package web

import (
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gopcorn/dashboard/internal/fleet"
)

// The /data/{what} pages: the answer of each kernel to one GET of the admin API, a card for each kernel,
// side by side. For the shapes that the dashboard knows, the card shows tables and labelled values. For the
// other shapes, it shows the JSON as nested tables (renderJSON).

// dataCard is the card of one kernel.
type dataCard struct {
	Kernel string
	Status string // the state of the kernel in the fleet: up, stale, down, draining, not ready; "" when not known
	Result fleet.Result
	At     time.Time // when the dashboard read the answer
	Err    string    // one sentence when there is no usable answer; "" when there is
	ErrCls string    // bad, or warn when the kernel does not offer the route (501)
	View   any       // the answer in a known shape; nil means the generic view
}

// dataLayouts names the pages with a layout of their own. A page that is not here shows the generic view.
var dataLayouts = map[string]bool{
	"info": true, "calls": true, "events": true, "storage": true, "processes": true, "runners": true, "workflows": true,
	"catalog": true, "security": true, "tokens": true, "keys": true, "limits": true, "policy": true, "log-level": true, "audit": true,
}

// dataWide names the pages whose cards hold wide tables: one card a row.
var dataWide = map[string]bool{"calls": true, "storage": true, "catalog": true, "runners": true, "workflows": true, "keys": true, "audit": true}

// dataChange is the link to the card on /actions that changes what a page shows. Role is the role it needs.
type dataChange struct {
	Href, Text, Role string
}

var dataChanges = map[string]dataChange{
	"limits":    {"/actions#limits", "Change the rate limits", RoleAdmin},
	"tokens":    {"/actions#token-revoke", "End an admin token", RoleAdmin},
	"keys":      {"/actions#key-revoke", "End an API key", RoleAdmin},
	"events":    {"/actions#events-replay", "Send events again", RoleOperator},
	"workflows": {"/actions#workflow-signal", "Send a signal to a workflow", RoleOperator},
	"policy":    {"/actions#policy-reload", "Reload the policy file", RoleOperator},
	"log-level": {"/actions#log-level", "Change the log level", RoleOperator},
}

// changeFor gives the change link of a page for a role, or nil when the role may not make the change.
func changeFor(what, role string) *dataChange {
	c, ok := dataChanges[what]
	if !ok || roleRank(role) < roleRank(c.Role) {
		return nil
	}
	return &c
}

// ---------- the known shapes ----------

type infoView struct {
	Version       string    `json:"version"`
	ConfigHash    string    `json:"config_hash"`
	GoVersion     string    `json:"go_version"`
	Instance      string    `json:"instance_id"`
	Host          string    `json:"hostname"`
	Started       time.Time `json:"started_at"`
	Uptime        float64   `json:"uptime_seconds"`
	Sources       []string  `json:"config_sources"`
	VersionDiffer bool      `json:"-"`
	ConfigDiffer  bool      `json:"-"`
	MajVersion    string    `json:"-"`
	MajConfig     string    `json:"-"`
}

type dCallEdge struct {
	From    string  `json:"from"`
	Feature string  `json:"feature"`
	Op      string  `json:"op"`
	Calls   int64   `json:"calls"`
	C4      int64   `json:"client_errors"`
	C5      int64   `json:"server_errors"`
	Mean    float64 `json:"mean_seconds"`
}

type callsView struct {
	Edges    []dCallEdge `json:"edges"`
	MaxEdges int         `json:"max_edges"`
	Kernel   string      `json:"-"` // for the links to the operations
}

type topicStats struct {
	Topic       string   `json:"topic"`
	Waiting     int64    `json:"waiting"`
	Retries     int64    `json:"retries"`
	DeadLetters int64    `json:"dead_letters"`
	Subscribers []string `json:"subscribers"`
}

type eventsView struct {
	Waiting     int64        `json:"waiting"`
	OldestAgeMs int64        `json:"oldest_age_ms"`
	Retries     int64        `json:"retries"`
	DeadLetters int64        `json:"dead_letters"`
	Topics      []topicStats `json:"topics"`
	Durable     bool         `json:"durable"`
}

