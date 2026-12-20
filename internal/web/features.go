package web

import (
	"context"
	"encoding/json"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gopcorn/dashboard/internal/fleet"
)

// ---------- features across kernels ----------

// The live stream of a kernel says for each feature if it is on and the state of its circuit. The rollout
// (the share of callers) and the tenant switches come only from GET /admin/features. The dashboard asks
// every kernel for it at most once in featureInfoTTL, for all the people who look at the page, and keeps the answer.

// featureInfo is what GET /admin/features says about one feature on one kernel.
type featureInfo struct {
	Name    string          `json:"name"`
	Enabled bool            `json:"enabled"`
	Percent *int            `json:"percent,omitempty"` // nil: no rollout, all callers get the feature
	Tenants map[string]bool `json:"tenants,omitempty"`
	Circuit string          `json:"circuit,omitempty"`
}

// featureInfos is kernel name -> feature name -> info. A kernel that did not answer is not in it.
type featureInfos map[string]map[string]featureInfo

const featureInfoTTL = 10 * time.Second

type featureInfoCache struct {
	mu   sync.Mutex
	at   time.Time // when the kernels answered last; zero: never
	busy bool      // a fresh ask runs in the background
	data featureInfos
}

// askFeatureInfos asks every kernel for GET /admin/features. It waits 3 seconds at most.
func (s *Server) askFeatureInfos(ctx context.Context) featureInfos {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out := featureInfos{}
	for _, r := range s.fleet.FanOut(ctx, s.kernelNames(), "GET", "/admin/features", nil, "") {
		if !r.OK() {
			continue
		}
		var list []featureInfo
		if json.Unmarshal(r.Body, &list) != nil {
			continue
		}
		m := make(map[string]featureInfo, len(list))
		for _, f := range list {
			m[f.Name] = f
		}
		out[r.Kernel] = m
	}
	return out
}

// featureInfo returns what the kernels said last about their features. With wait, or when the dashboard
// never asked, it asks the kernels now. Otherwise it returns the last answer at once, and asks again in the
// background when that answer is older than featureInfoTTL. The maps it returns do not change: do not write to them.
func (s *Server) featureInfo(ctx context.Context, wait bool) featureInfos {
	c := &s.finfo
	c.mu.Lock()
	if !wait && !c.at.IsZero() {
		d := c.data
		if s.now().Sub(c.at) >= featureInfoTTL && !c.busy {
			c.busy = true
			go func() {
				fresh := s.askFeatureInfos(context.Background())
				c.mu.Lock()
				c.data, c.at, c.busy = fresh, s.now(), false
				c.mu.Unlock()
			}()
		}
		c.mu.Unlock()
		return d
	}
	c.mu.Unlock()
	fresh := s.askFeatureInfos(ctx)
	c.mu.Lock()
	c.data, c.at = fresh, s.now()
	c.mu.Unlock()
	return fresh
}

// forgetFeatureInfo makes the next featureInfo ask the kernels again, after a change.
func (s *Server) forgetFeatureInfo() {
	s.finfo.mu.Lock()
	s.finfo.at = time.Time{}
	s.finfo.mu.Unlock()
}

type matrixRow struct {
	Name     string
	Selected bool
	Cells    []matrixCell
}

type matrixCell struct {
	Kernel  string
	Present bool
	Enabled bool
	Circuit string
	Rate    float64
	Err5    float64
	Known   bool // the kernel told its rollout and tenant switches
	Percent int  // the share of callers, 100 when there is no rollout
	Tenants int  // the number of tenant switches
}

// matrixKernel is one column of the table: a kernel, and its status, so that old numbers of a kernel that is down say so.
type matrixKernel struct {
	Name   string
	Status string
}

type matrixView struct {
	Kernels  []matrixKernel
	Rows     []matrixRow
	Selected string // the feature of the panel, "" when there is none
}

