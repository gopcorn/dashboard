package web

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gopcorn/dashboard/internal/fleet"
	"github.com/gopcorn/dashboard/internal/store"
)

// ---------- logs: one stream of what happened, newest first ----------

// The logs page merges the sources that exist today into one list of logEntry:
//   - the failed calls (status 500 or more) of each kernel, from memory: the fleet keeps the last 200 of each
//     kernel since it connected (level error, source call);
//   - the audit events of each kernel, from memory: the last 200 of each kernel since it connected (level audit,
//     source kernel);
//   - the dashboard's own audit log, from the database: the newest 300 entries, read at most once every 10
//     seconds for all viewers (level audit, source dashboard);
//   - the log lines of each kernel (levels debug, info, warn and error, source log): the fleet reads the newest
//     200 of each kernel while someone views the page, and keeps them 3 seconds. Only an operator or an admin
//     sees them: the lines hold request details.
// A new source adds a function that makes logEntry values; the template does not change.

// The levels of an entry. The kernel log lines bring warn, info and debug.
const (
	levelError = "error"
	levelAudit = "audit"
	levelWarn  = "warn"
	levelInfo  = "info"
	levelDebug = "debug"
	levelLog   = "log" // a kernel log line with no level (a text-format log file): only the All chip shows it
)

// The sources of an entry.
const (
	srcCall      = "call"
	srcKernel    = "kernel"
	srcDashboard = "dashboard"
	srcLog       = "log" // a log line of a kernel
)

// logLimit is the most entries the page shows.
const logLimit = 300

// logEntry is one line of the logs page.
type logEntry struct {
	Time        time.Time
	Level       string   // error, warn, info, debug or audit
	Source      string   // call, kernel, dashboard or log
	Kernel      string   // the kernel of the entry; "" for a dashboard entry
	Kernels     []string // a change that the dashboard sent: the kernels it went to
	Feature, Op string   // when known
	Subject     string   // the bold part of the line: the operation of a call, the action of an audit entry
	Href        string   // the page of Subject, or ""
	RequestID   string
	TraceID     string
	Attrs       map[string]string // the attributes of a log line
	Actor       string            // who did it, for an audit entry
	Message     string            // the rest of the line
	Status      int               // the HTTP status; 0 when not known
	DurationMs  float64
	HasDuration bool
}

// LevelWord is the level on screen.
func (e logEntry) LevelWord() string { return strings.ToUpper(e.Level) }

// Key names the entry, so that its open fields stay open when the live stream draws the list again.
func (e logEntry) Key() string {
	return strconv.FormatInt(e.Time.UnixNano(), 36) + "/" + e.Source + "/" + e.Kernel + "/" + e.Subject
}

// FieldsJSON is the list of [field, value] that logs.js shows when a person opens the entry.
func (e logEntry) FieldsJSON() string {
	out := [][2]string{{"timestamp", e.Time.UTC().Format(time.RFC3339Nano)}}
	for _, n := range logFieldNames {
		v := e.field(n)
		if n == "message" {
			v = []string{e.Subject}
			if e.Source != srcLog { // the message of a log line is its text; its attributes have their own rows
				v = e.field(n)
			}
		}
		for _, x := range v {
			if n == "severity" {
				x = strings.ToUpper(x)
			}
			out = append(out, [2]string{n, x})
		}
	}
	keys := make([]string, 0, len(e.Attrs))
	for k, v := range e.Attrs {
		if k == "feature" && v == e.Feature || k == "op" && v == e.Op {
			continue // it has a row already
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, [2]string{"attrs." + k, e.Attrs[k]})
	}
	b, _ := json.Marshal(out)
	return string(b)
}

// LevelClass is the class of the level pill: the colour goes with the word, never alone.
func (e logEntry) LevelClass() string {
	switch e.Level {
	case levelError:
		return "bad"
	case levelWarn:
		return "warn"
	case levelAudit, levelDebug, levelLog:
		return "off"
	case levelInfo:
		return "a"
	}
	return ""
}

