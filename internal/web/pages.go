package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gopcorn/dashboard/internal/fleet"
	"github.com/gopcorn/dashboard/internal/store"
)

// ---------- the fleet ----------

type fleetRow struct {
	S             fleet.State
	Status        string // up, stale, down, draining, not ready
	Reason        string // why the kernel is not up; "" when it is up
	VersionDrift  bool
	ConfigDrift   bool
	FeaturesOn    int
	FeaturesTotal int
}

type fleetView struct {
	Rows                     []fleetRow
	Up, Total, Firing, Drift int
	Calls, C5                float64
	MajVersion, MajConfig    string
	Now                      time.Time
	Attention                []attention // what needs attention, the most serious first
	Health                   banner
}

// trendPoints is the length of the trend lines: 2 minutes, one point a second.
const trendPoints = 120

// docsKernels is the docs page that tells how to set up kernels.
const docsKernels = "https://gopcorn.github.io/dashboard/kernels/"

// attention is one line of the "Needs attention" list.
type attention struct {
	Kind   string // the pill text: down, alerts, circuit, errors, stale, not ready, draining, differs
	Class  string // bad or warn
	Kernel string
	Text   string // one sentence
	Detail string // a second line, may be ""
	Href   string // where to fix it
	Link   string // the text of the link
}

// banner is the health line at the top of the overview.
type banner struct {
	Class string // ok, warn, bad; "" when no kernel is set up, which is not an error
	Icon  string // a name for the "icon" template
	Title string // one line
	Href  string // the list of what needs attention, or the docs; "" for no link
	Link  string // the text of the link
}

func statusOf(st fleet.State, now time.Time) string {
	switch {
	case !st.Connected:
		return "down"
	case st.Stale(now):
		return "stale"
	case st.Snap.Draining:
		return "draining"
	case !st.Snap.Ready:
		return "not ready"
	}
	return "up"
}

// reasonOf says in one sentence why a kernel is not up.
func reasonOf(st fleet.State, status string, now time.Time) string {
	switch status {
	case "down":
		if st.LastError != "" {
			return st.LastError
		}
		return "The dashboard cannot reach this kernel."
	case "stale":
		return fmt.Sprintf("No numbers came for %d seconds.", int(now.Sub(st.LastSeen).Seconds()))
	case "draining":
		return "The kernel is draining: it takes no new calls."
	case "not ready":
		return "The kernel is not ready to take calls."
	}
	return ""
}

