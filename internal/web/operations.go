package web

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gopcorn/dashboard/internal/fleet"
)

// ---------- the operations of a kernel ----------

// The operations pages read the kernels on demand, through the short cache (kcache.go). No database.
// How long each answer stays in the cache:
const (
	ttlCatalog  = 60 * time.Second
	ttlFeatures = 30 * time.Second
	ttlLimits   = 30 * time.Second
	ttlPolicy   = 30 * time.Second
	ttlMetrics  = 10 * time.Second
	ttlCalls    = 10 * time.Second
	ttlFailures = 10 * time.Second
)

// catalogFeature is one feature of GET /admin/catalog.
type catalogFeature struct {
	Name    string      `json:"name"`
	Version string      `json:"version"`
	Enabled bool        `json:"enabled"`
	Ops     []catalogOp `json:"ops"`
}

// catalogOp is one operation of GET /admin/catalog: its switch and the checks that run before its handler.
type catalogOp struct {
	Name           string    `json:"name"`
	Enabled        bool      `json:"enabled"`
	Access         string    `json:"access"`
	Requires       []string  `json:"requires"`
	Headers        []string  `json:"headers"`
	Guards         []string  `json:"guards"`
	PolicyAccess   string    `json:"policy_access"`
	PolicyRequires []string  `json:"policy_requires"`
	Request        []opField `json:"request"`
	Response       []opField `json:"response"`
}

type opField struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// opMetrics is one operation of GET /admin/metrics. All numbers are totals since the kernel started.
type opMetrics struct {
	Calls         int64            `json:"calls"`
	ByStatus      map[int]int64    `json:"by_status"`
	TotalMicros   int64            `json:"total_micros"`
	SlowestMicros int64            `json:"slowest_micros"`
	ByCode        map[string]int64 `json:"by_code"`
	P50           float64          `json:"p50_seconds"`
	P95           float64          `json:"p95_seconds"`
	P99           float64          `json:"p99_seconds"`
}

// unmatchedKey counts the calls whose name is not a real operation, for example an unknown feature.
const unmatchedKey = "_unmatched"

type policyInfo struct {
	File       string                `json:"file"`
	LoadedAt   time.Time             `json:"loaded_at"`
	SHA256     string                `json:"sha256"`
	Operations map[string]policyRule `json:"operations"`
}

type policyRule struct {
	Access   string   `json:"access"`
	Requires []string `json:"requires"`
}

type callsInfo struct {
	Edges []callEdge `json:"edges"`
}

// callEdge is the calls from one feature to one operation. The kernel does not know the calling operation.
type callEdge struct {
	From         string  `json:"from"`
	Feature      string  `json:"feature"`
	Op           string  `json:"op"`
	Calls        int64   `json:"calls"`
	ClientErrors int64   `json:"client_errors"`
	ServerErrors int64   `json:"server_errors"`
	MeanSeconds  float64 `json:"mean_seconds"`
}

type failuresInfo struct {
	Keep     int         `json:"keep"`
	Failures []opFailure `json:"failures"`
}

type opFailure struct {
	Time          time.Time `json:"time"`
	Status        int       `json:"status"`
	Code          string    `json:"code"`
	DurationMs    float64   `json:"duration_ms"`
	Caller        string    `json:"caller"`
	CallerFeature string    `json:"caller_feature"`
	Tenant        string    `json:"tenant"`
	RequestID     string    `json:"request_id"`
}

// ---------- numbers ----------

// opNumbers are the numbers of one operation, as the pages show them.
type opNumbers struct {
	Calls, Errors, C4, C5 int64
	ErrRate               float64 // the share of calls with status 400 or more, 0 to 1
	ErrBar                float64 // the error rate as a bar length of 0 to 100; at least 1 when there are errors
	P50, P95              float64 // the upper bound of the latency bucket, in seconds; 0 when there are no calls
	Slowest, Mean         float64 // seconds
}

func numbersOf(m opMetrics) opNumbers {
	n := opNumbers{Calls: m.Calls, P50: m.P50, P95: m.P95, Slowest: float64(m.SlowestMicros) / 1e6}
	for st, c := range m.ByStatus {
		switch {
		case st >= 500:
			n.C5 += c
		case st >= 400:
			n.C4 += c
		}
	}
	n.Errors = n.C4 + n.C5
	if m.Calls > 0 {
		n.ErrRate = float64(n.Errors) / float64(m.Calls)
		n.Mean = float64(m.TotalMicros) / float64(m.Calls) / 1e6
	}
	n.ErrBar = barLen(n.Errors, m.Calls)
	return n
}

