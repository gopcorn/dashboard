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
	Spark         []float64
	VersionDrift  bool
	ConfigDrift   bool
	FeaturesOn    int
	FeaturesTotal int
}

type fleetView struct {
	Rows                     []fleetRow
	Up, Total, Firing, Drift int
	Calls, C5                float64
	CallsTrend, C5Trend      []float64 // the totals of the kernels that are up, one point a second, the last 2 minutes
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
	Kind   string // the pill text: down, alerts, stale, not ready, draining, differs
	Class  string // bad or warn
	Kernel string
	Text   string // one sentence
	Detail string // a second line, may be ""
	Href   string // where to fix it
	Link   string // the text of the link
}

// banner is the health banner at the top of the fleet page.
type banner struct {
	Class string // ok, warn, bad; "" when no kernel is set up, which is not an error
	Icon  string // a name for the "icon" template
	Title string
	Cause string // the first cause, one sentence; "" when all is well
	Href  string // where to fix the first cause
	Link  string // the text of the link
}

func sparkOf(h []fleet.Point, n int) []float64 {
	if len(h) > n {
		h = h[len(h)-n:]
	}
	out := make([]float64, len(h))
	for i, p := range h {
		out[i] = p.Rate.Calls
	}
	return out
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

// attentionOf lists what needs attention: kernels that are down, alerts that fire, kernels that are stale,
// not ready or draining, and kernels that run another version or config than most. The most serious come first;
// inside each kind the kernels keep their order.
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

// healthOf gives the health banner of the fleet page. It counts the lines of the "Needs attention" list
// (v.Attention) and names the first, the most serious one.
func healthOf(v fleetView) banner {
	switch {
	case v.Total == 0:
		return banner{Icon: "info", Title: "No kernels are set up", Cause: "Add the kernels to the kernels file of the dashboard.",
			Href: docsKernels, Link: "Read how to set up kernels"}
	case len(v.Attention) == 0:
		return banner{Class: "ok", Icon: "check", Title: "All kernels are healthy"}
	}
	b := banner{Class: "warn", Icon: "warn"}
	for _, a := range v.Attention {
		if a.Class == "bad" {
			b.Class, b.Icon = "bad", "alert"
		}
	}
	if n := len(v.Attention); n == 1 {
		b.Title = "1 thing needs attention now"
	} else {
		b.Title = strconv.Itoa(n) + " things need attention now"
	}
	first := v.Attention[0]
	b.Cause, b.Href, b.Link = first.Text, first.Href, first.Link
	if first.Kind == "differs" {
		b.Href, b.Link = "#fleet-table", "See the table"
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
	var upHistory [][]fleet.Point
	for _, st := range states {
		r := fleetRow{S: st, Status: statusOf(st, now), Spark: sparkOf(st.History, trendPoints)}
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
			upHistory = append(upHistory, st.History)
		}
		if r.VersionDrift || r.ConfigDrift {
			v.Drift++
		}
		v.Rows = append(v.Rows, r)
	}
	v.CallsTrend = sumTrend(upHistory, trendPoints, func(p fleet.Point) float64 { return p.Rate.Calls })
	v.C5Trend = sumTrend(upHistory, trendPoints, func(p fleet.Point) float64 { return p.Rate.C5 })
	v.Attention = attentionOf(v)
	v.Health = healthOf(v)
	return v
}

// changesData is the "Recent changes" card: the newest entries of the dashboard's audit log.
func (s *Server) changesData(ctx context.Context) map[string]any {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	rows, err := s.st.ListAudit(ctx, "", "", 8)
	if err != nil {
		s.log.Error("recent changes", "err", err)
	}
	return map[string]any{"Changes": rows, "ChangesErr": err != nil}
}

// The fleet page. The live stream redraws the banner, the tiles, the table and the "Needs attention" list
// every second. The "Recent changes" card reads the database: it comes with the page and then asks for
// /fragments/changes every 10 seconds, so the stream never touches the database.
func (s *Server) fleetPage(c *Ctx) {
	data := s.changesData(c.R.Context())
	data["Title"], data["V"] = "Fleet", buildFleet(s.fleet.States(), s.now())
	c.Render("fleet", data)
}

// changesFragment gives the "Recent changes" card again. Like the rail fragment, it sends someone who must
// change the password to that page, and does not let htmx swap in a redirect.
func (s *Server) changesFragment(c *Ctx) {
	if c.User.MustChange {
		c.W.Header().Set("HX-Redirect", "/account/password")
		c.W.WriteHeader(http.StatusNoContent)
		return
	}
	c.Fragment("fleet", "changes_card", s.changesData(c.R.Context()))
}

func (s *Server) liveFleet(c *Ctx) {
	c.live(func() string {
		return c.fragmentHTML("fleet", "fleet_body", map[string]any{"V": buildFleet(s.fleet.States(), s.now())})
	})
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
			return `<p class="err">This kernel is no longer in the fleet. <a href="/">Go to the fleet</a>.</p>`
		}
		v.OOB = true
		return c.fragmentHTML("kernel", "kernel_body", map[string]any{"V": v, "Name": name})
	})
}

