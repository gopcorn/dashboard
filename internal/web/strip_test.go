package web

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gopcorn/dashboard/internal/auth"
	"github.com/gopcorn/dashboard/internal/store"
)

func TestBuildStrip(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 30, 0, time.UTC)
	from := now.Add(-time.Hour)
	if v := buildStrip(nil, nil, from, now, true); v.HasData || !v.Enabled {
		t.Errorf("no data = %+v", v)
	}
	totals := []store.OpTotal{
		opTotal("shop", "buy", 400, 0, 40, 20, nil, tb(4, 300, 5, 100)),
		opTotal("shop", "report", 19, 0, 0, 50, nil, tb(12, 19)), // slow, but under 20 calls
		opTotal("wallet", "debit", 600, 0, 40, 3, nil, tb(2, 600)),
	}
	for i := range totals {
		totals[i].First, totals[i].Last = now.Add(-59*time.Minute).Truncate(time.Minute), now.Truncate(time.Minute)
	}
	m := now.Truncate(time.Minute)
	pts := []store.OpPoint{{T: m.Add(-3 * time.Minute), SpanSeconds: 60, Calls: 60}, {T: m, SpanSeconds: 60, Calls: 120}} // two minutes with no row between
	v := buildStrip(totals, pts, from, now, false)
	if !v.HasData || v.Calls != 1019 || v.ErrRate != share(80, 1019) || !v.High || v.Covered != "1 hour" {
		t.Errorf("strip = %+v", v)
	}
	if v.SlowOp == nil || v.SlowOp.Label != "shop.buy" || v.SlowOp.Href != "/metrics?kernel=all&op=shop.buy&range=1h" || !strings.HasPrefix(v.SlowOp.Value, "p95 ≈ ") {
		t.Errorf("slowest = %+v", v.SlowOp)
	}
	// A tie of server errors goes to the first name.
	if v.ErrOp == nil || v.ErrOp.Label != "shop.buy" || v.ErrOp.Value != "40 server errors" {
		t.Errorf("most errors = %+v", v.ErrOp)
	}
	if len(v.Spark) != 4 || v.Spark[0] != 1 || v.SparkOK[1] || v.SparkOK[2] || !v.SparkOK[3] || v.Spark[3] != 2 {
		t.Errorf("spark = %v %v", v.Spark, v.SparkOK)
	}
	// The minutes with no row break the line: no fake zeros.
	svg := string(stripSpark([]float64{1, 2, 0, 0, 2, 1}, []bool{true, true, false, false, true, true}, "calls <x>"))
	if strings.Count(svg, "<polyline") != 2 || !strings.Contains(svg, `aria-label="calls &lt;x&gt;, highest 2.00"`) || strings.Contains(svg, ",37.0 ") {
		t.Errorf("spark with a gap: %s", svg)
	}
	if svg := string(stripSpark([]float64{1}, []bool{true}, "c")); !strings.Contains(svg, "not enough minutes yet") {
		t.Errorf("one minute: %s", svg)
	}
	// No server errors: no operation; too few calls everywhere: no slowest.
	v = buildStrip([]store.OpTotal{opTotal("a", "b", 5, 1, 0, 1, nil, tb(1, 5))}, nil, from, now, true)
	if v.ErrOp != nil || v.SlowOp != nil || v.Spark != nil {
		t.Errorf("quiet = %+v", v)
	}
}