// barLen is count as a share of total, as a bar length of 0 to 100. A share that is not 0 gets at least 1, so it shows.
func barLen(count, total int64) float64 {
	if total <= 0 || count <= 0 {
		return 0
	}
	return math.Max(1, math.Round(float64(count)/float64(total)*1000)/10)
}

// ---------- the list ----------

type kernelChoice struct {
	Name, Status string
	Selected     bool
}

type opRow struct {
	Feature, Op, Name string
	Access            string // after the policy
	ByPolicy          bool   // the policy raised the access
	Enabled           bool   // the switch of the operation
	FeatureOn         bool
	N                 opNumbers
	find              string // what the search looks in
}

type opsList struct {
	Kernel     string
	Status     string // of the kernel: up, down, ...
	Started    time.Time
	Kernels    []kernelChoice
	Rows       []opRow
	Total      int // operations before the filter
	Features   []string
	Feature, Q string
	Access     string // the access chip: "" for all
	Sort, Dir  string
	Sel        string // the operation of the drawer, "feature.op"; "" when there is none
	Tab        string // the tab of the drawer
	CatalogErr string // the kernel did not send its catalog: no table
	MetricsErr string // the kernel did not send its numbers: the table has no numbers
	Unmatched  int64
	NoKernel   string // the asked kernel does not exist

	selFeature, selOp string // the operation of the drawer, when the catalog has it
}

// The columns that sort, and their first direction.
var opSorts = map[string]string{"name": "asc", "calls": "desc", "errors": "desc", "p95": "desc", "slowest": "desc"}

// opAccesses are the access chips of the list, after "All".
var opAccesses = []string{"public", "user", "internal", "admin"}

// Tabs of the drawer of an operation. The first one is the default and is not in the URL.
var opTabs = []string{"checks", "callers", "failures"}

func opTabOf(s string) string {
	for _, t := range opTabs {
		if s == t {
			return t
		}
	}
	return opTabs[0]
}

// opsQuery is a view of the operations list: the kernel, the filters, the sort, and the drawer with its tab.
type opsQuery struct {
	Kernel, Feature, Q, Access, Sort, Dir, Op, Tab string
}

// url is the view as a link to base. Empty parts are left out, and so is the first tab.
func (v opsQuery) url(base string) string {
	vals := url.Values{}
	for k, x := range map[string]string{"kernel": v.Kernel, "feature": v.Feature, "q": v.Q, "access": v.Access, "sort": v.Sort, "dir": v.Dir, "op": v.Op} {
		if x != "" {
			vals.Set(k, x)
		}
	}
	if v.Op != "" {
		if t := opTabOf(v.Tab); t != opTabs[0] {
			vals.Set("tab", t)
		}
	}
	if len(vals) == 0 {
		return base
	}
	return base + "?" + vals.Encode()
}

// opsQueryOf reads a view of the list from a query. It keeps only known values: an unknown access, sort,
// direction or tab is dropped, and so is a part longer than 200 characters.
func opsQueryOf(q url.Values) opsQuery {
	part := func(k string) string {
		if v := strings.TrimSpace(q.Get(k)); len(v) <= 200 {
			return v
		}
		return ""
	}
	v := opsQuery{Kernel: part("kernel"), Feature: part("feature"), Q: part("q"), Op: part("op"), Tab: opTabOf(q.Get("tab"))}
	if a := q.Get("access"); slices.Contains(opAccesses, a) {
		v.Access = a
	}
	if s := q.Get("sort"); opSorts[s] != "" {
		v.Sort = s
	}
	if d := q.Get("dir"); d == "asc" || d == "desc" {
		v.Dir = d
	}
	return v
}

// safeOpsBack keeps only a view of the operations list, rebuilt from its known parts. Anything else is "/operations".
func safeOpsBack(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Path != "/operations" {
		return "/operations"
	}
	return opsQueryOf(u.Query()).url("/operations")
}

