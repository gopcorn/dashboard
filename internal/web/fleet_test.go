package web

import (
	"bytes"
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
)

// hello gives a state a version and a config, as the first event of its stream does.
func hello(st fleet.State, version, config string) fleet.State {
	st.Hello.Version, st.Hello.ConfigHash = version, config
	return st
}

// history gives a state one point a second with these call rates (5xx is a tenth of the calls), and the last one as its total.
func history(st fleet.State, calls ...float64) fleet.State {
	t0 := time.Unix(1_700_000_000, 0)
	for i, c := range calls {
		st.History = append(st.History, fleet.Point{T: t0.Add(time.Duration(i) * time.Second), Rate: fleet.Rate{Calls: c, C5: c / 10}})
	}
	if len(calls) > 0 {
		st.Total = st.History[len(st.History)-1].Rate
	}
	return st
}

func downState(name, lastError string) fleet.State {
	return fleet.State{Name: name, LastError: lastError}
}

func TestHealthOf(t *testing.T) {
	now := time.Now()
	a, b := hello(up("a", now, 0), "v1", "cfg1"), hello(up("b", now, 0), "v1", "cfg1")
	for _, tc := range []struct {
		name   string
		states []fleet.State
		want   banner
	}{
		{"all up and nothing else", []fleet.State{a, b},
			banner{Class: "ok", Icon: "check", Title: "All kernels are healthy"}},
		{"one down", []fleet.State{a, b, downState("c", "connection refused")},
			banner{Class: "bad", Icon: "alert", Title: "1 thing needs attention now", Cause: "c is down.", Href: "/kernels/c", Link: "Open c"}},
		{"alerts only", []fleet.State{hello(up("a", now, 2), "v1", "cfg1"), b},
			banner{Class: "bad", Icon: "alert", Title: "1 thing needs attention now", Cause: "2 alerts fire on a.", Href: "/alerts", Link: "Open the alerts"}},
		{"drift only", []fleet.State{a, b, hello(up("c", now, 0), "v1", "cfg2")},
			banner{Class: "warn", Icon: "warn", Title: "1 thing needs attention now", Cause: "c runs another config than most kernels.", Href: "#fleet-table", Link: "See the table"}},
		{"stale only", []fleet.State{a, hello(up("s", now.Add(-9*time.Second), 0), "v1", "cfg1")},
			banner{Class: "warn", Icon: "warn", Title: "1 thing needs attention now", Cause: "s sends no numbers.", Href: "/kernels/s", Link: "Open s"}},
		{"several things at once", []fleet.State{hello(up("a", now, 1), "v1", "cfg1"), b, hello(up("c", now, 0), "v2", "cfg1"), downState("d", "")},
			banner{Class: "bad", Icon: "alert", Title: "3 things need attention now", Cause: "d is down.", Href: "/kernels/d", Link: "Open d"}},
		{"no kernels set up", nil,
			banner{Icon: "info", Title: "No kernels are set up", Cause: "Add the kernels to the kernels file of the dashboard.", Href: docsKernels, Link: "Read how to set up kernels"}},
	} {
		if got := buildFleet(tc.states, now).Health; got != tc.want {
			t.Errorf("%s:\ngot  %+v\nwant %+v", tc.name, got, tc.want)
		}
	}
}

