package web

import (
	"context"
	"fmt"
	"html/template"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gopcorn/dashboard/internal/fleet"
	"github.com/gopcorn/dashboard/internal/store"
)

// ---------- history: the stored numbers as charts ----------

// historyRange is one of the range chips.
type historyRange struct {
	Key   string // the value of range= in the URL
	Label string // the text of the chip
	Long  string // for sentences: "the last hour"
	D     time.Duration
	Res   int // the stored samples to read, in seconds: 1 or 60; 0 is the live history in memory
}

// historyRanges are the choices, from short to long. The dashboard keeps one sample a second for 1 hour,
// so the ranges up to 1 hour read those, and the longer ranges read the one-minute means.
var historyRanges = []historyRange{
	{"live", "Live", "the last 2 minutes", 2 * time.Minute, 0},
	{"15m", "15 min", "the last 15 minutes", 15 * time.Minute, 1},
	{"1h", "1 hour", "the last hour", time.Hour, 1},
	{"6h", "6 hours", "the last 6 hours", 6 * time.Hour, 60},
	{"24h", "24 hours", "the last 24 hours", 24 * time.Hour, 60},
}

// defaultRange is the range when the URL names none, or names one that no longer exists (7d and 30d did once).
const defaultRange = "1h"

// maxChartPoints is the most points that one chart draws.
const maxChartPoints = 400

// maxChanges is the most changes that the list under the charts shows.
const maxChanges = 20

// skipActions are the audit actions that change nothing in the fleet: signing in and out, and changes
// to one's own password, passkeys and sessions. They get no mark on the charts. The values are LIKE patterns.
var skipActions = []string{"login.%", "logout", "password.%", "passkey.%", "sessions.%"}

// parseRange returns the range with this key, or the default range.
func parseRange(key string) historyRange {
	var def historyRange
	for _, r := range historyRanges {
		if r.Key == key {
			return r
		}
		if r.Key == defaultRange {
			def = r
		}
	}
	return def
}

// stepFor is the time that one point of a chart covers: a whole number of samples (res seconds),
// so that d needs at most maxPoints points.
func stepFor(d time.Duration, res, maxPoints int) time.Duration {
	r := time.Duration(max(res, 1)) * time.Second
	n := int64(math.Ceil(float64(d) / float64(maxPoints) / float64(r)))
	return time.Duration(max(n, 1)) * r
}

// downsample averages the points (sorted by time) in steps of step, counted from from. Each point that
// comes out has the mean time and the mean values of the points in its step. A step with no points gives
// no point, so a gap stays a gap.
func downsample(pts []store.Point, from time.Time, step time.Duration) []store.Point {
	var out []store.Point
	var acc store.Point
	var at time.Duration // the sum of the times, from from
	n, cur := 0, int64(math.MinInt64)
	flush := func() {
		if n == 0 {
			return
		}
		k := float64(n)
		out = append(out, store.Point{T: from.Add(at / time.Duration(n)), Calls: acc.Calls / k, C4: acc.C4 / k, C5: acc.C5 / k, InFlight: acc.InFlight / k})
		acc, at, n = store.Point{}, 0, 0
	}
	for _, p := range pts {
		off := p.T.Sub(from)
		b := int64(off / step)
		if off < 0 && off%step != 0 {
			b-- // floor, also before from
		}
		if b != cur {
			flush()
			cur = b
		}
		acc.Calls += p.Calls
		acc.C4 += p.C4
		acc.C5 += p.C5
		acc.InFlight += p.InFlight
		at += off
		n++
	}
	flush()
	return out
}