// view is this list as a query.
func (l opsList) view() opsQuery {
	return opsQuery{Kernel: l.Kernel, Feature: l.Feature, Q: l.Q, Access: l.Access, Sort: l.Sort, Dir: l.Dir, Op: l.Sel, Tab: l.Tab}
}

// Back is this view of the list: a switch in the table or the drawer comes back to it.
func (l opsList) Back() string { return l.view().url("/operations") }

// OpenURL opens the drawer of feature.op, with the same filters and tab.
func (l opsList) OpenURL(feature, op string) string {
	v := l.view()
	v.Op = feature + "." + op
	return v.url("/operations")
}

// accessChip is one chip of the access filter: a link to the same view with this access.
type accessChip struct {
	Label, Href string
	Current     bool
}

// AccessChips are the links All, public, user, internal and admin. Each keeps the other filters and the drawer.
func (l opsList) AccessChips() []accessChip {
	var out []accessChip
	for _, a := range append([]string{""}, opAccesses...) {
		v := l.view()
		v.Access = a
		label := a
		if a == "" {
			label = "All"
		}
		out = append(out, accessChip{Label: label, Href: v.url("/operations"), Current: a == l.Access})
	}
	return out
}

// SortURL is the link of a column head: the same list, sorted by key. A second click turns the direction.
func (l opsList) SortURL(key string) string {
	dir := opSorts[key]
	if l.Sort == key {
		dir = map[string]string{"asc": "desc", "desc": "asc"}[l.Dir]
	}
	v := l.view()
	v.Sort, v.Dir = key, dir
	return v.url("/operations")
}

// AriaSort is the aria-sort value of a column head.
func (l opsList) AriaSort(key string) string {
	if l.Sort != key {
		return "none"
	}
	if l.Dir == "asc" {
		return "ascending"
	}
	return "descending"
}

// Mark is the arrow of the sorted column head: "▲" up, "▼" down, "" for the other heads.
func (l opsList) Mark(key string) string {
	switch {
	case l.Sort != key:
		return ""
	case l.Dir == "asc":
		return "▲"
	}
	return "▼"
}

// ClearURL is the same list with no filter and no search. The drawer stays.
func (l opsList) ClearURL() string {
	v := l.view()
	v.Feature, v.Q, v.Access = "", "", ""
	return v.url("/operations")
}

// CloseURL is the same list with no drawer.
func (l opsList) CloseURL() string {
	v := l.view()
	v.Op, v.Tab = "", ""
	return v.url("/operations")
}

// FragmentURL is where the table asks for itself again: with the drawer, so the links and the selected row stay.
func (l opsList) FragmentURL() string { return l.view().url("/fragments/operations") }

// filterAccess keeps the rows with this access after the policy. "" keeps all.
func (l *opsList) filterAccess(access string) {
	l.Access = access
	if access == "" {
		return
	}
	rows := l.Rows[:0:0]
	for _, r := range l.Rows {
		if r.Access == access {
			rows = append(rows, r)
		}
	}
	l.Rows = rows
}

// effectiveAccess is the access of an operation after the policy file: the policy can only raise it.
func effectiveAccess(op catalogOp) (string, bool) {
	if op.PolicyAccess != "" && op.PolicyAccess != op.Access {
		return op.PolicyAccess, true
	}
	return op.Access, false
}