func TestAttentionList(t *testing.T) {
	now := time.Now()
	ready := func(st fleet.State) fleet.State { return hello(st, "v1", "cfg-aaaa-bbbb-cccc") }
	draining := ready(up("d", now, 0))
	draining.Snap.Draining = true
	notReady := ready(up("f", now, 0))
	notReady.Snap.Ready = false
	v := buildFleet([]fleet.State{
		ready(up("a", now, 1)),
		downState("b", "dial tcp: connection refused"),
		ready(up("c", now.Add(-10*time.Second), 3)), // stale: its alerts do not count
		draining,
		hello(up("e", now, 0), "v2", "cfg-other"),
		notReady,
	}, now)
	want := []attention{
		{Kind: "down", Class: "bad", Kernel: "b", Text: "b is down.", Detail: "dial tcp: connection refused", Href: "/kernels/b", Link: "Open b"},
		{Kind: "alerts", Class: "bad", Kernel: "a", Text: "1 alert fires on a.", Detail: "The alerts page shows which rule fires.", Href: "/alerts", Link: "Open the alerts"},
		{Kind: "stale", Class: "warn", Kernel: "c", Text: "c sends no numbers.", Detail: "No numbers came for 10 seconds.", Href: "/kernels/c", Link: "Open c"},
		{Kind: "not ready", Class: "bad", Kernel: "f", Text: "f is not ready.", Detail: "The kernel is not ready to take calls.", Href: "/kernels/f", Link: "Open f"},
		{Kind: "draining", Class: "warn", Kernel: "d", Text: "d is draining.", Detail: "The kernel is draining: it takes no new calls.", Href: "/kernels/d", Link: "Open d"},
		{Kind: "differs", Class: "warn", Kernel: "e", Text: "e runs another version and config than most kernels.", Detail: "Most kernels run v1 with config cfg-aaaa-b.", Href: "/kernels/e", Link: "Open e"},
	}
	if len(v.Attention) != len(want) {
		t.Fatalf("got %d items, want %d: %+v", len(v.Attention), len(want), v.Attention)
	}
	for i := range want {
		if v.Attention[i] != want[i] {
			t.Errorf("item %d:\ngot  %+v\nwant %+v", i, v.Attention[i], want[i])
		}
	}
	if v.Health.Title != "6 things need attention now" {
		t.Errorf("banner title %q", v.Health.Title)
	}
	// A down kernel with no error text still says why.
	if r := buildFleet([]fleet.State{downState("x", "")}, now).Rows[0]; r.Reason != "The dashboard cannot reach this kernel." {
		t.Errorf("reason %q", r.Reason)
	}
	if got := buildFleet([]fleet.State{ready(up("a", now, 0))}, now).Attention; len(got) != 0 {
		t.Errorf("a healthy fleet has items: %+v", got)
	}
}

