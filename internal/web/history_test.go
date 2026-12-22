package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gopcorn/dashboard/internal/auth"
	"github.com/gopcorn/dashboard/internal/fleet"
	"github.com/gopcorn/dashboard/internal/store"
)

func TestParseRange(t *testing.T) {
	for in, want := range map[string]string{
		"live": "live", "15m": "15m", "1h": "1h", "6h": "6h", "24h": "24h",
		"": "1h", "7d": "1h", "30d": "1h", "LIVE": "1h", "1h ": "1h", "<x>": "1h",
	} {
		if got := parseRange(in).Key; got != want {
			t.Errorf("parseRange(%q) = %q, want %q", in, got, want)
		}
	}
}

// Each range needs at most 400 points, and a point is a whole number of samples.
func TestStepFor(t *testing.T) {
	want := map[string]time.Duration{"live": time.Second, "15m": 3 * time.Second, "1h": 9 * time.Second, "6h": time.Minute, "24h": 4 * time.Minute}
	for _, r := range historyRanges {
		step := stepFor(r.D, r.Res, maxChartPoints)
		if step != want[r.Key] {
			t.Errorf("%s: step %v, want %v", r.Key, step, want[r.Key])
		}
		if n := int(r.D / step); n > maxChartPoints {
			t.Errorf("%s: %d points", r.Key, n)
		}
		if step%(time.Duration(max(r.Res, 1))*time.Second) != 0 {
			t.Errorf("%s: step %v is not a whole number of samples", r.Key, step)
		}
	}
	if got := stepFor(30*24*time.Hour, 60, 400); got != 108*time.Minute {
		t.Errorf("30 days: %v", got)
	}
}

