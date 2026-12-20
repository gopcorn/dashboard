package web

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/gopcorn/dashboard/internal/store"
)

// ---------- compare: the same range 24 hours ago, or the kernels side by side ----------

// The values of compare= on the metrics page.
const (
	compareNone      = ""
	compareYesterday = "yesterday"
	compareKernels   = "kernels"
)

// day is the shift of the "24 hours ago" comparison.
const day = 24 * time.Hour

// errBadCompare is the answer for a compare= value that the page does not know, or for compare=kernels
// with one kernel.
var errBadCompare = fmt.Errorf("bad compare")

// parseCompare checks compare= against kernel= ("" = no kernel= in the URL). Kernels are compared only
// for all kernels.
func parseCompare(compare, kernel string) (string, error) {
	switch compare {
	case compareNone, compareYesterday:
		return compare, nil
	case compareKernels:
		if kernel == "" || kernel == allKernels {
			return compare, nil
		}
	}
	return "", errBadCompare
}

// shiftPoints returns a copy of the points with each time moved by d: the points of 24 hours ago, moved
// by 24 hours, sit at the same time of day as the points of today.
func shiftPoints(pts []store.OpPoint, d time.Duration) []store.OpPoint {
	out := make([]store.OpPoint, len(pts))
	for i, p := range pts {
		p.T = p.T.Add(d)
		out[i] = p
	}
	return out
}

// ghostLine is a thin grey dashed line behind a chart: the same value 24 hours ago. It has a direct
// label, so the pattern and the word tell it apart, not the colour.
type ghostLine struct {
	Name  string    // the direct label: "yesterday"
	X, V  []float64 // X: 0 is the start of the range, 1 is now
	Break []bool    // Break[i]: a gap comes before point i
}

// ghostOf makes the grey line of the points of 24 hours ago, already shifted by 24 hours, with the
// value pick. It returns nil when there are no points.
func ghostOf(prev []store.OpPoint, from, now time.Time, step time.Duration, pick func(store.OpPoint) (float64, bool)) *ghostLine {
	span := now.Sub(from)
	g := &ghostLine{Name: "yesterday"}
	var lastT time.Time
	for _, p := range prev {
		v, ok := pick(p)
		if !ok {
			continue
		}
		x := float64(p.T.Add(step/2).Sub(from)) / float64(span)
		if x < 0 || x > 1 {
			continue
		}
		g.Break = append(g.Break, len(g.X) > 0 && p.T.Sub(lastT) > step*3/2)
		g.X, g.V, lastT = append(g.X, x), append(g.V, v), p.T
	}
	if len(g.X) == 0 {
		return nil
	}
	return g
}

// ghostEnd is where the grey line ends, for its label.
type ghostEnd struct{ x, y float64 }

// drawGhost writes the grey line inside the plot of a chart, and returns its newest point (nil when
// there is no line). y maps a value to the plot.
func drawGhost(b *strings.Builder, g *ghostLine, y func(float64) float64) *ghostEnd {
	if g == nil || len(g.X) == 0 {
		return nil
	}
	var line strings.Builder
	flush := func() {
		if pts := strings.TrimSpace(line.String()); pts != "" {
			fmt.Fprintf(b, `<polyline class="line ghost" points="%s" vector-effect="non-scaling-stroke"/>`, pts)
		}
		line.Reset()
	}
	for i := range g.X {
		if g.Break[i] {
			flush()
		}
		fmt.Fprintf(&line, "%.1f,%.1f ", g.X[i]*chartInnerW, y(g.V[i]))
	}
	flush()
	n := len(g.X) - 1
	return &ghostEnd{x: g.X[n], y: y(g.V[n])}
}

// ghostMax is the highest value of a grey line, for the scale; 0 for none.
func ghostMax(g *ghostLine) float64 {
	hi := 0.0
	if g != nil {
		for _, v := range g.V {
			hi = math.Max(hi, v)
		}
	}
	return hi
}

// ---------- the change against 24 hours ago, as text ----------

// deltaView is the change of a tile against 24 hours ago: an arrow and a sentence. The words carry the
// meaning; the arrow only helps the eye. Text "" means there is nothing to compare.
type deltaView struct {
	Arrow string // ↑, ↓ or →; "" when there is no data 24 hours ago
	Text  string
}

// noPrev is the delta when the same range 24 hours ago has no calls. It never shows a fake zero.
var noPrev = deltaView{Text: "No data 24 hours ago."}