type backendStatus struct {
	Kind      string  `json:"kind"`
	Address   string  `json:"address"`
	Healthy   bool    `json:"healthy"`
	Error     string  `json:"error"`
	LatencyMs float64 `json:"latency_ms"`
	Lag       *int64  `json:"consumer_lag"`
	Open      int     `json:"open_connections"`
	Max       int     `json:"max_connections"`
	Detail    string  `json:"detail"`
}

type migrationInfo struct {
	Feature   string    `json:"feature"`
	File      string    `json:"file"`
	Checksum  string    `json:"checksum"`
	AppliedAt time.Time `json:"applied_at"`
}

type storageView struct {
	Backends   []backendStatus `json:"backends"`
	Migrations []migrationInfo `json:"migrations"`
	Note       string          `json:"note"`
}

type processRow struct {
	Name     string    `json:"name"`
	Since    time.Time `json:"since"`
	Features []string  `json:"features"`
}

type runnerRow struct {
	Feature   string    `json:"feature"`
	Name      string    `json:"name"`
	State     string    `json:"state"`
	Ready     bool      `json:"ready"`
	Required  bool      `json:"require_ready"`
	Exclusive bool      `json:"exclusive"`
	Restarts  int64     `json:"restarts"`
	LastError string    `json:"last_error"`
	LastStart time.Time `json:"last_start"`
	Off       bool      `json:"switched_off"`
	Process   string    `json:"process"`
}

type workflowRow struct {
	ID     string    `json:"id"`
	Name   string    `json:"name"`
	Status string    `json:"status"`
	Error  string    `json:"error"`
	Start  time.Time `json:"start"`
	End    time.Time `json:"end"`
}

type catalogRow struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Enabled bool   `json:"enabled"`
	Ops     []struct {
		Name    string `json:"name"`
		Enabled bool   `json:"enabled"`
	} `json:"ops"`
	KeySpaces []json.RawMessage `json:"key_spaces"`
}

// listView is a list of rows with the raw answer, for the "Raw data" part of the card.
type listView[T any] struct {
	Rows []T
	Raw  json.RawMessage
}

type securityFacts struct {
	TLS              bool   `json:"tls"`
	AdminSeparate    bool   `json:"admin_separate"`
	ClientCert       bool   `json:"client_cert"`
	SocketPrivate    bool   `json:"socket_private"`
	SignIn           bool   `json:"sign_in"`
	StorageIsolation string `json:"storage_isolation"`
}

type securityView struct {
	Tokens        int            `json:"admin_tokens"`
	AllScopes     int            `json:"admin_tokens_all_scopes"`
	WithExpiry    int            `json:"admin_tokens_with_expiry"`
	DefaultToken  bool           `json:"default_admin_token"`
	FailedSignIns int            `json:"failed_admin_signins_1h"`
	Blocked       []string       `json:"blocked_addresses"`
	LockoutOn     bool           `json:"lockout_on"`
	Facts         *securityFacts `json:"facts"`
}

// tokenRow is one admin token. It has no field for a token value: a value that a kernel sends is dropped here.
type tokenRow struct {
	Name     string     `json:"name"`
	Scopes   []string   `json:"scopes"`
	LastUsed *time.Time `json:"last_used"`
	LastFrom string     `json:"last_from"`
	Expires  *time.Time `json:"expires"`
	Revoked  bool       `json:"revoked"`
	Expired  bool       `json:"-"`
}

// keyRow is one API key. Like tokenRow, it has no field for the key itself.
type keyRow struct {
	Name     string     `json:"name"`
	Provider string     `json:"provider"`
	Subject  string     `json:"subject"`
	Tenant   string     `json:"tenant"`
	Scopes   []string   `json:"scopes"`
	Operator bool       `json:"operator"`
	LastUsed *time.Time `json:"last_used"`
	Requests int64      `json:"requests"`
	Revoked  bool       `json:"revoked"`
}

type dRateRule struct {
	PerSecond float64 `json:"per_second"`
	Burst     int     `json:"burst"`
}

type dOpRate struct {
	Op string
	dRateRule
}

type dLimitsView struct {
	TimeoutMs   int64 `json:"timeout_ms"`
	MaxInFlight int64 `json:"max_in_flight"`
	InFlight    int64 `json:"in_flight"`
	RateLimit   *struct {
		dRateRule
		Ops map[string]dRateRule `json:"ops"`
	} `json:"rate_limit"`
	OpRates []dOpRate `json:"-"`
}

