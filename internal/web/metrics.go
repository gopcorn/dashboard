package web

import (
	"context"
	"fmt"
	"html/template"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gopcorn/dashboard/internal/store"
)

// ---------- metrics: the latency, calls and errors of each operation, from the stored minutes ----------

// metricsRange is one of the range chips of the metrics page. There is no live range: the page reads
// only the stored minutes.
type metricsRange struct {
	Key   string // the value of range= in the URL
	Label string // the text of the chip
	Long  string // for sentences: "the last hour"
	D     time.Duration
}

var metricsRanges = []metricsRange{
	{"15m", "15 min", "the last 15 minutes", 15 * time.Minute},
	{"1h", "1 hour", "the last hour", time.Hour},
	{"6h", "6 hours", "the last 6 hours", 6 * time.Hour},
	{"24h", "24 hours", "the last 24 hours", 24 * time.Hour},
}

const defaultMetricsRange = "1h"

// allKernels is the value of kernel= for the sum of all kernels. No kernel= means the first kernel.
const allKernels = "all"

// parseMetricsRange returns the range with this key, or the default range.
func parseMetricsRange(key string) metricsRange {
	var def metricsRange
	for _, r := range metricsRanges {
		if r.Key == key {
			return r
		}
		if r.Key == defaultMetricsRange {
			def = r
		}
	}
	return def
}

// metricsStepText says in one sentence what one point of a chart is.
func metricsStepText(step time.Duration) string {
	if step == time.Minute {
		return "Each point is one minute."
	}
	return fmt.Sprintf("Each point adds up %d minutes.", int(step/time.Minute))
}

// ---------- numbers as text ----------

// trimNum writes v with at most prec decimals and no zeros at the end.
func trimNum(v float64, prec int) string {
	s := strconv.FormatFloat(v, 'f', prec, 64)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s
}

// share is n / of, or 0 when of is 0.
func share(n, of int64) float64 {
	if of <= 0 {
		return 0
	}
	return float64(n) / float64(of)
}

// perSecond is n events in d, a second.
func perSecond(n int64, d time.Duration) float64 {
	if d <= 0 {
		return 0
	}
	return float64(n) / d.Seconds()
}

// covered is the time that the stored minutes of a range cover: from the start of the first stored minute
// to the end of the newest one, cut to the range. Rates divide by it, so a range that started before the
// dashboard did is not diluted by the minutes with no data.
func covered(from, to, first, last time.Time) time.Duration {
	if first.IsZero() || last.IsZero() {
		return 0
	}
	start, end := first, last.Add(time.Minute)
	if start.Before(from) {
		start = from
	}
	if end.After(to) {
		end = to
	}
	if !end.After(start) {
		return 0
	}
	return end.Sub(start)
}

// fmtSpan writes a length of time for a sentence: "14 minutes", "6 hours", "5 hours 59 minutes".
func fmtSpan(d time.Duration) string {
	m := int(d.Round(time.Minute) / time.Minute)
	plural := func(n int, one string) string {
		if n == 1 {
			return "1 " + one
		}
		return fmt.Sprintf("%d %ss", n, one)
	}
	switch {
	case m < 1:
		return "less than a minute"
	case m < 60:
		return plural(m, "minute")
	case m%60 == 0:
		return plural(m/60, "hour")
	}
	return plural(m/60, "hour") + " " + plural(m%60, "minute")
}

// ---------- percentiles and buckets ----------

// pctView is a percentile for a tile or a cell. The kernel counts calls in buckets, so a percentile is
// never exact: it is found by interpolation inside its bucket ("≈ 37 ms"), or it is above the last
// bucket bound ("> 10 s").
type pctView struct {
	Text string  // "≈ 37 ms", "> 10 s", "–"
	Note string  // the sentence that says how the value was found
	V    float64 // for sorting and for charts, in seconds; the last bound when Over
	OK   bool
	Over bool
}

// pctOf is the q quantile of a histogram (buckets not cumulative, one more than bounds) as text.
func pctOf(buckets []int64, bounds []float64, q float64) pctView {
	v, over, ok := store.Percentile(buckets, bounds, q)
	switch {
	case !ok:
		return pctView{Text: "–", Note: "No calls."}
	case len(bounds) == 0:
		return pctView{Text: "not known", Note: "The kernel sends no latency buckets."}
	case over:
		return pctView{Text: "> " + fmtBound(v), Note: "Above the last bucket bound (" + fmtBound(v) + ").", V: v, OK: true, Over: true}
	}
	lo, hi := 0.0, bounds[len(bounds)-1]
	for i, b := range bounds {
		if v <= b {
			hi = b
			if i > 0 {
				lo = bounds[i-1]
			}
			break
		}
	}
	return pctView{Text: "≈ " + fmtDur(v), Note: "Estimated inside the bucket " + fmtBound(lo) + " to " + fmtBound(hi) + ".", V: v, OK: true}
}

// slowestBucket names the highest bucket that has calls: the honest "slowest" of a range, since the
// kernel keeps no maximum for each minute. rank orders the answers (higher is slower; -1 is no calls).
func slowestBucket(buckets []int64, bounds []float64) (text string, rank int) {
	for i := len(buckets) - 1; i >= 0; i-- {
		if buckets[i] <= 0 {
			continue
		}
		switch {
		case len(bounds) == 0:
			return "not known", -1
		case i >= len(bounds):
			return "over " + fmtBound(bounds[len(bounds)-1]), i
		case i == 0:
			return "up to " + fmtBound(bounds[0]), i
		}
		return fmtBound(bounds[i-1]) + " to " + fmtBound(bounds[i]), i
	}
	return "–", -1
}