// callEntries are the failed calls of the kernels.
func callEntries(states []fleet.State) []logEntry {
	var out []logEntry
	for _, st := range states {
		for _, f := range st.Failures {
			var parts []string
			if f.Code != "" {
				parts = append(parts, f.Code)
			}
			if f.Caller != "" {
				parts = append(parts, "caller "+f.Caller)
			}
			if f.Tenant != "" {
				parts = append(parts, "tenant "+f.Tenant)
			}
			out = append(out, logEntry{Time: f.Time, Level: levelError, Source: srcCall, Kernel: st.Name, Feature: f.Feature, Op: f.Op,
				Subject: opLabel(f.Feature, f.Op), Href: opHref(f.Feature, f.Op, st.Name), RequestID: f.RequestID,
				Message: strings.Join(parts, " · "), Status: f.Status, DurationMs: f.DurationMs, HasDuration: true})
		}
	}
	return out
}

// kernelAuditEntries are the audit events of the kernels.
func kernelAuditEntries(states []fleet.State) []logEntry {
	var out []logEntry
	for _, st := range states {
		for _, e := range st.Audit {
			actor := e.Actor
			if e.OnBehalf != "" {
				actor += " for " + e.OnBehalf
			}
			var parts []string
			if e.Outcome != "" {
				parts = append(parts, e.Outcome)
			}
			if e.Feature != "" {
				parts = append(parts, "feature "+e.Feature)
			}
			if d := pairsText(e.Detail); d != "" {
				parts = append(parts, d)
			}
			out = append(out, logEntry{Time: e.Time, Level: levelAudit, Source: srcKernel, Kernel: st.Name, Feature: e.Feature,
				Subject: e.Action, RequestID: e.Request, Actor: actor, Message: strings.Join(parts, " · ")})
		}
	}
	return out
}

// logLineEntries are the log lines of the kernels. The message is the bold part; the attributes follow as
// "key value" text.
func logLineEntries(feeds []fleet.LogFeed) []logEntry {
	var out []logEntry
	for _, fd := range feeds {
		for _, l := range fd.Lines {
			lv := strings.ToLower(l.Level)
			switch lv {
			case levelError, levelWarn, levelInfo, levelDebug:
			case "warning":
				lv = levelWarn
			case "":
				lv = levelLog
			default:
				lv = levelInfo
			}
			out = append(out, logEntry{Time: l.Time, Level: lv, Source: srcLog, Kernel: fd.Kernel, Feature: l.Attrs["feature"], Op: l.Attrs["op"], Subject: l.Msg,
				RequestID: l.RequestID, TraceID: l.TraceID, Attrs: l.Attrs, Message: pairsText(l.Attrs)})
		}
	}
	return out
}

// logNote says in words what the page shows of the kernel log lines. canRead says whether the person may see them.
func logNote(feeds []fleet.LogFeed, canRead bool) string {
	if !canRead {
		return "Kernel log lines need the operator role."
	}
	var off, reasons, scope, failed, ok, files []string
	for _, fd := range feeds {
		for _, u := range fd.Missing {
			reasons = append(reasons, fd.Kernel+": no feature log lines from "+u+".")
		}
		switch fd.Status {
		case fleet.LogsOK:
			ok = append(ok, fd.Kernel)
			if fd.Source == fleet.LogSourceFile {
				files = append(files, fd.Kernel+": the end of its log file.")
			}
		case fleet.LogsOff:
			if fd.Reason != "" {
				reasons = append(reasons, fd.Kernel+": "+sentence(fd.Reason))
			} else {
				off = append(off, fd.Kernel)
			}
		case fleet.LogsNoScope:
			scope = append(scope, fd.Kernel)
		default:
			failed = append(failed, fd.Kernel)
		}
	}
	var parts []string
	if len(ok) > 0 {
		parts = append(parts, "Log lines shown from "+strings.Join(ok, ", ")+".")
	}
	parts = append(parts, files...)
	parts = append(parts, reasons...)
	if len(off) > 0 {
		text := "Kernel " + off[0] + " serves no log lines (it runs in production or an older version)."
		if len(off) > 1 {
			text = "Kernels " + strings.Join(off, ", ") + " serve no log lines (they run in production or an older version)."
		}
		parts = append(parts, text)
	}
	if len(scope) > 0 {
		if len(scope) > 1 {
			parts = append(parts, "The tokens of kernels "+strings.Join(scope, ", ")+" need the scope log:read.")
		} else {
			parts = append(parts, "The token of kernel "+scope[0]+" needs the scope log:read.")
		}
	}
	if len(failed) > 0 {
		parts = append(parts, "The dashboard could not read the log lines of "+"kernel"+map[bool]string{true: "s", false: ""}[len(failed) > 1]+" "+strings.Join(failed, ", ")+".")
	}
	return strings.Join(parts, " ")
}