// sameShare is the relative change under which two values count as about the same.
const sameShare = 0.05

// relChange is (cur - prev) / prev as a whole percent: "38%".
func relChange(cur, prev float64) string {
	return fmt.Sprintf("%.0f%%", math.Abs(cur-prev)/prev*100)
}

// latencyDelta compares a percentile with the same percentile 24 hours ago. A value above the last
// bucket bound is only "more than": two such values cannot be compared.
func latencyDelta(cur, prev pctView) deltaView {
	switch {
	case !prev.OK:
		return noPrev
	case !cur.OK:
		return deltaView{Text: "No calls now. 24 hours ago: " + prev.Text + "."}
	case cur.Over && prev.Over:
		return deltaView{Arrow: "→", Text: "Above the last bucket bound now and 24 hours ago. The page cannot compare them."}
	case cur.Over:
		return deltaView{Arrow: "↑", Text: "Slower. 24 hours ago: " + prev.Text + "."}
	case prev.Over:
		return deltaView{Arrow: "↓", Text: "Faster. 24 hours ago: " + prev.Text + "."}
	case prev.V <= 0 || math.Abs(cur.V-prev.V) < sameShare*prev.V:
		return deltaView{Arrow: "→", Text: "About the same. 24 hours ago: " + prev.Text + "."}
	case cur.V > prev.V:
		return deltaView{Arrow: "↑", Text: relChange(cur.V, prev.V) + " slower. 24 hours ago: " + prev.Text + "."}
	}
	return deltaView{Arrow: "↓", Text: relChange(cur.V, prev.V) + " faster. 24 hours ago: " + prev.Text + "."}
}

// callsDelta compares the calls a second with 24 hours ago. prevCalls 0 means no data then.
func callsDelta(cur, prev float64, prevCalls int64) deltaView {
	switch {
	case prevCalls <= 0 || prev <= 0:
		return noPrev
	case math.Abs(cur-prev) < sameShare*prev:
		return deltaView{Arrow: "→", Text: "About the same. 24 hours ago: " + fmtRate(prev) + " a second."}
	case cur > prev:
		return deltaView{Arrow: "↑", Text: relChange(cur, prev) + " more calls. 24 hours ago: " + fmtRate(prev) + " a second."}
	}
	return deltaView{Arrow: "↓", Text: relChange(cur, prev) + " fewer calls. 24 hours ago: " + fmtRate(prev) + " a second."}
}

// errorDelta compares the share of server errors with 24 hours ago. A change of less than 0.1
// percentage point, or of less than 5 % of the old share, is about the same.
func errorDelta(cur, prev float64, prevCalls int64) deltaView {
	switch {
	case prevCalls <= 0:
		return noPrev
	case math.Abs(cur-prev) < math.Max(0.001, sameShare*prev):
		return deltaView{Arrow: "→", Text: "About the same. 24 hours ago: " + fmtShare(prev) + "."}
	case cur > prev:
		return deltaView{Arrow: "↑", Text: "More errors. 24 hours ago: " + fmtShare(prev) + "."}
	}
	return deltaView{Arrow: "↓", Text: "Fewer errors. 24 hours ago: " + fmtShare(prev) + "."}
}

// bucketDelta compares the slowest bucket reached with 24 hours ago, by the rank of slowestBucket.
func bucketDelta(curRank, prevRank int, prevText string) deltaView {
	switch {
	case prevRank < 0:
		return noPrev
	case curRank == prevRank:
		return deltaView{Arrow: "→", Text: "The same bucket 24 hours ago."}
	case curRank > prevRank:
		return deltaView{Arrow: "↑", Text: "A slower bucket. 24 hours ago: " + prevText + "."}
	}
	return deltaView{Arrow: "↓", Text: "A faster bucket. 24 hours ago: " + prevText + "."}
}

// ---------- the kernels side by side ----------

// maxCompareKernels is the most kernels that the comparison charts draw.
const maxCompareKernels = 8

// The rule for the mark "slower than the others".
const (
	slowerFactor   = 1.5 // the p95 is at least 1.5 times the median p95 of the other kernels
	slowerMinCalls = 100 // a kernel with fewer calls than this in the range says too little
)