// livePoints is the live range from the history in memory: one point a second for the last d. For one kernel
// it is its own history. For all kernels it is the sum of the kernels that send numbers now, aligned at
// their newest point, as on the fleet page (see sumTrend).
func livePoints(states []fleet.State, kernel string, now time.Time, d time.Duration) []store.Point {
	var series [][]fleet.Point
	var longest []fleet.Point
	for _, st := range states {
		if kernel != "" && st.Name != kernel || kernel == "" && st.Stale(now) {
			continue
		}
		var h []fleet.Point
		for _, p := range st.History {
			if !p.T.Before(now.Add(-d)) && !p.T.After(now) {
				h = append(h, p)
			}
		}
		series = append(series, h)
		if len(h) > len(longest) {
			longest = h
		}
	}
	n := int(d / time.Second)
	calls := sumTrend(series, n, func(p fleet.Point) float64 { return p.Rate.Calls })
	c4 := sumTrend(series, n, func(p fleet.Point) float64 { return p.Rate.C4 })
	c5 := sumTrend(series, n, func(p fleet.Point) float64 { return p.Rate.C5 })
	inFlight := sumTrend(series, n, func(p fleet.Point) float64 { return float64(p.InFlight) })
	out := make([]store.Point, len(calls))
	for i := range out {
		out[i] = store.Point{T: longest[len(longest)-len(out)+i].T, Calls: calls[i], C4: c4[i], C5: c5[i], InFlight: inFlight[i]}
	}
	return out
}

// niceMax is the top of the scale: the smallest of 1, 2, 2.5 or 5 times a power of ten that is at least v.
// With no value above 0 the top is 1.
func niceMax(v float64) float64 {
	if !(v > 0) || math.IsInf(v, 0) {
		return 1
	}
	p := math.Pow(10, math.Floor(math.Log10(v)))
	for _, m := range []float64{1, 2, 2.5, 5, 10} {
		if top := m * p; top >= v*(1-1e-9) {
			return top
		}
	}
	return 10 * p
}

// axisNum writes a number of the left axis: at most 3 digits that count, with k for thousands and M for millions.
func axisNum(v float64) string {
	unit := ""
	switch {
	case v >= 1e6:
		v, unit = v/1e6, "M"
	case v >= 1e3:
		v, unit = v/1e3, "k"
	}
	f, _ := strconv.ParseFloat(strconv.FormatFloat(v, 'g', 3, 64), 64)
	return strconv.FormatFloat(f, 'f', -1, 64) + unit
}

// timeLabels are the 3 labels of the time axis, in UTC: the start, the middle and "now".
// The live range shows seconds.
func timeLabels(from, to time.Time, live bool) [3]string {
	layout := "15:04"
	if live {
		layout = "15:04:05"
	}
	mid := from.Add(to.Sub(from) / 2)
	return [3]string{from.UTC().Format(layout) + " UTC", mid.UTC().Format(layout), "now"}
}

// fmtRate writes a value as the tiles do: 2 decimals under 10, 1 under 1000, none above.
func fmtRate(v float64) string {
	switch {
	case v == 0:
		return "0"
	case v < 10:
		return fmt.Sprintf("%.2f", v)
	case v < 1000:
		return fmt.Sprintf("%.1f", v)
	}
	return fmt.Sprintf("%.0f", v)
}

// chartMark is an admin change on the time axis.
type chartMark struct {
	X     float64 // 0 is the start of the range, 1 is now
	Title string  // the hover text
}

// chartInput is what drawChart needs: the points, where they sit on the time axis, and the texts.
type chartInput struct {
	Class  string    // the colour of the series: calls, c5, c4 or inflight
	Label  string    // the accessible name
	Title  string    // the name of the series, for the hover text of the newest point
	X      []float64 // 0 is the start of the range, 1 is now
	V      []float64
	Break  []bool // Break[i]: a gap comes before point i, so the line stops
	Top    float64
	YLabel [3]string // 0, half, top
	XLabel [3]string
	Last   string // the time of the newest point, for its hover text
	Marks  []chartMark
	Ghost  *ghostLine // a thin grey line behind the chart (24 hours ago), or nil
}

// The chart in pixels. The SVG has no viewBox, so a text stays 13px at every width. The line sits in an
// inner SVG that stretches across the width; its strokes do not scale.
const (
	chartTop    = 18  // the line of the top value
	chartBase   = 136 // the line of 0: the time axis
	chartHeight = 172
	chartInnerW = 1000
)