// buildOpsList makes the table of the operations of one kernel from its catalog and its numbers. metrics may
// be nil (the kernel did not send them): then every number is unknown.
func buildOpsList(cat []catalogFeature, metrics map[string]opMetrics, feature, q, sortBy, dir string) opsList {
	l := opsList{Feature: feature, Q: strings.TrimSpace(q), Sort: sortBy, Dir: dir}
	if _, ok := opSorts[l.Sort]; !ok {
		l.Sort = "name"
	}
	if l.Dir != "asc" && l.Dir != "desc" {
		l.Dir = opSorts[l.Sort]
	}
	l.Unmatched = metrics[unmatchedKey].Calls
	needle := strings.ToLower(l.Q)
	for _, f := range cat {
		l.Features = append(l.Features, f.Name)
		for _, op := range f.Ops {
			l.Total++
			if feature != "" && f.Name != feature {
				continue
			}
			r := opRow{Feature: f.Name, Op: op.Name, Name: f.Name + "." + op.Name, Enabled: op.Enabled, FeatureOn: f.Enabled}
			r.Access, r.ByPolicy = effectiveAccess(op)
			r.N = numbersOf(metrics[r.Name])
			r.find = strings.ToLower(strings.Join(append(append(append([]string{r.Name, r.Access}, op.Requires...), op.PolicyRequires...), op.Guards...), " "))
			if needle != "" && !strings.Contains(r.find, needle) {
				continue
			}
			l.Rows = append(l.Rows, r)
		}
	}
	sort.Strings(l.Features)
	key := func(r opRow) float64 {
		switch l.Sort {
		case "calls":
			return float64(r.N.Calls)
		case "errors":
			return r.N.ErrRate
		case "p95":
			return r.N.P95
		case "slowest":
			return r.N.Slowest
		}
		return 0
	}
	sort.SliceStable(l.Rows, func(i, j int) bool {
		a, b := l.Rows[i], l.Rows[j]
		if l.Sort != "name" {
			if ka, kb := key(a), key(b); ka != kb {
				if l.Dir == "asc" {
					return ka < kb
				}
				return ka > kb
			}
			return a.Name < b.Name // ties keep the order of the names
		}
		if l.Dir == "desc" {
			return a.Name > b.Name
		}
		return a.Name < b.Name
	})
	return l
}

// pickKernel is the kernel of the page: the one asked for, or the first kernel that is connected, or the first kernel.
func (s *Server) pickKernel(asked string) (string, []kernelChoice, bool) {
	states := s.fleet.States()
	name := asked
	if name == "" {
		for _, st := range states {
			if st.Connected {
				name = st.Name
				break
			}
		}
		if name == "" && len(states) > 0 {
			name = states[0].Name
		}
	}
	var out []kernelChoice
	found := false
	for _, st := range states {
		status := statusOf(st, s.now())
		if status == "down" {
			s.kcache.dropAnswers(st.Name) // no old answers of a kernel that went away
		}
		out = append(out, kernelChoice{st.Name, status, st.Name == name})
		found = found || st.Name == name
	}
	return name, out, found
}

func (s *Server) kernelState(name string) fleet.State {
	if n := s.fleet.Node(name); n != nil {
		return n.State()
	}
	return fleet.State{}
}

func (s *Server) opsListData(ctx context.Context, q url.Values) opsList {
	name, kernels, found := s.pickKernel(q.Get("kernel"))
	if !found {
		l := opsList{Kernel: name, Kernels: kernels}
		if name != "" {
			l.NoKernel = name
		}
		return l
	}
	var cat []catalogFeature
	var metrics map[string]opMetrics
	var catErr, metErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		cat, catErr = cachedGet[[]catalogFeature](ctx, s, name, "/admin/catalog", ttlCatalog)
	}()
	go func() {
		defer wg.Done()
		metrics, metErr = cachedGet[map[string]opMetrics](ctx, s, name, "/admin/metrics", ttlMetrics)
	}()
	wg.Wait()
	v := opsQueryOf(q)
	l := buildOpsList(cat, metrics, v.Feature, v.Q, v.Sort, v.Dir)
	l.filterAccess(v.Access)
	l.Sel, l.Tab = v.Op, v.Tab
	st := s.kernelState(name)
	l.Kernel, l.Kernels, l.Status, l.Started = name, kernels, statusOf(st, s.now()), st.Hello.StartedAt
	if catErr != nil {
		l.CatalogErr = catErr.Error()
	}
	// The operation of the drawer, by its full name in the catalog: a made-up name never reaches the kernel.
	for _, f := range cat {
		for _, o := range f.Ops {
			if l.Sel != "" && f.Name+"."+o.Name == l.Sel {
				l.selFeature, l.selOp = f.Name, o.Name
			}
		}
	}
	if metErr != nil {
		l.MetricsErr = scopeHint(metErr.Error(), "metrics")
	}
	return l
}

// scopeHint adds what to do when the token of the dashboard lacks a scope.
func scopeHint(msg, scope string) string {
	if strings.Contains(msg, "answered 403") {
		return msg + ". The token of the dashboard needs the scope " + scope + "."
	}
	return msg
}

// opDrawer is the drawer of one operation on the list page: the parts of its page, and the list around it.
type opDrawer struct {
	P opPage
	L opsList
}

