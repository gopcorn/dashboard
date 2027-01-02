package web

import (
	"bufio"
	"bytes"
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gopcorn/dashboard/internal/auth"
	"github.com/gopcorn/dashboard/internal/fleet"
)

// The view of one kernel compares it with the whole fleet, and the live part draws the header, the tiles
// and the lower cards, but never the history card.
func TestKernelLiveFragment(t *testing.T) {
	now := time.Now()
	on := fleet.FeatureTotals{Name: "orders", Enabled: true, Circuit: "closed", Calls: 12345}
	off := fleet.FeatureTotals{Name: "wallet"}
	a := history(hello(up("a", now, 0, on), "v1", "cfg-aaaa-bbbb"), 1, 2, 3)
	b := history(hello(up("b", now, 2, on, off), "v1", "cfg-other-cccc"), 4, 5)
	b.Rates = map[string]fleet.Rate{"orders": {Calls: 5, C4: 0.25, C5: 0.5}}
	b.Failures = []fleet.Failure{{Kernel: "b", Time: now, Feature: "orders", Op: "create", Status: 503, RequestID: "req-1"}}
	c := hello(up("c", now, 0, on), "v1", "cfg-aaaa-bbbb")
	d := history(downState("d", "dial tcp: connection refused"), 3, 4)
	states := []fleet.State{a, b, c, d}

	if _, ok := buildKernel(states, "nope", now); ok {
		t.Error("a kernel that does not exist has a view")
	}
	v, ok := buildKernel(states, "b", now)
	if !ok || !v.Row.ConfigDrift || v.Row.VersionDrift || v.MajConfig != "cfg-aaaa-bbbb" {
		t.Fatalf("b: ok %v, drift %v/%v, majority %q", ok, v.Row.VersionDrift, v.Row.ConfigDrift, v.MajConfig)
	}
	if len(v.CallsTrend) != 2 || v.CallsTrend[1] != 5 {
		t.Errorf("calls trend %v", v.CallsTrend)
	}

	pages, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	draw := func(v *kernelView) string {
		t.Helper()
		v.OOB = true
		var buf bytes.Buffer
		if err := pages["kernel"].ExecuteTemplate(&buf, "kernel_body", map[string]any{"V": v, "Name": v.Row.S.Name}); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	html := draw(v)
	for _, want := range []string{
		`<h1 id="kernel-title">b</h1>`, `<span class="pill s" data-s="up">up</span>`,
		`<span class="mono" title="cfg-other-cccc">cfg-other-</span> <span class="pill warn" title="Most kernels run config cfg-aaaa-b">differs</span>`,
		`Most kernels run version <b class="mono">v1</b> with config <span class="mono">cfg-aaaa-b</span>.`,
		`<section class="tiles kernel-tiles" id="kernel-tiles" aria-label="Kernel numbers" hx-swap-oob="true">`,
		`<span class="label">Calls a second</span>`, `<span class="value">5.00</span>`, `<svg class="trend bad"`,
		`<span class="label">Alerts firing</span>`, `<span class="value">2</span><span class="pill bad">needs attention</span>`,
		`<span class="value">1 / 2</span><span class="pill warn">needs attention</span>`, `<span class="sub">1 off</span>`,
		`<div class="kernel-lower" id="kernel-lower" hx-swap-oob="true">`,
		`<span class="pill ok">on</span>`, `<span class="pill off">off</span>`, `<span class="pill c" data-c="closed">closed</span>`,
		`<td class="num">0.25</td>`, `<td class="num"><span class="badtext">0.50</span></td>`, `<td class="num">12,345</td>`,
		`<a href="/?kernel=b&amp;feature=orders&amp;range=1h">History<span class="sr-only"> of orders</span></a>`,
		`<a href="/logs?level=error&amp;kernel=b">All failures</a>`, `<td class="num"><span class="badtext">503</span></td>`,
		`No audit events since the dashboard connected.`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("the live part of b has no %s", want)
		}
	}
	for _, no := range []string{`history-title`, `class="card history"`, `hx-get`, ` style=`, `role="alert"`, `kernel-reason`} {
		if strings.Contains(html, no) {
			t.Errorf("the live part of b has %s", no)
		}
	}

	// A kernel that is down: the reason, no uptime, the empty states.
	v, _ = buildKernel(states, "d", now)
	html = draw(v)
	for _, want := range []string{
		`<span class="pill s" data-s="down">down</span>`, `<div class="banner bad kernel-reason">`, `<p>dial tcp: connection refused</p>`,
		`<span class="sr-only">down</span>`, `The kernel is down.`, `The last value. The kernel is down.`, `The kernel sends no features.`,
		`<p class="empty">This kernel sends no features.`, `<p class="empty">No failed calls since the dashboard connected.`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("the live part of d has no %s", want)
		}
	}
	if strings.Contains(html, "differs") {
		t.Error("a kernel that is down has the mark differs")
	}
	// A calm kernel: no marks.
	v, _ = buildKernel(states, "c", now)
	if html = draw(v); strings.Contains(html, "needs attention") || strings.Contains(html, "differs") || !strings.Contains(html, "All features are on.") {
		t.Error("the calm kernel c has a mark")
	}
}