func upperFirst(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	return string(unicode.ToUpper(r)) + s[n:]
}

// sentence ends a message of a kernel with a full stop when it has no end mark.
func sentence(s string) string {
	if strings.HasSuffix(s, ".") || strings.HasSuffix(s, "!") || strings.HasSuffix(s, "?") {
		return s
	}
	return s + "."
}

// pairsText writes a detail map as "key value, key value", in the order of the keys.
func pairsText(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+" "+m[k])
	}
	return strings.Join(parts, ", ")
}

// dashboardEntries are the entries of the dashboard's audit log. The body of a change sent to the kernels stays
// out: the page shows no bodies.
func dashboardEntries(rows []store.AuditRow) []logEntry {
	out := make([]logEntry, 0, len(rows))
	for _, r := range rows {
		e := logEntry{Time: r.At, Level: levelAudit, Source: srcDashboard, Subject: r.Action, Actor: r.Actor}
		var parts []string
		if r.Target != "" && r.Target != r.Actor {
			parts = append(parts, r.Target)
		}
		var d map[string]any
		_ = json.Unmarshal(r.Detail, &d)
		if strings.HasPrefix(r.Action, "act.") {
			params, _ := d["params"].(map[string]any)
			e.Feature, e.Op = str(params["feature"]), str(params["op"])
			if e.Feature == "" && strings.HasPrefix(r.Action, "act.feature") {
				e.Feature = str(params["name"])
			}
			res, _ := d["kernels"].(map[string]any)
			var ok, failed []string
			for k, v := range res {
				e.Kernels = append(e.Kernels, k)
				if str(v) == "ok" {
					ok = append(ok, k)
				} else {
					failed = append(failed, k+": "+str(v))
				}
			}
			sort.Strings(e.Kernels)
			sort.Strings(ok)
			sort.Strings(failed)
			if len(ok) > 0 {
				parts = append(parts, "done on "+strings.Join(ok, ", "))
			}
			if len(failed) > 0 {
				parts = append(parts, "failed on "+strings.Join(failed, ", "))
			}
		} else {
			flat := map[string]string{}
			for k, v := range d {
				switch v.(type) {
				case string, float64, bool:
					flat[k] = str(v)
				}
			}
			if t := pairsText(flat); t != "" {
				parts = append(parts, t)
			}
		}
		e.Message = strings.Join(parts, " · ")
		out = append(out, e)
	}
	return out
}

// str writes a JSON value of a detail as text: "" for none.
func str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return fmt.Sprintf("%g", x)
	}
	return fmt.Sprint(v)
}

// ---------- the filter ----------

// logRange is a choice of the time filter.
type logRange struct {
	Key, Label string
	D          time.Duration // 0: all that the dashboard keeps
}

var logRanges = []logRange{
	{"15m", "Last 15 minutes", 15 * time.Minute},
	{"1h", "Last hour", time.Hour},
	{"24h", "Last 24 hours", 24 * time.Hour},
	{"", "All kept", 0},
}

// logFilter is the filter of the logs page. Every part is in the URL. Level, Source, Kernel, Feature and Op can be
// a list with commas: one of the values is enough.
type logFilter struct {
	Level   string // "", error, warn, info, debug, audit or log
	Source  string // "", call, kernel, dashboard or log
	Kernel  string
	Feature string
	Op      string
	Q       string
	Range   string // a key of logRanges
	Query   string // the query language of logquery.go
	Paused  bool   // no live stream: the list stays as it is
}

// part is the list of values of a field of the panel.
func (f *logFilter) part(key string) *string {
	switch key {
	case "level":
		return &f.Level
	case "source":
		return &f.Source
	case "kernel":
		return &f.Kernel
	case "feature":
		return &f.Feature
	}
	return &f.Op
}