// percentOf is the rollout of a feature: 100 when the kernel has none.
func percentOf(fi featureInfo) int {
	if fi.Percent == nil {
		return 100
	}
	return min(max(*fi.Percent, 0), 100)
}

func buildMatrix(states []fleet.State, infos featureInfos, selected string, now time.Time) matrixView {
	v := matrixView{Selected: selected}
	names := map[string]bool{}
	for _, st := range states {
		v.Kernels = append(v.Kernels, matrixKernel{st.Name, statusOf(st, now)})
		for _, f := range st.Snap.Features {
			names[f.Name] = true
		}
	}
	var list []string
	for n := range names {
		list = append(list, n)
	}
	sort.Strings(list)
	for _, name := range list {
		row := matrixRow{Name: name, Selected: name == selected}
		for _, st := range states {
			cell := matrixCell{Kernel: st.Name}
			for _, f := range st.Snap.Features {
				if f.Name == name {
					r := st.Rates[name]
					cell = matrixCell{Kernel: st.Name, Present: true, Enabled: f.Enabled, Circuit: f.Circuit, Rate: r.Calls, Err5: r.C5}
					if fi, ok := infos[st.Name][name]; ok {
						cell.Known, cell.Percent, cell.Tenants = true, percentOf(fi), len(fi.Tenants)
					}
				}
			}
			row.Cells = append(row.Cells, cell)
		}
		v.Rows = append(v.Rows, row)
	}
	return v
}

// ---------- the panel of one feature ----------

// limitsInfo is what GET /admin/limits returns.
type limitsInfo struct {
	TimeoutMillis *int64 `json:"timeout_ms"`
	MaxInFlight   *int64 `json:"max_in_flight"`
	RateLimit     *struct {
		PerSecond float64             `json:"per_second"`
		Burst     int                 `json:"burst"`
		Ops       map[string]rateRule `json:"ops"`
	} `json:"rate_limit"`
}

type rateRule struct {
	PerSecond float64 `json:"per_second"`
	Burst     int     `json:"burst"`
}

// limitsView is the limits of one kernel as the panel shows them.
type limitsView struct {
	Known       bool   // the kernel answered
	Err         string // why it did not
	TimeoutMs   int64  // 0: not known
	MaxInFlight int64  // 0: no limit
	HasRate     bool   // a default rate limit applies
	Rate        rateRule
	Ops         []opRule // the rules of the operations of this feature
}

type opRule struct {
	Op string
	rateRule
}

// limitsOf turns one answer of GET /admin/limits into the view of the feature: the rules of other
// features are left out.
func limitsOf(r fleet.Result, feature string) limitsView {
	if !r.OK() {
		return limitsView{Err: r.Error}
	}
	var li limitsInfo
	if err := json.Unmarshal(r.Body, &li); err != nil {
		return limitsView{Err: "The kernel sent limits that the dashboard cannot read."}
	}
	v := limitsView{Known: true}
	if li.TimeoutMillis != nil {
		v.TimeoutMs = *li.TimeoutMillis
	}
	if li.MaxInFlight != nil {
		v.MaxInFlight = *li.MaxInFlight
	}
	if rl := li.RateLimit; rl != nil {
		if rl.PerSecond > 0 {
			v.HasRate, v.Rate = true, rateRule{rl.PerSecond, rl.Burst}
		}
		for name, rule := range rl.Ops {
			if op, ok := strings.CutPrefix(name, feature+"."); ok {
				v.Ops = append(v.Ops, opRule{op, rule})
			}
		}
		sort.Slice(v.Ops, func(i, j int) bool { return v.Ops[i].Op < v.Ops[j].Op })
	}
	return v
}

type panelKernel struct {
	Name    string
	Status  string // up, down, stale, ...
	Enabled bool
	Circuit string
	Known   bool // the kernel told its rollout and tenant switches
	Percent int
	Checked bool // ticked in the kernel picker
	Limits  limitsView
}

// tenantRow is one tenant that has its own switch on at least one kernel.
type tenantRow struct {
	Tenant  string
	On, Off []string // the kernels where the switch of the tenant is on, and off
}