// drawChart draws one chart as inline SVG: a faint grid of 3 lines, the axis labels, the area, the line,
// the newest point and the marks of the changes. Colours come from the class through currentColor.
func drawChart(c chartInput) template.HTML {
	esc := template.HTMLEscapeString
	y := func(v float64) float64 { return chartBase - math.Min(v, c.Top)/c.Top*(chartBase-chartTop) }
	mid := (chartTop + chartBase) / 2.0
	var b strings.Builder
	fmt.Fprintf(&b, `<svg class="hchart %s" width="100%%" height="%d" role="img" aria-label="%s">`, esc(c.Class), chartHeight, esc(c.Label))
	fmt.Fprintf(&b, `<svg class="plot" x="0" y="0" width="100%%" height="%d" viewBox="0 0 %d %d" preserveAspectRatio="none" aria-hidden="true">`, chartBase, chartInnerW, chartBase)
	for _, gy := range []float64{chartTop, mid} {
		fmt.Fprintf(&b, `<line class="grid" x1="0" x2="%d" y1="%.1f" y2="%.1f" vector-effect="non-scaling-stroke"/>`, chartInnerW, gy, gy)
	}
	for _, m := range c.Marks {
		fmt.Fprintf(&b, `<line class="mark-line" x1="%.1f" x2="%.1f" y1="%d" y2="%d" vector-effect="non-scaling-stroke"/>`, m.X*chartInnerW, m.X*chartInnerW, chartTop, chartBase)
	}
	ghostEnd := drawGhost(&b, c.Ghost, y) // behind the area and the line
	// One area and one line for each run of points with no gap.
	start := 0
	for i := 1; i <= len(c.V); i++ {
		if i < len(c.V) && !c.Break[i] {
			continue
		}
		var line strings.Builder
		for j := start; j < i; j++ {
			fmt.Fprintf(&line, "%.1f,%.1f ", c.X[j]*chartInnerW, y(c.V[j]))
		}
		pts := strings.TrimSpace(line.String())
		fmt.Fprintf(&b, `<polygon class="area" points="%.1f,%d %s %.1f,%d"/>`, c.X[start]*chartInnerW, chartBase, pts, c.X[i-1]*chartInnerW, chartBase)
		fmt.Fprintf(&b, `<polyline class="line" points="%s" vector-effect="non-scaling-stroke"/>`, pts)
		start = i
	}
	b.WriteString(`</svg>`)
	fmt.Fprintf(&b, `<line class="axis" x1="0" x2="100%%" y1="%d" y2="%d"/>`, chartBase, chartBase)
	fmt.Fprintf(&b, `<text class="ylab" x="0" y="%d">%s</text>`, chartTop-5, esc(c.YLabel[2]))
	fmt.Fprintf(&b, `<text class="ylab" x="0" y="%.0f">%s</text>`, mid-5, esc(c.YLabel[1]))
	fmt.Fprintf(&b, `<text class="ylab" x="0" y="%d">%s</text>`, chartBase-5, esc(c.YLabel[0]))
	for _, m := range c.Marks {
		fmt.Fprintf(&b, `<svg class="mark" x="%.2f%%" y="%d" overflow="visible"><title>%s</title><polygon points="-6,10 6,10 0,0"/></svg>`, m.X*100, chartBase+2, esc(m.Title))
	}
	curY := math.NaN()
	if n := len(c.V); n > 0 {
		curY = y(c.V[n-1])
		fmt.Fprintf(&b, `<circle class="last" cx="%.2f%%" cy="%.1f" r="4.5"><title>%s: %s at %s UTC</title></circle>`, c.X[n-1]*100, curY, esc(c.Title), fmtRate(c.V[n-1]), esc(c.Last))
	}
	if ghostEnd != nil {
		// The label of the grey line goes above its newest point, or below it when the newest point of
		// the chart is near.
		ly := math.Max(ghostEnd.y-8, 13)
		if !math.IsNaN(curY) && math.Abs(ly-curY) < 14 {
			ly = math.Min(ghostEnd.y+17, chartBase-4)
			if math.Abs(ly-curY) < 14 {
				ly = math.Max(curY-14, 13)
			}
		}
		fmt.Fprintf(&b, `<text class="dlab ghost" x="%.2f%%" dx="-10" y="%.1f" text-anchor="end">%s</text>`, ghostEnd.x*100, ly, esc(c.Ghost.Name))
	}
	ty := chartHeight - 6
	fmt.Fprintf(&b, `<text class="xlab" x="0" y="%d">%s</text>`, ty, esc(c.XLabel[0]))
	fmt.Fprintf(&b, `<text class="xlab" x="50%%" y="%d" text-anchor="middle">%s</text>`, ty, esc(c.XLabel[1]))
	fmt.Fprintf(&b, `<text class="xlab" x="100%%" y="%d" text-anchor="end">%s</text>`, ty, esc(c.XLabel[2]))
	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}