// sumTrend adds the series of several kernels, point by point. Series of different lengths are aligned
// at their newest point. The result has at most n points.
func sumTrend(series [][]fleet.Point, n int, pick func(fleet.Point) float64) []float64 {
	size := 0
	for _, h := range series {
		size = max(size, min(len(h), n))
	}
	out := make([]float64, size)
	for _, h := range series {
		for i := 0; i < min(len(h), size); i++ {
			out[size-1-i] += pick(h[len(h)-1-i])
		}
	}
	return out
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

// attentionOf lists what needs attention: kernels that are down, alerts that fire, circuits that are not closed,
// kernels that are stale, not ready or draining, and kernels that run another version or config than most. The
// most serious come first; inside each kind the kernels keep their order.
func attentionOf(v fleetView) []attention {
	var out []attention
	add := func(status string, a func(r fleetRow) attention) {
		for _, r := range v.Rows {
			if r.Status == status {
				out = append(out, a(r))
			}
		}
	}
	kernelLine := func(kind, class, text string) func(r fleetRow) attention {
		return func(r fleetRow) attention {
			n := r.S.Name
			return attention{Kind: kind, Class: class, Kernel: n, Text: n + " " + text, Detail: r.Reason, Href: "/kernels/" + n, Link: "Open " + n}
		}
	}
	add("down", kernelLine("down", "bad", "is down."))
	for _, r := range v.Rows {
		// Only kernels that are up count, as in the tile: the numbers of the others are old.
		if r.Status == "up" && r.S.Snap.Firing > 0 {
			n := r.S.Name
			verb := "fire"
			if r.S.Snap.Firing == 1 {
				verb = "fires"
			}
			out = append(out, attention{Kind: "alerts", Class: "bad", Kernel: n, Text: plural(r.S.Snap.Firing, "alert", "alerts") + " " + verb + " on " + n + ".",
				Detail: "The alerts page shows which rule fires.", Href: "/alerts", Link: "Open the alerts"})
		}
	}
	for _, r := range v.Rows {
		if r.Status != "up" {
			continue
		}
		for _, f := range r.S.Snap.Features {
			if f.Circuit == "" || f.Circuit == "closed" {
				continue
			}
			a := attention{Kind: "circuit", Class: "warn", Kernel: r.S.Name, Text: "The circuit of " + f.Name + " is " + f.Circuit + " on " + r.S.Name + ".",
				Detail: "The kernel lets a few calls through to test the feature.", Href: "/features?feature=" + url.QueryEscape(f.Name), Link: "Open " + f.Name}
			if f.Circuit == "open" {
				a.Class, a.Detail = "bad", "The kernel refuses the calls to this feature for a short time."
			}
			out = append(out, a)
		}
	}
	add("stale", kernelLine("stale", "warn", "sends no numbers."))
	add("not ready", kernelLine("not ready", "bad", "is not ready."))
	add("draining", kernelLine("draining", "warn", "is draining."))
	for _, r := range v.Rows {
		if !r.VersionDrift && !r.ConfigDrift {
			continue
		}
		n := r.S.Name
		what := "another version"
		switch {
		case r.VersionDrift && r.ConfigDrift:
			what = "another version and config"
		case r.ConfigDrift:
			what = "another config"
		}
		cfg := v.MajConfig
		if len(cfg) > 10 {
			cfg = cfg[:10]
		}
		out = append(out, attention{Kind: "differs", Class: "warn", Kernel: n, Text: n + " runs " + what + " than most kernels.",
			Detail: "Most kernels run " + v.MajVersion + " with config " + cfg + ".", Href: "/kernels/" + n, Link: "Open " + n})
	}
	return out
}

// healthOf gives the health line of the overview: one sentence about the kernels, and a link to the
// "Needs attention" list (v.Attention) when it has items.
func healthOf(v fleetView) banner {
	if v.Total == 0 {
		return banner{Icon: "info", Title: "No kernels are set up", Href: docsKernels, Link: "Read how to set up kernels"}
	}
	b := banner{Class: "ok", Icon: "check", Title: "All kernels are healthy"}
	if len(v.Attention) == 0 {
		return b
	}
	b.Class, b.Icon = "warn", "warn"
	for _, a := range v.Attention {
		if a.Class == "bad" {
			b.Class, b.Icon = "bad", "alert"
		}
	}
	b.Href, b.Link = "#attention", "See what needs attention"
	down := 0
	for _, r := range v.Rows {
		if r.Status == "down" {
			down++
		}
	}
	kernels := "kernels"
	if v.Total == 1 {
		kernels = "kernel"
	}
	verb := "is"
	if n := v.Total - v.Up; n > 1 {
		verb = "are"
	}
	switch notUp := v.Total - v.Up; {
	case notUp > 0 && down == notUp:
		b.Title = fmt.Sprintf("%d of %d %s %s down", notUp, v.Total, kernels, verb)
	case notUp > 0:
		b.Title = fmt.Sprintf("%d of %d %s %s not up", notUp, v.Total, kernels, verb)
	case len(v.Attention) == 1:
		b.Title = "All kernels are up. 1 thing needs attention"
	default:
		b.Title = fmt.Sprintf("All kernels are up. %d things need attention", len(v.Attention))
	}
	return b
}

// majority returns the value most kernels have; ties go to the first in order.
func majority(vals []string) string {
	count := map[string]int{}
	best, n := "", 0
	for _, v := range vals {
		if v == "" {
			continue
		}
		count[v]++
		if count[v] > n {
			best, n = v, count[v]
		}
	}
	return best
}

func buildFleet(states []fleet.State, now time.Time) fleetView {
	v := fleetView{Total: len(states), Now: now}
	var versions, configs []string
	for _, st := range states {
		if st.Connected {
			versions, configs = append(versions, st.Hello.Version), append(configs, st.Hello.ConfigHash)
		}
	}
	v.MajVersion, v.MajConfig = majority(versions), majority(configs)
	for _, st := range states {
		r := fleetRow{S: st, Status: statusOf(st, now)}
		r.Reason = reasonOf(st, r.Status, now)
		if st.Connected {
			r.VersionDrift = st.Hello.Version != v.MajVersion
			r.ConfigDrift = st.Hello.ConfigHash != v.MajConfig
		}
		for _, f := range st.Snap.Features {
			r.FeaturesTotal++
			if f.Enabled {
				r.FeaturesOn++
			}
		}
		if r.Status == "up" {
			v.Up++
			v.Calls += st.Total.Calls
			v.C5 += st.Total.C5
			v.Firing += st.Snap.Firing
		}
		if r.VersionDrift || r.ConfigDrift {
			v.Drift++
		}
		v.Rows = append(v.Rows, r)
	}
	v.Attention = attentionOf(v)
	v.Health = healthOf(v)
	return v
}

// ---------- one kernel ----------

type featureRow struct {
	T    fleet.FeatureTotals
	Rate fleet.Rate
}

type kernelView struct {
	Row                   fleetRow // with the marks "differs", against the whole fleet
	Features              []featureRow
	Failures              []fleet.Failure
	Audit                 []fleet.AuditEvent
	CallsTrend, C5Trend   []float64 // one point a second, the last 2 minutes
	MajVersion, MajConfig string    // what most kernels run
	OOB                   bool      // the live stream draws it: the tiles and the lower cards swap out of band
}

// buildKernel makes the view of one kernel from the states of the whole fleet, so that the marks "differs"
// compare it with the other kernels, as on the fleet page.
func buildKernel(states []fleet.State, name string, now time.Time) (*kernelView, bool) {
	fv := buildFleet(states, now)
	for _, r := range fv.Rows {
		if r.S.Name != name {
			continue
		}
		st := r.S
		v := &kernelView{Row: r, MajVersion: fv.MajVersion, MajConfig: fv.MajConfig}
		for _, f := range st.Snap.Features {
			v.Features = append(v.Features, featureRow{f, st.Rates[f.Name]})
		}
		h := [][]fleet.Point{st.History}
		v.CallsTrend = sumTrend(h, trendPoints, func(p fleet.Point) float64 { return p.Rate.Calls })
		v.C5Trend = sumTrend(h, trendPoints, func(p fleet.Point) float64 { return p.Rate.C5 })
		v.Failures, v.Audit = head(st.Failures, 15), head(st.Audit, 15)
		return v, true
	}
	return nil, false
}

func (s *Server) kernelView(name string) (*kernelView, bool) {
	if s.fleet.Node(name) == nil {
		return nil, false
	}
	return buildKernel(s.fleet.States(), name, s.now())
}

func head[T any](x []T, n int) []T {
	if len(x) > n {
		return x[:n]
	}
	return x
}

// The page of one kernel. The live stream draws the header, the tiles, the features and the latest failures
// and audit events again every second. The history card reads the database: it comes with the page only.
func (s *Server) kernelPage(c *Ctx) {
	v, ok := s.kernelView(c.R.PathValue("name"))
	if !ok {
		c.Error(404, "There is no kernel with this name.")
		return
	}
	name := v.Row.S.Name
	h, err := s.historyView(c.R.Context(), c.R.URL.Query(), "/kernels/"+url.PathEscape(name), name)
	if err != nil {
		s.log.Error("kernel: history", "kernel", name, "err", err)
	}
	h.Scope = "History" + strings.TrimPrefix(h.Scope, name) // the page names the kernel already: "History", "History / orders"
	c.Render("kernel", map[string]any{"Title": name, "V": v, "Name": name, "H": h, "HistoryErr": err != nil})
}

func (s *Server) liveKernel(c *Ctx) {
	name := c.R.PathValue("name")
	if _, ok := s.kernelView(name); !ok {
		http.NotFound(c.W, c.R)
		return
	}
	c.live(func() string {
		v, ok := s.kernelView(name)
		if !ok {
			return `<p class="err">This kernel is no longer in the fleet. <a href="/">Go to the overview</a>.</p>`
		}
		v.OOB = true
		return c.fragmentHTML("kernel", "kernel_body", map[string]any{"V": v, "Name": name})
	})
}

func (s *Server) kernelNames() []string {
	var out []string
	for _, n := range s.fleet.Nodes() {
		out = append(out, n.Name)
	}
	return out
}

// ---------- alerts ----------

type alertRow struct {
	Kernel string
	Rule   struct {
		Name       string  `json:"name"`
		Metric     string  `json:"metric"`
		Feature    string  `json:"feature"`
		Above      float64 `json:"above"`
		ForSeconds int     `json:"for_seconds"`
	}
	State    string
	Value    *float64
	Since    *time.Time
	Silenced bool
	Err      string
}

func (s *Server) alertRows(ctx context.Context) ([]alertRow, []store.Silence) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	silences, _ := s.st.ActiveSilences(ctx)
	results := s.fleet.FanOut(ctx, s.kernelNames(), "GET", "/admin/alerts", nil, "")
	var rows []alertRow
	for _, r := range results {
		if !r.OK() {
			rows = append(rows, alertRow{Kernel: r.Kernel, State: "unreachable", Err: r.Error})
			continue
		}
		var body struct {
			Alerts []struct {
				Rule struct {
					Name       string  `json:"name"`
					Metric     string  `json:"metric"`
					Feature    string  `json:"feature"`
					Above      float64 `json:"above"`
					ForSeconds int     `json:"for_seconds"`
				} `json:"rule"`
				State string     `json:"state"`
				Value *float64   `json:"value"`
				Since *time.Time `json:"since"`
			} `json:"alerts"`
		}
		_ = json.Unmarshal(r.Body, &body)
		for _, a := range body.Alerts {
			row := alertRow{Kernel: r.Kernel, Rule: a.Rule, State: a.State, Value: a.Value, Since: a.Since}
			for _, sl := range silences {
				if sl.Kernel == r.Kernel && sl.Rule == a.Rule.Name {
					row.Silenced = true
				}
			}
			rows = append(rows, row)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		rank := func(a alertRow) int {
			switch {
			case a.State == "firing" && !a.Silenced:
				return 0
			case a.State == "unreachable":
				return 1
			case a.State == "firing":
				return 2
			}
			return 3
		}
		return rank(rows[i]) < rank(rows[j])
	})
	return rows, silences
}