// kernelRow is one kernel of the comparison table.
type kernelRow struct {
	Name          string
	Calls         int64
	Err           float64 // the share of server errors (5xx)
	P50, P95, P99 pctView
	Slower        bool // slowerThanOthers
	Charted       bool // one of the busiest kernels, which the charts draw
	Class         string
	Href          string
}

// median is the median of the values (not empty).
func median(v []float64) float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// slowerThanOthers marks the kernels whose p95 is at least 1.5 times the median p95 of the other
// kernels. Only kernels with at least 100 calls count, on both sides; a kernel with no other kernel to
// compare with gets no mark. A p95 above the last bucket bound counts as that bound, which is the least
// it can be.
func slowerThanOthers(p95 []pctView, calls []int64) []bool {
	out := make([]bool, len(p95))
	for i := range p95 {
		if calls[i] < slowerMinCalls || !p95[i].OK {
			continue
		}
		var others []float64
		for j := range p95 {
			if j != i && calls[j] >= slowerMinCalls && p95[j].OK {
				others = append(others, p95[j].V)
			}
		}
		if len(others) == 0 {
			continue
		}
		if m := median(others); m > 0 && p95[i].V >= slowerFactor*m*(1-1e-9) { // 1e-9: 0.15 is 1.5 times 0.1
			out[i] = true
		}
	}
	return out
}

// kernelRows splits the points of OpSeriesByKernel by kernel and makes one row for each, with the
// percentiles from the summed buckets of that kernel. The rows come by calls, most first (ties by
// name); the busiest maxCompareKernels are Charted.
func kernelRows(pts []store.OpPoint) ([]kernelRow, map[string][]store.OpPoint) {
	by := map[string][]store.OpPoint{}
	var names []string
	for _, p := range pts {
		if _, ok := by[p.Kernel]; !ok {
			names = append(names, p.Kernel)
		}
		by[p.Kernel] = append(by[p.Kernel], p)
	}
	rows := make([]kernelRow, 0, len(names))
	for _, n := range names {
		t := store.SumPoints(by[n])
		rows = append(rows, kernelRow{Name: n, Calls: t.Calls, Err: share(t.E5, t.Calls),
			P50: pctOf(t.Buckets, t.Bounds, 0.5), P95: pctOf(t.Buckets, t.Bounds, 0.95), P99: pctOf(t.Buckets, t.Bounds, 0.99)})
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Calls != rows[j].Calls {
			return rows[i].Calls > rows[j].Calls
		}
		return rows[i].Name < rows[j].Name
	})
	p95 := make([]pctView, len(rows))
	calls := make([]int64, len(rows))
	for i, r := range rows {
		p95[i], calls[i] = r.P95, r.Calls
	}
	for i, slow := range slowerThanOthers(p95, calls) {
		rows[i].Slower = slow
	}
	// The charted kernels get their pattern by name, so that a kernel keeps its pattern when the
	// order of the calls changes.
	var charted []string
	for i := range rows {
		if i < maxCompareKernels {
			rows[i].Charted = true
			charted = append(charted, rows[i].Name)
		}
	}
	sort.Strings(charted)
	for i := range rows {
		for k, n := range charted {
			if n == rows[i].Name {
				rows[i].Class = fmt.Sprintf("k%d", k)
			}
		}
	}
	return rows, by
}

// shapeOf is the shape of the newest point of series k, centred on 0,0: a circle, a square, a triangle
// or a diamond, filled for the first four series and hollow for the next four.
func shapeOf(k int) string {
	shapes := []string{`<circle r="4.5"/>`, `<rect x="-4" y="-4" width="8" height="8"/>`, `<polygon points="0,-5.5 5,4 -5,4"/>`, `<polygon points="0,-5.5 5.5,0 0,5.5 -5.5,0"/>`}
	s := shapes[k%len(shapes)]
	if k%(2*len(shapes)) >= len(shapes) {
		s = strings.Replace(s, "/>", ` class="hollow"/>`, 1)
	}
	return s
}

// shortName cuts a kernel name for a direct label; the table and the hover text keep the whole name.
func shortName(s string) string {
	r := []rune(s)
	if len(r) <= 20 {
		return s
	}
	return string(r[:19]) + "…"
}