// historyChart is one chart of the card.
type historyChart struct {
	Title     string
	Now, High string
	Note      string // instead of the chart, when the numbers do not exist for this scope
	SVG       template.HTML
	Wide      bool // the chart takes the full width of the card
}

// rangeChip is one link of the range chips.
type rangeChip struct {
	Label   string
	Href    string
	Current bool
}

// historyView is the history card: the history page shows it, and the kernel page can show it too.
type historyView struct {
	Path        string // where the chips and the form go
	KernelFixed bool   // the page is about one kernel: no kernel select
	Range       historyRange
	Chips       []rangeChip
	Kernel      string
	Feature     string
	Kernels     []string
	Features    []string
	Scope       string // "All kernels", "eu-1", "eu-1 / orders"
	HasData     bool
	Charts      []historyChart
	Enabled     bool   // history is on
	Days        int    // how long the dashboard keeps the one-minute means
	Step        string // what one point is, one sentence
	Changes     []store.AuditRow
	MoreChanges bool
	ChangesErr  bool

	// For the overview.
	MoreHref, MoreLink string // a link in the head of the card, "" for none
	NoChangeList       bool   // another card lists the changes: the card shows only their marks
	Notice             string // one sentence above the charts, "" for none

	from, to time.Time   // the range that the charts show
	marks    []chartMark // the changes on the time axis
}

// historyScope is the title of the card.
func historyScope(kernel, feature string) string {
	s := "All kernels"
	if kernel != "" {
		s = kernel
	}
	if feature != "" {
		s += " / " + feature
	}
	return s
}

// stepText says in one sentence what one point of a chart is.
func stepText(r historyRange, step time.Duration) string {
	switch {
	case r.Res == 0:
		return "Each point is one second."
	case step == time.Duration(r.Res)*time.Second && r.Res == 60:
		return "Each point is the mean of one minute."
	case step == time.Second:
		return "Each point is one second."
	case step%time.Minute == 0:
		return fmt.Sprintf("Each point is the mean of %d minutes.", int(step/time.Minute))
	}
	return fmt.Sprintf("Each point is the mean of %d seconds.", int(step/time.Second))
}