// The rule for a high error rate. Server errors (status 500 and up) count; client errors (4xx) do not,
// because a kernel refuses many calls on purpose (401, 403, 429).
const (
	highErrorShare    = 0.05 // 5 % of the calls
	highErrorMinCalls = 20   // fewer calls than this say too little
)

// highErrorRate says whether the server errors of a set of calls need attention: at least 5 % of the
// calls failed with a status of 500 or more, out of at least 20 calls.
func highErrorRate(calls, e5 int64) bool {
	return calls >= highErrorMinCalls && float64(e5) >= highErrorShare*float64(calls)
}

// ---------- the operations table ----------

// barWidth is the width in pixels of the full error bar of a row.
const barWidth = 60

// opLabel is the name of an operation on screen: "shop.buy", or "_unmatched" for the calls to no real operation.
func opLabel(feature, op string) string {
	if feature == unmatchedKey && op == unmatchedKey {
		return unmatchedKey
	}
	return feature + "." + op
}

// metricsRow is one operation in the table.
type metricsRow struct {
	Name, Feature, Op string
	Label             string // opLabel
	Calls             int64
	Rate              float64 // calls a second
	Err, Err4         float64 // the shares of server errors (5xx) and client errors (4xx)
	High              bool    // highErrorRate
	BarW              string  // the width of the error bar, in pixels, for an SVG attribute
	P50, P95, P99     pctView
	Mean              float64 // seconds
	Slowest           string
	SlowestRank       int
	Coarse            bool // kernels with other bucket bounds were added on the bounds they share
	Href              string
	Current           bool // the charts show only this operation
	Codes             map[string]int64
}

// metricsRowOf makes the row of an operation; d is the time that the stored minutes cover.
func metricsRowOf(t store.OpTotal, d time.Duration) metricsRow {
	r := metricsRow{Name: t.Name(), Label: opLabel(t.Feature, t.Op), Feature: t.Feature, Op: t.Op, Calls: t.Calls, Rate: perSecond(t.Calls, d),
		Err: share(t.E5, t.Calls), Err4: share(t.E4, t.Calls), High: highErrorRate(t.Calls, t.E5),
		P50: pctOf(t.Buckets, t.Bounds, 0.5), P95: pctOf(t.Buckets, t.Bounds, 0.95), P99: pctOf(t.Buckets, t.Bounds, 0.99),
		Coarse: t.Coarse, Codes: t.Codes}
	r.BarW = trimNum(math.Min(1, r.Err)*barWidth, 1)
	if t.Calls > 0 {
		r.Mean = t.SumSeconds / float64(t.Calls)
	}
	r.Slowest, r.SlowestRank = slowestBucket(t.Buckets, t.Bounds)
	return r
}

// metricsSort is a column that the table can be sorted by.
type metricsSort struct {
	Key, Label string
	Desc       bool // the first click sorts from high to low
}

var metricsSorts = []metricsSort{{"name", "Operation", false}, {"calls", "Calls", true}, {"errors", "Error rate", true}, {"p95", "p95", true}, {"mean", "Mean", true}}

// parseSort returns the sort key and direction, or calls from high to low.
func parseSort(key, dir string) (string, string) {
	for _, s := range metricsSorts {
		if s.Key == key {
			if dir != "asc" && dir != "desc" {
				dir = "asc"
				if s.Desc {
					dir = "desc"
				}
			}
			return key, dir
		}
	}
	return "calls", "desc"
}

// sortOps sorts the rows in place by a key of metricsSorts. Ties go by name, A to Z. A percentile above the
// last bound is slower than any percentile under it; an operation with no percentile is the fastest.
func sortOps(rows []metricsRow, key, dir string) {
	val := func(r metricsRow) float64 {
		switch key {
		case "calls":
			return float64(r.Calls)
		case "errors":
			return r.Err
		case "p95":
			switch {
			case !r.P95.OK:
				return -1
			case r.P95.Over:
				return r.P95.V + 1e9
			}
			return r.P95.V
		case "mean":
			return r.Mean
		}
		return 0
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if key != "name" {
			if va, vb := val(a), val(b); va != vb {
				if dir == "asc" {
					return va < vb
				}
				return va > vb
			}
			return a.Name < b.Name
		}
		if dir == "desc" {
			return a.Name > b.Name
		}
		return a.Name < b.Name
	})
}

// filterOps keeps the rows of a feature ("" = all) whose name holds q (any case), and that have the
// error code ("" = any).
func filterOps(rows []metricsRow, feature, q, code string) []metricsRow {
	q = strings.ToLower(strings.TrimSpace(q))
	var out []metricsRow
	for _, r := range rows {
		if feature != "" && r.Feature != feature {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(r.Name), q) && !strings.Contains(strings.ToLower(r.Label), q) {
			continue
		}
		if code != "" && r.Codes[code] <= 0 {
			continue
		}
		out = append(out, r)
	}
	return out
}

// ---------- the top error codes ----------

// metricsCodeRow is one "status code" pair of the error codes card.
type metricsCodeRow struct {
	Code         string // "409 insufficient_funds"
	Status, Name string // "409", "insufficient_funds"
	Count        int64
	Share        float64 // of all counted error responses
	Ops          []string
	Href         string // the table with only the operations that have the code
}

// maxCodes is the most codes that the card shows.
const maxCodes = 10

// topCodes adds up the error codes of the operations and returns the n most frequent, most first (ties by
// code), with the names of the operations that have each one, and the sum of all codes.
func topCodes(totals []store.OpTotal, n int) ([]metricsCodeRow, int64) {
	byCode := map[string]*metricsCodeRow{}
	var all int64
	for _, t := range totals {
		for code, c := range t.Codes {
			if c <= 0 {
				continue
			}
			r := byCode[code]
			if r == nil {
				r = &metricsCodeRow{Code: code}
				r.Status, r.Name, _ = strings.Cut(code, " ")
				byCode[code] = r
			}
			r.Count += c
			r.Ops = append(r.Ops, opLabel(t.Feature, t.Op))
			all += c
		}
	}
	out := make([]metricsCodeRow, 0, len(byCode))
	for _, r := range byCode {
		r.Share = share(r.Count, all)
		sort.Strings(r.Ops)
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Code < out[j].Code
	})
	if len(out) > n {
		out = out[:n]
	}
	return out, all
}