type featurePanel struct {
	Name       string
	Kernels    []panelKernel // only the kernels that have the feature
	On         int           // kernels where the feature is on
	Percent    int           // the share of callers when every kernel that told it agrees; -1 when they differ or nobody told
	AllTold    bool          // every kernel in the panel told its share
	Tenants    []tenantRow
	Circuits   bool // a kernel has circuit breakers
	LimitsSeen bool // the dashboard asked the kernels for their limits
}

// buildPanel makes the panel of one feature. picked says which kernels to tick: nil ticks all of them.
// limits may be nil: then the panel has no limits.
func buildPanel(states []fleet.State, infos featureInfos, limits map[string]limitsView, name string, picked map[string]bool, now time.Time) (featurePanel, bool) {
	p := featurePanel{Name: name, Percent: -1, LimitsSeen: limits != nil, AllTold: true}
	tenants := map[string]*tenantRow{}
	agreed, first := -1, true
	for _, st := range states {
		var ft *fleet.FeatureTotals
		for i := range st.Snap.Features {
			if st.Snap.Features[i].Name == name {
				ft = &st.Snap.Features[i]
			}
		}
		if ft == nil {
			continue
		}
		k := panelKernel{Name: st.Name, Status: statusOf(st, now), Enabled: ft.Enabled, Circuit: ft.Circuit, Checked: picked == nil || picked[st.Name]}
		fi, known := infos[st.Name][name]
		if known {
			// The page asked the kernel just now: its answer is newer than the last snapshot of the stream,
			// which may not show a change of a second ago yet.
			k.Enabled = fi.Enabled
			if fi.Circuit != "" {
				k.Circuit = fi.Circuit
			}
		}
		if k.Enabled {
			p.On++
		}
		if k.Circuit != "" {
			p.Circuits = true
		}
		if !known {
			p.AllTold = false
		} else {
			k.Known, k.Percent = true, percentOf(fi)
			switch {
			case first:
				agreed, first = k.Percent, false
			case agreed != k.Percent:
				agreed = -2
			}
			for t, on := range fi.Tenants {
				row := tenants[t]
				if row == nil {
					row = &tenantRow{Tenant: t}
					tenants[t] = row
				}
				if on {
					row.On = append(row.On, st.Name)
				} else {
					row.Off = append(row.Off, st.Name)
				}
			}
		}
		if limits != nil {
			k.Limits = limits[st.Name]
		}
		p.Kernels = append(p.Kernels, k)
	}
	if agreed >= 0 {
		p.Percent = agreed
	}
	for _, row := range tenants {
		p.Tenants = append(p.Tenants, *row)
	}
	sort.Slice(p.Tenants, func(i, j int) bool { return p.Tenants[i].Tenant < p.Tenants[j].Tenant })
	return p, len(p.Kernels) > 0
}

// askLimits asks the kernels for GET /admin/limits, for the panel. It waits 3 seconds at most.
func (s *Server) askLimits(ctx context.Context, kernels []string, feature string) map[string]limitsView {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out := map[string]limitsView{}
	for _, r := range s.fleet.FanOut(ctx, kernels, "GET", "/admin/limits", nil, "") {
		out[r.Kernel] = limitsOf(r, feature)
	}
	return out
}

// ---------- the result of a change ----------

// actView is the answer of every kernel to one change.
type actView struct {
	Title  string // what the change did, in words: "Turn off orders"
	Method string
	Path   string
	Body   string
	Rows   []actResult
	OK     int
	Total  int
}

type actResult struct {
	Result fleet.Result
	Pretty string
}