// known keeps the values of a list that are allowed.
func known(list string, allowed ...string) string {
	var out []string
	for _, v := range strings.Split(list, ",") {
		if contains(allowed, v) && !contains(out, v) {
			out = append(out, v)
		}
	}
	return strings.Join(out, ",")
}

func logFilterOf(q url.Values) logFilter {
	f := logFilter{Kernel: q.Get("kernel"), Feature: strings.TrimSpace(q.Get("feature")), Op: strings.TrimSpace(q.Get("op")),
		Q: strings.TrimSpace(q.Get("q")), Query: strings.TrimSpace(q.Get("query")), Paused: q.Get("live") == "off"}
	f.Level = known(q.Get("level"), levelError, levelWarn, levelInfo, levelDebug, levelAudit, levelLog)
	f.Source = known(q.Get("source"), srcCall, srcKernel, srcDashboard, srcLog)
	for _, r := range logRanges {
		if r.Key == q.Get("range") {
			f.Range = r.Key
		}
	}
	return f
}

// values is the filter as a query.
func (f logFilter) values() url.Values {
	v := url.Values{}
	for k, x := range map[string]string{"level": f.Level, "source": f.Source, "kernel": f.Kernel, "feature": f.Feature, "op": f.Op, "q": f.Q, "range": f.Range, "query": f.Query} {
		if x != "" {
			v.Set(k, x)
		}
	}
	if f.Paused {
		v.Set("live", "off")
	}
	return v
}

// with is the address of the logs page with one part of the filter changed.
func (f logFilter) with(key, val string) string {
	v := f.values()
	if val == "" {
		v.Del(key)
	} else {
		v.Set(key, val)
	}
	if len(v) == 0 {
		return "/logs"
	}
	return "/logs?" + v.Encode()
}

// narrowed says whether a part of the filter other than the level hides entries.
func (f logFilter) narrowed() bool {
	return f.Source != "" || f.Kernel != "" || f.Feature != "" || f.Op != "" || f.Q != "" || f.Range != "" || f.Query != ""
}

func (f logFilter) span() time.Duration {
	for _, r := range logRanges {
		if r.Key == f.Range {
			return r.D
		}
	}
	return 0
}

// keep says whether the entry passes the filter. The query is not part of it: see logsData.
func (f logFilter) keep(e logEntry, now time.Time) bool {
	if f.Level != "" && !inList(f.Level, e.Level) || f.Source != "" && !inList(f.Source, e.Source) {
		return false
	}
	if f.Kernel != "" && !inList(f.Kernel, e.Kernel) && !slices.ContainsFunc(e.Kernels, func(k string) bool { return inList(f.Kernel, k) }) {
		return false
	}
	if f.Feature != "" && !inList(f.Feature, e.Feature) || f.Op != "" && !inList(f.Op, e.Op) {
		return false
	}
	if d := f.span(); d > 0 && e.Time.Before(now.Add(-d)) {
		return false
	}
	if f.Q != "" {
		q := strings.ToLower(f.Q)
		hit := false
		for _, s := range []string{e.Message, e.Subject, e.RequestID, e.Actor} {
			if strings.Contains(strings.ToLower(s), q) {
				hit = true
				break
			}
		}
		if !hit {
			return false
		}
	}
	return true
}

// mergeLogs gives the entries of all sources that the filter keeps, newest first. On the same time, a failed call
// comes before a kernel log line, a log line before an audit event, and a kernel before the dashboard.
func mergeLogs(states []fleet.State, dash []store.AuditRow, f logFilter, now time.Time) []logEntry {
	return mergeLogsWith(states, nil, dash, f, now)
}

// mergeLogsWith is mergeLogs with the log lines of the kernels (nil for a person who may not see them).
func mergeLogsWith(states []fleet.State, feeds []fleet.LogFeed, dash []store.AuditRow, f logFilter, now time.Time) []logEntry {
	var all []logEntry
	for _, src := range [][]logEntry{callEntries(states), logLineEntries(feeds), kernelAuditEntries(states), dashboardEntries(dash)} {
		for _, e := range src {
			if f.keep(e, now) {
				all = append(all, e)
			}
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].Time.After(all[j].Time) })
	return all
}

// ---------- the histogram ----------

