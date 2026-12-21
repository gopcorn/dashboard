package web

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gopcorn/dashboard/internal/fleet"
	"github.com/gopcorn/dashboard/internal/store"
)

func TestParseCompare(t *testing.T) {
	for _, tc := range []struct {
		compare, kernel, want string
		bad                   bool
	}{
		{"", "", "", false}, {"", "eu-1", "", false}, {"yesterday", "eu-1", "yesterday", false}, {"yesterday", "all", "yesterday", false},
		{"kernels", "", "kernels", false}, {"kernels", "all", "kernels", false},
		{"kernels", "eu-1", "", true}, {"week", "", "", true}, {"Yesterday", "", "", true}, {"<b>", "all", "", true},
	} {
		got, err := parseCompare(tc.compare, tc.kernel)
		if got != tc.want || (err != nil) != tc.bad {
			t.Errorf("parseCompare(%q, %q) = %q %v", tc.compare, tc.kernel, got, err)
		}
	}
}

// The points of 24 hours ago move by 24 hours, so that they sit at the same time of day; the input stays.
func TestShiftPoints(t *testing.T) {
	m := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	in := []store.OpPoint{{T: m, Calls: 5}, {T: m.Add(time.Minute), Calls: 7}}
	out := shiftPoints(in, day)
	if !out[0].T.Equal(m.Add(day)) || !out[1].T.Equal(m.Add(day+time.Minute)) || out[1].Calls != 7 {
		t.Errorf("shifted = %+v", out)
	}
	if !in[0].T.Equal(m) {
		t.Error("shiftPoints changed its input")
	}
	if len(shiftPoints(nil, day)) != 0 {
		t.Error("no points")
	}
}

// The grey line: the points of 24 hours ago, at the time of day of today; a gap breaks it; points
// outside the range and points with no value are left out; no points give no line.
func TestGhostOf(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 30, 0, time.UTC)
	from := now.Add(-time.Hour)
	at := func(m int) time.Time { return from.Truncate(time.Minute).Add(time.Duration(m) * time.Minute) }
	prev := []store.OpPoint{{T: at(-5), Calls: 1}, {T: at(10), Calls: 60, SpanSeconds: 60}, {T: at(11), Calls: 120, SpanSeconds: 60},
		{T: at(30), Calls: 0, SpanSeconds: 60}, {T: at(40), Calls: 60, SpanSeconds: 60}}
	g := ghostOf(prev, from, now, time.Minute, func(p store.OpPoint) (float64, bool) { return p.Rate(), p.Calls > 0 })
	if g == nil || len(g.X) != 3 || g.Name != "yesterday" || fmt.Sprint(g.V) != "[1 2 1]" || fmt.Sprint(g.Break) != "[false false true]" {
		t.Fatalf("ghost = %+v", g)
	}
	if g.X[0] <= 0 || g.X[2] >= 1 || ghostMax(g) != 2 || ghostMax(nil) != 0 {
		t.Errorf("x %v max %v", g.X, ghostMax(g))
	}
	if ghostOf(nil, from, now, time.Minute, func(store.OpPoint) (float64, bool) { return 1, true }) != nil {
		t.Error("a line with no points")
	}
	// The line sits behind the area and the line of a chart, with a direct label.
	svg := string(drawChart(chartInput{Class: "calls", Title: "Calls a second", X: []float64{0.2, 0.9}, V: []float64{1, 1.5}, Break: []bool{false, false}, Top: 2,
		XLabel: [3]string{"a", "b", "now"}, Ghost: g}))
	gi, ai := strings.Index(svg, `<polyline class="line ghost"`), strings.Index(svg, `<polygon class="area"`)
	if gi < 0 || ai < 0 || gi > ai || strings.Count(svg, `class="line ghost"`) != 2 || !strings.Contains(svg, `<text class="dlab ghost"`) || !strings.Contains(svg, `>yesterday</text>`) {
		t.Errorf("the chart has no grey line behind it\n%s", svg)
	}
	svg = string(drawLines(linesInput{X: []float64{0.5}, Break: []bool{false}, Series: []lineSeries{{Class: "p95", Name: "p95", V: []float64{1}, Has: []bool{true}}},
		Top: 2, Fmt: fmtDur, Ghost: g}))
	if strings.Index(svg, `class="line ghost"`) > strings.Index(svg, `class="line p95"`) || !strings.Contains(svg, `<text class="dlab ghost"`) || strings.Contains(svg, `<circle class="last ghost"`) {
		t.Errorf("lines with a grey line\n%s", svg)
	}
}