// sumTotals adds the operations into one, for the tiles.
func sumTotals(totals []store.OpTotal) store.OpTotal {
	var s store.OpTotal
	for _, t := range totals {
		s.Calls += t.Calls
		s.E4 += t.E4
		s.E5 += t.E5
		s.SumSeconds += t.SumSeconds
		s.Restarted = s.Restarted || t.Restarted
		if s.First.IsZero() || t.First.Before(s.First) {
			s.First = t.First
		}
		if t.Last.After(s.Last) {
			s.Last = t.Last
		}
		var coarse bool
		s.Bounds, s.Buckets, coarse = store.AddBuckets(s.Bounds, s.Buckets, t.Bounds, t.Buckets)
		s.Coarse = s.Coarse || t.Coarse || coarse
	}
	return s
}

// ---------- charts with more than one line ----------

// lineSeries is one line of a chart. A point with Has false is not drawn and breaks the line.
type lineSeries struct {
	Class string // the colour and the dash pattern: p50, p95, p99, c5, c4
	Name  string // the direct label at the end of the line, and the name in the hover text
	V     []float64
	Has   []bool
}

// linesInput is what drawLines needs.
type linesInput struct {
	Label  string    // the accessible name
	X      []float64 // 0 is the start of the range, 1 is now
	Break  []bool    // Break[i]: a gap comes before point i
	Series []lineSeries
	Top    float64
	YLabel [3]string
	XLabel [3]string
	Last   string // the time of the newest point
	Fmt    func(float64) string
	Marks  []chartMark
	Ghost  *ghostLine // a thin grey line behind the others (24 hours ago), or nil
	Shapes bool       // the newest point of each series has its own shape (shapeOf), not a circle
}

// drawLines draws several lines on one scale, in the style of drawChart: the same grid, axes, marks and
// newest points, no area. The lines differ by dash pattern (CSS classes) and each has a direct label at
// its newest point, so colour is never the only key.
func drawLines(c linesInput) template.HTML {
	esc := template.HTMLEscapeString
	y := func(v float64) float64 { return chartBase - math.Min(v, c.Top)/c.Top*(chartBase-chartTop) }
	mid := (chartTop + chartBase) / 2.0
	var b strings.Builder
	fmt.Fprintf(&b, `<svg class="hchart lines" width="100%%" height="%d" role="img" aria-label="%s">`, chartHeight, esc(c.Label))
	fmt.Fprintf(&b, `<svg class="plot" x="0" y="0" width="100%%" height="%d" viewBox="0 0 %d %d" preserveAspectRatio="none" aria-hidden="true">`, chartBase, chartInnerW, chartBase)
	for _, gy := range []float64{chartTop, mid} {
		fmt.Fprintf(&b, `<line class="grid" x1="0" x2="%d" y1="%.1f" y2="%.1f" vector-effect="non-scaling-stroke"/>`, chartInnerW, gy, gy)
	}
	for _, m := range c.Marks {
		fmt.Fprintf(&b, `<line class="mark-line" x1="%.1f" x2="%.1f" y1="%d" y2="%d" vector-effect="non-scaling-stroke"/>`, m.X*chartInnerW, m.X*chartInnerW, chartTop, chartBase)
	}
	type end struct {
		x, y  float64
		class string
		name  string
		v     float64
		ghost bool
		k     int // the index of the series
	}
	var ends []end
	if g := drawGhost(&b, c.Ghost, y); g != nil { // behind the other lines
		ends = append(ends, end{x: g.x, y: g.y, class: "ghost", name: c.Ghost.Name, ghost: true})
	}
	for k, s := range c.Series {
		var line strings.Builder
		flush := func() {
			if pts := strings.TrimSpace(line.String()); pts != "" {
				fmt.Fprintf(&b, `<polyline class="line %s" points="%s" vector-effect="non-scaling-stroke"/>`, esc(s.Class), pts)
			}
			line.Reset()
		}
		last := -1
		for i := range s.V {
			if !s.Has[i] || c.Break[i] {
				flush()
			}
			if !s.Has[i] {
				continue
			}
			fmt.Fprintf(&line, "%.1f,%.1f ", c.X[i]*chartInnerW, y(s.V[i]))
			last = i
		}
		flush()
		if last >= 0 {
			ends = append(ends, end{x: c.X[last], y: y(s.V[last]), class: s.Class, name: s.Name, v: s.V[last], k: k})
		}
	}
	b.WriteString(`</svg>`)
	fmt.Fprintf(&b, `<line class="axis" x1="0" x2="100%%" y1="%d" y2="%d"/>`, chartBase, chartBase)
	fmt.Fprintf(&b, `<text class="ylab" x="0" y="%d">%s</text>`, chartTop-5, esc(c.YLabel[2]))
	fmt.Fprintf(&b, `<text class="ylab" x="0" y="%.0f">%s</text>`, mid-5, esc(c.YLabel[1]))
	fmt.Fprintf(&b, `<text class="ylab" x="0" y="%d">%s</text>`, chartBase-5, esc(c.YLabel[0]))
	for _, m := range c.Marks {
		fmt.Fprintf(&b, `<svg class="mark" x="%.2f%%" y="%d" overflow="visible"><title>%s</title><polygon points="-6,10 6,10 0,0"/></svg>`, m.X*100, chartBase+2, esc(m.Title))
	}
	for _, e := range ends {
		switch {
		case e.ghost: // the grey line has a label and no point
		case c.Shapes:
			fmt.Fprintf(&b, `<svg class="last %s" x="%.2f%%" y="%.1f" overflow="visible"><title>%s: %s at %s UTC</title>%s</svg>`, esc(e.class), e.x*100, e.y, esc(e.name), esc(c.Fmt(e.v)), esc(c.Last), shapeOf(e.k))
		default:
			fmt.Fprintf(&b, `<circle class="last %s" cx="%.2f%%" cy="%.1f" r="4"><title>%s: %s at %s UTC</title></circle>`, esc(e.class), e.x*100, e.y, esc(e.name), esc(c.Fmt(e.v)), esc(c.Last))
		}
	}
	// The direct labels sit above the newest points, left of them, at least 15 px apart.
	labels := make([]end, len(ends))
	copy(labels, ends)
	sort.SliceStable(labels, func(i, j int) bool { return labels[i].y < labels[j].y })
	prev := math.Inf(-1)
	for i := range labels { // from the top down: push a label down when it would touch the one above
		ly := math.Max(math.Max(labels[i].y-8, prev+15), 13)
		labels[i].y, prev = ly, ly
	}
	limit := float64(chartBase - 4)
	for i := len(labels) - 1; i >= 0; i-- { // from the bottom up: keep them above the time axis
		labels[i].y = math.Min(labels[i].y, limit)
		limit = labels[i].y - 15
	}
	for _, l := range labels {
		fmt.Fprintf(&b, `<text class="dlab %s" x="%.2f%%" dx="-10" y="%.1f" text-anchor="end">%s</text>`, esc(l.class), l.x*100, l.y, esc(l.name))
	}
	ty := chartHeight - 6
	fmt.Fprintf(&b, `<text class="xlab" x="0" y="%d">%s</text>`, ty, esc(c.XLabel[0]))
	fmt.Fprintf(&b, `<text class="xlab" x="50%%" y="%d" text-anchor="middle">%s</text>`, ty, esc(c.XLabel[1]))
	fmt.Fprintf(&b, `<text class="xlab" x="100%%" y="%d" text-anchor="end">%s</text>`, ty, esc(c.XLabel[2]))
	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}