// historyView reads the numbers and the changes for the query (range, kernel, feature). path is the page
// that the links go to. fixedKernel, if not "", is the kernel of the page, whatever the query says.
func (s *Server) historyView(ctx context.Context, q url.Values, path, fixedKernel string) (historyView, error) {
	rng := parseRange(q.Get("range"))
	kernel, feature := q.Get("kernel"), q.Get("feature")
	if fixedKernel != "" {
		kernel = fixedKernel
	}
	now := s.now()
	from := now.Add(-rng.D)
	v := historyView{Path: path, KernelFixed: fixedKernel != "", Range: rng, Kernel: kernel, Feature: feature,
		Kernels: s.kernelNames(), Scope: historyScope(kernel, feature), Enabled: s.cfg.HistoryOn, Days: s.cfg.HistoryDays}
	if v.Days == 0 {
		v.Days = 30
	}
	for _, r := range historyRanges {
		qv := url.Values{"range": {r.Key}}
		if kernel != "" && fixedKernel == "" {
			qv.Set("kernel", kernel)
		}
		if feature != "" {
			qv.Set("feature", feature)
		}
		v.Chips = append(v.Chips, rangeChip{Label: r.Label, Href: path + "?" + qv.Encode(), Current: r.Key == rng.Key})
	}
	if kernel != "" && !contains(v.Kernels, kernel) {
		v.Kernels = append(v.Kernels, kernel) // a kernel that is gone may still have samples
	}

	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var err error
	if v.Features, err = s.st.Features(rctx, kernel, now); err != nil {
		s.log.Error("history: features", "err", err)
	}
	if feature != "" && !contains(v.Features, feature) {
		v.Features = append(v.Features, feature)
	}

	// The points: the history in memory for the live range, the stored samples for the others.
	// Memory has no history for each feature, so the live range of one feature reads the stored samples.
	var pts []store.Point
	step := stepFor(rng.D, rng.Res, maxChartPoints)
	switch {
	case rng.Res == 0 && feature == "":
		pts = livePoints(s.fleet.States(), kernel, now, rng.D)
	default:
		res := max(rng.Res, 1)
		raw, err := s.st.Series(rctx, kernel, feature, res, from, now)
		if err != nil {
			return v, err
		}
		pts = downsample(raw, from, step)
	}
	v.Step = stepText(rng, step)

	rows, err := s.st.ListAuditRange(rctx, from, now, skipActions, kernel, maxChanges+1)
	if err != nil {
		s.log.Error("history: changes", "err", err)
		v.ChangesErr = true
	}
	if len(rows) > maxChanges {
		rows, v.MoreChanges = rows[:maxChanges], true
	}
	v.Changes = rows

	v.from, v.to = from, now
	if len(pts) == 0 {
		return v, nil
	}
	v.HasData = true
	span := now.Sub(from)
	frac := func(t time.Time) float64 { return math.Min(1, math.Max(0, float64(t.Sub(from))/float64(span))) }
	xs := make([]float64, len(pts))
	breaks := make([]bool, len(pts))
	for i, p := range pts {
		xs[i] = frac(p.T)
		breaks[i] = i > 0 && p.T.Sub(pts[i-1].T) > step*5/2
	}
	var marks []chartMark
	for _, r := range rows {
		what := r.Actor
		if what == "" {
			what = "someone"
		}
		what += ", " + r.Action
		if r.Target != "" {
			what += " on " + r.Target
		}
		marks = append(marks, chartMark{X: frac(r.At), Title: r.At.UTC().Format("15:04:05") + " UTC: " + what})
	}
	v.marks = marks
	labels := timeLabels(from, now, rng.Res == 0)
	lastAt := pts[len(pts)-1].T.UTC().Format("15:04:05")
	changes := ""
	switch len(marks) {
	case 0:
	case 1:
		changes = " A mark shows 1 admin change."
	default:
		changes = fmt.Sprintf(" Marks show %d admin changes.", len(marks))
	}
	scope := v.Scope // in a sentence
	if kernel == "" {
		scope = "all kernels" + strings.TrimPrefix(scope, "All kernels")
	}
	for _, m := range []struct {
		class, title string
		pick         func(store.Point) float64
	}{
		{"calls", "Calls a second", func(p store.Point) float64 { return p.Calls }},
		{"c5", "Server errors a second (5xx)", func(p store.Point) float64 { return p.C5 }},
		{"c4", "Client errors a second (4xx)", func(p store.Point) float64 { return p.C4 }},
		{"inflight", "Requests in flight", func(p store.Point) float64 { return p.InFlight }},
	} {
		if m.class == "inflight" && feature != "" {
			v.Charts = append(v.Charts, historyChart{Title: m.title, Note: "The kernels count the requests in flight for all features together. Choose All features to see them."})
			continue
		}
		vals := make([]float64, len(pts))
		high := 0.0
		for i, p := range pts {
			vals[i] = m.pick(p)
			high = math.Max(high, vals[i])
		}
		top := niceMax(high)
		cur, hi := fmtRate(vals[len(vals)-1]), fmtRate(high)
		v.Charts = append(v.Charts, historyChart{Title: m.title, Now: cur, High: hi, SVG: drawChart(chartInput{
			Class: m.class, Title: m.title, X: xs, V: vals, Break: breaks, Top: top,
			YLabel: [3]string{"0", axisNum(top / 2), axisNum(top)}, XLabel: labels, Last: lastAt, Marks: marks,
			Label: fmt.Sprintf("%s, %s, %s: now %s, highest %s.%s", m.title, rng.Long, scope, cur, hi, changes),
		})})
	}
	return v, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// historyRedirect sends the old history page to the overview, which has the same charts. The query (range,
// kernel, feature) stays.
func historyRedirect(w http.ResponseWriter, r *http.Request) {
	to := "/"
	if q := r.URL.RawQuery; q != "" {
		to += "?" + q
	}
	http.Redirect(w, r, to, http.StatusMovedPermanently)
}