func TestDeltas(t *testing.T) {
	p := func(v float64) pctView { return pctView{Text: "≈ " + fmtDur(v), V: v, OK: true} }
	over := pctView{Text: "> 10 s", V: 10, OK: true, Over: true}
	for _, tc := range []struct {
		name      string
		got, want deltaView
	}{
		{"slower", latencyDelta(p(0.062), p(0.045)), deltaView{"↑", "38% slower. 24 hours ago: ≈ 45 ms."}},
		{"faster", latencyDelta(p(0.045), p(0.062)), deltaView{"↓", "27% faster. 24 hours ago: ≈ 62 ms."}},
		{"about the same", latencyDelta(p(0.0462), p(0.045)), deltaView{"→", "About the same. 24 hours ago: ≈ 45 ms."}},
		{"no data then", latencyDelta(p(0.05), pctView{Text: "–"}), deltaView{"", "No data 24 hours ago."}},
		{"no calls now", latencyDelta(pctView{Text: "–"}, p(0.05)), deltaView{"", "No calls now. 24 hours ago: ≈ 50 ms."}},
		{"over now", latencyDelta(over, p(0.05)), deltaView{"↑", "Slower. 24 hours ago: ≈ 50 ms."}},
		{"over then", latencyDelta(p(0.05), over), deltaView{"↓", "Faster. 24 hours ago: > 10 s."}},
		{"over both", latencyDelta(over, over), deltaView{"→", "Above the last bucket bound now and 24 hours ago. The page cannot compare them."}},
		{"more calls", callsDelta(3.6, 3, 1000), deltaView{"↑", "20% more calls. 24 hours ago: 3.00 a second."}},
		{"fewer calls", callsDelta(1.5, 3, 1000), deltaView{"↓", "50% fewer calls. 24 hours ago: 3.00 a second."}},
		{"same calls", callsDelta(3.1, 3, 1000), deltaView{"→", "About the same. 24 hours ago: 3.00 a second."}},
		{"no calls then", callsDelta(3, 0, 0), deltaView{"", "No data 24 hours ago."}},
		{"more errors", errorDelta(0.021, 0.006, 500), deltaView{"↑", "More errors. 24 hours ago: 0.6 %."}},
		{"fewer errors", errorDelta(0.006, 0.021, 500), deltaView{"↓", "Fewer errors. 24 hours ago: 2.1 %."}},
		{"no errors both", errorDelta(0, 0, 500), deltaView{"→", "About the same. 24 hours ago: 0 %."}},
		{"a tiny change", errorDelta(0.0105, 0.01, 500), deltaView{"→", "About the same. 24 hours ago: 1 %."}},
		{"errors, no data then", errorDelta(0.1, 0, 0), deltaView{"", "No data 24 hours ago."}},
		{"slower bucket", bucketDelta(7, 5, "50 ms to 100 ms"), deltaView{"↑", "A slower bucket. 24 hours ago: 50 ms to 100 ms."}},
		{"faster bucket", bucketDelta(5, 7, "250 ms to 500 ms"), deltaView{"↓", "A faster bucket. 24 hours ago: 250 ms to 500 ms."}},
		{"same bucket", bucketDelta(5, 5, "x"), deltaView{"→", "The same bucket 24 hours ago."}},
		{"bucket, no data then", bucketDelta(5, -1, "–"), deltaView{"", "No data 24 hours ago."}},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, tc.got, tc.want)
		}
	}
	for _, tc := range []struct {
		calls int64
		span  time.Duration
		want  string
	}{
		{0, 0, "No data 24 hours ago. The tiles and the charts have nothing to compare with."},
		{500, time.Hour, ""}, {500, 59 * time.Minute, ""},
		{500, 5*time.Hour + 10*time.Minute, "The data of 24 hours ago covers only 5 hours 10 minutes of 6 hours. The grey lines have gaps, and the tiles compare with that part only."},
	} {
		d := time.Hour
		if tc.span > time.Hour {
			d = 6 * time.Hour
		}
		if got := prevNote(tc.calls, tc.span, d); got != tc.want {
			t.Errorf("prevNote(%d, %v) = %q", tc.calls, tc.span, got)
		}
	}
}

