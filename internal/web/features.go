package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gopcorn/dashboard/internal/fleet"
	"github.com/gopcorn/dashboard/internal/store"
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

// featureInfoAt is when the kernels answered GET /admin/features last; zero when they never did, or after a change.
func (s *Server) featureInfoAt() time.Time {
	s.finfo.mu.Lock()
	defer s.finfo.mu.Unlock()
	return s.finfo.at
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
	Href     string // opens the drawer of the feature, with the same filter
	Ops      int    // the number of operations; -1 when no kernel told it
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
	Selected string // the feature of the drawer, "" when there is none
	Q        string // the filter on the names
	Total    int    // the features before the filter
	Back     string // this view: a switch in the table comes back to it
	ClearURL string // the same view with no filter
}

// matrixOpts says what the table shows besides the state of the fleet.
type matrixOpts struct {
	Selected string         // the feature of the drawer
	Q        string         // keep the features whose name has this text, in any case
	Tab      string         // the tab of the drawer
	InfoAt   time.Time      // when the kernels told infos: newer than the last event of a kernel, infos win
	Ops      map[string]int // feature -> number of operations; a feature not in it shows no number
}

// Tabs of the drawer. The first one is the default and is not in the URL.
var drawerTabs = []string{"controls", "operations", "activity"}

func tabOf(s string) string {
	for _, t := range drawerTabs {
		if s == t {
			return t
		}
	}
	return drawerTabs[0]
}

// featuresURL is a view of the features page: the drawer of feature (none for ""), on tab, with the filter q.
func featuresURL(feature, q, tab string) string {
	v := url.Values{}
	if feature != "" {
		v.Set("feature", feature)
		if t := tabOf(tab); t != drawerTabs[0] {
			v.Set("tab", t)
		}
	}
	if q != "" {
		v.Set("q", q)
	}
	if len(v) == 0 {
		return "/features"
	}
	return "/features?" + v.Encode()
}

// safeBack keeps only a view of the features page, rebuilt from its known parts. Anything else is "/features".
func safeBack(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Path != "/features" {
		return "/features"
	}
	q := u.Query()
	return featuresURL(q.Get("feature"), q.Get("q"), q.Get("tab"))
}

// percentOf is the rollout of a feature: 100 when the kernel has none.
func percentOf(fi featureInfo) int {
	if fi.Percent == nil {
		return 100
	}
	return min(max(*fi.Percent, 0), 100)
}