// ---------- failures and the kernels' audit events, merged ----------

func (s *Server) mergedFailures(kernel, feature, op string) []fleet.Failure {
	var all []fleet.Failure
	for _, st := range s.fleet.States() {
		if kernel != "" && st.Name != kernel {
			continue
		}
		for _, f := range st.Failures {
			if (feature == "" || f.Feature == feature) && (op == "" || f.Op == op) {
				all = append(all, f)
			}
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Time.After(all[j].Time) })
	return head(all, 200)
}

// filterQuery is the query of a page filter, for the URL of its live stream.
func filterQuery(q url.Values, keys ...string) string {
	v := url.Values{}
	for _, k := range keys {
		if x := q.Get(k); x != "" {
			v.Set(k, x)
		}
	}
	return v.Encode()
}

func (s *Server) failuresPage(c *Ctx) {
	q := c.R.URL.Query()
	c.Render("failures", map[string]any{"Title": "Failed calls", "Failures": s.mergedFailures(q.Get("kernel"), q.Get("feature"), q.Get("op")),
		"Kernels": s.kernelNames(), "Kernel": q.Get("kernel"), "Feature": q.Get("feature"), "Op": q.Get("op"),
		"LiveQuery": filterQuery(q, "kernel", "feature", "op"), "Filtered": q.Get("kernel") != "" || q.Get("feature") != "" || q.Get("op") != ""})
}

func (s *Server) liveFailures(c *Ctx) {
	q := c.R.URL.Query()
	filtered := q.Get("kernel") != "" || q.Get("feature") != "" || q.Get("op") != ""
	c.live(func() string {
		return c.fragmentHTML("failures", "failures_body", map[string]any{"Failures": s.mergedFailures(q.Get("kernel"), q.Get("feature"), q.Get("op")), "Filtered": filtered})
	})
}

// mergedAudit gives the newest audit events of the kernels. kernel keeps one kernel; action keeps the
// actions that start with it, in any case.
func (s *Server) mergedAudit(kernel, action string) []fleet.AuditEvent {
	var all []fleet.AuditEvent
	action = strings.ToLower(strings.TrimSpace(action))
	for _, st := range s.fleet.States() {
		if kernel != "" && st.Name != kernel {
			continue
		}
		for _, e := range st.Audit {
			if action == "" || strings.HasPrefix(strings.ToLower(e.Action), action) {
				all = append(all, e)
			}
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Time.After(all[j].Time) })
	return head(all, 200)
}

func (s *Server) kernelAuditPage(c *Ctx) {
	q := c.R.URL.Query()
	c.Render("kernel_audit", map[string]any{"Title": "Kernel audit events", "Events": s.mergedAudit(q.Get("kernel"), q.Get("action")),
		"Kernels": s.kernelNames(), "Kernel": q.Get("kernel"), "Action": q.Get("action"),
		"LiveQuery": filterQuery(q, "kernel", "action"), "Filtered": q.Get("kernel") != "" || q.Get("action") != ""})
}