// alertHistory is one change of an alert rule, from the audit events of the kernels: it fired or it ended.
type alertHistory struct {
	Kernel, Rule, Metric, Value, State string
	Time                               time.Time
}

// alertHistoryOf takes the alert events (alert.firing, alert.resolved) from the audit events of the kernels,
// newest first. events holds the audit events of each kernel.
func alertHistoryOf(events map[string][]fleet.AuditEvent, n int) []alertHistory {
	var out []alertHistory
	for kernel, list := range events {
		for _, e := range list {
			state, ok := strings.CutPrefix(e.Action, "alert.")
			if !ok {
				continue
			}
			val := e.Detail["value"]
			if f, err := strconv.ParseFloat(val, 64); err == nil {
				val = strconv.FormatFloat(f, 'g', 4, 64)
			}
			out = append(out, alertHistory{Kernel: kernel, Rule: e.Detail["rule"], Metric: e.Detail["metric"], Value: val, State: state, Time: e.Time})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Time.Equal(out[j].Time) {
			return out[i].Time.After(out[j].Time)
		}
		return out[i].Kernel < out[j].Kernel
	})
	return head(out, n)
}

// alertEvents asks each kernel for its newest alert events. A kernel keeps its last 1,000 audit events.
func (s *Server) alertEvents(ctx context.Context) map[string][]fleet.AuditEvent {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out := map[string][]fleet.AuditEvent{}
	for _, r := range s.fleet.FanOut(ctx, s.kernelNames(), "GET", "/admin/audit?action=alert.&limit=30", nil, "") {
		var list []fleet.AuditEvent
		if r.OK() && json.Unmarshal(r.Body, &list) == nil {
			out[r.Kernel] = list
		}
	}
	return out
}