func TestFleetTiles(t *testing.T) {
	now := time.Now()
	a := history(hello(up("a", now, 2), "v1", "cfg1"), 1, 2, 3)
	b := history(hello(up("b", now, 0), "v1", "cfg2"), 10, 20)
	c := history(hello(up("c", now, 1), "v1", "cfg1"), 4, 5, 6, 7)
	down := history(downState("d", "refused"), 100, 100, 100) // its old numbers do not count
	v := buildFleet([]fleet.State{a, b, c, down}, now)
	if v.Up != 3 || v.Total != 4 || v.Firing != 3 || v.Drift != 1 {
		t.Errorf("up %d total %d firing %d drift %d", v.Up, v.Total, v.Firing, v.Drift)
	}
	if v.Calls != 30 || v.C5 < 2.99 || v.C5 > 3.01 {
		t.Errorf("calls %v 5xx %v", v.Calls, v.C5)
	}
	// Aligned at the newest point: c 4 5 6 7, a 1 2 3, b 10 20.
	if fmt.Sprint(v.CallsTrend) != "[4 6 18 30]" {
		t.Errorf("calls trend %v", v.CallsTrend)
	}
	if last := v.C5Trend[len(v.C5Trend)-1]; last < 2.99 || last > 3.01 {
		t.Errorf("5xx trend ends at %v, want the tile value 3", last)
	}
	long := make([]float64, 200)
	for i := range long {
		long[i] = float64(i)
	}
	if tr := buildFleet([]fleet.State{history(up("l", now, 0), long...)}, now).CallsTrend; len(tr) != trendPoints || tr[0] != 80 || tr[trendPoints-1] != 199 {
		t.Errorf("long trend: %d points, from %v to %v", len(tr), tr[0], tr[len(tr)-1])
	}
	if tr := buildFleet(nil, now).CallsTrend; len(tr) != 0 {
		t.Errorf("trend with no kernel: %v", tr)
	}

	// The tiles as the stream draws them.
	pages, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	draw := func(v fleetView) string {
		var buf bytes.Buffer
		if err := pages["fleet"].ExecuteTemplate(&buf, "fleet_body", map[string]any{"V": v}); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	html := draw(v)
	for _, want := range []string{
		`<div class="banner bad health">`, `<b class="banner-title" data-announce="fleet">4 things need attention now</b><span class="banner-cause">d is down. <a href="/kernels/d">Open d</a></span>`,
		`<div class="tile warn">`, `<section class="tiles fleet-tiles"`, `<span class="label">Kernels up</span>`, `<span class="value">3 / 4</span><span class="pill warn">needs attention</span>`, `<span class="sub">1 not up</span>`,
		`<span class="value">30.0</span>`, `aria-label="Calls a second, last 2 minutes, highest 30.00"`, `<svg class="trend bad"`,
		`<span class="label">Alerts firing</span>`, `<span class="value">3</span><span class="pill bad">needs attention</span></div>`,
		`<span class="value">1</span><span class="pill warn">needs attention</span>`,
		`id="fleet-table"`, `<span class="pill s" data-s="down">down</span><div class="reason small">refused</div>`, `<a href="/kernels/b"><b>b</b></a>`,
		`<span class="pill bad">down</span><div class="list-main"><span>d is down.</span><span class="muted small">refused</span></div><a class="list-link" href="/kernels/d">Open d</a>`,
		`<span>2 alerts fire on a.</span>`, `<span>1 alert fires on c.</span>`, `<span>b runs another config than most kernels.</span>`,
		`<span class="muted small">4 items</span>`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("the fleet has no %s", want)
		}
	}
	for _, no := range []string{`style=`, `recent-changes`, `Nothing needs attention.`} {
		if strings.Contains(html, no) {
			t.Errorf("the fleet has %s", no)
		}
	}
	calm := draw(buildFleet([]fleet.State{history(hello(up("a", now, 0), "v1", "c"), 1, 2)}, now))
	for _, want := range []string{`<div class="banner ok health">`, `All kernels are healthy`, `<div class="tile">`, `<span class="sub">All kernels are up.</span>`, `No rule fires now.`, `<p class="empty">Nothing needs attention.</p>`} {
		if !strings.Contains(calm, want) {
			t.Errorf("the calm fleet has no %s", want)
		}
	}
	if strings.Contains(calm, "needs attention</span>") {
		t.Error("a calm tile has the mark")
	}
	empty := draw(buildFleet(nil, now))
	for _, want := range []string{`<div class="banner health">`, `No kernels are set up`, `<a href="` + docsKernels + `">Read how to set up kernels</a>`, `<p class="empty">Add kernels to the file that <code>DASHBOARD_KERNELS_FILE</code> names`, `Nothing needs attention.`} {
		if !strings.Contains(empty, want) {
			t.Errorf("the empty fleet has no %s", want)
		}
	}
	if strings.Contains(empty, `class="tiles"`) {
		t.Error("the empty fleet has tiles")
	}
}