func (d opDrawer) Tabs() []drawerTab {
	labels := map[string]string{"checks": "Checks", "callers": "Callers", "failures": "Failures"}
	var out []drawerTab
	for _, t := range opTabs {
		v := d.L.view()
		v.Tab = t
		out = append(out, drawerTab{ID: t, Label: labels[t], Href: v.url("/operations"), Current: t == d.L.Tab})
	}
	return out
}

// CloseURL is the list with the same filters and no drawer.
func (d opDrawer) CloseURL() string { return d.L.CloseURL() }

// The list of the operations of one kernel. The table asks for /fragments/operations every 10 seconds.
// ?op=FEATURE.OP opens the drawer of that operation and &tab= picks its tab. The drawer is outside the table,
// so it does not change under the hand.
func (s *Server) operationsPage(c *Ctx) {
	l := s.opsListData(c.R.Context(), c.R.URL.Query())
	status := http.StatusOK
	if l.NoKernel != "" {
		status = http.StatusNotFound
	}
	data := map[string]any{"Title": "Operations", "Path": "/operations", "L": l}
	switch {
	case l.Sel == "" || l.NoKernel != "" || l.CatalogErr != "":
	case l.selOp == "":
		data["NoOp"] = true
	default:
		data["D"] = opDrawer{P: s.opPageData(c.R.Context(), l.selFeature, l.selOp, l.Kernel, l.Tab), L: l}
	}
	c.S.render(c.W, c.R, c.Sess, "operations", data, status)
}

func (s *Server) operationsFragment(c *Ctx) {
	if c.User.MustChange {
		c.W.Header().Set("HX-Redirect", "/account/password")
		c.W.WriteHeader(http.StatusNoContent)
		return
	}
	c.Fragment("operations", "ops_table", map[string]any{"L": s.opsListData(c.R.Context(), c.R.URL.Query())})
}

// ---------- the page of one operation ----------

// statusRow is one line of "Responses by status".
type statusRow struct {
	Status int
	Class  string // success, redirect, client error, server error
	Kind   string // ok, warn, bad: the colour of the bar; the word in Class says the same
	Count  int64
	Share  float64 // 0 to 1
	Bar    float64 // 0 to 100
}

// codeRow is one error code of the operation, with the check of the kernel that gives it, if any.
type codeRow struct {
	Status int
	Code   string
	Count  int64
	Check  string // the kernel check that refuses with this code; "" when it is not a kernel refusal
	Why    string
}

// kernelRefusals are the codes that the kernel's own checks give, before the handler runs. A handler may return the
// same code, so a count is a guess. "503 overloaded" is not here: the kernel does not count it.
var kernelRefusals = map[string][2]string{
	"401 unauthorized":           {"sign-in", "The caller did not sign in."},
	"403 forbidden":              {"access", "The access level of the caller is too low."},
	"403 missing_scope":          {"scopes", "The caller lacks a scope that the operation or the policy needs."},
	"401 guard_failed":           {"guard", "A guard refused the call."},
	"413 too_large":              {"body size", "The body is larger than the limit."},
	"429 rate_limited":           {"rate limit", "The rate limit refused the call."},
	"404 unknown_op":             {"internal only", "A caller from outside called an internal operation."},
	"503 feature_disabled":       {"feature switch", "The feature is off for this caller."},
	"503 operation_off":          {"operation switch", "The operation is off."},
	"503 circuit_open":           {"circuit", "The circuit of the feature is open."},
	"503 rate_limit_unavailable": {"rate limit", "The rate limit service did not answer."},
}

// compareRow is the operation on one kernel, for the strip "Compare kernels".
type compareRow struct {
	Kernel, Status string
	Selected       bool
	Err            string // the kernel did not answer
	Enabled        bool
	NoNumbers      bool // the kernel did not send its numbers
	N              opNumbers
}

