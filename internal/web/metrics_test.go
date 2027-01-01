package web

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gopcorn/dashboard/internal/auth"
	"github.com/gopcorn/dashboard/internal/fleet"
	"github.com/gopcorn/dashboard/internal/store"
)

var testBounds = []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

// tb is a histogram on testBounds with n calls in the bucket i, for each pair (i, n).
func tb(pairs ...int64) []int64 {
	out := make([]int64, len(testBounds)+1)
	for i := 0; i+1 < len(pairs); i += 2 {
		out[pairs[i]] += pairs[i+1]
	}
	return out
}

func TestParseMetricsRange(t *testing.T) {
	for in, want := range map[string]string{"15m": "15m", "1h": "1h", "6h": "6h", "24h": "24h", "": "1h", "live": "1h", "7d": "1h", "6H": "1h", "<b>": "1h"} {
		if got := parseMetricsRange(in).Key; got != want {
			t.Errorf("parseMetricsRange(%q) = %q, want %q", in, got, want)
		}
	}
}

// Each range has a step of the store: one minute up to 6 hours, five minutes at 24 hours, and at most 400 points.
func TestMetricsStep(t *testing.T) {
	want := map[string]time.Duration{"15m": time.Minute, "1h": time.Minute, "6h": time.Minute, "24h": 5 * time.Minute}
	for _, r := range metricsRanges {
		step := store.OpStep(r.D)
		if step != want[r.Key] || int(r.D/step) > maxChartPoints {
			t.Errorf("%s: step %v, %d points", r.Key, step, int(r.D/step))
		}
	}
	if metricsStepText(time.Minute) != "Each point is one minute." || metricsStepText(5*time.Minute) != "Each point adds up 5 minutes." {
		t.Error("step text")
	}
}