// histSteps are the bucket widths of the histogram, from short to long. histStep takes the shortest that gives
// at most histMaxBars bars, so a span gives about 24 to 48 bars.
var histSteps = []time.Duration{
	time.Second, 2 * time.Second, 5 * time.Second, 10 * time.Second, 15 * time.Second, 30 * time.Second,
	time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 15 * time.Minute, 30 * time.Minute,
	time.Hour, 2 * time.Hour, 3 * time.Hour, 6 * time.Hour, 12 * time.Hour, 24 * time.Hour,
}

const histMaxBars = 48

// histStep is the bucket width for a span. Past the longest step it uses whole days.
func histStep(span time.Duration) time.Duration {
	for _, s := range histSteps {
		if span <= s*histMaxBars {
			return s
		}
	}
	day := 24 * time.Hour
	return day * ((span + day*histMaxBars - 1) / (day * histMaxBars))
}

// stepWords says a bucket width in words for the label of the chart.
func stepWords(d time.Duration) string {
	switch d {
	case 24 * time.Hour:
		return "day"
	case time.Hour:
		return "hour"
	case time.Minute:
		return "minute"
	case time.Second:
		return "second"
	}
	switch {
	case d%(24*time.Hour) == 0:
		return plural(int(d/(24*time.Hour)), "day", "days")
	case d%time.Hour == 0:
		return plural(int(d/time.Hour), "hour", "hours")
	case d%time.Minute == 0:
		return plural(int(d/time.Minute), "minute", "minutes")
	}
	return plural(int(d/time.Second), "second", "seconds")
}

// logHist is the small chart over the list: one bar for each time bucket, the errors in the colour of a problem at its foot.
type logHist struct {
	SVG      template.HTML
	From, To string // the times at the two ends, UTC
}

// histOf draws the entries over the time of the filter (or, with no range, from the oldest entry to now). The
// width of a bucket comes from the span (histStep), and the buckets start on whole steps. An empty bucket is a
// thin tick on the base line, so the time axis stays true. The entries come from memory and from the read of
// the audit log: the chart costs no read of its own.
func histOf(entries []logEntry, f logFilter, now time.Time) *logHist {
	if len(entries) == 0 {
		return nil
	}
	span := f.span()
	if span == 0 {
		span = now.Sub(entries[len(entries)-1].Time)
	}
	if span < time.Minute {
		span = time.Minute
	}
	step := histStep(span)
	from := now.Add(-span).Truncate(step)
	bars := int(now.Sub(from)/step) + 1
	total, errs := make([]int, bars), make([]int, bars)
	nerr := 0
	for _, e := range entries {
		i := int(e.Time.Sub(from) / step)
		if e.Time.Before(from) {
			continue
		}
		if i >= bars {
			i = bars - 1
		}
		total[i]++
		if e.Level == levelError {
			errs[i]++
			nerr++
		}
	}
	top := 0
	for _, n := range total {
		top = max(top, n)
	}
	layout := "15:04"
	if span > 24*time.Hour {
		layout = "Jan 2 15:04"
	}
	const h, bw = 40, 10
	var b strings.Builder
	fmt.Fprintf(&b, `<svg class="log-hist-svg" viewBox="0 0 %d %d" preserveAspectRatio="none" role="img" aria-label="%s">`, bars*bw, h,
		template.HTMLEscapeString(fmt.Sprintf("Entries over time, %s to %s UTC, one bar for each %s: %s, %s. The most in one bar: %d.",
			from.UTC().Format(layout), now.UTC().Format(layout), stepWords(step), plural(len(entries), "entry", "entries"), plural(nerr, "error", "errors"), top)))
	bar := func(i, n, base int, class string) int {
		if n == 0 {
			return 0
		}
		hh := max(2, n*h/top)
		if base+hh > h {
			hh = h - base
		}
		fmt.Fprintf(&b, `<rect class="%s" x="%d" y="%d" width="%d" height="%d"/>`, class, i*bw+1, h-base-hh, bw-2, hh)
		return hh
	}
	for i := range bars {
		if total[i] == 0 {
			fmt.Fprintf(&b, `<rect class="z" x="%d" y="%d" width="%d" height="1"/>`, i*bw+1, h-1, bw-2)
			continue
		}
		e := bar(i, errs[i], 0, "e")
		bar(i, total[i]-errs[i], e, "a")
	}
	b.WriteString(`</svg>`)
	return &logHist{SVG: template.HTML(b.String()), From: from.UTC().Format(layout), To: now.UTC().Format(layout) + " UTC"}
}