// alertsData is the data of the alerts page and its fragment.
func (s *Server) alertsData(ctx context.Context) map[string]any {
	rows, sil := s.alertRows(ctx)
	var firing, unreachable []alertRow
	rules := map[string]bool{}
	var ruleNames []string
	for _, r := range rows {
		switch {
		case r.State == "unreachable":
			unreachable = append(unreachable, r)
			continue
		case r.State == "firing":
			firing = append(firing, r)
		}
		if !rules[r.Rule.Name] {
			rules[r.Rule.Name] = true
			ruleNames = append(ruleNames, r.Rule.Name)
		}
	}
	sort.Strings(ruleNames)
	until := map[string]time.Time{}
	for _, x := range sil {
		k := x.Kernel + "/" + x.Rule
		if x.Until.After(until[k]) {
			until[k] = x.Until
		}
	}
	return map[string]any{"Rows": rows, "Silences": sil, "Firing": firing, "Unreachable": unreachable, "RuleNames": ruleNames,
		"SilencedUntil": until, "History": alertHistoryOf(s.alertEvents(ctx), 30), "Kernels": s.kernelNames(), "Now": s.now()}
}

func (s *Server) alertsPage(c *Ctx) {
	data := s.alertsData(c.R.Context())
	data["Title"] = "Alerts"
	c.Render("alerts", data)
}

