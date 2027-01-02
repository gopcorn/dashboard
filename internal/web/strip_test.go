package web

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gopcorn/dashboard/internal/auth"
	"github.com/gopcorn/dashboard/internal/config"
	"github.com/gopcorn/dashboard/internal/store"
)

func TestBuildStrip(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 30, 0, time.UTC)
	from := now.Add(-time.Hour)
	if v := buildStrip(nil, from, now, true); v.HasData || !v.Enabled {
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
	v := buildStrip(totals, from, now, false)
	if !v.HasData || v.Calls != 1019 || v.ErrRate != share(80, 1019) || !v.High || v.Covered != "1 hour" || !v.P95.OK {
		t.Errorf("strip = %+v", v)
	}
	// Every operation, the most calls first, with the rule of the metrics page for a high error rate.
	if len(v.Ops) != 3 || v.Ops[0].Label != "wallet.debit" || v.Ops[1].Label != "shop.buy" || v.Ops[2].Label != "shop.report" ||
		!v.Ops[0].High || !v.Ops[1].High || v.Ops[2].High {
		t.Errorf("operations = %+v", v.Ops)
	}
}

// The busiest operations card: it comes with the overview and then asks for its fragment every 30 seconds. The
// fragment reads the stored hour through the cache of 30 seconds, and that read gives the live stream its numbers.
func TestBusiestFragment(t *testing.T) {
	var mu sync.Mutex
	clock := time.Now().UTC().Truncate(time.Minute).Add(10 * time.Second) // +31 s below stays in the same minute
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	ts, st := testServerAt(t, metricsFleet(t, "sk1"), now)
	cleanOps(t, st)
	ctx := context.Background()

	// Not signed in: htmx gets 401 and a redirect header, never a sign-in page to swap in.
	req, _ := http.NewRequest("GET", ts.URL+"/fragments/busiest", nil)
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

	// The overview: the card asks for the fragment every 30 seconds; the live part has no card.
	res, page := get(c, ts.URL, "/")
	if res.StatusCode != 200 || !strings.Contains(page, `<section class="card busiest" id="busiest" aria-labelledby="busiest-title" hx-get="/fragments/busiest" hx-trigger="every 30s" hx-swap="outerHTML">`) {
		t.Errorf("the overview has no busiest card: %d", res.StatusCode)
	}
	if i, j := strings.Index(page, `id="live"`), strings.Index(page, `class="ov-main"`); i < 0 || j < i || strings.Contains(page[i:j], "busiest") {
		t.Error("the card is inside the live part")
	}
	// The card is under the traffic card in the wide column; the lists are in the narrow column.
	if m, h, b, s := strings.Index(page, `class="ov-main"`), strings.Index(page, `id="history-title"`), strings.Index(page, `id="busiest"`), strings.Index(page, `class="ov-side"`); m < 0 || !(m < h && h < b && b < s) || s > strings.Index(page, `id="attention"`) {
		t.Errorf("the busiest card is not under the traffic card in the wide column (%d, %d, %d, %d)", m, h, b, s)
	}

	// No data, history off (the test server), the kernel is not up: one short empty line, no error.
	res, frag := get(c, ts.URL, "/fragments/busiest")
	if res.StatusCode != 200 || !strings.Contains(frag, `<p class="empty">No calls yet.</p>`) || strings.Contains(frag, `class="err"`) || strings.Contains(frag, "<html") {
		t.Errorf("empty card: %d\n%s", res.StatusCode, frag)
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
	if _, frag = get(c, ts.URL, "/fragments/busiest"); !strings.Contains(frag, "No calls yet.") {
		t.Error("the card did not come from the cache")
	}
	mu.Lock()
	clock = clock.Add(31 * time.Second)
	mu.Unlock()
	_, frag = get(c, ts.URL, "/fragments/busiest")
	for _, want := range []string{`<h2 id="busiest-title">Busiest operations</h2><a href="/operations">All operations</a>`,
		`<th scope="col" class="num">Calls/s</th>`,
		`<tr><td><a class="mono" href="/operations/shop/buy">shop.buy</a></td><td class="num">1.0`, `</td><td class="num"><span class="badtext">5 %</span></td>`, // 60 calls a minute, 3 server errors
		`<a class="mono" href="/operations/shop/report">shop.report</a></td><td class="num">0.5`, `</td><td class="num">0 %</td>`,
		`<a class="mono" href="/operations/x/y">x.y</a>`,
		`From the stored minutes of the last hour, all kernels.`} {
		if !strings.Contains(frag, want) {
			t.Errorf("the card has no %s\n%s", want, frag)
		}
	}
	if strings.Index(frag, "shop.buy") > strings.Index(frag, "shop.report") || strings.Index(frag, "shop.report") > strings.Index(frag, "x.y") {
		t.Error("the operations are not in the order of their calls")
	}
	if strings.Contains(frag, " style=") || strings.Contains(frag, "<script") {
		t.Error("a style attribute or a script")
	}
	// The overview now reads the stored hour: the p95 says where it comes from, and the operation that fails often needs attention.
	_, page = get(c, ts.URL, "/")
	for _, want := range []string{`<span class="sub">From the stored minutes of the last hour.</span>`, `<span>shop.buy fails often.</span>`,
		`5 % of its calls in the last hour ended with a server error.`, `<a class="list-link" href="/metrics?kernel=all&amp;op=shop.buy&amp;range=1h">Open the metrics</a>`} {
		if !strings.Contains(page, want) {
			t.Errorf("the overview has no %s", want)
		}
	}

	// Someone who must change the password gets a redirect header for htmx, not the card.
	h, _ := auth.HashPassword("first-password-long-enough")
	if _, err := st.CreateUser(ctx, "newbie", h, RoleViewer, true); err != nil {
		t.Fatal(err)
	}
	nc := client(t)
	post(nc, ts.URL, "/login", map[string][]string{"username": {"newbie"}, "password": {"first-password-long-enough"}})
	if res, body := get(nc, ts.URL, "/fragments/busiest"); res.StatusCode != 204 || res.Header.Get("HX-Redirect") != "/account/password" || body != "" {
		t.Errorf("must change: %d %q", res.StatusCode, res.Header.Get("HX-Redirect"))
	}
}

// The live stream reads the newest strip from memory, and stops using it when it is too old.
func TestLastStrip(t *testing.T) {
	var mu sync.Mutex
	clock := time.Now()
	s := &Server{cfg: &config.Config{HistoryOn: true}, now: func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }}
	if v := s.lastStrip(); v.HasData || !v.Enabled {
		t.Errorf("before a read: %+v", v)
	}
	s.stripC.shown.Store(&shownStrip{stripView{HasData: true, Calls: 5}, clock})
	if v := s.lastStrip(); !v.HasData || v.Calls != 5 {
		t.Errorf("after a read: %+v", v)
	}
	mu.Lock()
	clock = clock.Add(shownMaxAge + time.Second)
	mu.Unlock()
	if v := s.lastStrip(); v.HasData {
		t.Errorf("too old: %+v", v)
	}
}