// kernelCharts draws the comparison: p95, calls a second and the error rate, one line for each charted
// kernel. The lines share one time axis: a kernel with no calls in a step has no point there.
func kernelCharts(rows []kernelRow, by map[string][]store.OpPoint, from, now time.Time, step time.Duration, rng metricsRange, op string, marks []chartMark) []historyChart {
	var charted []kernelRow
	for _, r := range rows {
		if r.Charted {
			charted = append(charted, r)
		}
	}
	sort.Slice(charted, func(i, j int) bool { return charted[i].Class < charted[j].Class })
	// The steps of all charted kernels, sorted.
	seen := map[time.Time]bool{}
	var ts []time.Time
	for _, r := range charted {
		for _, p := range by[r.Name] {
			if !seen[p.T] {
				seen[p.T] = true
				ts = append(ts, p.T)
			}
		}
	}
	if len(ts) == 0 {
		return nil
	}
	sort.Slice(ts, func(i, j int) bool { return ts[i].Before(ts[j]) })
	idx := make(map[time.Time]int, len(ts))
	span := now.Sub(from)
	xs := make([]float64, len(ts))
	breaks := make([]bool, len(ts))
	for i, t := range ts {
		idx[t] = i
		xs[i] = math.Min(1, math.Max(0, float64(t.Add(step/2).Sub(from))/float64(span)))
		breaks[i] = i > 0 && t.Sub(ts[i-1]) > step*3/2
	}
	series := func(pick func(store.OpPoint) (float64, bool)) ([]lineSeries, float64) {
		var out []lineSeries
		hi := 0.0
		for _, r := range charted {
			s := lineSeries{Class: r.Class, Name: shortName(r.Name), V: make([]float64, len(ts)), Has: make([]bool, len(ts))}
			for _, p := range by[r.Name] {
				i := idx[p.T]
				s.V[i], s.Has[i] = pick(p)
				if s.Has[i] {
					hi = math.Max(hi, s.V[i])
				}
			}
			out = append(out, s)
		}
		return out, hi
	}
	where := "all kernels"
	if op != "" {
		where += ", " + op
	}
	labels := timeLabels(from, now, false)
	lastAt := ts[len(ts)-1].UTC().Format("15:04")
	names := make([]string, len(charted))
	for i, r := range charted {
		names[i] = r.Name
	}
	who := strings.Join(names, ", ")

	p95, hiLat := series(func(p store.OpPoint) (float64, bool) {
		v, _, ok := store.Percentile(p.Buckets, p.Bounds, 0.95)
		return v, ok && len(p.Bounds) > 0
	})
	topLat := niceSeconds(hiLat)
	calls, hiCalls := series(func(p store.OpPoint) (float64, bool) { return p.Rate(), p.SpanSeconds > 0 })
	topCalls := niceMax(hiCalls)
	errs, hiErr := series(func(p store.OpPoint) (float64, bool) { return share(p.E5, p.Calls), p.Calls > 0 })
	topErr := math.Min(1, niceMax(math.Max(hiErr, 0.01)))
	return []historyChart{
		{Title: "p95 latency", High: fmtDur(hiLat), SVG: drawLines(linesInput{
			Label: fmt.Sprintf("p95 latency of each kernel, %s, %s: %s. Highest %s.", rng.Long, where, who, fmtDur(hiLat)),
			X:     xs, Break: breaks, Series: p95, Top: topLat, YLabel: [3]string{"0", fmtBound(topLat / 2), fmtBound(topLat)},
			XLabel: labels, Last: lastAt, Fmt: fmtDur, Marks: marks, Shapes: true,
		})},
		{Title: "Calls a second", High: fmtRate(hiCalls), SVG: drawLines(linesInput{
			Label: fmt.Sprintf("Calls a second of each kernel, %s, %s: %s. Highest %s.", rng.Long, where, who, fmtRate(hiCalls)),
			X:     xs, Break: breaks, Series: calls, Top: topCalls, YLabel: [3]string{"0", axisNum(topCalls / 2), axisNum(topCalls)},
			XLabel: labels, Last: lastAt, Fmt: fmtRate, Marks: marks, Shapes: true,
		})},
		{Title: "Error rate (5xx)", High: fmtShare(hiErr), SVG: drawLines(linesInput{
			Label: fmt.Sprintf("Share of server errors of each kernel, %s, %s: %s. Highest %s.", rng.Long, where, who, fmtShare(hiErr)),
			X:     xs, Break: breaks, Series: errs, Top: topErr, YLabel: [3]string{"0", fmtShare(topErr / 2), fmtShare(topErr)},
			XLabel: labels, Last: lastAt, Fmt: fmtShare, Marks: marks, Shapes: true,
		})},
	}
}