type opPage struct {
	Kernel, Status string
	Kernels        []kernelChoice
	Started        time.Time
	Feature, Op    string
	Name           string
	NoKernel       bool
	CatalogErr     string
	Found          bool // the catalog of the kernel has the operation
	Cat            catalogOp
	Version        string
	FeatureOn      bool
	Access         string
	ByPolicy       bool

	MetricsErr string
	N          opNumbers
	P99        float64
	Statuses   []statusRow
	Codes      []codeRow
	Refused    []codeRow
	RefusedSum int64

	LimitsErr   string
	TimeoutMs   int64
	OpRate      *rateRule // the rate rule of this operation
	DefaultRate *rateRule // the rate rule of every operation, when there is one

	PolicyErr  string
	Policy     policyInfo
	PolicyRule *policyRule

	FeaturesErr string
	FInfo       *featureInfo

	CallsErr string
	Callers  []callEdge

	FailuresErr string
	Failures    []opFailure
	Keep        int

	Compare []compareRow
	Missing []string // kernels that do not have the operation
}

func statusClass(st int) (string, string) {
	switch {
	case st >= 500:
		return "server error", "bad"
	case st >= 400:
		return "client error", "warn"
	case st >= 300:
		return "redirect", "ok"
	}
	return "success", "ok"
}

// fillNumbers puts the numbers of the operation in the page: the tiles, the status lines, the codes and the refusals.
func (p *opPage) fillNumbers(m opMetrics) {
	p.N, p.P99 = numbersOf(m), m.P99
	for st, c := range m.ByStatus {
		class, kind := statusClass(st)
		row := statusRow{Status: st, Class: class, Kind: kind, Count: c, Bar: barLen(c, m.Calls)}
		if m.Calls > 0 {
			row.Share = float64(c) / float64(m.Calls)
		}
		p.Statuses = append(p.Statuses, row)
	}
	sort.Slice(p.Statuses, func(i, j int) bool { return p.Statuses[i].Status < p.Statuses[j].Status })
	for key, c := range m.ByCode {
		row := codeRow{Code: key, Count: c}
		if st, code, ok := strings.Cut(key, " "); ok {
			row.Status, _ = strconv.Atoi(st)
			row.Code = code
		}
		if r, ok := kernelRefusals[key]; ok {
			row.Check, row.Why = r[0], r[1]
			p.Refused = append(p.Refused, row)
			p.RefusedSum += c
		}
		p.Codes = append(p.Codes, row)
	}
	byCount := func(rows []codeRow) func(i, j int) bool {
		return func(i, j int) bool {
			if rows[i].Count != rows[j].Count {
				return rows[i].Count > rows[j].Count
			}
			if rows[i].Status != rows[j].Status {
				return rows[i].Status < rows[j].Status
			}
			return rows[i].Code < rows[j].Code
		}
	}
	sort.Slice(p.Codes, byCount(p.Codes))
	sort.Slice(p.Refused, byCount(p.Refused))
}

// findOp finds feature.op in a catalog.
func findOp(cat []catalogFeature, feature, op string) (catalogFeature, catalogOp, bool) {
	for _, f := range cat {
		if f.Name != feature {
			continue
		}
		for _, o := range f.Ops {
			if o.Name == op {
				return f, o, true
			}
		}
	}
	return catalogFeature{}, catalogOp{}, false
}

// fillLimits puts the rate rule of the operation and the timeout of the kernel in the page.
func (p *opPage) fillLimits(li limitsInfo) {
	if li.TimeoutMillis != nil {
		p.TimeoutMs = *li.TimeoutMillis
	}
	if rl := li.RateLimit; rl != nil {
		if r, ok := rl.Ops[p.Name]; ok {
			p.OpRate = &r
		}
		if rl.PerSecond > 0 {
			p.DefaultRate = &rateRule{rl.PerSecond, rl.Burst}
		}
	}
}