// ---------- the dashboard's audit log, read at most once every 10 seconds ----------

const (
	dashAuditTTL  = 10 * time.Second
	dashAuditRows = 300
)

// dashAuditCache holds the newest entries of the dashboard's audit log for the logs page, its live stream and the
// overview card. The live streams never wait for the database: they take what is here and, when it is old, start
// one read in the background.
type dashAuditCache struct {
	mu   sync.Mutex
	rows []store.AuditRow
	at   time.Time
	err  error
	busy bool
}

func (s *Server) readDashAudit(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	rows, err := s.st.ListAudit(ctx, "", "", dashAuditRows)
	if err != nil {
		s.log.Error("logs: audit log", "err", err)
	}
	c := &s.daudit
	c.mu.Lock()
	if err == nil {
		c.rows = rows
	}
	c.at, c.err, c.busy = s.now(), err, false
	c.mu.Unlock()
}

// dashAudit gives the entries, and reads them first when they are older than 10 seconds.
func (s *Server) dashAudit(ctx context.Context) ([]store.AuditRow, error) {
	if s.st == nil {
		return nil, nil
	}
	c := &s.daudit
	c.mu.Lock()
	fresh := !c.at.IsZero() && s.now().Sub(c.at) < dashAuditTTL
	c.mu.Unlock()
	if !fresh {
		s.readDashAudit(ctx)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rows, c.err
}

// lastDashAudit gives the entries that are in memory. When they are old, it starts one read in the background.
func (s *Server) lastDashAudit() ([]store.AuditRow, error) {
	if s.st == nil {
		return nil, nil
	}
	c := &s.daudit
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.busy && (c.at.IsZero() || s.now().Sub(c.at) >= dashAuditTTL) {
		c.busy = true
		go s.readDashAudit(context.Background())
	}
	return c.rows, c.err
}

// staleDashAudit makes the next look read the audit log again: a person just wrote to it.
func (s *Server) staleDashAudit() {
	c := &s.daudit
	c.mu.Lock()
	c.at = time.Time{}
	c.mu.Unlock()
}

// ---------- the page ----------

// logsData is the data of the list part of the page, which the live stream draws again.
func (s *Server) logsData(f logFilter, dash []store.AuditRow, dashErr error, feeds []fleet.LogFeed) map[string]any {
	now := s.now()
	every := mergeLogsWith(s.fleet.States(), feeds, dash, logFilter{}, now)
	match, queryErr := parseLogQuery(f.Query)
	var all []logEntry
	if queryErr == nil {
		for i := range every {
			if f.keep(every[i], now) && (match == nil || match(&every[i])) {
				all = append(all, every[i])
			}
		}
	}
	entries := head(all, logLimit)
	var empty string
	switch {
	case queryErr != nil:
		empty = "The query has an error."
	case f.narrowed():
		empty = "No entry matches the filter."
	case f.Level == levelError:
		empty = "No failed calls since the dashboard connected. A failed call has status 500 or more."
	case f.Level == levelAudit:
		empty = "No audit entries yet. The kernels and the dashboard write one for each change and sign-in."
	case f.Level == levelWarn || f.Level == levelInfo:
		empty = "No " + f.Level + " log lines. They come from the kernels, and only an operator or an admin sees them."
	default:
		empty = "No entries yet. The list shows failed calls, audit entries and kernel log lines. A failed call has status 500 or more."
	}
	foot := plural(len(entries), "entry", "entries") + ", newest first."
	if len(all) > len(entries) {
		foot = fmt.Sprintf("The newest %d of %d entries.", len(entries), len(all))
	}
	out := map[string]any{"Entries": entries, "Hist": histOf(all, f, now), "Foot": foot, "Empty": empty,
		"Filtered": f.narrowed() || f.Level != "", "AuditErr": dashErr != nil && f.Level != levelError && f.Source != srcCall && f.Source != srcKernel, "Paused": f.Paused}
	if queryErr != nil {
		out["QueryErr"] = sentence(upperFirst(queryErr.Error()))
	} else {
		out["Facets"] = facetsOf(every, f, match, now)
	}
	return out
}

func (s *Server) logsPage(c *Ctx) {
	f := logFilterOf(c.R.URL.Query())
	dash, err := s.dashAudit(c.R.Context())
	canRead := c.canReadKernelLogs()
	feeds := s.kernelLogs(c)
	data := s.logsData(f, dash, err, feeds)
	data["LogNote"] = logNote(feeds, canRead)
	type chip struct {
		Label, Href string
		Current     bool
	}
	var levels []chip
	for _, l := range []struct{ Key, Label string }{{"", "All"}, {levelError, "Errors"}, {levelWarn, "Warn"}, {levelInfo, "Info"}, {levelDebug, "Debug"}, {levelAudit, "Audit"}} {
		levels = append(levels, chip{l.Label, f.with("level", l.Key), f.Level == l.Key})
	}
	sources := map[string]string{srcCall: "Only failed calls.", srcKernel: "Only kernel audit events.", srcDashboard: "Only dashboard entries.", srcLog: "Only kernel log lines."}
	data["Title"], data["F"], data["Levels"], data["Ranges"], data["Kernels"] = "Logs", f, levels, logRanges, s.kernelNames()
	data["SourceNote"], data["NoSource"], data["NoOp"] = sources[f.Source], f.with("source", ""), f.with("op", "")
	data["LiveQuery"] = f.values().Encode()
	data["LiveSwitch"] = f.with("live", map[bool]string{true: "", false: "off"}[f.Paused])
	data["Examples"] = logExamples
	if strings.Contains(f.Kernel, ",") { // more than one kernel, chosen in the panel
		data["KernelList"] = strings.ReplaceAll(f.Kernel, ",", ", ")
	}
	c.Render("logs", data)
}

// logExamples are queries that a person can start from.
var logExamples = []struct{ Query, Text string }{
	{`severity>=WARNING`, "Warnings and errors"},
	{`source=log AND NOT message:"digest ran"`, "Log lines, without one message"},
	{`severity=(ERROR OR WARNING) AND feature="orders"`, "Problems of one feature"},
	{`attrs.err:*`, "Lines that have the attribute err"},
	{`message=~"^(circuit|alert) "`, "A regular expression"},
	{`status>=500 AND duration_ms>1000`, "Slow failed calls"},
}

func (s *Server) liveLogs(c *Ctx) {
	f := logFilterOf(c.R.URL.Query())
	c.live(func() string {
		dash, err := s.lastDashAudit()
		return c.fragmentHTML("logs", "logs_body", s.logsData(f, dash, err, s.kernelLogs(c)))
	})
}

// canReadKernelLogs says whether the person may see the log lines of the kernels: an operator or an admin.
func (c *Ctx) canReadKernelLogs() bool {
	return c.User != nil && roleRank(c.User.Role) >= roleRank(RoleOperator)
}

// kernelLogs reads the log lines of the kernels, for a person who may see them. The fleet keeps them 3 seconds,
// so many viewers cause few reads. A viewer causes none.
func (s *Server) kernelLogs(c *Ctx) []fleet.LogFeed {
	if !c.canReadKernelLogs() {
		return nil
	}
	return s.fleet.Logs(c.R.Context())
}

// latestLogs are the 5 newest entries, for the overview card. read says whether it may read the audit log (the
// page) or takes what is in memory (the live stream).
func (s *Server) latestLogs(ctx context.Context, read bool) []logEntry {
	var dash []store.AuditRow
	if read {
		dash, _ = s.dashAudit(ctx)
	} else {
		dash, _ = s.lastDashAudit()
	}
	return head(mergeLogs(s.fleet.States(), dash, logFilter{}, s.now()), 5)
}

// ---------- the old addresses ----------

// logsRedirect sends an old page to the logs page with the same filter: level, and the parts of the old query
// that the logs page knows (from → to).
func logsRedirect(level, source string, keep map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		v := url.Values{"level": {level}}
		if source != "" {
			v.Set("source", source)
		}
		for from, to := range keep {
			if x := strings.TrimSpace(q.Get(from)); x != "" {
				v.Set(to, x)
			}
		}
		http.Redirect(w, r, "/logs?"+v.Encode(), http.StatusMovedPermanently)
	}
}