func buildMatrix(states []fleet.State, infos featureInfos, o matrixOpts, now time.Time) matrixView {
	o.Q = strings.TrimSpace(o.Q)
	v := matrixView{Selected: o.Selected, Q: o.Q, Back: featuresURL(o.Selected, o.Q, o.Tab), ClearURL: featuresURL(o.Selected, "", o.Tab)}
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
	v.Total = len(list)
	needle := strings.ToLower(o.Q)
	for _, name := range list {
		if needle != "" && !strings.Contains(strings.ToLower(name), needle) {
			continue
		}
		row := matrixRow{Name: name, Selected: name == o.Selected, Href: featuresURL(name, o.Q, o.Tab), Ops: -1}
		if n, ok := o.Ops[name]; ok {
			row.Ops = n
		}
		for _, st := range states {
			cell := matrixCell{Kernel: st.Name}
			for _, f := range st.Snap.Features {
				if f.Name == name {
					r := st.Rates[name]
					cell = matrixCell{Kernel: st.Name, Present: true, Enabled: f.Enabled, Circuit: f.Circuit, Rate: r.Calls, Err5: r.C5}
					if fi, ok := infos[st.Name][name]; ok {
						cell.Known, cell.Percent, cell.Tenants = true, percentOf(fi), len(fi.Tenants)
						// Just after a change the kernel told its new state before the stream did.
						if !o.InfoAt.IsZero() && o.InfoAt.After(st.LastSeen) {
							cell.Enabled = fi.Enabled
							if fi.Circuit != "" {
								cell.Circuit = fi.Circuit
							}
						}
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
	Circuits   bool   // a kernel has circuit breakers
	Circuit    string // the state of the circuit when every kernel has the same one; "" when they differ or have none
	LimitsSeen bool   // the dashboard asked the kernels for their limits

	// The drawer around the panel, filled by featuresData.
	Tab         string // controls, operations or activity
	Q           string // the filter of the table, kept in every link
	OpCount     int    // the number of operations; -1 when no kernel told it
	Ops         []panelOp
	OpsKnown    bool // a kernel sent its catalog
	Activity    []activityRow
	ActivityErr bool // the dashboard could not read its audit log
}

// panelOp is one operation of the feature, over the kernels that have it.
type panelOp struct {
	Op, Name   string // "buy", "shop.buy"
	Access     string // after the policy
	ByPolicy   bool
	On, Of     int // the switch of the operation is on in On of Of kernels
	Calls      int64
	CallsKnown bool // a kernel sent its numbers
}

// activityRow is one change of the feature in the dashboard's audit log.
type activityRow struct {
	At         time.Time
	Actor      string
	Title      string // "Turn off orders"
	OK, Failed []string
}

// drawerTab is one tab of the drawer: a link to the same page with another tab.
type drawerTab struct {
	ID, Label, Href string
	Current         bool
}

// State is the state of the feature in one word: on, off, or mixed when the kernels differ.
func (p featurePanel) State() string {
	switch p.On {
	case len(p.Kernels):
		return "on"
	case 0:
		return "off"
	}
	return "mixed"
}

// KernelNames are the kernels that have the feature, for "applies to local".
func (p featurePanel) KernelNames() string {
	var out []string
	for _, k := range p.Kernels {
		out = append(out, k.Name)
	}
	if len(out) > 3 {
		return strconv.Itoa(len(out)) + " kernels"
	}
	return strings.Join(out, ", ")
}

func (p featurePanel) Tabs() []drawerTab {
	labels := map[string]string{"controls": "Controls", "operations": "Operations", "activity": "Activity"}
	var out []drawerTab
	for _, t := range drawerTabs {
		out = append(out, drawerTab{ID: t, Label: labels[t], Href: featuresURL(p.Name, p.Q, t), Current: t == p.Tab})
	}
	return out
}

// CloseURL is the table with the same filter and no drawer.
func (p featurePanel) CloseURL() string { return featuresURL("", p.Q, "") }

// PickURL is the drawer with every kernel ticked; PickNoneURL with none.
func (p featurePanel) PickURL() string     { return featuresURL(p.Name, p.Q, p.Tab) }
func (p featurePanel) PickNoneURL() string { return p.PickURL() + "&pick=none" }

// Back is the view of the drawer, where a change comes back to.
func (p featurePanel) Back() string { return featuresURL(p.Name, p.Q, p.Tab) }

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
	for i, k := range p.Kernels {
		if i == 0 {
			p.Circuit = k.Circuit
		} else if k.Circuit != p.Circuit {
			p.Circuit = ""
			break
		}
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

// catalogs gives the catalog of each kernel. With wait it asks the kernels that are up, through the short cache
// (kcache.go), as the operations pages do. Otherwise, and for a kernel that is not up, it takes the last answer
// of any age and never waits. A kernel with no answer is not in the map.
func (s *Server) catalogs(ctx context.Context, wait bool) map[string][]catalogFeature {
	out := map[string][]catalogFeature{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, st := range s.fleet.States() {
		if wait && statusOf(st, s.now()) == "up" {
			wg.Add(1)
			go func(name string) {
				defer wg.Done()
				if cat, err := cachedGet[[]catalogFeature](ctx, s, name, "/admin/catalog", ttlCatalog); err == nil {
					mu.Lock()
					out[name] = cat
					mu.Unlock()
				}
			}(st.Name)
			continue
		}
		if v, ok, _ := s.kcache.peek(st.Name, "/admin/catalog", ttlCatalog, s.now()); ok {
			if cat, ok := v.([]catalogFeature); ok {
				out[st.Name] = cat
			}
		}
	}
	wg.Wait()
	return out
}

// opCounts is the number of operations of each feature, over all kernels: an operation counts once.
func opCounts(cats map[string][]catalogFeature) map[string]int {
	seen := map[string]map[string]bool{}
	for _, cat := range cats {
		for _, f := range cat {
			if seen[f.Name] == nil {
				seen[f.Name] = map[string]bool{}
			}
			for _, op := range f.Ops {
				seen[f.Name][op.Name] = true
			}
		}
	}
	out := make(map[string]int, len(seen))
	for f, ops := range seen {
		out[f] = len(ops)
	}
	return out
}

// panelOps lists the operations of feature on the kernels, by name. metrics may lack a kernel: its calls are not known.
func panelOps(cats map[string][]catalogFeature, metrics map[string]map[string]opMetrics, feature string, kernels []string) []panelOp {
	byName := map[string]*panelOp{}
	var names []string
	for _, k := range kernels {
		for _, f := range cats[k] {
			if f.Name != feature {
				continue
			}
			for _, op := range f.Ops {
				p := byName[op.Name]
				if p == nil {
					p = &panelOp{Op: op.Name, Name: feature + "." + op.Name}
					p.Access, p.ByPolicy = effectiveAccess(op)
					byName[op.Name] = p
					names = append(names, op.Name)
				}
				p.Of++
				if op.Enabled {
					p.On++
				}
				if m, ok := metrics[k]; ok {
					p.CallsKnown = true
					p.Calls += m[p.Name].Calls
				}
			}
		}
	}
	sort.Strings(names)
	out := make([]panelOp, 0, len(names))
	for _, n := range names {
		out = append(out, *byName[n])
	}
	return out
}

// activityOf turns the audit rows of the changes of a feature into lines: what changed, who, where.
func activityOf(rows []store.AuditRow) []activityRow {
	out := make([]activityRow, 0, len(rows))
	for _, r := range rows {
		var d struct {
			Kernels map[string]string `json:"kernels"`
			Params  map[string]string `json:"params"`
			Body    string            `json:"body"`
		}
		_ = json.Unmarshal(r.Detail, &d)
		a := activityRow{At: r.At, Actor: r.Actor, Title: r.Action}
		if def, ok := findAction(strings.TrimPrefix(r.Action, "act.")); ok {
			a.Title = changeTitle(def, d.Params, []byte(d.Body))
		}
		for k, res := range d.Kernels {
			if res == "ok" {
				a.OK = append(a.OK, k)
			} else {
				a.Failed = append(a.Failed, k)
			}
		}
		sort.Strings(a.OK)
		sort.Strings(a.Failed)
		out = append(out, a)
	}
	return out
}

// featureActivity reads the last changes of a feature from the dashboard's audit log: its switch and share, its
// tenant switches and the switches of its operations. The targets are the kernel paths that act writes.
func (s *Server) featureActivity(ctx context.Context, feature string, n int) ([]activityRow, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	e := url.PathEscape(feature)
	rows, err := s.st.ListAuditTargets(ctx, "/admin/features/"+e, []string{"/admin/features/" + e + "/tenants/", "/admin/operations/" + e + "/"}, n)
	if err != nil {
		return nil, err
	}
	return activityOf(rows), nil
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

// featuresQuery is the view of the features page that the URL asks for: the drawer of a feature, its tab, and
// the filter of the table.
type featuresQuery struct {
	Feature, Tab, Q string
}

func featuresQueryOf(q url.Values) featuresQuery {
	return featuresQuery{Feature: strings.TrimSpace(q.Get("feature")), Tab: tabOf(q.Get("tab")), Q: strings.TrimSpace(q.Get("q"))}
}

// liveQuery is the query of the live stream of the table: the same selection and filter.
func (fq featuresQuery) liveQuery() string {
	if u := featuresURL(fq.Feature, fq.Q, fq.Tab); u != "/features" {
		return strings.TrimPrefix(u, "/features")
	}
	return ""
}

// featuresData is what the features page needs. fq is the view, picked the kernels to tick in the drawer
// (nil: all), result the answer to a change (nil: none).
func (s *Server) featuresData(c *Ctx, fq featuresQuery, picked map[string]bool, result *actView) map[string]any {
	ctx := c.R.Context()
	states := s.fleet.States()
	data := map[string]any{"Title": "Features", "Path": "/features", "Result": result, "LiveQuery": "", "Q": fq.Q}
	if fq.Feature == "" {
		infos := s.featureInfo(ctx, false)
		data["M"] = buildMatrix(states, infos, matrixOpts{Q: fq.Q, InfoAt: s.featureInfoAt(), Ops: opCounts(s.catalogs(ctx, true))}, s.now())
		data["LiveQuery"] = fq.liveQuery()
		return data
	}
	var infos featureInfos
	var limits map[string]limitsView
	var cats map[string][]catalogFeature
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); infos = s.featureInfo(ctx, true) }()
	go func() { defer wg.Done(); cats = s.catalogs(ctx, true) }()
	if fq.Tab == "controls" {
		wg.Add(1)
		go func() { defer wg.Done(); limits = s.askLimits(ctx, s.kernelNames(), fq.Feature) }()
	}
	wg.Wait()
	p, ok := buildPanel(states, infos, limits, fq.Feature, picked, s.now())
	if !ok {
		fq.Feature, fq.Tab = "", ""
	}
	counts := opCounts(cats)
	m := buildMatrix(states, infos, matrixOpts{Selected: fq.Feature, Q: fq.Q, Tab: fq.Tab, InfoAt: s.featureInfoAt(), Ops: counts}, s.now())
	data["M"], data["Sel"], data["Unknown"], data["LiveQuery"] = m, ok, !ok, fq.liveQuery()
	if !ok {
		return data
	}
	p.Tab, p.Q, p.OpCount = fq.Tab, fq.Q, -1
	if n, known := counts[p.Name]; known {
		p.OpCount = n
	}
	var kernels []string
	for _, k := range p.Kernels {
		kernels = append(kernels, k.Name)
	}
	switch fq.Tab {
	case "operations":
		metrics := map[string]map[string]opMetrics{}
		var mu sync.Mutex
		for _, k := range kernels {
			if _, has := cats[k]; !has {
				continue
			}
			p.OpsKnown = true
			wg.Add(1)
			go func(k string) {
				defer wg.Done()
				if m, err := cachedGet[map[string]opMetrics](ctx, s, k, "/admin/metrics", ttlMetrics); err == nil {
					mu.Lock()
					metrics[k] = m
					mu.Unlock()
				}
			}(k)
		}
		wg.Wait()
		p.Ops = panelOps(cats, metrics, p.Name, kernels)
	case "activity":
		rows, err := s.featureActivity(ctx, p.Name, 10)
		if err != nil {
			s.log.Error("features: activity", "feature", p.Name, "err", err)
		}
		p.Activity, p.ActivityErr = rows, err != nil
	}
	data["P"] = p
	return data
}

// The features page. /features?feature=NAME opens the drawer of that feature, &tab= picks its tab, and q filters
// the table. The live stream draws the table again every second; the drawer and a result are outside it, so they
// do not change under the hand. pick=none opens the drawer with no kernel ticked.
func (s *Server) featuresPage(c *Ctx) {
	q := c.R.URL.Query()
	var picked map[string]bool
	if q.Get("pick") == "none" {
		picked = map[string]bool{}
	}
	c.Render("features", s.featuresData(c, featuresQueryOf(q), picked, nil))
}

func (s *Server) liveFeatures(c *Ctx) {
	fq := featuresQueryOf(c.R.URL.Query())
	c.live(func() string {
		o := matrixOpts{Selected: fq.Feature, Q: fq.Q, Tab: fq.Tab, InfoAt: s.featureInfoAt(), Ops: opCounts(s.catalogs(c.R.Context(), false))}
		return c.fragmentHTML("features", "features_body", map[string]any{"M": buildMatrix(s.fleet.States(), s.featureInfo(c.R.Context(), false), o, s.now())})
	})
}

// featureResult shows the features page with the drawer of the feature and the answer of each kernel to a change
// from that drawer. The kernels that got the change stay ticked. back is the view the change came from.
func (s *Server) featureResult(c *Ctx, name, back string, sent []string, v *actView) {
	s.forgetFeatureInfo()
	picked := map[string]bool{}
	for _, k := range sent {
		picked[k] = true
	}
	u, _ := url.Parse(safeBack(back))
	fq := featuresQueryOf(u.Query())
	fq.Feature, fq.Tab = name, "controls"
	c.Render("features", s.featuresData(c, fq, picked, v))
}

// toggleResult ends a change of a switch: of a feature (op "") in the features table, or of an operation in the
// operations list. Back to the same view, with a toast that says the new state, or why a kernel did not change.
// When every kernel changed, the toast can undo it.
func (s *Server) toggleResult(c *Ctx, feature, op, back string, enabled bool, sent []string, v *actView) {
	name := feature
	if op == "" {
		s.forgetFeatureInfo()
		back = safeBack(back)
	} else {
		name = feature + "." + op
		for _, k := range sent {
			s.kcache.forget(k, "/admin/catalog")
		}
		back = safeOpsBack(back)
	}
	state := "off"
	if enabled {
		state = "on"
	}
	if v.OK == v.Total {
		c.S.setFlash(c.W, flash{Kind: "ok", Text: name + " is " + state + " on " + strings.Join(sent, ", ") + ".",
			Undo: &flashUndo{Feature: feature, Op: op, Kernels: sent, Enabled: !enabled, Back: back}})
	} else {
		var why []string
		for _, r := range v.Rows {
			if !r.Result.OK() {
				msg := r.Result.Error
				if msg == "" {
					msg = "status " + strconv.Itoa(r.Result.Status)
				}
				why = append(why, r.Result.Kernel+": "+msg)
			}
		}
		c.failed(name + " did not change on " + strings.Join(why, "; ") + ".")
	}
	http.Redirect(c.W, c.R, back, http.StatusSeeOther)
}