// opPageData reads what the page of an operation shows. part "" is the whole page, with the compare strip. A tab of
// the drawer (checks, callers, failures) reads only its own kernel and only what that tab and the numbers need.
func (s *Server) opPageData(ctx context.Context, feature, op, asked, part string) opPage {
	name, kernels, found := s.pickKernel(asked)
	p := opPage{Kernel: name, Kernels: kernels, Feature: feature, Op: op, Name: feature + "." + op, NoKernel: !found}
	if !found {
		return p
	}
	st := s.kernelState(name)
	p.Status, p.Started = statusOf(st, s.now()), st.Hello.StartedAt
	need := func(tab string) bool { return part == "" || part == tab }

	// The compare strip needs the catalog and the numbers of every kernel; the page needs them of its own kernel.
	names := s.kernelNames()
	if part != "" {
		names = []string{name}
	}
	cats := make([][]catalogFeature, len(names))
	mets := make([]map[string]opMetrics, len(names))
	catErrs, metErrs := make([]error, len(names)), make([]error, len(names))
	var wg sync.WaitGroup
	for i, k := range names {
		wg.Add(2)
		go func() {
			defer wg.Done()
			cats[i], catErrs[i] = cachedGet[[]catalogFeature](ctx, s, k, "/admin/catalog", ttlCatalog)
		}()
		go func() {
			defer wg.Done()
			mets[i], metErrs[i] = cachedGet[map[string]opMetrics](ctx, s, k, "/admin/metrics", ttlMetrics)
		}()
	}
	wg.Wait()
	now := s.now()
	for i, k := range names {
		row := compareRow{Kernel: k, Status: statusOf(s.kernelState(k), now), Selected: k == name}
		if catErrs[i] != nil {
			row.Err = catErrs[i].Error()
		} else if _, o, ok := findOp(cats[i], feature, op); !ok {
			p.Missing = append(p.Missing, k)
			continue
		} else {
			row.Enabled = o.Enabled
		}
		if metErrs[i] != nil {
			row.NoNumbers = true
		} else {
			row.N = numbersOf(mets[i][p.Name])
		}
		p.Compare = append(p.Compare, row)

		if k != name {
			continue
		}
		if catErrs[i] != nil {
			p.CatalogErr = catErrs[i].Error()
			continue
		}
		f, o, ok := findOp(cats[i], feature, op)
		p.Found = ok
		p.Cat, p.Version, p.FeatureOn = o, f.Version, f.Enabled
		p.Access, p.ByPolicy = effectiveAccess(o)
		if metErrs[i] != nil {
			p.MetricsErr = scopeHint(metErrs[i].Error(), "metrics")
		} else {
			p.fillNumbers(mets[i][p.Name])
		}
	}
	if !p.Found {
		return p
	}

	// The checks, the callers and the failures: only for an operation that the kernel has, so a made-up name never reaches a kernel.
	if need("checks") {
		wg.Add(3)
		go func() {
			defer wg.Done()
			li, err := cachedGet[limitsInfo](ctx, s, name, "/admin/limits", ttlLimits)
			if err != nil {
				p.LimitsErr = err.Error()
				return
			}
			p.fillLimits(li)
		}()
		go func() {
			defer wg.Done()
			pi, err := cachedGet[policyInfo](ctx, s, name, "/admin/policy", ttlPolicy)
			if err != nil {
				p.PolicyErr = err.Error()
				return
			}
			p.Policy = pi
			if r, ok := pi.Operations[p.Name]; ok {
				p.PolicyRule = &r
			}
		}()
		go func() {
			defer wg.Done()
			list, err := cachedGet[[]featureInfo](ctx, s, name, "/admin/features", ttlFeatures)
			if err != nil {
				p.FeaturesErr = err.Error()
				return
			}
			for i := range list {
				if list[i].Name == feature {
					p.FInfo = &list[i]
				}
			}
		}()
	}
	if need("callers") {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ci, err := cachedGet[callsInfo](ctx, s, name, "/admin/calls", ttlCalls)
			if err != nil {
				p.CallsErr = err.Error()
				return
			}
			for _, e := range ci.Edges {
				if e.Feature == feature && e.Op == op {
					p.Callers = append(p.Callers, e)
				}
			}
			sort.Slice(p.Callers, func(i, j int) bool { return p.Callers[i].Calls > p.Callers[j].Calls })
		}()
	}
	if need("failures") {
		wg.Add(1)
		go func() {
			defer wg.Done()
			path := "/admin/failures?" + url.Values{"feature": {feature}, "op": {op}, "limit": {"20"}}.Encode()
			fi, err := cachedGet[failuresInfo](ctx, s, name, path, ttlFailures)
			if err != nil {
				p.FailuresErr = err.Error()
				return
			}
			p.Failures, p.Keep = fi.Failures, fi.Keep
		}()
	}
	wg.Wait()
	return p
}

// PageURL is the page of the operation on its kernel; ListURL the list of that kernel with the drawer of the operation.
func (p opPage) PageURL() string {
	return "/operations/" + url.PathEscape(p.Feature) + "/" + url.PathEscape(p.Op) + "?kernel=" + url.QueryEscape(p.Kernel)
}