func (s *Server) alertsFragment(c *Ctx) {
	c.Fragment("alerts", "alerts_body", s.alertsData(c.R.Context()))
}

func (s *Server) silenceAdd(c *Ctx) {
	r := c.R
	kernel, rule := r.PostFormValue("kernel"), strings.TrimSpace(r.PostFormValue("rule"))
	reason := strings.TrimSpace(r.PostFormValue("reason"))
	mins, _ := strconv.Atoi(r.PostFormValue("minutes"))
	if s.fleet.Node(kernel) == nil || rule == "" || len(rule) > 200 || mins < 1 || mins > 7*24*60 {
		c.Error(400, "Choose a kernel, a rule and 1 minute to 7 days.")
		return
	}
	if len(reason) > 300 {
		c.Error(400, "Write a shorter reason: 300 characters at most.")
		return
	}
	until := s.now().Add(time.Duration(mins) * time.Minute)
	if err := s.st.AddSilence(r.Context(), kernel, rule, c.User.Username, reason, until); err != nil {
		c.Error(500, "Could not save the silence.")
		return
	}
	detail := map[string]any{"minutes": mins}
	if reason != "" {
		detail["reason"] = reason
	}
	c.audit("alert.silence", kernel+"/"+rule, detail)
	c.done("Silenced the rule " + rule + " on " + kernel + " for " + minutesText(mins) + ".")
	http.Redirect(c.W, r, "/alerts", http.StatusSeeOther)
}

func (s *Server) silenceDelete(c *Ctx) {
	id, _ := strconv.ParseInt(c.R.PathValue("id"), 10, 64)
	if err := s.st.DeleteSilence(c.R.Context(), id); err != nil {
		c.failed("Could not remove the silence.")
		http.Redirect(c.W, c.R, "/alerts", http.StatusSeeOther)
		return
	}
	c.audit("alert.unsilence", strconv.FormatInt(id, 10), nil)
	c.done("Removed the silence. The rule can alert again.")
	http.Redirect(c.W, c.R, "/alerts", http.StatusSeeOther)
}

// minutesText says a time of whole minutes in the largest unit that fits: "30 minutes", "2 hours", "1 day".
func minutesText(m int) string {
	switch {
	case m%1440 == 0:
		return plural(m/1440, "day", "days")
	case m%60 == 0:
		return plural(m/60, "hour", "hours")
	}
	return plural(m, "minute", "minutes")
}

// ---------- the kernels' admin data, side by side ----------

type dataSource struct {
	Title string
	Path  string
	Note  string
}