func (s *Server) liveKernelAudit(c *Ctx) {
	q := c.R.URL.Query()
	filtered := q.Get("kernel") != "" || q.Get("action") != ""
	c.live(func() string {
		return c.fragmentHTML("kernel_audit", "kernel_audit_body", map[string]any{"Events": s.mergedAudit(q.Get("kernel"), q.Get("action")), "Filtered": filtered})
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

// ---------- the dashboard's own audit log ----------

func (s *Server) auditPage(c *Ctx) {
	q := c.R.URL.Query()
	rows, err := s.st.ListAudit(c.R.Context(), q.Get("actor"), q.Get("action"), 300)
	if err != nil {
		c.Error(500, "Could not read the audit log.")
		return
	}
	type row struct {
		store.AuditRow
		DetailText string
	}
	out := make([]row, len(rows))
	for i, r := range rows {
		d := string(r.Detail)
		if d == "null" || d == "{}" {
			d = ""
		}
		out[i] = row{r, d}
	}
	c.Render("audit", map[string]any{"Title": "Dashboard audit log", "Rows": out, "Actor": q.Get("actor"), "Action": q.Get("action")})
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
	"audit":     {"Kernel audit logs (last 200)", "/admin/audit?limit=200", ""},
	"metrics":   {"Metrics", "/admin/metrics", "needs the scope metrics"},
}

func (s *Server) dataNames() []string {
	var out []string
	for k := range dataSources {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (s *Server) dataPage(c *Ctx) {
	what := c.R.PathValue("what")
	src, ok := dataSources[what]
	if !ok {
		c.Error(404, "There is no such view.")
		return
	}
	kernels := c.R.URL.Query()["kernel"]
	data := s.dataBody(c, what, kernels)
	data["Title"], data["Query"], data["Names"], data["Sources"] = src.Title, dataQuery(kernels), s.dataNames(), dataSources
	data["Choices"] = kernelChoices(what, s.kernelNames(), kernels)
	c.Render("data", data)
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

// ---------- actions: a change sent to several kernels ----------

type actionDef struct {
	ID     string
	Title  string
	Method string
	Path   string // with {name} parts
	Role   string
	Params []string
	Body   string // a hint for the body
	Help   string
}

var actionList = []actionDef{
	{"feature-set", "Switch a feature on or off, or limit it to a share of callers", "PUT", "/admin/features/{name}", RoleOperator, []string{"name"}, `{"enabled": false}  or  {"percent": 10}`, ""},
	{"operation-set", "Switch one operation on or off", "PUT", "/admin/operations/{feature}/{op}", RoleOperator, []string{"feature", "op"}, `{"enabled": false}`, ""},
	{"tenant-set", "Switch a feature on or off for one tenant", "PUT", "/admin/features/{name}/tenants/{tenant}", RoleOperator, []string{"name", "tenant"}, `{"enabled": false}`, ""},
	{"log-level", "Change the log level", "PUT", "/admin/log-level", RoleOperator, nil, `{"level": "debug"}`, ""},
	{"policy-reload", "Reload the policy file", "POST", "/admin/policy/reload", RoleOperator, nil, "", ""},
	{"events-replay", "Send events again", "POST", "/admin/events/replay", RoleOperator, nil, `see the admin API page of the docs`, "Check the body in the kernel docs before you send it to every kernel."},
	{"workflow-signal", "Send a signal to a workflow", "POST", "/admin/workflows/{id}/signal/{name}", RoleOperator, []string{"id", "name"}, "the signal body", ""},
	{"workflow-terminate", "End a workflow", "POST", "/admin/workflows/{id}/terminate", RoleOperator, []string{"id"}, "", ""},
	{"limits", "Change the rate limits", "PUT", "/admin/limits", RoleAdmin, nil, `see GET /admin/limits for the shape`, ""},
	{"token-revoke", "End an admin token of the kernels", "POST", "/admin/tokens/{name}/revoke", RoleAdmin, []string{"name"}, "", "Do not revoke the token that this dashboard uses."},
	{"key-revoke", "End an API key", "POST", "/admin/keys/{name}/revoke", RoleAdmin, []string{"name"}, "", ""},
}

func findAction(id string) (actionDef, bool) {
	for _, a := range actionList {
		if a.ID == id {
			return a, true
		}
	}
	return actionDef{}, false
}

func (s *Server) actionsPage(c *Ctx) {
	var list []actionDef
	for _, a := range actionList {
		if roleRank(c.User.Role) >= roleRank(a.Role) {
			list = append(list, a)
		}
	}
	c.Render("actions", map[string]any{"Title": "Actions", "Actions": list, "Kernels": s.kernelNames()})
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
	if !ok {
		c.Error(404, "There is no such action.")
		return
	}
	if roleRank(c.User.Role) < roleRank(def.Role) {
		c.Error(403, "This action needs the role "+def.Role+".")
		return
	}
	_ = r.ParseForm()
	path := def.Path
	params := map[string]string{}
	for _, p := range def.Params {
		v := strings.TrimSpace(r.PostFormValue("p_" + p))
		if v == "" || len(v) > 200 {
			c.Error(400, "Fill in "+p+".")
			return
		}
		params[p] = v
		path = strings.ReplaceAll(path, "{"+p+"}", url.PathEscape(v))
	}
	body, err := buildBody(r)
	if err != nil {
		c.Error(400, err.Error())
		return
	}
	var names []string
	for _, k := range r.PostForm["kernels"] {
		if s.fleet.Node(k) != nil {
			names = append(names, k)
		}
	}
	if len(names) == 0 {
		c.Error(400, "Choose at least one kernel.")
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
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
	c.audit("act."+def.ID, path, map[string]any{"kernels": summary, "params": params, "body": string(body)})
	// A change from the panel of the features page shows its result on that page, under the same panel.
	if r.PostFormValue("from") == "features" && (def.ID == "feature-set" || def.ID == "tenant-set") {
		s.featureResult(c, params["name"], names, v)
		return
	}
	// A change from the page of an operation shows its result on that page.
	if r.PostFormValue("from") == "operation" && def.ID == "operation-set" {
		s.operationResult(c, params["feature"], params["op"], names, v)
		return
	}
	c.Render("act_result", map[string]any{"Title": v.Title, "V": v})
}