func (p opPage) ListURL() string {
	return opsQuery{Kernel: p.Kernel, Op: p.Name}.url("/operations")
}

// FragmentURL is where the body of the page asks for itself again.
func (p opPage) FragmentURL() string {
	return "/fragments/operations/" + url.PathEscape(p.Feature) + "/" + url.PathEscape(p.Op) + "?kernel=" + url.QueryEscape(p.Kernel)
}

// opParams reads feature and op from the path. Names are short; anything else is not an operation.
func opParams(r *http.Request) (string, string, bool) {
	f, o := r.PathValue("feature"), r.PathValue("op")
	return f, o, f != "" && o != "" && len(f) <= 100 && len(o) <= 100
}

func (s *Server) renderOperation(c *Ctx, p opPage, result *actView) {
	status := http.StatusOK
	if p.NoKernel || (p.CatalogErr == "" && !p.Found) {
		status = http.StatusNotFound
	}
	c.S.render(c.W, c.R, c.Sess, "operation", map[string]any{"Title": p.Name, "Path": "/operations", "P": p, "Result": result}, status)
}

// The page of one operation on one kernel. The body below the header asks for its fragment every 10 seconds.
func (s *Server) operationPage(c *Ctx) {
	f, o, ok := opParams(c.R)
	if !ok {
		c.Error(404, "There is no such operation.")
		return
	}
	s.renderOperation(c, s.opPageData(c.R.Context(), f, o, c.R.URL.Query().Get("kernel"), ""), nil)
}

func (s *Server) operationFragment(c *Ctx) {
	if c.User.MustChange {
		c.W.Header().Set("HX-Redirect", "/account/password")
		c.W.WriteHeader(http.StatusNoContent)
		return
	}
	f, o, ok := opParams(c.R)
	if !ok {
		http.NotFound(c.W, c.R)
		return
	}
	c.Fragment("operation", "op_body", map[string]any{"P": s.opPageData(c.R.Context(), f, o, c.R.URL.Query().Get("kernel"), "")})
}

// operationResult shows the page of the operation with the answer of each kernel to a change of its switch.
func (s *Server) operationResult(c *Ctx, feature, op string, sent []string, v *actView) {
	for _, k := range sent {
		s.kcache.forget(k, "/admin/catalog")
	}
	kernel := ""
	if len(sent) > 0 {
		kernel = sent[0]
	}
	s.renderOperation(c, s.opPageData(c.R.Context(), feature, op, kernel, ""), v)
}

// ---------- words for the numbers ----------

// fmtDur says a time in seconds in words: "0.42 ms", "12 ms", "2.00 s".
func fmtDur(sec float64) string {
	ms := sec * 1000
	switch {
	case sec <= 0:
		return "0 ms"
	case ms < 1:
		return fmt.Sprintf("%.2f ms", ms)
	case ms < 10:
		return fmt.Sprintf("%.1f ms", ms)
	case sec < 1:
		return fmt.Sprintf("%.0f ms", ms)
	case sec < 10:
		return fmt.Sprintf("%.2f s", sec)
	}
	return fmt.Sprintf("%.1f s", sec)
}

// lastBound is the top bucket bound of the kernel (default buckets). A percentile there may be larger.
const lastBound = 10.0

// fmtBound says a bucket bound: "50 ms", "2.5 s".
func fmtBound(sec float64) string {
	if sec < 1 {
		return strconv.FormatFloat(math.Round(sec*1e6)/1e3, 'f', -1, 64) + " ms"
	}
	return strconv.FormatFloat(sec, 'f', -1, 64) + " s"
}

// upTo says a percentile, which is the upper bound of a bucket: "up to 50 ms". At the top bound the call may
// be in the bucket from 5 to 10 seconds or above it, so the words say "over 5 s".
func upTo(sec float64) string {
	if sec >= lastBound {
		return "over 5 s"
	}
	return "up to " + fmtBound(sec)
}

// fmtShare says a share of 0 to 1 in percent: "16.7 %", "< 0.1 %".
func fmtShare(x float64) string {
	switch {
	case x <= 0:
		return "0 %"
	case x < 0.001:
		return "< 0.1 %"
	case x >= 1:
		return "100 %"
	}
	return strconv.FormatFloat(math.Round(x*1000)/10, 'f', -1, 64) + " %"
}
