package web

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gopcorn/dashboard/internal/auth"
	"github.com/gopcorn/dashboard/internal/config"
	"github.com/gopcorn/dashboard/internal/fleet"
)

// pageServer has the templates but no database: enough for the sign-in page.
func pageServer(t *testing.T) http.Handler {
	t.Helper()
	s := &Server{cfg: &config.Config{Dev: true, Origin: "http://localhost:1"}, log: slog.New(slog.NewTextHandler(io.Discard, nil)), now: time.Now}
	var err error
	if s.pages, err = parseTemplates(); err != nil {
		t.Fatal(err)
	}
	s.routes()
	return s.Handler()
}

// The server draws the theme and the density from their cookies, so the first paint is right.
// Only the exact allowed values count.
func TestThemeAndDensityCookies(t *testing.T) {
	h := pageServer(t)
	for _, tc := range []struct {
		cookies []*http.Cookie
		want    string
	}{
		{nil, `<html lang="en" data-theme="gopcorn">`},
		{[]*http.Cookie{{Name: "theme", Value: "night"}}, `<html lang="en" data-theme="night">`},
		{[]*http.Cookie{{Name: "theme", Value: "ocean"}, {Name: "density", Value: "compact"}}, `<html lang="en" data-theme="gopcorn" data-density="compact">`},
		{[]*http.Cookie{{Name: "theme", Value: "forest"}}, `<html lang="en" data-theme="gopcorn">`},
		// Older versions had other themes (ocean and forest too). The dark ones move to night, the light ones to the default.
		{[]*http.Cookie{{Name: "theme", Value: "graphite"}}, `<html lang="en" data-theme="night">`},
		{[]*http.Cookie{{Name: "theme", Value: "neumorphic"}}, `<html lang="en" data-theme="gopcorn">`},
		{[]*http.Cookie{{Name: "theme", Value: "ink"}}, `<html lang="en" data-theme="gopcorn">`},
		{[]*http.Cookie{{Name: "theme", Value: "dark"}}, `<html lang="en" data-theme="night">`},
		{[]*http.Cookie{{Name: "theme", Value: "light"}}, `<html lang="en" data-theme="gopcorn">`},
		{[]*http.Cookie{{Name: "density", Value: "compact"}}, `<html lang="en" data-theme="gopcorn" data-density="compact">`},
		// Anything else gives the default.
		{[]*http.Cookie{{Name: "theme", Value: "Night"}, {Name: "density", Value: "comfortable"}}, `<html lang="en" data-theme="gopcorn">`},
		{[]*http.Cookie{{Name: "theme", Value: "blue"}, {Name: "density", Value: "compact2"}}, `<html lang="en" data-theme="gopcorn">`},
		{[]*http.Cookie{{Name: "theme", Value: `night" onload="x`}}, `<html lang="en" data-theme="gopcorn">`},
	} {
		req := httptest.NewRequest("GET", "/login", nil)
		for _, c := range tc.cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), tc.want+"\n") {
			t.Errorf("cookies %v: %d, want %s in\n%.200s", tc.cookies, rec.Code, tc.want, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "rail-fleet") || strings.Contains(rec.Body.String(), "badge-") {
			t.Errorf("the sign-in page shows the rail numbers")
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/login", nil))
	if !strings.Contains(rec.Body.String(), `<script src="/static/prefs.js?v=`) {
		t.Error("the page does not load prefs.js")
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/static/prefs.js", nil))
	if rec.Code != 200 || !strings.Contains(rec.Header().Get("Content-Type"), "javascript") || strings.Contains(rec.Body.String(), "eval(") {
		t.Errorf("prefs.js: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
}

func up(name string, now time.Time, firing int, features ...fleet.FeatureTotals) fleet.State {
	return fleet.State{Name: name, Connected: true, LastSeen: now, Snap: fleet.Snapshot{Ready: true, Firing: firing, Features: features}}
}

func TestBuildRail(t *testing.T) {
	now := time.Now()
	on := func(n string) fleet.FeatureTotals { return fleet.FeatureTotals{Name: n, Enabled: true} }
	off := func(n string) fleet.FeatureTotals { return fleet.FeatureTotals{Name: n} }
	stale := up("s", now.Add(-10*time.Second), 4, off("x"))
	down := fleet.State{Name: "d", Snap: fleet.Snapshot{Firing: 7, Features: []fleet.FeatureTotals{off("y")}}}
	for _, tc := range []struct {
		name   string
		states []fleet.State
		want   railView
	}{
		{"none", nil, railView{Live: "Offline", LiveClass: "bad"}},
		{"all up", []fleet.State{up("a", now, 2, on("shop"), off("wallet")), up("b", now, 1, off("shop"), off("orders"))},
			railView{Total: 2, Up: 2, Health: "ok", Firing: 3, FeaturesOff: 3, Live: "Live", LiveClass: "ok"}},
		{"one down", []fleet.State{up("a", now, 2, off("shop")), down},
			railView{Total: 2, Up: 1, Down: 1, Health: "warn", Firing: 2, FeaturesOff: 1, Live: "Live", LiveClass: "ok"}},
		{"only stale", []fleet.State{stale, down},
			railView{Total: 2, Down: 2, Health: "bad", Live: "Stale", LiveClass: "warn"}},
		{"all down", []fleet.State{down},
			railView{Total: 1, Down: 1, Health: "bad", Live: "Offline", LiveClass: "bad"}},
	} {
		if got := buildRail(tc.states, now); got != tc.want {
			t.Errorf("%s: got %+v\nwant %+v", tc.name, got, tc.want)
		}
	}
}

// A badge with 0 is hidden, and the fragment swaps the badges and the marker out of band.
func TestRailFragmentTemplate(t *testing.T) {
	pages, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	draw := func(v railView) string {
		var b bytes.Buffer
		if err := pages["error"].ExecuteTemplate(&b, "rail_fragment", map[string]any{"Rail": v}); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	quiet := draw(railView{Total: 1, Up: 1, Health: "ok", Live: "Live", LiveClass: "ok", OOB: true})
	for _, want := range []string{
		`<div class="fleet-line" id="rail-fleet" hx-get="/fragments/rail" hx-trigger="every 2s" hx-swap="outerHTML"><span class="dot ok" aria-hidden="true"></span><span>1 kernel</span><span class="sub">all up</span></div>`,
		`<span class="badge bad" id="badge-alerts" hidden hx-swap-oob="true">0`,
		`<span class="badge" id="badge-features" hidden hx-swap-oob="true">0`,
		`<span class="live ok" id="rail-live" hx-swap-oob="true"><span class="dot" aria-hidden="true"></span>Live</span>`,
	} {
		if !strings.Contains(quiet, want) {
			t.Errorf("no %s in\n%s", want, quiet)
		}
	}
	busy := draw(railView{Total: 3, Up: 1, Down: 2, Health: "warn", Firing: 5, FeaturesOff: 2, Live: "Stale", LiveClass: "warn", OOB: true})
	for _, want := range []string{
		`<span>3 kernels</span><span class="sub">2 down</span>`, `class="dot warn"`,
		`<span class="badge bad" id="badge-alerts" hx-swap-oob="true">5<span class="sr-only"> firing</span></span>`,
		`<span class="badge" id="badge-features" hx-swap-oob="true">2<span class="sr-only"> off</span></span>`,
		`<span class="live warn" id="rail-live" hx-swap-oob="true"><span class="dot" aria-hidden="true"></span>Stale</span>`,
	} {
		if !strings.Contains(busy, want) {
			t.Errorf("no %s in\n%s", want, busy)
		}
	}
}

// fakeKernel streams a hello and then a snapshot every 100 ms, until the dashboard goes away.
func fakeKernel(t *testing.T, name string, firing int, features string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/admin/stream" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		fmt.Fprintf(w, "event: hello\ndata: {\"instance_id\":%q,\"version\":\"v1.7.0\",\"config_hash\":\"abc\"}\n\n", name)
		f.Flush()
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			fmt.Fprintf(w, "event: snapshot\ndata: {\"time\":%q,\"ready\":true,\"alerts_firing\":%d,\"features\":%s}\n\n", time.Now().Format(time.RFC3339Nano), firing, features)
			f.Flush()
			select {
			case <-r.Context().Done():
				return
			case <-tick.C:
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// The rail's numbers come from the fleet: on the first paint and in the fragment, which needs a sign-in.
func TestRailNumbersFromTheFleet(t *testing.T) {
	k1 := fakeKernel(t, "k1", 2, `[{"name":"shop","enabled":true},{"name":"wallet","enabled":false}]`)
	k2 := fakeKernel(t, "k2", 1, `[{"name":"shop","enabled":false},{"name":"orders","enabled":false}]`)
	fl := fleet.NewFleet(nil)
	var nodes []*fleet.Node
	for _, o := range []fleet.Options{{Name: "k1", URL: k1.URL}, {Name: "k2", URL: k2.URL}, {Name: "k3", URL: "http://127.0.0.1:1"}} {
		o.Token, o.Insecure = "tok", true
		n, err := fleet.New(o)
		if err != nil {
			t.Fatal(err)
		}
		fl.Add(n)
		nodes = append(nodes, n)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel) // runs before the kernels close
	go fl.Run(ctx)
	ts, st := testServerWith(t, fl)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !(len(nodes[0].State().Snap.Features) == 2 && len(nodes[1].State().Snap.Features) == 2) {
		time.Sleep(20 * time.Millisecond)
	}

	// Not signed in: the fragment refuses.
	anon := client(t)
	if res, _ := get(anon, ts.URL, "/fragments/rail"); res.StatusCode != 303 || !strings.HasSuffix(res.Header.Get("Location"), "/login") {
		t.Errorf("fragment, not signed in: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	req, _ := http.NewRequest("GET", ts.URL+"/fragments/rail", nil)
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
	u, _ := url.Parse(ts.URL)
	c.Jar.SetCookies(u, []*http.Cookie{{Name: "theme", Value: "night"}, {Name: "density", Value: "compact"}})

	// k1 and k2 are up (alerts 2 + 1, features off 1 + 2), k3 cannot be reached.
	res, frag := get(c, ts.URL, "/fragments/rail")
	if res.StatusCode != 200 {
		t.Fatalf("fragment: %d", res.StatusCode)
	}
	for _, want := range []string{
		`<span class="dot warn" aria-hidden="true"></span><span>3 kernels</span><span class="sub">1 down</span>`,
		`id="badge-alerts" hx-swap-oob="true">3<span class="sr-only"> firing</span>`,
		`id="badge-features" hx-swap-oob="true">3<span class="sr-only"> off</span>`,
		`id="rail-live" hx-swap-oob="true"><span class="dot" aria-hidden="true"></span>Live</span>`,
	} {
		if !strings.Contains(frag, want) {
			t.Errorf("the fragment has no %s:\n%s", want, frag)
		}
	}
	if strings.Contains(frag, "<html") {
		t.Error("the fragment has the layout")
	}

	// The first paint has the same numbers (not out of band), the choices of the person, and the marks of the rail.
	_, page := get(c, ts.URL, "/")
	for _, want := range []string{
		`<html lang="en" data-theme="night" data-density="compact">`,
		`<span>3 kernels</span><span class="sub">1 down</span>`,
		`<span>Overview</span> <span class="badge bad" id="badge-alerts">3<span class="sr-only"> firing</span></span></a>`,
		`<span>Features</span> <span class="badge" id="badge-features">3<span class="sr-only"> off</span></span></a>`,
		`<span class="live ok" id="rail-live"><span class="dot" aria-hidden="true"></span>Live</span>`,
		`<a href="/" aria-current="page">`,
		`<a href="/settings/appearance">Appearance</a>`,
		`data-pref="density" data-value="compact" aria-pressed="true">Compact</button>`,
		`hx-get="/fragments/rail" hx-trigger="every 2s" hx-swap="outerHTML"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the fleet page has no %s", want)
		}
	}
	if strings.Contains(page, `hx-swap-oob`) {
		t.Error("the first paint swaps out of band")
	}

	// Someone who must change the password sees no numbers, and the fragment sends htmx to the password page.
	h2, _ := auth.HashPassword("one-time-password-long")
	if _, err := st.CreateUser(ctx, "neo", h2, RoleViewer, true); err != nil {
		t.Fatal(err)
	}
	c2 := client(t)
	if res := post(c2, ts.URL, "/login", url.Values{"username": {"neo"}, "password": {"one-time-password-long"}}); res.StatusCode != 303 {
		t.Fatalf("sign-in: %d", res.StatusCode)
	}
	_, pw := get(c2, ts.URL, "/account/password")
	if strings.Contains(pw, "badge-") || strings.Contains(pw, "rail-fleet") || strings.Contains(pw, "rail-live") {
		t.Error("the password page shows the rail numbers")
	}
	if res, body := get(c2, ts.URL, "/fragments/rail"); res.StatusCode != 204 || res.Header.Get("HX-Redirect") != "/account/password" || body != "" {
		t.Errorf("fragment with a one-time password: %d %q %q", res.StatusCode, res.Header.Get("HX-Redirect"), body)
	}
}

// Settings > Appearance shows the three themes, marks the one in use, and the rail menu keeps no theme chips.
func TestAppearancePage(t *testing.T) {
	ts, st := testServer(t)
	h, _ := auth.HashPassword("viewer-password-long-enough")
	if _, err := st.CreateUser(context.Background(), "vera", h, RoleViewer, false); err != nil {
		t.Fatal(err)
	}
	c := client(t)
	if res := post(c, ts.URL, "/login", url.Values{"username": {"vera"}, "password": {"viewer-password-long-enough"}}); res.StatusCode != 303 {
		t.Fatalf("sign-in: %d", res.StatusCode)
	}
	u, _ := url.Parse(ts.URL)
	for _, tc := range []struct {
		cookie, pressed string
	}{{"", "gopcorn"}, {"graphite", "night"}, {"forest", "gopcorn"}} {
		cookies := []*http.Cookie{{Name: "theme", Value: tc.cookie, MaxAge: -1}}
		if tc.cookie != "" {
			cookies = []*http.Cookie{{Name: "theme", Value: tc.cookie}}
		}
		c.Jar.SetCookies(u, cookies)
		res, page := get(c, ts.URL, "/settings/appearance")
		if res.StatusCode != 200 {
			t.Fatalf("appearance: %d", res.StatusCode)
		}
		for _, k := range []string{"gopcorn", "night"} {
			want := `data-pref="theme" data-value="` + k + `" aria-pressed="` + map[bool]string{true: "true", false: "false"}[k == tc.pressed] + `"`
			if !strings.Contains(page, want) {
				t.Errorf("cookie %q: no %s", tc.cookie, want)
			}
		}
		if strings.Contains(page, `data-pref="theme" data-value=""`) || strings.Contains(page, `id="pref-theme"`) {
			t.Error("the old theme chips are still in the page")
		}
		if strings.Contains(page, `data-value="ocean"`) || strings.Contains(page, `data-value="forest"`) {
			t.Error("a theme that is gone is still in the page")
		}
	}
}