type dPolicyRule struct {
	Op       string
	Access   string   `json:"access"`
	Requires []string `json:"requires"`
}

type policyView struct {
	File     string                 `json:"file"`
	LoadedAt *time.Time             `json:"loaded_at"`
	SHA      string                 `json:"sha256"`
	Ops      map[string]dPolicyRule `json:"operations"`
	Rules    []dPolicyRule          `json:"-"`
}

type logLevelView struct {
	Level string `json:"level"`
}

type kernelAuditRow struct {
	Time      time.Time         `json:"time"`
	Actor     string            `json:"actor"`
	OnBehalf  string            `json:"on_behalf_of"`
	Action    string            `json:"action"`
	Feature   string            `json:"feature"`
	Outcome   string            `json:"outcome"`
	Remote    string            `json:"remote"`
	RequestID string            `json:"request_id"`
	Detail    map[string]string `json:"detail"`
}

// parseView reads the answer of a kernel in the shape of the page. It returns nil when the page has no
// layout of its own or the answer does not fit the shape: the card then shows the generic view.
func parseView(what string, body json.RawMessage, now time.Time) any {
	list := func(into any) bool { return json.Unmarshal(body, into) == nil }
	switch what {
	case "info":
		var v infoView
		if list(&v) {
			return &v
		}
	case "calls":
		var v callsView
		if list(&v) {
			sort.SliceStable(v.Edges, func(i, j int) bool {
				a, b := v.Edges[i], v.Edges[j]
				if a.Calls != b.Calls {
					return a.Calls > b.Calls
				}
				return a.From+" "+a.Feature+"."+a.Op < b.From+" "+b.Feature+"."+b.Op
			})
			return &v
		}
	case "events":
		var v eventsView
		if list(&v) {
			return &v
		}
	case "storage":
		var v storageView
		if list(&v) {
			return &v
		}
	case "processes":
		var v listView[processRow]
		if list(&v.Rows) {
			v.Raw = body
			return &v
		}
	case "runners":
		var v listView[runnerRow]
		if list(&v.Rows) {
			v.Raw = body
			return &v
		}
	case "workflows":
		var v listView[workflowRow]
		if list(&v.Rows) {
			v.Raw = body
			return &v
		}
	case "catalog":
		var v listView[catalogRow]
		if list(&v.Rows) {
			v.Raw = body
			return &v
		}
	case "security":
		var v securityView
		if list(&v) {
			return &v
		}
	case "tokens":
		var v listView[tokenRow]
		if list(&v.Rows) {
			for i := range v.Rows {
				if e := v.Rows[i].Expires; e != nil && !e.IsZero() && e.Before(now) {
					v.Rows[i].Expired = true
				}
			}
			return &v // no Raw: the page never shows what the kernel sent about tokens as it is
		}
	case "keys":
		var v listView[keyRow]
		if list(&v.Rows) {
			return &v
		}
	case "limits":
		var v dLimitsView
		if list(&v) {
			if v.RateLimit != nil {
				for op, r := range v.RateLimit.Ops {
					v.OpRates = append(v.OpRates, dOpRate{op, r})
				}
				sort.Slice(v.OpRates, func(i, j int) bool { return v.OpRates[i].Op < v.OpRates[j].Op })
			}
			return &v
		}
	case "policy":
		var v policyView
		if list(&v) {
			for op, r := range v.Ops {
				r.Op = op
				v.Rules = append(v.Rules, r)
			}
			sort.Slice(v.Rules, func(i, j int) bool { return v.Rules[i].Op < v.Rules[j].Op })
			return &v
		}
	case "log-level":
		var v logLevelView
		if list(&v) && v.Level != "" {
			return &v
		}
	case "audit":
		var v listView[kernelAuditRow]
		if list(&v.Rows) {
			return &v
		}
	}
	return nil
}