var dataSources = map[string]dataSource{
	"info":      {"Version and config", "/admin/info", ""},
	"features":  {"Features", "/admin/features", ""},
	"catalog":   {"Catalog of operations", "/admin/catalog", ""},
	"calls":     {"Calls between features", "/admin/calls", ""},
	"processes": {"Features processes", "/admin/processes", ""},
	"runners":   {"Runners", "/admin/runners", "needs the scope runners:read"},
	"workflows": {"Workflows", "/admin/workflows", "needs the scope workflows:read"},
	"events":    {"Events and the outbox", "/admin/events", ""},
	"storage":   {"Storage", "/admin/storage", ""},
	"security":  {"Security settings", "/admin/security", ""},
	"tokens":    {"Admin tokens", "/admin/tokens", "needs the scope tokens:read"},
	"keys":      {"API keys", "/admin/keys", "needs the scope keys:read"},
	"limits":    {"Rate limits", "/admin/limits", ""},
	"log-level": {"Log level", "/admin/log-level", ""},
	"policy":    {"Policy", "/admin/policy", ""},
	"metrics":   {"Metrics", "/admin/metrics", "needs the scope metrics"},
}

func (s *Server) dataPage(c *Ctx) {
	what := c.R.PathValue("what")
	if _, ok := dataSources[what]; !ok {
		c.Error(404, "There is no such view.")
		return
	}
	c.Render("data", s.dataPageData(c, what, c.R.URL.Query()["kernel"]))
}

// dataPageData is what a data page needs: the cards, the kernel chips, and the kernel picker of its forms.
func (s *Server) dataPageData(c *Ctx, what string, kernels []string) map[string]any {
	src := dataSources[what]
	data := s.dataBody(c, what, kernels)
	data["Title"], data["Query"] = src.Title, dataQuery(kernels)
	data["Choices"] = kernelChoices(what, s.kernelNames(), kernels)
	data["Pick"] = newPick(s.kernelNames(), s.knownKernels(kernels))
	data["CanOperate"] = roleRank(c.User.Role) >= roleRank(RoleOperator)
	data["CanAdmin"] = roleRank(c.User.Role) >= roleRank(RoleAdmin)
	data["Form"] = (*dataForm)(nil)
	if what == "events" {
		data["Topics"] = eventTopics(data["Cards"].([]dataCard))
	}
	return data
}