// The page of a kernel: the header, the tiles and the history card for this kernel. The stream has no history card.
func TestKernelPage(t *testing.T) {
	fl := fleet.NewFleet(nil)
	for _, name := range []string{"kp1", "kp2"} {
		n, err := fleet.New(fleet.Options{Name: name, URL: "http://127.0.0.1:1", Insecure: true})
		if err != nil {
			t.Fatal(err)
		}
		fl.Add(n)
	}
	ts, st := testServerWith(t, fl)
	ctx := context.Background()
	h, _ := auth.HashPassword("viewer-password-long-enough")
	if _, err := st.CreateUser(ctx, "vera", h, RoleViewer, false); err != nil {
		t.Fatal(err)
	}
	c := client(t)
	if res := post(c, ts.URL, "/login", url.Values{"username": {"vera"}, "password": {"viewer-password-long-enough"}}); res.StatusCode != 303 {
		t.Fatalf("sign-in: %d", res.StatusCode)
	}

	res, page := get(c, ts.URL, "/kernels/kp1")
	if res.StatusCode != 200 {
		t.Fatalf("kernel page: %d", res.StatusCode)
	}
	for _, want := range []string{
		`<title>kp1 · Dashboard</title>`, `<h1 id="kernel-title">kp1</h1>`, `<span class="pill s" data-s="down">down</span>`,
		`sse-connect="/live/kernels/kp1"`, `<div id="live" sse-swap="update">`,
		`<section class="tiles kernel-tiles" id="kernel-tiles" aria-label="Kernel numbers">`, `<span class="label">Server errors a second</span>`,
		`<section class="card history" aria-labelledby="history-title">`, `<h2 id="history-title">History</h2>`,
		`<a class="chip" href="/kernels/kp1?range=1h" aria-current="true">1 hour</a>`, `<a class="chip" href="/kernels/kp1?range=15m">15 min</a>`,
		`<form method="get" action="/kernels/kp1" class="inline history-filters">`,
		`<div class="kernel-lower" id="kernel-lower">`,
		`<a href="/settings/runtime?kernel=kp1">Limits</a>`, `<a href="/logs?level=error&amp;kernel=kp1">All failures</a>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the kernel page has no %s", want)
		}
	}
	for _, no := range []string{` style=`, `<select name="kernel"`, `hx-swap-oob`} {
		if strings.Contains(page, no) {
			t.Errorf("the kernel page has %s", no)
		}
	}
	// The order on the page: header, tiles, history, features.
	if i, j, k, l := strings.Index(page, `id="kernel-title"`), strings.Index(page, `id="kernel-tiles"`), strings.Index(page, `id="history-title"`), strings.Index(page, `id="features-title"`); !(i < j && j < k && k < l) {
		t.Errorf("the cards are not in order: %d %d %d %d", i, j, k, l)
	}
	if _, page := get(c, ts.URL, "/kernels/kp1?range=6h&feature=orders&kernel=kp2"); !strings.Contains(page, `<h2 id="history-title">History / orders</h2>`) ||
		!strings.Contains(page, `<a class="chip" href="/kernels/kp1?feature=orders&amp;range=6h" aria-current="true">6 hours</a>`) {
		t.Error("the history card of kp1 does not keep the feature or takes the kernel of the query")
	}

	if res, _ := get(c, ts.URL, "/kernels/nope"); res.StatusCode != 404 {
		t.Errorf("unknown kernel: %d", res.StatusCode)
	}
	if res, _ := get(c, ts.URL, "/live/kernels/nope"); res.StatusCode != 404 {
		t.Errorf("unknown kernel, stream: %d", res.StatusCode)
	}

	// The first event of the stream.
	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(sctx, "GET", ts.URL+"/live/kernels/kp1", nil)
	sres, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer sres.Body.Close()
	if sres.StatusCode != 200 || !strings.HasPrefix(sres.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream: %d %s", sres.StatusCode, sres.Header.Get("Content-Type"))
	}
	var ev strings.Builder
	sc := bufio.NewScanner(sres.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() && sc.Text() != "" {
		ev.WriteString(sc.Text() + "\n")
	}
	event := ev.String()
	for _, want := range []string{"event: update\n", `<h1 id="kernel-title">kp1</h1>`, `id="kernel-tiles" aria-label="Kernel numbers" hx-swap-oob="true"`, `id="kernel-lower" hx-swap-oob="true"`} {
		if !strings.Contains(event, want) {
			t.Errorf("the stream has no %s:\n%s", want, event)
		}
	}
	for _, no := range []string{`history`, `<html`, `kernel-links`} {
		if strings.Contains(event, no) {
			t.Errorf("the stream has %s", no)
		}
	}
}