// errOf says in one sentence why a card has no usable answer, and how serious it is.
func errOf(r fleet.Result, note string) (string, string) {
	switch {
	case r.OK():
		return "", ""
	case r.Status == 0:
		return "The dashboard cannot reach this kernel: " + r.Error + ".", "bad"
	case r.Status == 501:
		msg := "This kernel does not offer this view."
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(r.Body, &e) == nil && e.Error != "" {
			msg = "This kernel does not offer this view: " + e.Error + "."
		}
		return msg, "warn"
	case r.Status == 401 || r.Status == 403:
		msg := "The kernel refused the token of the dashboard (" + r.Error + ")."
		if note != "" {
			msg += " The token " + note + "."
		}
		return msg, "bad"
	}
	if r.Error == "" {
		return "The kernel sent an answer that the dashboard cannot read.", "bad"
	}
	return "The kernel did not give the data: " + r.Error + ".", "bad"
}

// buildDataCards makes the cards of a page from the answers of the kernels. states gives the state of each
// kernel in the fleet. For the page "info", it marks the kernels that run another version or config than most.
func buildDataCards(what string, results []fleet.Result, states []fleet.State, now time.Time) []dataCard {
	status := map[string]string{}
	for _, st := range states {
		status[st.Name] = statusOf(st, now)
	}
	src := dataSources[what]
	cards := make([]dataCard, len(results))
	for i, r := range results {
		c := dataCard{Kernel: r.Kernel, Status: status[r.Kernel], Result: r, At: now}
		c.Err, c.ErrCls = errOf(r, src.Note)
		if c.Err == "" && dataLayouts[what] {
			c.View = parseView(what, r.Body, now)
			if v, ok := c.View.(*callsView); ok {
				v.Kernel = r.Kernel
			}
		}
		cards[i] = c
	}
	if what == "info" {
		var versions, configs []string
		for _, c := range cards {
			if v, ok := c.View.(*infoView); ok {
				versions, configs = append(versions, v.Version), append(configs, v.ConfigHash)
			}
		}
		mv, mc := majority(versions), majority(configs)
		for _, c := range cards {
			if v, ok := c.View.(*infoView); ok {
				v.MajVersion, v.MajConfig = mv, mc
				v.VersionDiffer, v.ConfigDiffer = v.Version != mv, v.ConfigHash != mc
			}
		}
	}
	return cards
}

func (s *Server) dataCards(ctx context.Context, what string, kernels []string) []dataCard {
	src := dataSources[what]
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if len(kernels) == 0 {
		kernels = s.kernelNames()
	}
	res := s.fleet.FanOut(ctx, kernels, "GET", src.Path, nil, "")
	return buildDataCards(what, res, s.fleet.States(), s.now())
}

// dataBody is the data of the template "data_body": the page and the fragment share it.
func (s *Server) dataBody(c *Ctx, what string, kernels []string) map[string]any {
	return map[string]any{"What": what, "Src": dataSources[what], "Cards": s.dataCards(c.R.Context(), what, kernels),
		"Wide": dataWide[what], "Change": changeFor(what, c.User.Role)}
}

// dataChoice is one chip of the kernel picker of a data page.
type dataChoice struct {
	Name, Href string
	Current    bool
}

func kernelChoices(what string, names, chosen []string) []dataChoice {
	out := []dataChoice{{Name: "All kernels", Href: "/data/" + what, Current: len(chosen) == 0}}
	for _, n := range names {
		cur := len(chosen) == 1 && chosen[0] == n
		out = append(out, dataChoice{Name: n, Href: "/data/" + what + dataQuery([]string{n}), Current: cur})
	}
	return out
}

// toneOf gives the pill class of a state word of a runner or a workflow. The pill always shows the word too.
func toneOf(state string) string {
	switch strings.ToLower(strings.NewReplacer("_", "", " ", "", "-", "").Replace(state)) {
	case "running", "completed", "ok", "healthy", "active":
		return "ok"
	case "backingoff", "stopping", "standby", "continuedasnew", "timedout", "nodata":
		return "warn"
	case "failed", "terminated", "error", "firing":
		return "bad"
	}
	return "off"
}

// fmtMs says a time in milliseconds in words: whole seconds as "2 s", the rest as fmtDur does.
func fmtMs(ms int64) string {
	if ms >= 1000 && ms%1000 == 0 {
		return strconv.FormatInt(ms/1000, 10) + " s"
	}
	return fmtDur(float64(ms) / 1000)
}