// changeTitle says in words what a change of a feature does. Other actions keep their title.
func changeTitle(def actionDef, params map[string]string, body []byte) string {
	var b struct {
		Enabled *bool `json:"enabled"`
		Percent *int  `json:"percent"`
	}
	raw := map[string]json.RawMessage{}
	if json.Unmarshal(body, &b) != nil || json.Unmarshal(body, &raw) != nil {
		return def.Title
	}
	name := params["name"]
	switch def.ID {
	case "feature-set":
		share := ""
		if b.Percent != nil {
			share = strconv.Itoa(*b.Percent) + " %"
		}
		switch {
		case b.Enabled != nil && b.Percent != nil && *b.Enabled:
			return "Turn on " + name + " for " + share + " of callers"
		case b.Enabled != nil && b.Percent != nil:
			return "Turn off " + name + " and set its share to " + share
		case b.Enabled != nil && *b.Enabled:
			return "Turn on " + name
		case b.Enabled != nil:
			return "Turn off " + name
		case b.Percent != nil:
			return "Set the share of " + name + " to " + share
		}
	case "operation-set":
		op := params["feature"] + "." + params["op"]
		switch {
		case b.Enabled != nil && *b.Enabled:
			return "Turn on " + op
		case b.Enabled != nil:
			return "Turn off " + op
		}
	case "tenant-set":
		tenant := params["tenant"]
		v, ok := raw["enabled"]
		switch {
		case !ok:
		case string(v) == "null":
			return "Let tenant " + tenant + " follow the global switch of " + name
		case b.Enabled != nil && *b.Enabled:
			return "Turn on " + name + " for tenant " + tenant
		case b.Enabled != nil:
			return "Turn off " + name + " for tenant " + tenant
		}
	}
	return def.Title
}

// ---------- the page ----------

// featuresData is what the features page needs. selected is the feature of the panel ("" for none),
// picked the kernels to tick in it (nil: all), result the answer to a change (nil: none).
func (s *Server) featuresData(c *Ctx, selected string, picked map[string]bool, result *actView) map[string]any {
	ctx := c.R.Context()
	states := s.fleet.States()
	data := map[string]any{"Title": "Features", "Path": "/features", "Result": result, "LiveQuery": ""}
	if selected == "" {
		data["M"] = buildMatrix(states, s.featureInfo(ctx, false), "", s.now())
		return data
	}
	var infos featureInfos
	var limits map[string]limitsView
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); infos = s.featureInfo(ctx, true) }()
	go func() { defer wg.Done(); limits = s.askLimits(ctx, s.kernelNames(), selected) }()
	wg.Wait()
	m := buildMatrix(states, infos, selected, s.now())
	p, ok := buildPanel(states, infos, limits, selected, picked, s.now())
	if !ok {
		m.Selected = ""
	}
	data["M"], data["Sel"], data["P"], data["Unknown"] = m, ok, p, !ok
	if ok {
		data["LiveQuery"] = "?feature=" + url.QueryEscape(selected)
	}
	return data
}

// The features page. /features?feature=NAME opens the panel of that feature. The live stream draws the
// table again every second; the panel and a result are outside it, so they do not change under the hand.
// pick=none opens the panel with no kernel ticked.
func (s *Server) featuresPage(c *Ctx) {
	q := c.R.URL.Query()
	var picked map[string]bool
	if q.Get("pick") == "none" {
		picked = map[string]bool{}
	}
	c.Render("features", s.featuresData(c, strings.TrimSpace(q.Get("feature")), picked, nil))
}

func (s *Server) liveFeatures(c *Ctx) {
	selected := c.R.URL.Query().Get("feature")
	c.live(func() string {
		return c.fragmentHTML("features", "features_body", map[string]any{"M": buildMatrix(s.fleet.States(), s.featureInfo(c.R.Context(), false), selected, s.now())})
	})
}

// featureResult shows the features page with the panel of the feature and the answer of each kernel to a change
// from that panel. The kernels that got the change stay ticked.
func (s *Server) featureResult(c *Ctx, name string, sent []string, v *actView) {
	s.forgetFeatureInfo()
	picked := map[string]bool{}
	for _, k := range sent {
		picked[k] = true
	}
	c.Render("features", s.featuresData(c, name, picked, v))
}