func TestDownsample(t *testing.T) {
	from := time.Unix(1_700_000_000, 0)
	at := func(s int) time.Time { return from.Add(time.Duration(s) * time.Second) }
	var pts []store.Point
	for s := 0; s < 9; s++ { // 0..8: three steps of 3
		pts = append(pts, store.Point{T: at(s), Calls: float64(s), C4: 1, C5: float64(s % 3), InFlight: 3})
	}
	pts = append(pts, store.Point{T: at(20), Calls: 100}) // after a gap: a step of its own
	got := downsample(pts, from, 3*time.Second)
	want := []store.Point{
		{T: at(1), Calls: 1, C4: 1, C5: 1, InFlight: 3},
		{T: at(4), Calls: 4, C4: 1, C5: 1, InFlight: 3},
		{T: at(7), Calls: 7, C4: 1, C5: 1, InFlight: 3},
		{T: at(20), Calls: 100},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
	// A step as long as a sample changes nothing.
	if same := downsample(pts, from, time.Second); fmt.Sprint(same) != fmt.Sprint(pts) {
		t.Errorf("step of one sample: %v", same)
	}
	if downsample(nil, from, time.Second) != nil {
		t.Error("no points gave points")
	}
	// A point before from (the query includes the edge) goes to a step of its own, not into the first one.
	early := downsample([]store.Point{{T: at(-1), Calls: 9}, {T: at(0), Calls: 1}}, from, 3*time.Second)
	if len(early) != 2 || early[0].Calls != 9 || early[1].Calls != 1 {
		t.Errorf("a point before from: %v", early)
	}
	// 3600 one second samples become 400 points.
	var hour []store.Point
	for s := 0; s < 3600; s++ {
		hour = append(hour, store.Point{T: at(s), Calls: 1})
	}
	if n := len(downsample(hour, from, stepFor(time.Hour, 1, maxChartPoints))); n != 400 {
		t.Errorf("an hour: %d points", n)
	}
}

func TestLivePoints(t *testing.T) {
	now := time.Unix(1_700_000_200, 0)
	// history (fleet_test.go) starts at 1_700_000_000, one point a second, 5xx a tenth of the calls.
	calls := func(n int, v float64) []float64 {
		out := make([]float64, n)
		for i := range out {
			out[i] = v
		}
		return out
	}
	a := history(up("a", now, 0), calls(201, 1)...) // 200 seconds up to now: the newest 120 count
	b := history(up("b", now, 0), calls(150, 2)...) // ends 50 seconds ago
	b.LastSeen = now                                // b still sends numbers, its last points are not new
	stale := history(up("s", now.Add(-time.Minute), 0), calls(201, 50)...)
	for i := range a.History {
		a.History[i].InFlight = 2
	}
	one := livePoints([]fleet.State{a, b, stale}, "a", now, 2*time.Minute)
	if len(one) != 120 || one[0].T != now.Add(-119*time.Second) || one[119].T != now || one[119].Calls != 1 || one[119].InFlight != 2 || one[0].C5 != 0.1 {
		t.Errorf("one kernel: %d points, %v .. %v", len(one), one[0], one[len(one)-1])
	}
	// All kernels: a and b, not the stale one; aligned at the newest point; the times of the longest.
	all := livePoints([]fleet.State{a, b, stale}, "", now, 2*time.Minute)
	if len(all) != 120 {
		t.Fatalf("all kernels: %d points", len(all))
	}
	last := all[len(all)-1]
	if last.T != now || last.Calls != 3 || last.InFlight != 2 {
		t.Errorf("all kernels end with %+v", last)
	}
	if first := all[0]; first.Calls != 1 { // b has only 70 points in the window
		t.Errorf("all kernels start with %+v", first)
	}
	if got := livePoints([]fleet.State{stale}, "", now, 2*time.Minute); len(got) != 0 {
		t.Errorf("only a stale kernel: %v", got)
	}
	if got := livePoints([]fleet.State{downState("d", "x")}, "d", now, 2*time.Minute); len(got) != 0 {
		t.Errorf("a kernel with no history: %v", got)
	}
}

func TestAxisLabels(t *testing.T) {
	for in, want := range map[float64]float64{0: 1, -3: 1, 0.3: 0.5, 1: 1, 1.01: 2, 2.2: 2.5, 3: 5, 7: 10, 30.1: 50, 52: 100, 99.9: 100, 230: 250, 0.004: 0.005} {
		if got := niceMax(in); fmt.Sprintf("%.6g", got) != fmt.Sprintf("%.6g", want) {
			t.Errorf("niceMax(%v) = %v, want %v", in, got, want)
		}
	}
	for in, want := range map[float64]string{0: "0", 0.25: "0.25", 1.25: "1.25", 25: "25", 50: "50", 125: "125", 2500: "2.5k", 10000: "10k", 1.25e6: "1.25M", 1.0 / 3: "0.333"} {
		if got := axisNum(in); got != want {
			t.Errorf("axisNum(%v) = %q, want %q", in, got, want)
		}
	}
	from := time.Date(2026, 12, 20, 13, 5, 30, 0, time.FixedZone("CET", 3600))
	if got := timeLabels(from, from.Add(time.Hour), false); got != [3]string{"12:05 UTC", "12:35", "now"} {
		t.Errorf("hour labels %q", got)
	}
	if got := timeLabels(from, from.Add(2*time.Minute), true); got != [3]string{"12:05:30 UTC", "12:06:30", "now"} {
		t.Errorf("live labels %q", got)
	}
}

func TestDrawChart(t *testing.T) {
	svg := string(drawChart(chartInput{
		Class: "c5", Label: `Server errors a second, the last hour, all kernels: now 2.00, highest 4.00. A mark shows 1 admin change.`, Title: "Server errors a second (5xx)",
		X: []float64{0, 0.25, 0.5, 0.75, 1}, V: []float64{1, 4, 2, 3, 2}, Break: []bool{false, false, false, true, false}, Top: 5,
		YLabel: [3]string{"0", "2.5", "5"}, XLabel: [3]string{"12:05 UTC", "12:35", "now"}, Last: "13:05:00",
		Marks: []chartMark{{X: 0.5, Title: `12:35:00 UTC: sam, act.feature-set on /admin/features/<x>`}},
	}))
	for _, want := range []string{
		`<svg class="hchart c5" width="100%" height="172" role="img" aria-label="Server errors a second, the last hour, all kernels: now 2.00, highest 4.00. A mark shows 1 admin change.">`,
		`preserveAspectRatio="none" aria-hidden="true">`,
		`<line class="grid" x1="0" x2="1000" y1="18.0" y2="18.0"`, `<line class="grid" x1="0" x2="1000" y1="77.0" y2="77.0"`, `<line class="axis" x1="0" x2="100%" y1="136" y2="136"/>`,
		`<text class="ylab" x="0" y="13">5</text>`, `<text class="ylab" x="0" y="72">2.5</text>`, `<text class="ylab" x="0" y="131">0</text>`,
		// 3 points, then a gap, then 2: two areas and two lines. y = 136 - v/5*118.
		`<polyline class="line" points="0.0,112.4 250.0,41.6 500.0,88.8" vector-effect="non-scaling-stroke"/>`,
		`<polygon class="area" points="0.0,136 0.0,112.4 250.0,41.6 500.0,88.8 500.0,136"/>`,
		`<polyline class="line" points="750.0,65.2 1000.0,88.8"`,
		`<circle class="last" cx="100.00%" cy="88.8" r="4.5"><title>Server errors a second (5xx): 2.00 at 13:05:00 UTC</title></circle>`,
		`<line class="mark-line" x1="500.0" x2="500.0"`,
		`<svg class="mark" x="50.00%" y="138" overflow="visible"><title>12:35:00 UTC: sam, act.feature-set on /admin/features/&lt;x&gt;</title><polygon points="-6,10 6,10 0,0"/></svg>`,
		`<text class="xlab" x="0" y="166">12:05 UTC</text>`, `<text class="xlab" x="50%" y="166" text-anchor="middle">12:35</text>`, `<text class="xlab" x="100%" y="166" text-anchor="end">now</text>`,
	} {
		if !strings.Contains(svg, want) {
			t.Errorf("the chart has no %s\n%s", want, svg)
		}
	}
	if n := strings.Count(svg, `<polyline`); n != 2 {
		t.Errorf("%d lines, want 2", n)
	}
	if strings.Contains(svg, "style=") || strings.Contains(svg, "<x>") {
		t.Errorf("the chart has a style attribute or text that is not escaped:\n%s", svg)
	}
}

// The history page with each range, from samples in the database. The page needs a sign-in.
// The traffic card of the overview: the history charts, with the range, kernel and feature of the query.
func TestOverviewTraffic(t *testing.T) {
	fl := fleet.NewFleet(nil)
	for _, name := range []string{"hk1", "hk2"} {
		n, err := fleet.New(fleet.Options{Name: name, URL: "http://127.0.0.1:1", Insecure: true})
		if err != nil {
			t.Fatal(err)
		}
		fl.Add(n)
	}
	ts, st := testServerWith(t, fl)
	cleanOps(t, st) // no stored minutes: no latency chart
	ctx := context.Background()
	if _, err := st.Exec(ctx, `DELETE FROM samples`); err != nil { // "All kernels" means every kernel in the table
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = st.Exec(context.Background(), `DELETE FROM samples`) })

	anon := client(t)
	if res, _ := get(anon, ts.URL, "/?range=1h"); res.StatusCode != 303 || !strings.HasSuffix(res.Header.Get("Location"), "/login") {
		t.Fatalf("not signed in: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	h, _ := auth.HashPassword("viewer-password-long-enough")
	if _, err := st.CreateUser(ctx, "vera", h, RoleViewer, false); err != nil {
		t.Fatal(err)
	}
	c := client(t)
	if res := post(c, ts.URL, "/login", url.Values{"username": {"vera"}, "password": {"viewer-password-long-enough"}}); res.StatusCode != 303 {
		t.Fatalf("sign-in: %d", res.StatusCode)
	}

	// No samples yet: every stored range is empty, and so is Live (no kernel sends numbers).
	for _, r := range historyRanges {
		_, page := get(c, ts.URL, "/?range="+r.Key)
		if !strings.Contains(page, `<b>No samples in this range yet.</b>`) || strings.Contains(page, `class="hchart`) {
			t.Errorf("%s with no samples is not empty", r.Key)
		}
		// The test server runs with history off (HistoryOn is false): the banner says so, and the empty card says why.
		if !strings.Contains(page, `History is switched off. The setting <code>DASHBOARD_HISTORY=off</code> stops it.`) {
			t.Errorf("%s: no banner for history that is off", r.Key)
		}
		if r.Res > 0 && !strings.Contains(page, `History is switched off, so the dashboard stores no samples.`) {
			t.Errorf("%s: the empty card does not say that history is off", r.Key)
		}
	}

	// One second samples for the last 10 minutes; one-minute means for the last 24 hours, with a spike 3 hours ago.
	now := time.Now().Truncate(time.Second)
	var in []store.Sample
	for s := 1; s <= 600; s++ {
		t := now.Add(-time.Duration(s) * time.Second)
		in = append(in,
			store.Sample{Kernel: "hk1", Feature: "orders", Res: 1, T: t, Calls: 10, C4: 1, C5: 0.5},
			store.Sample{Kernel: "hk1", Feature: "", Res: 1, T: t, InFlight: 4},
			store.Sample{Kernel: "hk2", Feature: "pay", Res: 1, T: t, Calls: 5})
	}
	minute := now.Truncate(time.Minute)
	for m := 1; m <= 24*60; m++ {
		t := minute.Add(-time.Duration(m) * time.Minute)
		calls := 10.0
		if m == 180 {
			calls = 110 // with hk2: 115 in that minute
		}
		in = append(in,
			store.Sample{Kernel: "hk1", Feature: "orders", Res: 60, T: t, Calls: calls, C4: 1, C5: 0.5},
			store.Sample{Kernel: "hk1", Feature: "", Res: 60, T: t, InFlight: 4},
			store.Sample{Kernel: "hk2", Feature: "pay", Res: 60, T: t, Calls: 5})
	}
	if err := st.AddSamples(ctx, in); err != nil {
		t.Fatal(err)
	}
	// Changes: one that counts, and a sign-in that does not.
	if err := st.AddAudit(ctx, "sam", "act.feature-set", "/admin/features/orders", "127.0.0.1", []byte(`{"kernels": {"hk1": "ok"}}`)); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"range=15m", []string{`<h2 id="history-title">Traffic</h2>`, `<a class="chip" href="/?range=15m" aria-current="true">15 min</a>`,
			`<a class="card-more" href="/metrics?kernel=all&amp;range=15m">All metrics</a>`, `Point at the mark to see the change.`,
			`<b>Calls a second</b> <span class="muted">now <span class="num">15.0</span> · highest <span class="num">15.0</span></span>`,
			`aria-label="Calls a second, the last 15 minutes, all kernels: now 15.0, highest 15.0. A mark shows 1 admin change."`,
			`<text class="ylab" x="0" y="13">20</text>`, `<text class="ylab" x="0" y="72">10</text>`,
			`aria-label="Requests in flight, the last 15 minutes, all kernels: now 4.00, highest 4.00.`,
			`aria-label="Server errors a second (5xx), the last 15 minutes, all kernels: now 0.50, highest 0.50.`,
			`Each point is the mean of 3 seconds.`, `<svg class="mark" x="`}},
		{"range=1h", []string{`<a class="chip" href="/?range=1h" aria-current="true">1 hour</a>`, `now <span class="num">15.0</span>`, `Each point is the mean of 9 seconds.`}},
		{"", []string{`<a class="chip" href="/?range=1h" aria-current="true">1 hour</a>`, `now <span class="num">15.0</span>`}}, // the default, stored samples
		{"range=6h", []string{`highest <span class="num">115.0</span>`, `Each point is the mean of one minute.`, `<option value="">All kernels</option><option>hk1</option><option>hk2</option>`}},
		{"range=24h", []string{`highest <span class="num">40.0</span>`, `Each point is the mean of 4 minutes.`, `then one-minute means for 30 days.`}}, // (115 + 3 × 15) / 4
		{"range=7d", []string{`<a class="chip" href="/?range=1h" aria-current="true">1 hour</a>`}},                                                     // gone: the default
		{"range=6h&kernel=hk1&feature=orders", []string{`<h2 id="history-title">Traffic: hk1 / orders</h2>`, `highest <span class="num">110.0</span>`,
			`<a class="chip" href="/?feature=orders&amp;kernel=hk1&amp;range=24h">24 hours</a>`, `<a class="card-more" href="/metrics?feature=orders&amp;kernel=hk1&amp;range=6h">All metrics</a>`,
			`<option selected>hk1</option>`, `<option value="">All features</option><option selected>orders</option></select>`,
			`The kernels count the requests in flight for all features together. Choose All features to see them.`,
			`aria-label="Calls a second, the last 6 hours, hk1 / orders: now 10.0, highest 110.0.`}},
		{"range=1h&kernel=hk2", []string{`<h2 id="history-title">Traffic: hk2</h2>`, `now <span class="num">5.00</span>`, `<option value="">All features</option><option>pay</option></select>`, `<svg class="hchart inflight"`}},
		{"range=1h&kernel=hk-gone", []string{`<option selected>hk-gone</option>`, `<b>No samples in this range yet.</b>`}},
		{"range=live&feature=pay", []string{`<a class="chip" href="/?feature=pay&amp;range=live" aria-current="true">Live</a>`, `<h2 id="history-title">Traffic: All kernels / pay</h2>`,
			`<a class="card-more" href="/metrics?feature=pay&amp;kernel=all&amp;range=15m">All metrics</a>`,
			`now <span class="num">5.00</span>`, `Live for one feature reads the stored samples of the last 2 minutes.`}},
		{"range=live", []string{`<b>No samples in this range yet.</b>`, `Live shows the kernels that send numbers now.`}},
	} {
		res, page := get(c, ts.URL, "/?"+tc.query)
		if res.StatusCode != 200 {
			t.Errorf("%s: %d", tc.query, res.StatusCode)
			continue
		}
		for _, want := range tc.want {
			if !strings.Contains(page, want) {
				t.Errorf("%s: the page has no %s", tc.query, want)
			}
		}
		if strings.Contains(page, " style=") {
			t.Errorf("%s: the page has a style attribute", tc.query)
		}
		if strings.Contains(page, `class="hchart`) {
			if n := strings.Count(page, `role="img"`); n < 3 {
				t.Errorf("%s: %d charts", tc.query, n)
			}
			for _, m := range regexp.MustCompile(`<polyline class="line" points="([^"]*)"`).FindAllStringSubmatch(page, -1) {
				if n := len(strings.Fields(m[1])); n > maxChartPoints+1 {
					t.Errorf("%s: a line with %d points", tc.query, n)
				}
			}
		}
	}

	// The overview has the marks of the changes, and no list of them: the "Latest errors and changes" card lists them.
	_, page := get(c, ts.URL, "/?range=15m")
	if strings.Contains(page, "Changes in this range") || !strings.Contains(page, `<svg class="mark"`) {
		t.Error("the traffic card has a list of the changes, or no marks")
	}
	// The page of a kernel lists the changes of the range: the action, not the sign-in of vera.
	_, page = get(c, ts.URL, "/kernels/hk1?range=15m")
	if !strings.Contains(page, `<b>sam</b> <span class="mono">act.feature-set</span> <span class="muted">on</span> /admin/features/orders</span>`) || strings.Contains(page, `login.ok`) {
		t.Errorf("the changes list is wrong:\n%s", page[strings.Index(page, "Changes in this range"):])
	}
	// On hk2 the action to hk1 has no mark.
	for _, p := range []string{"/?range=15m&kernel=hk2", "/kernels/hk2?range=15m"} {
		if _, page := get(c, ts.URL, p); strings.Contains(page, `class="mark"`) {
			t.Errorf("%s shows the change to hk1", p)
		}
	}
	if _, page := get(c, ts.URL, "/kernels/hk2?range=15m"); !strings.Contains(page, "No admin changes in this range.") {
		t.Error("hk2 lists the change to hk1")
	}
	// More than 20 changes: the newest 20 and a link to the audit log.
	for i := 0; i < 25; i++ {
		_ = st.AddAudit(ctx, "sam", "user.update", fmt.Sprintf("u%d", i), "127.0.0.1", nil)
	}
	_, page = get(c, ts.URL, "/?range=15m")
	if n := strings.Count(page, `<svg class="mark"`); n != 4*maxChanges { // a mark for each change on each of the 4 charts
		t.Errorf("%d marks, want %d", n, 4*maxChanges)
	}
	_, page = get(c, ts.URL, "/kernels/hk1?range=15m")
	if strings.Count(page, `<li><time class="num"`) != maxChanges || !strings.Contains(page, `The list shows the newest 20. <a href="/logs?level=audit&amp;source=dashboard">See all changes</a>`) {
		t.Error("the list does not stop at 20")
	}

	// With stored minutes of the operations, the card also draws the p95 of each minute, with the same marks.
	var ops []store.OpSample
	for i := 1; i <= 10; i++ {
		ops = append(ops, store.OpSample{Kernel: "hk1", Feature: "orders", Op: "buy", Minute: now.Truncate(time.Minute).Add(-time.Duration(i) * time.Minute), SpanSeconds: 60, Calls: 60, SumSeconds: 3, Bounds: testBounds, Buckets: tb(5, 60)})
	}
	if err := st.AddOpSamples(ctx, ops); err != nil {
		t.Fatal(err)
	}
	_, page = get(c, ts.URL, "/?range=1h")
	for _, want := range []string{`<figure class="wide">`, `<b>Latency p95</b>`, `aria-label="Latency p95, the last hour, all kernels: now `, `<polyline class="line p95"`} {
		if !strings.Contains(page, want) {
			t.Errorf("no latency chart: no %s", want)
		}
	}
	if n := strings.Count(page, `<svg class="mark"`); n != 5*maxChanges {
		t.Errorf("%d marks with the latency chart, want %d", n, 5*maxChanges)
	}
	// The live range has no stored minutes: no latency chart. Another feature has no minutes: no latency chart.
	for _, p := range []string{"/?range=live&feature=pay", "/?range=1h&feature=pay"} {
		if _, page := get(c, ts.URL, p); strings.Contains(page, "Latency p95") {
			t.Errorf("%s has a latency chart", p)
		}
	}
}

// The old history page sends to the overview, with its query, for anyone (the overview asks for the sign-in).
func TestHistoryRedirect(t *testing.T) {
	ts, st := testServer(t)
	for _, tc := range []struct{ path, to string }{
		{"/history", "/"},
		{"/history?range=15m&kernel=eu-1&feature=orders", "/?range=15m&kernel=eu-1&feature=orders"},
	} {
		if res, _ := get(client(t), ts.URL, tc.path); res.StatusCode != http.StatusMovedPermanently || res.Header.Get("Location") != tc.to {
			t.Errorf("%s: %d %q, want 301 %q", tc.path, res.StatusCode, res.Header.Get("Location"), tc.to)
		}
	}
	// A viewer follows it to the overview, which keeps the range of the query.
	c, _ := signIn(t, ts, st, "vera", RoleViewer)
	c.CheckRedirect = nil
	res, page := get(c, ts.URL, "/history?range=6h")
	if res.StatusCode != 200 || res.Request.URL.Path != "/" || !strings.Contains(page, `<a class="chip" href="/?range=6h" aria-current="true">6 hours</a>`) || !strings.Contains(page, "<h1>Overview</h1>") {
		t.Errorf("a viewer: %d %s", res.StatusCode, res.Request.URL)
	}
}