// The strip of the fleet page: its own card that htmx fills; the fragment with no data, with data, from
// the cache for 30 seconds; the role rule.
func TestMetricsStrip(t *testing.T) {
	var mu sync.Mutex
	clock := time.Now().UTC().Truncate(time.Minute).Add(10 * time.Second) // +31 s below stays in the same minute
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	ts, st := testServerAt(t, metricsFleet(t, "sk1"), now)
	cleanOps(t, st)
	ctx := context.Background()

	// Not signed in: htmx gets 401 and a redirect header, never a sign-in page to swap in.
	req, _ := http.NewRequest("GET", ts.URL+"/fragments/metrics-strip", nil)
	req.Header.Set("HX-Request", "true")
	res, err := client(t).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 401 || res.Header.Get("HX-Redirect") != "/login" {
		t.Errorf("not signed in: %d %q", res.StatusCode, res.Header.Get("HX-Redirect"))
	}
	c, _ := signIn(t, ts, st, "vic", RoleViewer)

	// The fleet page: a card that asks for the fragment on load and every 60 seconds; the live part has no strip.
	_, page := get(c, ts.URL, "/")
	if !strings.Contains(page, `<section class="card metrics-strip" aria-labelledby="strip-title" hx-get="/fragments/metrics-strip" hx-trigger="load, every 60s" hx-swap="innerHTML">`) {
		t.Error("the fleet page has no strip card")
	}
	if i, j := strings.Index(page, `id="live"`), strings.Index(page, `metrics-strip`); i < 0 || j < 0 || strings.Contains(page[i:strings.Index(page, `id="recent-changes"`)], "metrics-strip") {
		t.Error("the strip is inside the live part")
	}

	// No data, history off (the test server): one short empty line, no error.
	res, frag := get(c, ts.URL, "/fragments/metrics-strip")
	if res.StatusCode != 200 || !strings.Contains(frag, `<p class="empty">History is switched off, so the dashboard stores no metrics.</p>`) || strings.Contains(frag, `class="err"`) ||
		strings.Contains(frag, "<html") {
		t.Errorf("empty strip: %d\n%s", res.StatusCode, frag)
	}

	// Data: the last hour of the whole fleet. The cache still has the empty strip for 30 seconds.
	m := clock.Truncate(time.Minute)
	var in []store.OpSample
	for i := 0; i < 70; i++ {
		in = append(in,
			store.OpSample{Kernel: "sk1", Feature: "shop", Op: "buy", Minute: m.Add(-time.Duration(i) * time.Minute), SpanSeconds: 60, Calls: 60, E5: 3, SumSeconds: 3, Bounds: testBounds, Buckets: tb(5, 60)},
			store.OpSample{Kernel: "sk1", Feature: "shop", Op: "report", Minute: m.Add(-time.Duration(i) * time.Minute), SpanSeconds: 60, Calls: 30, SumSeconds: 30, Bounds: testBounds, Buckets: tb(8, 30)},
			store.OpSample{Kernel: "gone", Feature: "x", Op: "y", Minute: m.Add(-time.Duration(i) * time.Minute), SpanSeconds: 60, Calls: 10, SumSeconds: 0.1, Bounds: testBounds, Buckets: tb(0, 10)})
	}
	if err := st.AddOpSamples(ctx, in); err != nil {
		t.Fatal(err)
	}
	if _, frag = get(c, ts.URL, "/fragments/metrics-strip"); !strings.Contains(frag, "History is switched off") {
		t.Error("the strip did not come from the cache")
	}
	mu.Lock()
	clock = clock.Add(31 * time.Second)
	mu.Unlock()
	_, frag = get(c, ts.URL, "/fragments/metrics-strip")
	for _, want := range []string{`<h2 id="strip-title">Metrics, last hour</h2><a href="/metrics?kernel=all&amp;range=1h">Open metrics</a>`,
		`<dt>Calls</dt><dd>6,000</dd>`, // 60 minutes x 100 calls, every kernel
		`<dt>Error rate (5xx)</dt><dd>3 %</dd>`,
		`Slowest operation: <a class="mono" href="/metrics?kernel=all&amp;op=shop.report&amp;range=1h">shop.report</a>`,
		`Most server errors: <a class="mono" href="/metrics?kernel=all&amp;op=shop.buy&amp;range=1h">shop.buy</a> <span class="muted">(180 server errors)</span>`,
		`<svg class="spark"`, "500 ms to 1 s"} {
		if !strings.Contains(frag, want) {
			t.Errorf("the strip has no %s\n%s", want, frag)
		}
	}
	if strings.Contains(frag, " style=") || strings.Contains(frag, "<script") {
		t.Error("a style attribute or a script")
	}

	// Someone who must change the password gets a redirect header for htmx, not the strip.
	h, _ := auth.HashPassword("first-password-long-enough")
	if _, err := st.CreateUser(ctx, "newbie", h, RoleViewer, true); err != nil {
		t.Fatal(err)
	}
	nc := client(t)
	post(nc, ts.URL, "/login", map[string][]string{"username": {"newbie"}, "password": {"first-password-long-enough"}})
	if res, body := get(nc, ts.URL, "/fragments/metrics-strip"); res.StatusCode != 204 || res.Header.Get("HX-Redirect") != "/account/password" || body != "" {
		t.Errorf("must change: %d %q", res.StatusCode, res.Header.Get("HX-Redirect"))
	}
}