func TestMetricsNumbers(t *testing.T) {
	// The texts of times and shares come from fmtDur, fmtBound and fmtShare (operations.go, tested there).
	// A bucket bound stays exact: the metrics page names bounds and the ticks of its axes with fmtBound.
	for in, want := range map[float64]string{0.0005: "0.5 ms", 0.0025: "2.5 ms", 0.125: "125 ms", 0.25: "250 ms", 1.25: "1.25 s", 2.5: "2.5 s", 10: "10 s"} {
		if got := fmtBound(in); got != want {
			t.Errorf("fmtBound(%v) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[time.Duration]string{20 * time.Second: "less than a minute", time.Minute: "1 minute", 14 * time.Minute: "14 minutes", time.Hour: "1 hour", 6 * time.Hour: "6 hours", 5*time.Hour + 59*time.Minute: "5 hours 59 minutes", 61 * time.Minute: "1 hour 1 minute"} {
		if got := fmtSpan(in); got != want {
			t.Errorf("fmtSpan(%v) = %q, want %q", in, got, want)
		}
	}
}

// Rates divide by the time that the stored minutes cover, cut to the range.
func TestRateMaths(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 30, 0, time.UTC)
	from := now.Add(-time.Hour)
	at := func(h, m int) time.Time { return time.Date(2026, 12, 20, h, m, 0, 0, time.UTC) }
	for _, tc := range []struct {
		first, last time.Time
		want        time.Duration
	}{
		{at(11, 1), at(11, 59), 59 * time.Minute},  // the whole hour, minute rows 11:01 to 11:59
		{at(11, 50), at(11, 59), 10 * time.Minute}, // the dashboard started at 11:49
		{at(11, 0), at(12, 0), time.Hour},          // the rows at the edges are cut to the range
		{at(12, 0), at(12, 0), 30 * time.Second},   // the current minute: up to now
		{time.Time{}, time.Time{}, 0},              // no rows
		{at(10, 0), at(10, 30), 0},                 // before the range
	} {
		if got := covered(from, now, tc.first, tc.last); got != tc.want {
			t.Errorf("covered(%v, %v) = %v, want %v", tc.first.Format("15:04"), tc.last.Format("15:04"), got, tc.want)
		}
	}
	if perSecond(600, 10*time.Minute) != 1 || perSecond(5, 0) != 0 {
		t.Error("perSecond")
	}
	if share(1, 4) != 0.25 || share(1, 0) != 0 {
		t.Error("share")
	}
}

// The high error rule: 5 % or more server errors, out of at least 20 calls.
func TestHighErrorRate(t *testing.T) {
	for _, tc := range []struct {
		calls, e5 int64
		want      bool
	}{{100, 5, true}, {100, 4, false}, {20, 1, true}, {19, 19, false}, {0, 0, false}, {1000, 49, false}, {1000, 50, true}} {
		if got := highErrorRate(tc.calls, tc.e5); got != tc.want {
			t.Errorf("highErrorRate(%d, %d) = %v", tc.calls, tc.e5, got)
		}
	}
}

// Percentiles say how they were found: an estimate inside a bucket, or above the last bound.
func TestPercentileChoice(t *testing.T) {
	p := pctOf(tb(3, 4, 4, 6), testBounds, 0.5) // 40 % in (10, 25] ms, 60 % in (25, 50] ms
	if !p.OK || p.Over || p.Text != "≈ 29 ms" || p.Note != "Estimated inside the bucket 25 ms to 50 ms." {
		t.Errorf("p50 = %+v", p)
	}
	p = pctOf(tb(0, 90, 12, 10), testBounds, 0.95)
	if !p.OK || !p.Over || p.Text != "> 10 s" || p.V != 10 || p.Note != "Above the last bucket bound (10 s)." {
		t.Errorf("p95 over = %+v", p)
	}
	p = pctOf(tb(0, 10), testBounds, 0.5)
	if p.Text != "≈ 0.50 ms" || p.Note != "Estimated inside the bucket 0 ms to 1 ms." {
		t.Errorf("first bucket = %+v", p)
	}
	if p := pctOf(tb(), testBounds, 0.5); p.OK || p.Text != "–" {
		t.Errorf("no calls = %+v", p)
	}
	if p := pctOf([]int64{4}, nil, 0.5); p.OK || p.Text != "not known" {
		t.Errorf("no bounds = %+v", p)
	}
	for _, tc := range []struct {
		b    []int64
		want string
		rank int
	}{{tb(0, 3), "up to 1 ms", 0}, {tb(0, 3, 9, 1), "1 s to 2.5 s", 9}, {tb(12, 1), "over 10 s", 12}, {tb(), "–", -1}} {
		if got, rank := slowestBucket(tc.b, testBounds); got != tc.want || rank != tc.rank {
			t.Errorf("slowestBucket(%v) = %q %d, want %q %d", tc.b, got, rank, tc.want, tc.rank)
		}
	}
}

func opTotal(feature, op string, calls, e4, e5 int64, sum float64, codes map[string]int64, buckets []int64) store.OpTotal {
	return store.OpTotal{Feature: feature, Op: op, Calls: calls, E4: e4, E5: e5, SumSeconds: sum, Codes: codes, Bounds: testBounds, Buckets: buckets}
}

func TestSortAndFilterOps(t *testing.T) {
	totals := []store.OpTotal{
		opTotal("shop", "buy", 400, 60, 40, 20, map[string]int64{"409 insufficient_funds": 60, "503 ledger_unavailable": 40}, tb(4, 300, 5, 100)),
		opTotal("shop", "browse", 1000, 277, 0, 1, map[string]int64{"429 rate_limited": 277}, tb(0, 700, 1, 300)),
		opTotal("shop", "report", 80, 0, 6, 50, map[string]int64{"504 timeout": 6}, tb(7, 58, 9, 16, 12, 6)),
		opTotal("wallet", "debit", 500, 72, 24, 3.5, map[string]int64{"404 unknown_op": 72, "503 ledger_unavailable": 24}, tb(2, 400, 3, 100)),
		opTotal("orders", "hook", 0, 0, 0, 0, nil, tb()),
	}
	var rows []metricsRow
	for _, t := range totals {
		rows = append(rows, metricsRowOf(t, 100*time.Second))
	}
	names := func(rs []metricsRow) string {
		var s []string
		for _, r := range rs {
			s = append(s, r.Name)
		}
		return strings.Join(s, " ")
	}
	r := rows[0]
	if r.Rate != 4 || r.Err != 0.1 || r.Err4 != 0.15 || !r.High || r.BarW != "6" || r.Mean != 0.05 || r.Slowest != "50 ms to 100 ms" {
		t.Errorf("shop.buy row = %+v", r)
	}
	if rows[2].P95.Text != "> 10 s" || !rows[2].High || rows[3].High {
		t.Errorf("report %+v, debit high %v", rows[2].P95, rows[3].High)
	}
	for _, tc := range []struct{ key, dir, want string }{
		{"calls", "desc", "shop.browse wallet.debit shop.buy shop.report orders.hook"},
		{"calls", "asc", "orders.hook shop.report shop.buy wallet.debit shop.browse"},
		{"errors", "desc", "shop.buy shop.report wallet.debit orders.hook shop.browse"}, // ties by name
		{"p95", "desc", "shop.report shop.buy wallet.debit shop.browse orders.hook"},    // above 10 s first, no calls last
		{"mean", "desc", "shop.report shop.buy wallet.debit shop.browse orders.hook"},
		{"name", "asc", "orders.hook shop.browse shop.buy shop.report wallet.debit"},
		{"name", "desc", "wallet.debit shop.report shop.buy shop.browse orders.hook"},
	} {
		rs := append([]metricsRow(nil), rows...)
		sortOps(rs, tc.key, tc.dir)
		if got := names(rs); got != tc.want {
			t.Errorf("sort %s %s = %s\nwant %s", tc.key, tc.dir, got, tc.want)
		}
	}
	for _, tc := range []struct{ key, dir, wantKey, wantDir string }{
		{"", "", "calls", "desc"}, {"name", "", "name", "asc"}, {"p95", "", "p95", "desc"}, {"p95", "asc", "p95", "asc"},
		{"mean", "up", "mean", "desc"}, {"drop table", "asc", "calls", "desc"},
	} {
		if k, d := parseSort(tc.key, tc.dir); k != tc.wantKey || d != tc.wantDir {
			t.Errorf("parseSort(%q, %q) = %s %s", tc.key, tc.dir, k, d)
		}
	}
	for _, tc := range []struct{ feature, q, code, want string }{
		{"", "", "", "shop.buy shop.browse shop.report wallet.debit orders.hook"},
		{"shop", "", "", "shop.buy shop.browse shop.report"},
		{"", "B", "", "shop.buy shop.browse wallet.debit"}, // any case, the whole name
		{"shop", "r", "", "shop.browse shop.report"},
		{"", "", "503 ledger_unavailable", "shop.buy wallet.debit"},
		{"wallet", "", "503 ledger_unavailable", "wallet.debit"},
		{"", "  ", "", "shop.buy shop.browse shop.report wallet.debit orders.hook"},
		{"nope", "", "", ""},
	} {
		if got := names(filterOps(rows, tc.feature, tc.q, tc.code)); got != tc.want {
			t.Errorf("filter %q %q %q = %q, want %q", tc.feature, tc.q, tc.code, got, tc.want)
		}
	}

	codes, all := topCodes(totals, 3)
	if all != 60+40+277+6+72+24 || len(codes) != 3 {
		t.Fatalf("top codes = %+v, all %d", codes, all)
	}
	got := fmt.Sprintf("%s %d %.3f %v | %s %d | %s %d %v", codes[0].Code, codes[0].Count, codes[0].Share, codes[0].Ops, codes[1].Code, codes[1].Count, codes[2].Code, codes[2].Count, codes[2].Ops)
	if want := "429 rate_limited 277 0.578 [shop.browse] | 404 unknown_op 72 | 503 ledger_unavailable 64 [shop.buy wallet.debit]"; got != want {
		t.Errorf("top codes = %s\nwant %s", got, want)
	}
	if codes[2].Status != "503" || codes[2].Name != "ledger_unavailable" {
		t.Errorf("code parts = %q %q", codes[2].Status, codes[2].Name)
	}
	if c, n := topCodes(nil, 3); len(c) != 0 || n != 0 {
		t.Errorf("no totals: %v %d", c, n)
	}

	// The sum of all operations for the tiles: counts and buckets add up.
	s := sumTotals(totals)
	if s.Calls != 1980 || s.E5 != 70 || len(s.Buckets) != len(testBounds)+1 || s.Buckets[0] != 700 || s.Buckets[12] != 6 {
		t.Errorf("sum = %+v", s)
	}
}

func TestDrawLines(t *testing.T) {
	svg := string(drawLines(linesInput{
		Label: "Latency, the last hour, all kernels: <now>", X: []float64{0, 0.5, 1}, Break: []bool{false, false, false},
		Series: []lineSeries{
			{Class: "p50", Name: "p50", V: []float64{0.01, 0.02, 0.02}, Has: []bool{true, true, true}},
			{Class: "p95", Name: "p95", V: []float64{0.05, 0, 0.021}, Has: []bool{true, false, true}}, // a point with no value breaks the line
			{Class: "p99", Name: "p99", V: []float64{0.1, 0.2, 0.3}, Has: []bool{true, true, true}},   // above the top: drawn at the top
		},
		Top: 0.25, YLabel: [3]string{"0", "125 ms", "250 ms"}, XLabel: [3]string{"11:00 UTC", "11:30", "now"}, Last: "12:00", Fmt: fmtDur,
		Marks: []chartMark{{X: 0.5, Title: "11:30 UTC: eu-1 restarted"}},
	}))
	for _, want := range []string{
		`<svg class="hchart lines" width="100%" height="172" role="img" aria-label="Latency, the last hour, all kernels: &lt;now&gt;">`,
		`<text class="ylab" x="0" y="13">250 ms</text>`, `<text class="ylab" x="0" y="72">125 ms</text>`,
		// y = 136 - v/0.25*118
		`<polyline class="line p50" points="0.0,131.3 500.0,126.6 1000.0,126.6" vector-effect="non-scaling-stroke"/>`,
		`<polyline class="line p95" points="0.0,112.4" vector-effect="non-scaling-stroke"/>`,
		`<polyline class="line p95" points="1000.0,126.1" vector-effect="non-scaling-stroke"/>`,
		`<polyline class="line p99" points="0.0,88.8 500.0,41.6 1000.0,18.0"`,
		`<circle class="last p99" cx="100.00%" cy="18.0" r="4"><title>p99: 300 ms at 12:00 UTC</title></circle>`,
		`<svg class="mark" x="50.00%" y="138" overflow="visible"><title>11:30 UTC: eu-1 restarted</title>`,
		`<text class="dlab p99" x="100.00%" dx="-10" y="13.0" text-anchor="end">p99</text>`,
		`<text class="xlab" x="0" y="166">11:00 UTC</text>`,
	} {
		if !strings.Contains(svg, want) {
			t.Errorf("the chart has no %s\n%s", want, svg)
		}
	}
	// The labels of p50 (126.6) and p95 (126.1) would overlap: they stay 15 px apart.
	re := regexp.MustCompile(`<text class="dlab (p50|p95)" x="[^"]*" dx="-10" y="([0-9.]+)"`)
	ys := map[string]float64{}
	for _, m := range re.FindAllStringSubmatch(svg, -1) {
		var y float64
		fmt.Sscan(m[2], &y)
		ys[m[1]] = y
	}
	// They stay above the time axis (136) too.
	if len(ys) != 2 || ys["p50"]-ys["p95"] < 15 || ys["p50"] > chartBase-4 {
		t.Errorf("direct labels at %v", ys)
	}
	if strings.Contains(svg, "style=") || strings.Contains(svg, "<now>") {
		t.Errorf("the chart has a style attribute or text that is not escaped")
	}
}

func TestRestartsAndAlerts(t *testing.T) {
	m := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	at := func(i int) time.Time { return m.Add(time.Duration(i) * time.Minute) }
	samples := []store.KernelSample{
		{Kernel: "a", Minute: at(0), UptimeSeconds: 7200, AlertsFiring: 1},
		{Kernel: "a", Minute: at(1), UptimeSeconds: 7260, AlertsFiring: 1},
		{Kernel: "a", Minute: at(2), UptimeSeconds: 30, Restarts: 1}, // both signs: one row
		{Kernel: "a", Minute: at(7), UptimeSeconds: 10},              // after a gap, the uptime went back again
		{Kernel: "b", Minute: at(0), UptimeSeconds: 100, AlertsFiring: 2},
		{Kernel: "b", Minute: at(3), UptimeSeconds: 280, Restarts: 1}, // the stream said hello again, the uptime grew
	}
	rs := findRestarts(samples)
	var got []string
	for _, r := range rs {
		got = append(got, r.At.Format("15:04")+" "+r.Kernel+": "+r.What)
	}
	want := []string{
		"10:02 a: the stream said hello with a new start time, and the uptime went back from 2h 1m to 0m 30s",
		"10:03 b: the stream said hello with a new start time",
		"10:07 a: the uptime went back from 0m 30s to 0m 10s",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("restarts\n got %q\nwant %q", got, want)
	}
	ts, vals := alertPoints(samples, m, 5*time.Minute)
	if len(ts) != 2 || !ts[0].Equal(m) || vals[0] != 3 || vals[1] != 0 {
		t.Errorf("alert points %v %v", ts, vals)
	}
	if ts, _ := alertPoints(nil, m, time.Minute); len(ts) != 0 {
		t.Error("alert points with no samples")
	}
}

func TestMetricsQueryHref(t *testing.T) {
	q := metricsQuery{Range: "6h", Kernel: "eu-1", Op: "shop.buy", Sort: "calls", Dir: "desc"}
	if got := q.href(); got != "/metrics?kernel=eu-1&op=shop.buy&range=6h" {
		t.Errorf("href = %s", got)
	}
	got := q.with(func(m *metricsQuery) { m.Op, m.Sort, m.Dir, m.Q = "", "p95", "asc", "a&b" })
	if got != "/metrics?dir=asc&kernel=eu-1&q=a%26b&range=6h&sort=p95" {
		t.Errorf("with = %s", got)
	}
	if q.Op != "shop.buy" {
		t.Error("with changed the query")
	}
}

// The metrics page from samples in the database: scope, ranges, tiles, charts, table, codes, filters.
func TestMetricsPage(t *testing.T) {
	fl := fleet.NewFleet(nil)
	for _, name := range []string{"mk1", "mk2"} {
		n, err := fleet.New(fleet.Options{Name: name, URL: "http://127.0.0.1:1", Insecure: true})
		if err != nil {
			t.Fatal(err)
		}
		fl.Add(n)
	}
	// The clock of the server stands still: when a new minute started after the samples below were made, the page
	// left one minute of them out. The 10 seconds keep the time off the edge of a minute, as in real use.
	now := time.Now().UTC().Truncate(time.Minute)
	ts, st := testServerAt(t, fl, func() time.Time { return now.Add(10 * time.Second) })
	ctx := context.Background()
	clean := func() {
		for _, tbl := range []string{"op_samples", "kernel_samples"} {
			if _, err := st.Exec(context.Background(), "DELETE FROM "+tbl); err != nil {
				t.Fatal(err)
			}
		}
	}
	clean()
	t.Cleanup(clean)

	anon := client(t)
	if res, _ := get(anon, ts.URL, "/metrics"); res.StatusCode != 303 || !strings.HasSuffix(res.Header.Get("Location"), "/login") {
		t.Fatalf("not signed in: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	h, _ := auth.HashPassword("viewer-password-long-enough")
	if _, err := st.CreateUser(ctx, "vic", h, RoleViewer, false); err != nil {
		t.Fatal(err)
	}
	c := client(t)
	if res := post(c, ts.URL, "/login", url.Values{"username": {"vic"}, "password": {"viewer-password-long-enough"}}); res.StatusCode != 303 {
		t.Fatalf("sign-in: %d", res.StatusCode)
	}

	// No samples: an empty card that says why (the test server runs with history off), and no charts.
	res, page := get(c, ts.URL, "/metrics")
	if res.StatusCode != 200 || !strings.Contains(page, `<b>No samples in this range yet.</b>`) || strings.Contains(page, `class="hchart`) ||
		!strings.Contains(page, `History is switched off, so the dashboard does not read the metrics of the kernels.`) {
		t.Fatalf("empty page: %d", res.StatusCode)
	}
	if !strings.Contains(page, `<a href="/metrics" aria-current="page">`) || !strings.Contains(page, `<a href="/" aria-current="page">`) {
		t.Error("the tabs have no current Metrics link, or the rail does not mark Overview")
	}
	if res, _ := get(c, ts.URL, "/metrics?kernel=nope"); res.StatusCode != 404 {
		t.Errorf("an unknown kernel: %d", res.StatusCode)
	}

	// 24 hours of minutes on mk1, the last 30 minutes on mk2. shop.buy fails a lot 3 hours ago.
	var in []store.OpSample
	var ks []store.KernelSample
	for i := 0; i < 24*60; i++ {
		m := now.Add(-time.Duration(i) * time.Minute)
		calls, e5, codes := int64(60), int64(1), map[string]int64{"503 ledger_unavailable": 1, "409 insufficient_funds": 2}
		if i >= 180 && i < 190 {
			calls, e5, codes = 200, 150, map[string]int64{"503 ledger_unavailable": 150, "409 insufficient_funds": 2}
		}
		in = append(in,
			store.OpSample{Kernel: "mk1", Feature: "shop", Op: "buy", Minute: m, SpanSeconds: 60, Calls: calls, E4: 2, E5: e5, Codes: codes, SumSeconds: 3,
				Bounds: testBounds, Buckets: tb(3, 30, 4, 24, 5, calls-54)},
			store.OpSample{Kernel: "mk1", Feature: "shop", Op: "browse", Minute: m, SpanSeconds: 60, Calls: 120, E4: 30, Codes: map[string]int64{"429 rate_limited": 30},
				SumSeconds: 0.12, Bounds: testBounds, Buckets: tb(0, 120)})
		ks = append(ks, store.KernelSample{Kernel: "mk1", Minute: m, UptimeSeconds: 1e6 - float64(i)*60, AlertsFiring: map[bool]int{true: 1}[i < 5]})
		if i < 30 {
			in = append(in, store.OpSample{Kernel: "mk2", Feature: "wallet", Op: "debit", Minute: m, SpanSeconds: 60, Calls: 30, SumSeconds: 0.3,
				Bounds: testBounds, Buckets: tb(2, 30)})
			ks = append(ks, store.KernelSample{Kernel: "mk2", Minute: m, UptimeSeconds: float64(30-i) * 60})
		}
	}
	// mk1 restarted 2 hours ago: the uptime goes back.
	for i := range ks {
		if ks[i].Kernel == "mk1" && ks[i].Minute.Equal(now.Add(-120*time.Minute)) {
			ks[i].UptimeSeconds, ks[i].Restarts = 20, 1
		}
		if ks[i].Kernel == "mk1" && ks[i].Minute.After(now.Add(-120*time.Minute)) {
			ks[i].UptimeSeconds = 20 + ks[i].Minute.Sub(now.Add(-120*time.Minute)).Seconds()
		}
	}
	if err := st.AddOpSamples(ctx, in); err != nil {
		t.Fatal(err)
	}
	if err := st.AddKernelSamples(ctx, ks); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		query string
		want  []string
		not   []string
	}{
		// No kernel: the first kernel; the default range is 1 hour.
		{"", []string{`<h2 id="metrics-title">mk1</h2>`, `<option selected>mk1</option>`,
			`<a class="chip" href="/metrics?kernel=mk1&amp;range=1h" aria-current="true">1 hour</a>`,
			`<a class="chip" href="/metrics?kernel=mk1&amp;range=24h">24 hours</a>`,
			`<span class="label">Calls</span>`, `<span class="value">10,800</span>`, // 60 minutes x 180 calls
			`<span class="value">0.6 %</span>`, // 60 server errors of 10,800 calls
			`<span class="label">p95</span>`, `Estimated inside the bucket`, "<span class=\"value\">50\u00a0ms to 100\u00a0ms</span>",
			`<b>Latency</b>`, `<b>Calls a second</b>`, `<b>Errors a second</b>`, `<b>Alerts firing</b>`,
			`<polyline class="line p95"`, `<text class="dlab p99"`, `<svg class="hchart calls"`, `<svg class="hchart alerts"`,
			`>shop.buy</a>`, `href="/metrics?kernel=mk1&amp;op=shop.buy&amp;range=1h"`, // a row links to the charts of its operation
			`No kernel restarts in this range.`, `Each point is one minute.`,
			`<a class="mono" href="/metrics?code=429&#43;rate_limited&amp;kernel=mk1&amp;range=1h#ops">rate_limited</a>`},
			[]string{`For All kernels the page adds up`, `wallet.debit`, `class="filter-chip"`}},
		{"kernel=all&range=15m", []string{`<h2 id="metrics-title">All kernels</h2>`, `<option value="all" selected>All kernels</option>`,
			`wallet.debit`, `<span class="value">3,150</span>`, // 15 x 180 + 15 x 30
			`For All kernels the page adds up the buckets and the counts of all kernels, and then finds the percentiles from the sums. It never averages the percentiles of the kernels.`,
			`<span class="muted small">3 with calls in this range</span>`}, nil},
		{"kernel=mk1&range=6h", []string{`<b>mk1</b> restarted: the stream said hello with a new start time, and the uptime went back`,
			`aria-label="Calls a second, the last 6 hours, mk1: now 3.00, highest 5.33. A mark shows 1 kernel restart."`,
			`<svg class="mark"`, `<span class="pill bad">high</span>`}, nil}, // the spike: shop.buy has 1,850 server errors of 23,000 calls
		{"kernel=mk1&range=24h", []string{`Each point adds up 5 minutes.`, `<span class="value">260,600</span>`}, nil},
		{"kernel=mk1&range=2d", []string{`<a class="chip" href="/metrics?kernel=mk1&amp;range=1h" aria-current="true">1 hour</a>`}, nil},
		// One operation: a chip, the tiles and charts of that operation, the table still lists every operation.
		{"kernel=mk1&range=1h&op=shop.buy", []string{`<p class="filter-chip">Showing only <b class="mono">shop.buy</b>. <a href="/metrics?kernel=mk1&amp;range=1h">Show all</a></p>`,
			`<span class="value">3,600</span>`, `<tr class="current">`, `<span class="pill">shown</span>`, `shop.browse`,
			`aria-label="Latency, the last hour, mk1, shop.buy:`, `error responses with a code for shop.buy`,
			`<input type="hidden" name="op" value="shop.buy">`}, []string{`rate_limited</a>`}},
		{"kernel=mk1&op=shop.nothing", []string{`<b>shop.nothing has no calls in this range.</b>`, `Choose a longer range, or show all operations.`}, nil},
		{"kernel=mk1&op=nodot", []string{`<h2 id="metrics-title">mk1</h2>`, `<b>Latency</b>`}, []string{`class="filter-chip"`}},
		// Sorting and filters of the table.
		{"kernel=mk1&sort=name&dir=asc", []string{`<th scope="col" aria-sort="ascending"><a class="sort" href="/metrics?dir=desc&amp;kernel=mk1&amp;range=1h&amp;sort=name#ops">Operation <span aria-hidden="true">↑</span></a></th>`,
			`<th scope="col" class="num" aria-sort="none"><a class="sort" href="/metrics?kernel=mk1&amp;range=1h#ops">Calls</a></th>`}, nil},
		{"kernel=mk1&q=BUY", []string{`<span class="muted small">1 of 2</span>`, `Clear the filters`}, []string{`>shop.browse</a>`}},
		{"kernel=mk1&feature=nope", []string{`No operation matches the filters.`, `<option selected>nope</option>`}, nil},
		{"kernel=mk1&code=429+rate_limited", []string{`Showing only operations with the error <b class="mono">429 rate_limited</b>.`, `>shop.browse</a>`}, []string{`>shop.buy</a>`}},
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
			t.Errorf("%s: the page has a style attribute or an inline script", tc.query)
		}
		for _, m := range regexp.MustCompile(`<polyline class="line[^"]*" points="([^"]*)"`).FindAllStringSubmatch(page, -1) {
			if n := len(strings.Fields(m[1])); n > maxChartPoints+1 {
				t.Errorf("%s: a line with %d points", tc.query, n)
			}
		}
	}
	// The table links of the shop.buy row: the operation, sorted like the page.
	_, page = get(c, ts.URL, "/metrics?kernel=mk1&sort=p95&dir=desc")
	if i, j := strings.Index(page, `>shop.buy</a>`), strings.Index(page, `>shop.browse</a>`); i < 0 || j < 0 || i > j {
		t.Error("p95 from high to low does not put shop.buy first")
	}
}

// The calls to no real operation are one row, named _unmatched; the search finds them by that name.
func TestUnmatchedRow(t *testing.T) {
	if opLabel("_unmatched", "_unmatched") != "_unmatched" || opLabel("shop", "buy") != "shop.buy" {
		t.Error("opLabel")
	}
	tot := opTotal("_unmatched", "_unmatched", 14, 14, 0, 0, map[string]int64{"404 unknown_feature": 14}, tb(0, 14))
	r := metricsRowOf(tot, time.Minute)
	if r.Label != "_unmatched" || r.Name != "_unmatched._unmatched" || len(filterOps([]metricsRow{r}, "", "unmatched", "")) != 1 {
		t.Errorf("row = %+v", r)
	}
	if codes, _ := topCodes([]store.OpTotal{tot}, 3); len(codes) != 1 || fmt.Sprint(codes[0].Ops) != "[_unmatched]" {
		t.Errorf("codes = %+v", codes)
	}
}