// ---------- kernel restarts ----------

// restartRow is a restart of a kernel that the samples show.
type restartRow struct {
	At     time.Time
	Kernel string
	What   string // how the dashboard knows
}

// findRestarts finds the restarts in kernel samples (sorted by kernel and minute): a minute in which
// the dashboard saw a new start in the stream, or in which the uptime went back. Both in the same
// minute give one row. The rows come back by time.
func findRestarts(samples []store.KernelSample) []restartRow {
	var out []restartRow
	for i, x := range samples {
		var why []string
		if x.Restarts > 0 {
			why = append(why, "the stream said hello with a new start time")
		}
		if i > 0 && samples[i-1].Kernel == x.Kernel && x.UptimeSeconds+1 < samples[i-1].UptimeSeconds {
			why = append(why, "the uptime went back from "+fmtUptime(samples[i-1].UptimeSeconds)+" to "+fmtUptime(x.UptimeSeconds))
		}
		if len(why) > 0 {
			out = append(out, restartRow{At: x.Minute, Kernel: x.Kernel, What: strings.Join(why, ", and ")})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

// alertPoints adds up the alerts that fire on the kernels in each minute, then keeps the highest sum of
// each step. ts are the starts of the steps, sorted.
func alertPoints(samples []store.KernelSample, from time.Time, step time.Duration) (ts []time.Time, vals []float64) {
	byMinute := map[time.Time]int{}
	for _, x := range samples {
		byMinute[x.Minute.UTC()] += x.AlertsFiring
	}
	minutes := make([]time.Time, 0, len(byMinute))
	for m := range byMinute {
		minutes = append(minutes, m)
	}
	sort.Slice(minutes, func(i, j int) bool { return minutes[i].Before(minutes[j]) })
	for _, m := range minutes {
		t := m.Truncate(step)
		if t.Before(from.Truncate(step)) {
			t = from.Truncate(step)
		}
		if n := len(ts); n > 0 && ts[n-1].Equal(t) {
			vals[n-1] = math.Max(vals[n-1], float64(byMinute[m]))
			continue
		}
		ts = append(ts, t)
		vals = append(vals, float64(byMinute[m]))
	}
	return ts, vals
}

// ---------- the page ----------

// metricsQuery is the state of the page in its URL, so that a view can be shared.
type metricsQuery struct {
	Range, Kernel, Op string // Kernel: a name or allKernels
	Feature, Q, Code  string // the filters of the table
	Sort, Dir         string
	Compare           string // compareNone, compareYesterday or compareKernels
}

// href is the page with this state.
func (m metricsQuery) href() string {
	v := url.Values{"range": {m.Range}, "kernel": {m.Kernel}}
	for k, x := range map[string]string{"op": m.Op, "feature": m.Feature, "q": m.Q, "code": m.Code, "compare": m.Compare} {
		if x != "" {
			v.Set(k, x)
		}
	}
	if def, ddir := parseSort("", ""); m.Sort != "" && (m.Sort != def || m.Dir != ddir) {
		v.Set("sort", m.Sort)
		v.Set("dir", m.Dir)
	}
	return "/metrics?" + v.Encode()
}

// csvHref is the CSV export of the same scope and filters, without the sort and the comparison.
func (m metricsQuery) csvHref() string {
	v := url.Values{"range": {m.Range}, "kernel": {m.Kernel}}
	for k, x := range map[string]string{"op": m.Op, "feature": m.Feature, "q": m.Q, "code": m.Code} {
		if x != "" {
			v.Set(k, x)
		}
	}
	return "/metrics.csv?" + v.Encode()
}

// with returns the href after a change.
func (m metricsQuery) with(change func(*metricsQuery)) string {
	change(&m)
	return m.href()
}

// metricsTiles are the numbers at the top.
type metricsTiles struct {
	Calls         int64
	Rate          float64
	Err, Err4     float64
	High          bool
	P50, P95, P99 pctView
	Slowest       string
	Coarse        bool

	// The change against the same range 24 hours ago, with compare=yesterday.
	CallsD, ErrD, P50D, P95D, P99D, SlowD deltaView
}

// sortLink is the link in the head of a sortable column.
type sortLink struct {
	Key, Label string
	Href       string
	Current    bool
	Dir        string // of the current column: asc or desc
	Class      string // "num" for a column of numbers
}

// metricsView is everything the metrics page shows.
type metricsView struct {
	Q            metricsQuery
	Range        metricsRange
	Chips        []rangeChip
	Kernel       string // "" = all kernels
	Kernels      []string
	Scope        string // "All kernels", "eu-1"
	Op           string // "shop.buy" when the charts show one operation
	ShowAll      string // the link that drops the operation
	Enabled      bool   // history is on: the poller runs
	HasData      bool
	Newest       time.Time // the newest stored minute of the scope, when the range has none
	Step         string
	Covered      string // the time that the stored minutes cover, for the sentences
	Tiles        metricsTiles
	Charts       []historyChart
	Restarts     []restartRow
	MoreRestarts bool

	Ops       []metricsRow
	OpsAll    int // the operations before the filters
	Features  []string
	SortLinks []sortLink
	ClearHref string // the table with no filters

	Codes    []metricsCodeRow
	CodesAll int64

	CSVHref      string
	CompareChips []rangeChip
	Compare      string // compareNone, compareYesterday or compareKernels
	PrevNote     string // with compare=yesterday: what the data of 24 hours ago covers
	PrevHas      bool   // the same range 24 hours ago has calls

	KernelRows    []kernelRow // with compare=kernels
	KernelCharts  []historyChart
	KernelsHidden int // kernels that the charts leave out (only the busiest 8 are drawn)
}

// maxRestarts is the most restarts that the list under the charts shows.
const maxRestarts = 20

// errNoKernel is the answer for a kernel name that is not in the fleet.
var errNoKernel = fmt.Errorf("no such kernel")

// metricsView reads the stored minutes for the query.
func (s *Server) metricsView(ctx context.Context, q url.Values) (metricsView, error) {
	rng := parseMetricsRange(q.Get("range"))
	v := metricsView{Range: rng, Kernels: s.kernelNames(), Enabled: s.cfg.HistoryOn}
	mq := metricsQuery{Range: rng.Key, Kernel: q.Get("kernel"), Feature: q.Get("feature"), Q: strings.TrimSpace(q.Get("q")), Code: q.Get("code")}
	mq.Sort, mq.Dir = parseSort(q.Get("sort"), q.Get("dir"))
	var err error
	if mq.Compare, err = parseCompare(q.Get("compare"), mq.Kernel); err != nil {
		return v, err
	}
	if mq.Compare == compareKernels {
		mq.Kernel = allKernels
	}
	v.Compare = mq.Compare
	switch {
	case mq.Kernel == allKernels:
	case mq.Kernel == "" && len(v.Kernels) > 0:
		mq.Kernel, v.Kernel = v.Kernels[0], v.Kernels[0]
	case mq.Kernel == "":
		mq.Kernel = allKernels
	case contains(v.Kernels, mq.Kernel):
		v.Kernel = mq.Kernel
	default:
		return v, errNoKernel
	}
	var opFeature, opName string
	if f, o, ok := strings.Cut(q.Get("op"), "."); ok && f != "" && o != "" {
		mq.Op, opFeature, opName = f+"."+o, f, o
	}
	v.Q, v.Op = mq, mq.Op
	v.Scope = "All kernels"
	if v.Kernel != "" {
		v.Scope = v.Kernel
	}
	v.ShowAll = mq.with(func(m *metricsQuery) { m.Op = "" })
	v.CSVHref = mq.csvHref()
	for _, c := range []struct{ key, label string }{{compareNone, "No comparison"}, {compareYesterday, "Compare with 24 hours ago"}, {compareKernels, "Compare kernels"}} {
		v.CompareChips = append(v.CompareChips, rangeChip{Label: c.label, Current: c.key == mq.Compare, Href: mq.with(func(m *metricsQuery) {
			m.Compare = c.key
			if c.key == compareKernels {
				m.Kernel = allKernels
			}
		})})
	}
	v.ClearHref = mq.with(func(m *metricsQuery) { m.Feature, m.Q, m.Code = "", "", "" }) + "#ops"
	for _, r := range metricsRanges {
		v.Chips = append(v.Chips, rangeChip{Label: r.Label, Href: mq.with(func(m *metricsQuery) { m.Range = r.Key }), Current: r.Key == rng.Key})
	}
	for _, so := range metricsSorts {
		l := sortLink{Key: so.Key, Label: so.Label, Current: so.Key == mq.Sort, Dir: mq.Dir}
		switch so.Key {
		case "calls", "mean":
			l.Class = "num"
		case "p95":
			l.Class = "num pcol"
		}
		next := "asc"
		if so.Desc {
			next = "desc"
		}
		if l.Current { // a second click turns the order round
			next = map[string]string{"asc": "desc", "desc": "asc"}[mq.Dir]
		}
		l.Href = mq.with(func(m *metricsQuery) { m.Sort, m.Dir = so.Key, next }) + "#ops"
		v.SortLinks = append(v.SortLinks, l)
	}

	now := s.now()
	from := now.Add(-rng.D)
	step := store.OpStep(rng.D)
	v.Step = metricsStepText(step)

	// The reads run at the same time: the charts, the operations of the scope, the kernel samples, and
	// what the comparison needs.
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var (
		pts, prevPts, kpts []store.OpPoint
		totals, prevTot    []store.OpTotal
		ksamples           []store.KernelSample
	)
	opF := store.OpFilter{Kernel: v.Kernel, Feature: opFeature, Op: opName}
	reads := []func() error{
		func() (err error) { pts, err = s.st.OpSeries(rctx, opF, from, now, step); return },
		func() (err error) {
			totals, err = s.st.OpTotals(rctx, store.OpFilter{Kernel: v.Kernel}, from, now)
			return
		},
		func() (err error) { ksamples, err = s.st.KernelSamples(rctx, v.Kernel, from, now); return },
	}
	switch mq.Compare {
	case compareYesterday:
		reads = append(reads,
			func() (err error) {
				prevPts, err = s.st.OpSeries(rctx, opF, from.Add(-day), now.Add(-day), step)
				return
			},
			func() (err error) { prevTot, err = s.st.OpTotals(rctx, opF, from.Add(-day), now.Add(-day)); return })
	case compareKernels:
		reads = append(reads, func() (err error) { kpts, err = s.st.OpSeriesByKernel(rctx, opF, from, now, step); return })
	}
	errs := make([]error, len(reads))
	var wg sync.WaitGroup
	for i, read := range reads {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = read()
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return v, err
		}
	}

	// The operations table: every operation of the scope, then the filters.
	all := sumTotals(totals)
	span := covered(from, now, all.First, all.Last)
	var rows []metricsRow
	feats := map[string]bool{}
	for _, t := range totals {
		r := metricsRowOf(t, span)
		r.Current = r.Name == mq.Op
		name := r.Name
		r.Href = mq.with(func(m *metricsQuery) { m.Op = name })
		rows = append(rows, r)
		if !feats[t.Feature] {
			feats[t.Feature] = true
			v.Features = append(v.Features, t.Feature)
		}
	}
	if mq.Feature != "" && !feats[mq.Feature] {
		v.Features = append(v.Features, mq.Feature)
	}
	v.OpsAll = len(rows)
	rows = filterOps(rows, mq.Feature, mq.Q, mq.Code)
	sortOps(rows, mq.Sort, mq.Dir)
	v.Ops = rows

	// The tiles and the codes follow the charts: the scope, and the operation when one is chosen.
	scoped := totals
	if mq.Op != "" {
		scoped = nil
		for _, t := range totals {
			if t.Name() == mq.Op {
				scoped = append(scoped, t)
			}
		}
	}
	sum := sumTotals(scoped)
	tspan := covered(from, now, sum.First, sum.Last)
	if mq.Op != "" {
		tspan = span // the rate of one operation over the same time as the table
	}
	v.Covered = fmtSpan(tspan)
	v.Tiles = metricsTiles{Calls: sum.Calls, Rate: perSecond(sum.Calls, tspan), Err: share(sum.E5, sum.Calls), Err4: share(sum.E4, sum.Calls),
		High: highErrorRate(sum.Calls, sum.E5), P50: pctOf(sum.Buckets, sum.Bounds, 0.5), P95: pctOf(sum.Buckets, sum.Bounds, 0.95),
		P99: pctOf(sum.Buckets, sum.Bounds, 0.99), Coarse: sum.Coarse}
	var slowRank int
	v.Tiles.Slowest, slowRank = slowestBucket(sum.Buckets, sum.Bounds)
	if mq.Compare == compareYesterday {
		prev := sumTotals(prevTot)
		pspan := covered(from.Add(-day), now.Add(-day), prev.First, prev.Last)
		v.PrevHas = prev.Calls > 0
		t := &v.Tiles
		t.CallsD = callsDelta(t.Rate, perSecond(prev.Calls, pspan), prev.Calls)
		t.ErrD = errorDelta(t.Err, share(prev.E5, prev.Calls), prev.Calls)
		t.P50D = latencyDelta(t.P50, pctOf(prev.Buckets, prev.Bounds, 0.5))
		t.P95D = latencyDelta(t.P95, pctOf(prev.Buckets, prev.Bounds, 0.95))
		t.P99D = latencyDelta(t.P99, pctOf(prev.Buckets, prev.Bounds, 0.99))
		ptext, prank := slowestBucket(prev.Buckets, prev.Bounds)
		t.SlowD = bucketDelta(slowRank, prank, ptext)
		v.PrevNote = prevNote(prev.Calls, pspan, rng.D)
	}
	v.Codes, v.CodesAll = topCodes(scoped, maxCodes)
	for i := range v.Codes {
		code := v.Codes[i].Code
		v.Codes[i].Href = mq.with(func(m *metricsQuery) { m.Code, m.Feature, m.Q = code, "", "" }) + "#ops"
	}

	restarts := findRestarts(ksamples)
	if len(restarts) > maxRestarts {
		restarts, v.MoreRestarts = restarts[len(restarts)-maxRestarts:], true
	}
	v.Restarts = restarts

	if len(pts) == 0 {
		if t, err := s.st.LatestOpMinute(rctx, v.Kernel); err == nil {
			v.Newest = t
		}
		return v, nil
	}
	v.HasData = true
	var prev []store.OpPoint
	if mq.Compare == compareYesterday {
		prev = shiftPoints(prevPts, day)
	}
	v.Charts = metricsCharts(pts, prev, ksamples, restarts, from, now, step, rng, v.Scope, mq.Op)
	if mq.Compare == compareKernels {
		var by map[string][]store.OpPoint
		v.KernelRows, by = kernelRows(kpts)
		for i := range v.KernelRows {
			name := v.KernelRows[i].Name
			v.KernelRows[i].Href = mq.with(func(m *metricsQuery) { m.Kernel, m.Compare = name, compareNone })
			if !v.KernelRows[i].Charted {
				v.KernelsHidden++
			}
		}
		v.KernelCharts = kernelCharts(v.KernelRows, by, from, now, step, rng, mq.Op, restartMarks(restarts, from, now))
	}
	return v, nil
}

// metricsCharts draws the four charts: latency, calls, errors and alerts.
// prev are the points of 24 hours ago, shifted by 24 hours, for the grey lines; nil for none.
func metricsCharts(pts, prev []store.OpPoint, ksamples []store.KernelSample, restarts []restartRow, from, now time.Time, step time.Duration, rng metricsRange, scope, op string) []historyChart {
	span := now.Sub(from)
	frac := func(t time.Time) float64 { return math.Min(1, math.Max(0, float64(t.Sub(from))/float64(span))) }
	n := len(pts)
	xs := make([]float64, n)
	breaks := make([]bool, n)
	for i, p := range pts {
		xs[i] = frac(p.T.Add(step / 2))
		breaks[i] = i > 0 && p.T.Sub(pts[i-1].T) > step*3/2
	}
	marks := restartMarks(restarts, from, now)
	restartText := ""
	switch len(marks) {
	case 0:
	case 1:
		restartText = " A mark shows 1 kernel restart."
	default:
		restartText = fmt.Sprintf(" Marks show %d kernel restarts.", len(marks))
	}
	where := scope
	if scope == "All kernels" {
		where = "all kernels"
	}
	if op != "" {
		where += ", " + op
	}
	labels := timeLabels(from, now, false)
	lastAt := pts[n-1].T.UTC().Format("15:04")

	// Latency: p50, p95 and p99 of each step, from the summed buckets.
	var lat [3]lineSeries
	hiLat := 0.0
	over := false
	for k, q := range []struct {
		class, name string
		q           float64
	}{{"p50", "p50", 0.5}, {"p95", "p95", 0.95}, {"p99", "p99", 0.99}} {
		lat[k] = lineSeries{Class: q.class, Name: q.name, V: make([]float64, n), Has: make([]bool, n)}
		for i, p := range pts {
			val, o, ok := store.Percentile(p.Buckets, p.Bounds, q.q)
			lat[k].V[i], lat[k].Has[i] = val, ok && len(p.Bounds) > 0
			over = over || (ok && o)
			if lat[k].Has[i] {
				hiLat = math.Max(hiLat, val)
			}
		}
	}
	latGhost := ghostOf(prev, from, now, step, func(p store.OpPoint) (float64, bool) {
		v, _, ok := store.Percentile(p.Buckets, p.Bounds, 0.95)
		return v, ok && len(p.Bounds) > 0
	})
	topLat := niceSeconds(math.Max(hiLat, ghostMax(latGhost)))
	nowP := func(s lineSeries) string {
		for i := n - 1; i >= 0; i-- {
			if s.Has[i] {
				return fmtDur(s.V[i])
			}
		}
		return "–"
	}
	latNote := ""
	if over {
		latNote = " Some values are above the last bucket bound and show at that bound."
	}
	latChart := historyChart{Title: "Latency", Now: "p50 " + nowP(lat[0]) + " · p95 " + nowP(lat[1]) + " · p99 " + nowP(lat[2]), SVG: drawLines(linesInput{
		Label: fmt.Sprintf("Latency, %s, %s: p50 now %s, p95 now %s, p99 now %s, highest p99 %s.%s%s", rng.Long, where, nowP(lat[0]), nowP(lat[1]), nowP(lat[2]), fmtDur(hiLat), latNote, restartText),
		X:     xs, Break: breaks, Series: lat[:], Top: topLat, YLabel: [3]string{"0", fmtBound(topLat / 2), fmtBound(topLat)},
		XLabel: labels, Last: lastAt, Fmt: fmtDur, Marks: marks, Ghost: latGhost,
	})}

	// Calls a second.
	calls := make([]float64, n)
	e5 := lineSeries{Class: "c5", Name: "5xx", V: make([]float64, n), Has: make([]bool, n)}
	e4 := lineSeries{Class: "c4", Name: "4xx", V: make([]float64, n), Has: make([]bool, n)}
	hiCalls, hiErr := 0.0, 0.0
	for i, p := range pts {
		calls[i] = p.Rate()
		e5.V[i], e5.Has[i] = float64(p.E5)/p.SpanSeconds, p.SpanSeconds > 0
		e4.V[i], e4.Has[i] = float64(p.E4)/p.SpanSeconds, p.SpanSeconds > 0
		hiCalls = math.Max(hiCalls, calls[i])
		hiErr = math.Max(hiErr, math.Max(e5.V[i], e4.V[i]))
	}
	callsGhost := ghostOf(prev, from, now, step, func(p store.OpPoint) (float64, bool) { return p.Rate(), p.SpanSeconds > 0 })
	errGhost := ghostOf(prev, from, now, step, func(p store.OpPoint) (float64, bool) { return float64(p.E5) / p.SpanSeconds, p.SpanSeconds > 0 })
	topCalls, topErr := niceMax(math.Max(hiCalls, ghostMax(callsGhost))), niceMax(math.Max(hiErr, ghostMax(errGhost)))
	callsChart := historyChart{Title: "Calls a second", Now: "now " + fmtRate(calls[n-1]), High: fmtRate(hiCalls), SVG: drawChart(chartInput{
		Class: "calls", Title: "Calls a second", X: xs, V: calls, Break: breaks, Top: topCalls,
		YLabel: [3]string{"0", axisNum(topCalls / 2), axisNum(topCalls)}, XLabel: labels, Last: lastAt, Marks: marks, Ghost: callsGhost,
		Label: fmt.Sprintf("Calls a second, %s, %s: now %s, highest %s.%s", rng.Long, where, fmtRate(calls[n-1]), fmtRate(hiCalls), restartText),
	})}
	errChart := historyChart{Title: "Errors a second", Now: "5xx " + fmtRate(e5.V[n-1]) + " · 4xx " + fmtRate(e4.V[n-1]), High: fmtRate(hiErr), SVG: drawLines(linesInput{
		Label: fmt.Sprintf("Errors a second, %s, %s: server errors (5xx) now %s, client errors (4xx) now %s, highest %s.%s", rng.Long, where, fmtRate(e5.V[n-1]), fmtRate(e4.V[n-1]), fmtRate(hiErr), restartText),
		X:     xs, Break: breaks, Series: []lineSeries{e5, e4}, Top: topErr, YLabel: [3]string{"0", axisNum(topErr / 2), axisNum(topErr)},
		XLabel: labels, Last: lastAt, Fmt: fmtRate, Marks: marks, Ghost: errGhost,
	})}

	// Alerts firing, from the kernel samples.
	alertsChart := historyChart{Title: "Alerts firing"}
	ats, avals := alertPoints(ksamples, from, step)
	if len(ats) == 0 {
		alertsChart.Note = "No kernel samples in this range. The dashboard stores one for each kernel and minute while the kernel streams."
	} else {
		ax := make([]float64, len(ats))
		ab := make([]bool, len(ats))
		hi := 0.0
		for i, t := range ats {
			ax[i] = frac(t.Add(step / 2))
			ab[i] = i > 0 && t.Sub(ats[i-1]) > step*3/2
			hi = math.Max(hi, avals[i])
		}
		top := niceMax(math.Max(hi, 2)) // whole alerts: 0, 1, 2 at the least
		cur := fmtCount(avals[len(avals)-1])
		alertsChart.Now, alertsChart.High = "now "+cur, fmtCount(hi)
		alertsChart.SVG = drawChart(chartInput{
			Class: "alerts", Title: "Alerts firing", X: ax, V: avals, Break: ab, Top: top,
			YLabel: [3]string{"0", axisNum(top / 2), axisNum(top)}, XLabel: labels, Last: ats[len(ats)-1].UTC().Format("15:04"), Marks: marks,
			Label: fmt.Sprintf("Alerts firing, %s, %s: now %s, highest %s.%s", rng.Long, strings.TrimSuffix(where, ", "+op), cur, fmtCount(hi), restartText),
		})
	}
	if prev != nil {
		// The accessible names say what the grey lines show.
		for _, c := range []struct {
			ch    *historyChart
			g     *ghostLine
			what  string
			value func(float64) string
		}{{&latChart, latGhost, "p95", fmtDur}, {&callsChart, callsGhost, "calls a second", fmtRate}, {&errChart, errGhost, "server errors a second", fmtRate}} {
			txt := " A grey dashed line shows " + c.what + " 24 hours ago"
			if c.g == nil {
				txt = " There is no data 24 hours ago."
			} else {
				txt += ", highest " + c.value(ghostMax(c.g)) + "."
			}
			c.ch.SVG = withLabelSuffix(c.ch.SVG, txt)
		}
	}
	return []historyChart{latChart, callsChart, errChart, alertsChart}
}

// withLabelSuffix adds text to the end of the aria-label of a chart.
func withLabelSuffix(svg template.HTML, text string) template.HTML {
	s := string(svg)
	i := strings.Index(s, `aria-label="`)
	if i < 0 {
		return svg
	}
	j := strings.Index(s[i+len(`aria-label="`):], `"`)
	if j < 0 {
		return svg
	}
	at := i + len(`aria-label="`) + j
	return template.HTML(s[:at] + template.HTMLEscapeString(text) + s[at:])
}

// restartMarks are the marks of the restarts on the time axis.
func restartMarks(restarts []restartRow, from, now time.Time) []chartMark {
	span := now.Sub(from)
	var marks []chartMark
	for _, r := range restarts {
		x := math.Min(1, math.Max(0, float64(r.At.Add(time.Minute/2).Sub(from))/float64(span)))
		marks = append(marks, chartMark{X: x, Title: r.At.UTC().Format("15:04") + " UTC: " + r.Kernel + " restarted"})
	}
	return marks
}

// prevNote says what the data of the same range 24 hours ago covers, when it does not cover it all.
func prevNote(calls int64, span, d time.Duration) string {
	switch {
	case calls <= 0:
		return "No data 24 hours ago. The tiles and the charts have nothing to compare with."
	case span < d-2*time.Minute:
		return "The data of 24 hours ago covers only " + fmtSpan(span) + " of " + fmtSpan(d) + ". The grey lines have gaps, and the tiles compare with that part only."
	}
	return ""
}

// fmtCount writes a whole number of things.
func fmtCount(v float64) string { return strconv.FormatFloat(math.Round(v), 'f', 0, 64) }

// niceSeconds is the top of a latency scale: niceMax, but at least 1 ms.
func niceSeconds(v float64) float64 { return niceMax(math.Max(v, 0.001)) }

func (s *Server) metricsPage(c *Ctx) {
	v, err := s.metricsView(c.R.Context(), c.R.URL.Query())
	switch {
	case err == errNoKernel:
		c.Error(404, "There is no kernel with this name.")
		return
	case err == errBadCompare:
		c.Error(400, "The page cannot compare this. Use compare=yesterday, or compare=kernels with All kernels.")
		return
	case err != nil:
		s.log.Error("metrics", "err", err)
		c.Error(500, "Could not read the metrics.")
		return
	}
	c.Render("metrics", map[string]any{"Title": "Metrics", "M": v})
}