// The "Recent changes" card: the newest 8 entries of the audit log, on the page and in a fragment that needs a sign-in.
func TestRecentChangesFragment(t *testing.T) {
	ts, st := testServer(t)
	ctx := context.Background()

	anon := client(t)
	if res, _ := get(anon, ts.URL, "/fragments/changes"); res.StatusCode != 303 || !strings.HasSuffix(res.Header.Get("Location"), "/login") {
		t.Errorf("fragment, not signed in: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	req, _ := http.NewRequest("GET", ts.URL+"/fragments/changes", nil)
	req.Header.Set("HX-Request", "true")
	res, err := anon.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 401 || res.Header.Get("HX-Redirect") != "/login" {
		t.Errorf("htmx fragment, not signed in: %d %q", res.StatusCode, res.Header.Get("HX-Redirect"))
	}

	h, _ := auth.HashPassword("viewer-password-long-enough")
	if _, err := st.CreateUser(ctx, "vera", h, RoleViewer, false); err != nil {
		t.Fatal(err)
	}
	c := client(t)
	if res := post(c, ts.URL, "/login", url.Values{"username": {"vera"}, "password": {"viewer-password-long-enough"}}); res.StatusCode != 303 {
		t.Fatalf("sign-in: %d", res.StatusCode)
	}
	_, frag := get(c, ts.URL, "/fragments/changes")
	if !strings.Contains(frag, "<b>vera</b> <span class=\"mono\">login.ok</span>") {
		t.Errorf("the sign-in is not in the card:\n%s", frag)
	}
	for i := 0; i < 10; i++ {
		if err := st.AddAudit(ctx, "admin", fmt.Sprintf("test.%d", i), fmt.Sprintf("target-%d", i), "127.0.0.1", nil); err != nil {
			t.Fatal(err)
		}
	}
	res, frag = get(c, ts.URL, "/fragments/changes")
	if res.StatusCode != 200 {
		t.Fatalf("fragment: %d", res.StatusCode)
	}
	for _, want := range []string{
		`<section class="card changes" id="recent-changes" aria-labelledby="changes-title" hx-get="/fragments/changes" hx-trigger="every 10s" hx-swap="outerHTML">`,
		`<a href="/audit">All changes</a>`,
		`<b>admin</b> <span class="mono">test.9</span> <span class="muted">on</span> target-9`, `test.2`,
	} {
		if !strings.Contains(frag, want) {
			t.Errorf("the fragment has no %s:\n%s", want, frag)
		}
	}
	if !regexp.MustCompile(`<time class="muted small" datetime="[0-9T:Z-]+" title="[0-9: -]+ UTC">(now|\d+s ago)</time>`).MatchString(frag) {
		t.Errorf("no relative time with the exact UTC time in the title:\n%s", frag)
	}
	if n := strings.Count(frag, "<li>"); n != 8 {
		t.Errorf("%d entries, want 8", n)
	}
	if strings.Contains(frag, "test.1<") || strings.Contains(frag, "login.ok") || strings.Contains(frag, "<html") {
		t.Errorf("the fragment has old entries or the layout:\n%s", frag)
	}

	// The page has the card, outside the part that the stream draws.
	_, page := get(c, ts.URL, "/")
	live := strings.Index(page, `sse-connect="/live/fleet"`)
	card := strings.Index(page, `id="recent-changes"`)
	if live < 0 || card < 0 || strings.Count(page, `id="recent-changes"`) != 1 {
		t.Fatalf("the fleet page has no stream or no card (%d, %d)", live, card)
	}
	if strings.Contains(page, ` style=`) {
		t.Error("the fleet page has a style attribute")
	}

	// Someone who must change the password gets no entries, and htmx goes to the password page.
	h2, _ := auth.HashPassword("one-time-password-long")
	if _, err := st.CreateUser(ctx, "neo", h2, RoleViewer, true); err != nil {
		t.Fatal(err)
	}
	c2 := client(t)
	if res := post(c2, ts.URL, "/login", url.Values{"username": {"neo"}, "password": {"one-time-password-long"}}); res.StatusCode != 303 {
		t.Fatalf("sign-in: %d", res.StatusCode)
	}
	if res, body := get(c2, ts.URL, "/fragments/changes"); res.StatusCode != 204 || res.Header.Get("HX-Redirect") != "/account/password" || body != "" {
		t.Errorf("fragment with a one-time password: %d %q %q", res.StatusCode, res.Header.Get("HX-Redirect"), body)
	}
}