// eventTopics are the topics that the kernels know, for the list of the replay form.
func eventTopics(cards []dataCard) []string {
	seen := map[string]bool{}
	var out []string
	for _, c := range cards {
		if v, ok := c.View.(*eventsView); ok {
			for _, t := range v.Topics {
				if !seen[t.Topic] {
					seen[t.Topic] = true
					out = append(out, t.Topic)
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

func (s *Server) dataFragment(c *Ctx) {
	what := c.R.PathValue("what")
	if _, ok := dataSources[what]; !ok {
		http.NotFound(c.W, c.R)
		return
	}
	c.Fragment("data", "data_body", s.dataBody(c, what, c.R.URL.Query()["kernel"]))
}

func dataQuery(kernels []string) string {
	v := url.Values{}
	for _, k := range kernels {
		v.Add("kernel", k)
	}
	if len(v) == 0 {
		return ""
	}
	return "?" + v.Encode()
}

// ---------- changes: one change sent to several kernels ----------

// actionDef is one kind of change of the admin API. Home is the page with its form: the switches post to /act/{id};
// the other changes have typed forms of their own (runtime.go, change.go), which build the body on the server.
type actionDef struct {
	ID     string
	Title  string
	Method string
	Path   string // with {name} parts
	Role   string
	Params []string
	Home   string
}

var actionList = []actionDef{
	{"feature-set", "Switch a feature on or off, or limit it to a share of callers", "PUT", "/admin/features/{name}", RoleOperator, []string{"name"}, "/features"},
	{"operation-set", "Switch one operation on or off", "PUT", "/admin/operations/{feature}/{op}", RoleOperator, []string{"feature", "op"}, "/operations"},
	{"tenant-set", "Switch a feature on or off for one tenant", "PUT", "/admin/features/{name}/tenants/{tenant}", RoleOperator, []string{"name", "tenant"}, "/features"},
	{"log-level", "Change the log level", "PUT", "/admin/log-level", RoleOperator, nil, "/settings/runtime#log-level"},
	{"policy-reload", "Reload the policy file", "POST", "/admin/policy/reload", RoleOperator, nil, "/settings/runtime#policy"},
	{"limits", "Change the rate limits", "PUT", "/admin/limits", RoleAdmin, nil, "/settings/runtime#limits"},
	{"events-replay", "Send events again", "POST", "/admin/events/replay", RoleOperator, nil, "/data/events#replay"},
	{"workflow-signal", "Send a signal to a workflow", "POST", "/admin/workflows/{id}/signal/{name}", RoleOperator, []string{"id", "name"}, "/data/workflows#signal"},
	{"workflow-terminate", "End a workflow", "POST", "/admin/workflows/{id}/terminate", RoleOperator, []string{"id"}, "/data/workflows#end"},
	{"token-revoke", "Revoke an admin token of the kernels", "POST", "/admin/tokens/{name}/revoke", RoleAdmin, []string{"name"}, "/data/tokens"},
	{"key-revoke", "Revoke an API key", "POST", "/admin/keys/{name}/revoke", RoleAdmin, []string{"name"}, "/data/keys"},
}

// switchActions are the changes that /act/{id} takes: the switches of the features and operations pages. Every
// other change goes through its typed form.
var switchActions = map[string]bool{"feature-set": true, "operation-set": true, "tenant-set": true}

func findAction(id string) (actionDef, bool) {
	for _, a := range actionList {
		if a.ID == id {
			return a, true
		}
	}
	return actionDef{}, false
}

// mustAction is findAction for an id that is in actionList.
func mustAction(id string) actionDef {
	a, ok := findAction(id)
	if !ok {
		panic("no action " + id)
	}
	return a
}

// actionPath puts the parameters into the path of a change.
func actionPath(def actionDef, params map[string]string) string {
	path := def.Path
	for _, p := range def.Params {
		path = strings.ReplaceAll(path, "{"+p+"}", url.PathEscape(params[p]))
	}
	return path
}

// knownKernels keeps the names of kernels that the fleet has, in the order of the form.
func (s *Server) knownKernels(names []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, k := range names {
		if !seen[k] && s.fleet.Node(k) != nil {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

// sendChange sends one change to the kernels, in the name of the person, and writes it to the audit log of the
// dashboard with the answer of each kernel. The body of a change never holds a secret.
func (s *Server) sendChange(c *Ctx, def actionDef, params map[string]string, body []byte, names []string) *actView {
	path := actionPath(def, params)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.R.Context()), 30*time.Second)
	defer cancel()
	results := s.fleet.FanOut(ctx, names, def.Method, path, body, c.User.Username)
	v := &actView{Title: changeTitle(def, params, body), Method: def.Method, Path: path, Body: string(body), Total: len(results)}
	summary := map[string]string{}
	for _, res := range results {
		if res.OK() {
			v.OK++
			summary[res.Kernel] = "ok"
		} else {
			summary[res.Kernel] = res.Error
		}
		v.Rows = append(v.Rows, actResult{Result: res, Pretty: string(res.Body)})
	}
	if params == nil {
		params = map[string]string{}
	}
	logged := string(body)
	if def.ID == "workflow-signal" && len(body) > 0 {
		logged = "(a payload of " + strconv.Itoa(len(body)) + " bytes, not stored)" // a payload can hold anything
	}
	c.audit("act."+def.ID, path, map[string]any{"kernels": summary, "params": params, "body": logged})
	return v
}

// buildBody makes the JSON body: the body field if there is one, otherwise the b_<key> fields
// (true and false become booleans, whole numbers become numbers).
func buildBody(r *http.Request) ([]byte, error) {
	if raw := strings.TrimSpace(r.PostFormValue("body")); raw != "" {
		if len(raw) > 64<<10 {
			return nil, fmt.Errorf("the body is too large (64 KiB at most)")
		}
		if !json.Valid([]byte(raw)) {
			return nil, fmt.Errorf("the body is not valid JSON")
		}
		return []byte(raw), nil
	}
	obj := map[string]any{}
	for k, v := range r.PostForm {
		key, ok := strings.CutPrefix(k, "b_")
		if !ok || len(v) == 0 || v[0] == "" {
			continue
		}
		switch val := v[0]; {
		case val == "true":
			obj[key] = true
		case val == "false":
			obj[key] = false
		default:
			if n, err := strconv.Atoi(val); err == nil {
				obj[key] = n
			} else {
				obj[key] = val
			}
		}
	}
	if len(obj) == 0 {
		return nil, nil
	}
	return json.Marshal(obj)
}

func (s *Server) act(c *Ctx) {
	r := c.R
	def, ok := findAction(r.PathValue("id"))
	if !ok || !switchActions[def.ID] {
		c.Error(404, "There is no such switch. The other changes have their own forms: see Settings.")
		return
	}
	if roleRank(c.User.Role) < roleRank(def.Role) {
		c.Error(403, "This change needs the role "+def.Role+".")
		return
	}
	_ = r.ParseForm()
	params := map[string]string{}
	for _, p := range def.Params {
		v := strings.TrimSpace(r.PostFormValue("p_" + p))
		if v == "" || len(v) > 200 {
			c.Error(400, "Fill in "+p+".")
			return
		}
		params[p] = v
	}
	body, err := buildBody(r)
	if err != nil {
		c.Error(400, err.Error())
		return
	}
	if def.ID == "feature-set" {
		var b map[string]json.RawMessage
		if json.Unmarshal(body, &b) == nil {
			if raw, ok := b["percent"]; ok && string(raw) != "null" {
				n, err := strconv.Atoi(string(raw))
				if err != nil || n < 0 || n > 100 {
					c.Error(400, "The share is a whole number from 0 to 100.")
					return
				}
			}
		}
	}
	// A switch in the features table, or of an operation in the operations list, sends {"enabled": true} or
	// {"enabled": false} only.
	toggle := r.PostFormValue("from") == "toggle" && (def.ID == "feature-set" || def.ID == "operation-set")
	var toggleOn bool
	if toggle {
		var b map[string]json.RawMessage
		if json.Unmarshal(body, &b) != nil || len(b) != 1 || (string(b["enabled"]) != "true" && string(b["enabled"]) != "false") {
			c.Error(400, "A switch sends on or off only.")
			return
		}
		toggleOn = string(b["enabled"]) == "true"
	}
	names := s.knownKernels(r.PostForm["kernels"])
	if len(names) == 0 {
		c.Error(400, "Choose at least one kernel.")
		return
	}
	v := s.sendChange(c, def, params, body, names)
	// A switch in the table goes back to the same view, with a toast.
	if toggle {
		if def.ID == "operation-set" {
			s.toggleResult(c, params["feature"], params["op"], r.PostFormValue("back"), toggleOn, names, v)
		} else {
			s.toggleResult(c, params["name"], "", r.PostFormValue("back"), toggleOn, names, v)
		}
		return
	}
	// A change from the drawer of the features page shows its result on that page, under the same drawer.
	if r.PostFormValue("from") == "features" && (def.ID == "feature-set" || def.ID == "tenant-set") {
		s.featureResult(c, params["name"], r.PostFormValue("back"), names, v)
		return
	}
	// A change from the page of an operation shows its result on that page.
	if r.PostFormValue("from") == "operation" && def.ID == "operation-set" {
		s.operationResult(c, params["feature"], params["op"], names, v)
		return
	}
	s.actResultPage(c, v, def.Home, "Features")
}

// actResultPage shows the answer of each kernel to a change, with a way back to the page of its form.
func (s *Server) actResultPage(c *Ctx, v *actView, back, backText string) {
	path, _, _ := strings.Cut(back, "#")
	path, _, _ = strings.Cut(path, "?")
	c.Render("act_result", map[string]any{"Title": v.Title, "V": v, "Back": back, "BackText": backText, "Path": path})
}