// The rule "slower than the others": p95 at least 1.5 times the median p95 of the other kernels, with at
// least 100 calls on both sides.
func TestSlowerThanOthers(t *testing.T) {
	p := func(v float64) pctView { return pctView{V: v, OK: true} }
	for _, tc := range []struct {
		name  string
		p95   []pctView
		calls []int64
		want  string
	}{
		{"one slow kernel", []pctView{p(0.15), p(0.1), p(0.09)}, []int64{500, 500, 500}, "[true false false]"},
		{"just at 1.5 times", []pctView{p(0.15), p(0.1)}, []int64{100, 100}, "[true false]"},
		{"just under", []pctView{p(0.149), p(0.1)}, []int64{100, 100}, "[false false]"},
		{"too few calls", []pctView{p(1), p(0.1)}, []int64{99, 500}, "[false false]"},
		{"the others have too few calls", []pctView{p(1), p(0.1)}, []int64{500, 99}, "[false false]"},
		{"one kernel", []pctView{p(1)}, []int64{500}, "[false]"},
		{"the median of an even count", []pctView{p(0.29), p(0.1), p(0.2), p(0.29)}, []int64{100, 100, 100, 100}, "[false false false false]"}, // others of a 0.29: median 0.2
		{"two slow of four", []pctView{p(0.5), p(0.5), p(0.1), p(0.1)}, []int64{100, 100, 100, 100}, "[true true false false]"},                // others of a 0.5: 0.5, 0.1, 0.1, median 0.1
		{"no percentile", []pctView{{}, p(0.1), p(0.1)}, []int64{500, 500, 500}, "[false false false]"},
		{"above the last bound counts as the bound", []pctView{{V: 10, OK: true, Over: true}, p(1), p(2)}, []int64{500, 500, 500}, "[true false false]"},
	} {
		if got := fmt.Sprint(slowerThanOthers(tc.p95, tc.calls)); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
	if median([]float64{3, 1, 2}) != 2 || median([]float64{4, 1, 2, 3}) != 2.5 {
		t.Error("median")
	}
}

func TestKernelRows(t *testing.T) {
	m := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	var pts []store.OpPoint
	add := func(kernel string, calls int64, bucket int64, e5 int64) {
		for i := 0; i < 3; i++ {
			pts = append(pts, store.OpPoint{Kernel: kernel, T: m.Add(time.Duration(i) * time.Minute), SpanSeconds: 60, Calls: calls, E5: e5, Bounds: testBounds, Buckets: tb(bucket, calls)})
		}
	}
	// Ten kernels: k-slow is slow (marked, but not charted: it is the 9th busiest); k-few has too few calls.
	add("k-slow", 100, 8, 0) // (0.5, 1] s
	for i := 0; i < 8; i++ {
		add(fmt.Sprintf("k%d", i), int64(200+i), 4, 1) // (25, 50] ms
	}
	add("k-few", 10, 12, 0)
	rows, by := kernelRows(pts)
	if len(rows) != 10 || len(by) != 10 {
		t.Fatalf("%d rows", len(rows))
	}
	var order, charted, slow []string
	classes := map[string]string{}
	for _, r := range rows {
		order = append(order, r.Name)
		if r.Charted {
			charted = append(charted, r.Name)
			classes[r.Name] = r.Class
		}
		if r.Slower {
			slow = append(slow, r.Name)
		}
	}
	if fmt.Sprint(order) != "[k7 k6 k5 k4 k3 k2 k1 k0 k-slow k-few]" || len(charted) != 8 || fmt.Sprint(slow) != "[k-slow]" {
		t.Errorf("order %v charted %v slow %v", order, charted, slow)
	}
	// The patterns follow the names, not the order of the calls.
	if classes["k0"] != "k0" || classes["k7"] != "k7" {
		t.Errorf("classes %v", classes)
	}
	r := rows[0]
	if r.Calls != 621 || r.Err != share(3, 621) || r.P95.Text != "≈ 49 ms" {
		t.Errorf("k7 = %+v", r)
	}
	// With only three kernels the slow one is charted and gets the mark.
	pts = nil
	add("a", 300, 4, 0)
	add("b", 300, 4, 0)
	add("slow", 300, 8, 0)
	rows, by = kernelRows(pts)
	if rows[2].Name != "slow" || !rows[2].Slower || rows[0].Slower {
		t.Errorf("rows = %+v", rows)
	}
	charts := kernelCharts(rows, by, m.Add(-57*time.Minute), m.Add(3*time.Minute), time.Minute, parseMetricsRange("1h"), "", nil)
	if len(charts) != 3 {
		t.Fatalf("%d charts", len(charts))
	}
	svg := string(charts[0].SVG)
	for _, want := range []string{`<polyline class="line k0"`, `<polyline class="line k2"`, `<text class="dlab k2"`, `>slow</text>`,
		`<svg class="last k1"`, `<rect x="-4" y="-4" width="8" height="8"/>`, `aria-label="p95 latency of each kernel, the last hour, all kernels: a, b, slow. Highest 975 ms."`} {
		if !strings.Contains(svg, want) {
			t.Errorf("the p95 chart has no %s\n%s", want, svg)
		}
	}
	if charts[1].Title != "Calls a second" || charts[2].Title != "Error rate (5xx)" || kernelCharts(nil, nil, m, m, time.Minute, parseMetricsRange("1h"), "", nil) != nil {
		t.Error("charts")
	}
	if shortName("a-very-long-kernel-name-indeed") != "a-very-long-kernel-…" || shortName("eu-1") != "eu-1" {
		t.Error("shortName")
	}
	if !strings.Contains(shapeOf(4), `class="hollow"`) || strings.Contains(shapeOf(3), "hollow") {
		t.Error("shapeOf")
	}
}

// metricsFleet is a fleet of kernels that the tests name; no kernel is reachable.
func metricsFleet(t *testing.T, names ...string) *fleet.Fleet {
	t.Helper()
	fl := fleet.NewFleet(nil)
	for _, name := range names {
		n, err := fleet.New(fleet.Options{Name: name, URL: "http://127.0.0.1:1", Insecure: true})
		if err != nil {
			t.Fatal(err)
		}
		fl.Add(n)
	}
	return fl
}

// cleanOps empties the tables of the stored minutes now and after the test.
func cleanOps(t *testing.T, st *store.Store) {
	t.Helper()
	clean := func() {
		for _, tbl := range []string{"op_samples", "kernel_samples"} {
			if _, err := st.Exec(context.Background(), "DELETE FROM "+tbl); err != nil {
				t.Fatal(err)
			}
		}
	}
	clean()
	t.Cleanup(clean)
}

// The comparisons on the page, from samples in the database: today and 24 hours ago on ck1, a slow ck2.
func TestMetricsCompare(t *testing.T) {
	fl := metricsFleet(t, "ck1", "ck2", "ck3")
	ts, st := testServerWith(t, fl)
	cleanOps(t, st)
	ctx := context.Background()
	c, _ := signIn(t, ts, st, "vic", RoleViewer)

	now := time.Now().UTC().Truncate(time.Minute)
	var in []store.OpSample
	for i := 0; i < 90; i++ {
		m := now.Add(-time.Duration(i) * time.Minute)
		// Today: 120 calls a minute in (25, 50] ms, 6 server errors. 24 hours ago: 60 calls in (10, 25] ms, 1 error.
		in = append(in,
			store.OpSample{Kernel: "ck1", Feature: "shop", Op: "buy", Minute: m, SpanSeconds: 60, Calls: 120, E5: 6, SumSeconds: 4, Bounds: testBounds, Buckets: tb(4, 120)},
			store.OpSample{Kernel: "ck1", Feature: "shop", Op: "buy", Minute: m.Add(-day), SpanSeconds: 60, Calls: 60, E5: 1, SumSeconds: 1, Bounds: testBounds, Buckets: tb(3, 60)},
			// ck2 is slow: (100, 250] ms. ck3 is like ck1.
			store.OpSample{Kernel: "ck2", Feature: "shop", Op: "buy", Minute: m, SpanSeconds: 60, Calls: 50, SumSeconds: 8, Bounds: testBounds, Buckets: tb(6, 50)},
			store.OpSample{Kernel: "ck3", Feature: "shop", Op: "buy", Minute: m, SpanSeconds: 60, Calls: 40, SumSeconds: 1.5, Bounds: testBounds, Buckets: tb(4, 40)},
		)
	}
	if err := st.AddOpSamples(ctx, in); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		query string
		want  []string
		not   []string
	}{
		// No comparison: three chips, the first current; no deltas, no grey line.
		{"kernel=ck1", []string{`<nav class="chips compare-chips" aria-label="Compare">`, `<a class="chip" href="/metrics?kernel=ck1&amp;range=1h" aria-current="true">No comparison</a>`,
			`<a class="chip" href="/metrics?compare=yesterday&amp;kernel=ck1&amp;range=1h">Compare with 24 hours ago</a>`,
			`<a class="chip" href="/metrics?compare=kernels&amp;kernel=all&amp;range=1h">Compare kernels</a>`,
			`<a class="btn" href="/metrics.csv?kernel=ck1&amp;range=1h" download>`, `Download CSV</a>`},
			[]string{`class="sub delta"`, `class="line ghost"`}},
		// 24 hours ago: the tiles say the change in words, the charts have grey lines with a direct label.
		{"kernel=ck1&compare=yesterday", []string{`<a class="chip" href="/metrics?compare=yesterday&amp;kernel=ck1&amp;range=1h" aria-current="true">Compare with 24 hours ago</a>`,
			`<span class="delta-arrow" aria-hidden="true">↑</span> 100% more calls. 24 hours ago: 1.0`,
			`<span class="delta-arrow" aria-hidden="true">↑</span> More errors. 24 hours ago: 1.7 %.`,
			`101% slower. 24 hours ago: ≈ 24`, `A slower bucket. 24 hours ago: 10 ms to 25 ms.`,
			`<polyline class="line ghost"`, `<text class="dlab ghost"`, `>yesterday</text>`, `A grey dashed line shows p95 24 hours ago, highest`,
			`yesterday, a thin grey dashed line`, `<input type="hidden" name="compare" value="yesterday">`,
			`href="/metrics?compare=yesterday&amp;kernel=ck1&amp;range=6h"`, // the range chips keep the comparison
			`The comparison reads the same range 24 hours earlier`}, nil},
		// ck2 has nothing 24 hours ago: no fake zeros.
		{"kernel=ck2&compare=yesterday", []string{`No data 24 hours ago.`, `No data 24 hours ago. The tiles and the charts have nothing to compare with.`, `There is no data 24 hours ago.`},
			[]string{`class="line ghost"`, `more calls`}},
		// 6 hours: 24 hours ago covers only 90 minutes of the range.
		{"kernel=ck1&compare=yesterday&range=6h", []string{`The data of 24 hours ago covers only 1 hour `, ` of 6 hours. The grey lines have gaps`, `<polyline class="line ghost"`}, nil},
		// The kernels side by side.
		{"compare=kernels", []string{`<h2 id="kcompare-title">Kernels side by side</h2>`, `<h2 id="metrics-title">All kernels</h2>`,
			`<polyline class="line k0"`, `<polyline class="line k1"`, `<polyline class="line k2"`, `<text class="dlab k1"`,
			`<td><a class="mono" href="/metrics?kernel=ck2&amp;range=1h">ck2</a></td>`, `<span class="pill warn">slower than the others</span>`,
			`its p95 is at least 1.5 times the median p95 of the other kernels that have at least 100 calls`,
			`<span class="mono">ck3</span>`, `<b>p95 latency</b>`, `<b>Error rate (5xx)</b>`},
			[]string{`The charts show the 8 busiest kernels`, `<b>Latency</b>`}},
		{"compare=kernels&kernel=all&op=shop.buy&range=15m", []string{`aria-label="p95 latency of each kernel, the last 15 minutes, all kernels, shop.buy: ck1, ck2, ck3.`}, nil},
	} {
		res, page := get(c, ts.URL, "/metrics?"+tc.query)
		if res.StatusCode != 200 {
			t.Errorf("%s: %d", tc.query, res.StatusCode)
			continue
		}
		for _, want := range tc.want {
			if !strings.Contains(page, want) {
				t.Errorf("%s: the page has no %s", tc.query, want)
			}
		}
		for _, not := range tc.not {
			if strings.Contains(page, not) {
				t.Errorf("%s: the page has %s", tc.query, not)
			}
		}
		if strings.Contains(page, " style=") || strings.Contains(page, "<script>") {
			t.Errorf("%s: a style attribute or an inline script", tc.query)
		}
	}
	// The slower mark sits on ck2 only.
	_, page := get(c, ts.URL, "/metrics?compare=kernels")
	if strings.Count(page, "slower than the others</span>") != 1 || strings.Index(page, ">ck2</a>") > strings.Index(page, "slower than the others</span>") {
		t.Error("the mark is not on ck2 alone")
	}
	for q, want := range map[string]int{"compare=week": 400, "compare=kernels&kernel=ck1": 400, "compare=yesterday&kernel=nope": 404} {
		if res, _ := get(c, ts.URL, "/metrics?"+q); res.StatusCode != want {
			t.Errorf("%s: %d, want %d", q, res.StatusCode, want)
		}
	}
}
