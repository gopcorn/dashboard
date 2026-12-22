package web

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/gopcorn/dashboard/internal/auth"
)

// oldNavPaths are the 27 pages of the rail before the five sections (four groups and the account).
var oldNavPaths = []string{
	"/", "/features", "/failures", "/alerts", "/history", "/metrics",
	"/data/info", "/operations", "/data/calls", "/data/events", "/data/storage", "/data/workflows", "/data/runners", "/data/processes", "/data/catalog",
	"/actions", "/data/policy", "/data/limits", "/data/log-level", "/data/tokens", "/data/keys", "/data/security",
	"/audit", "/data/audit", "/kernel-audit", "/users", "/account",
}

// navRedirects are old pages that redirect to a page of the navigation: the overview has the history charts,
// and the logs page has the failed calls and both audit logs.
var navRedirects = map[string]string{"/history": "/", "/failures": "/logs?level=error", "/audit": "/logs?level=audit&source=dashboard",
	"/data/audit": "/logs?level=audit", "/kernel-audit": "/logs?level=audit",
	"/actions": "/settings/runtime", "/data/policy": "/settings/runtime#policy", "/data/limits": "/settings/runtime#limits",
	"/data/log-level": "/settings/runtime#log-level"}

// navPath is the path of a redirect target, without its query.
func navPath(p string) string { p, _, _ = strings.Cut(p, "#"); p, _, _ = strings.Cut(p, "?"); return p }

// Every page of the old rail is in exactly one tab of one section, or redirects to one, and an admin reaches it
// from the navigation.
func TestNavKeepsEveryOldPage(t *testing.T) {
	if len(navSections) != 5 {
		t.Fatalf("%d sections, want 5", len(navSections))
	}
	where := map[string][]string{}
	for _, s := range navSections {
		for _, tab := range s.Tabs {
			for _, l := range tab.Links {
				where[l.Href] = append(where[l.Href], s.Label+" > "+tab.Label)
			}
		}
	}
	for _, p := range oldNavPaths {
		if to, ok := navRedirects[p]; ok {
			p = navPath(to)
		}
		if n := len(where[p]); n != 1 {
			t.Errorf("%s is in %d places: %v", p, n, where[p])
			continue
		}
		v := buildNav(p, RoleAdmin)
		found := false
		for _, l := range append(append([]navLinkView{}, v.Tabs...), v.Sub...) {
			if l.Href == p && l.Current {
				found = true
			}
		}
		if (v.Section == "Features" && p == "/features") || (v.Section == "Logs" && p == "/logs") || (v.Section == "Settings" && p == "/settings/runtime") {
			found = true // one page: no tab strip
		}
		if !found {
			t.Errorf("%s is not a current tab or link of %s: %+v", p, v.Section, v)
		}
	}
}

// The role rules of the old rail stay: Users for admins. Runtime is for every role; its forms check the role.
func TestNavRoles(t *testing.T) {
	hrefs := func(path, role string) string {
		v := buildNav(path, role)
		var out []string
		for _, l := range append(v.Tabs, v.Sub...) {
			out = append(out, l.Href)
		}
		return strings.Join(out, " ")
	}
	for _, tc := range []struct {
		path, role string
		want, no   []string
	}{
		{"/settings/runtime", RoleViewer, []string{"/settings/runtime", "/data/tokens", "/account", "/data/info"}, []string{"/actions", "/users"}},
		{"/settings/runtime", RoleAdmin, []string{"/settings/runtime", "/users"}, []string{"/actions"}},
		{"/account", RoleViewer, []string{"/account"}, []string{"/users"}},
		{"/account", RoleOperator, []string{"/account"}, []string{"/users"}},
		{"/account", RoleAdmin, []string{"/users", "/account"}, nil},
	} {
		got := " " + hrefs(tc.path, tc.role) + " "
		for _, w := range tc.want {
			if !strings.Contains(got, " "+w+" ") {
				t.Errorf("%s as %s: no %s in %s", tc.path, tc.role, w, got)
			}
		}
		for _, n := range tc.no {
			if strings.Contains(got, " "+n+" ") {
				t.Errorf("%s as %s: %s is there", tc.path, tc.role, n)
			}
		}
	}
	// The Team tab goes to the first page the role may see.
	for role, want := range map[string]string{RoleViewer: "/account", RoleAdmin: "/users"} {
		for _, tab := range buildNav("/settings/runtime", role).Tabs {
			if tab.Label == "Team" && tab.Href != want {
				t.Errorf("Team for %s goes to %s, want %s", role, tab.Href, want)
			}
		}
	}
	for _, p := range palettePages(RoleViewer) {
		if p.Href == "/actions" || p.Href == "/users" {
			t.Errorf("the viewer's palette has %s", p.Href)
		}
	}
}

// A page below a section marks the section; a page in no section marks none and has no tabs.
func TestNavCurrentSection(t *testing.T) {
	for path, want := range map[string]string{
		"/operations/fulfil/release": "Operations", "/kernels/local": "Overview", "/metrics": "Overview",
		"/data/calls": "Operations", "/logs": "Logs", "/settings/runtime": "Settings", "/data/tokens": "Settings", "/features": "Features",
		"/search": "", "/account/password": "",
	} {
		v := buildNav(path, RoleViewer)
		cur := ""
		n := 0
		for _, it := range v.Items {
			if it.Current {
				cur, n = it.Label, n+1
			}
		}
		if cur != want || v.Section != want || n > 1 {
			t.Errorf("%s: rail marks %q (%d), section %q, want %q", path, cur, n, v.Section, want)
		}
		if want == "" && (len(v.Tabs) > 0 || len(v.Sub) > 0) {
			t.Errorf("%s: tabs on a page in no section", path)
		}
	}
	if v := buildNav("/operations/fulfil/release", RoleViewer); len(v.Tabs) != 3 || !v.Tabs[0].Current {
		t.Errorf("an operation page does not mark the Operations tab: %+v", v.Tabs)
	}
	if v := buildNav("/data/keys", RoleViewer); v.Sub == nil || v.SubName != "Access" || !v.Sub[1].Current {
		t.Errorf("keys: %+v", v)
	}
	if v := buildNav("/settings/runtime", RoleViewer); v.Sub != nil || len(v.Tabs) != 5 || !v.Tabs[0].Current || v.Tabs[0].Label != "Runtime" {
		t.Errorf("runtime: %+v", v)
	}
}

// /settings goes to the first page of its section, and the old pages of the logs go to the logs page with
// their filter; the page itself checks the role as before.
func TestNavRedirectsAndPages(t *testing.T) {
	ts, st := testServer(t)
	h, _ := auth.HashPassword("viewer-password-long-enough")
	if _, err := st.CreateUser(context.Background(), "vera", h, RoleViewer, false); err != nil {
		t.Fatal(err)
	}
	c := client(t)
	if res := post(c, ts.URL, "/login", url.Values{"username": {"vera"}, "password": {"viewer-password-long-enough"}}); res.StatusCode != 303 {
		t.Fatalf("sign-in: %d", res.StatusCode)
	}
	for from, to := range map[string]string{"/settings": "/settings/runtime"} {
		if res, _ := get(c, ts.URL, from); res.StatusCode != 302 || res.Header.Get("Location") != to {
			t.Errorf("%s: %d %q, want 302 %s", from, res.StatusCode, res.Header.Get("Location"), to)
		}
	}
	for from, to := range navRedirects {
		if res, _ := get(c, ts.URL, from); res.StatusCode != 301 || res.Header.Get("Location") != to {
			t.Errorf("%s: %d %q, want 301 %s", from, res.StatusCode, res.Header.Get("Location"), to)
		}
	}
	// The overview: its tabs, and its name once in the breadcrumb.
	_, page := get(c, ts.URL, "/")
	for _, want := range []string{`<nav class="tabs" aria-label="Overview"><a href="/" aria-current="page">Overview</a><a href="/metrics">Metrics</a><a href="/alerts">Alerts</a></nav>`,
		`<nav class="crumbs" aria-label="Breadcrumb"><span aria-current="page">Overview</span></nav>`} {
		if !strings.Contains(page, want) {
			t.Errorf("/ has no %s", want)
		}
	}
	if _, page := get(c, ts.URL, "/metrics"); !strings.Contains(page, `<span>Overview</span><span aria-hidden="true">›</span><span aria-current="page">Metrics</span>`) {
		t.Error("/metrics has no breadcrumb with its section")
	}
	if res, _ := get(client(t), ts.URL, "/settings"); res.StatusCode != 303 {
		t.Errorf("/settings, not signed in: %d", res.StatusCode)
	}
	_, page = get(c, ts.URL, "/data/calls")
	for _, want := range []string{
		`<a href="/operations" aria-current="page">`, `<nav class="tabs" aria-label="Operations">`,
		`<a href="/data/calls" aria-current="page">Calls</a>`, `<span>Operations</span><span aria-hidden="true">›</span>`,
		`<details class="usermenu">`, `data-pref="density"`, `<a href="/settings/appearance">Appearance</a>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("/data/calls has no %s", want)
		}
	}
	_, page = get(c, ts.URL, "/settings/runtime")
	for _, want := range []string{
		`<a href="/settings" aria-current="page">`, `<a href="/settings/runtime" aria-current="page">Runtime</a>`, `<h1>Runtime</h1>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("/settings/runtime has no %s", want)
		}
	}
	if strings.Contains(page, `class="subtabs"`) {
		t.Error("/settings/runtime has a second row of links")
	}
	_, page = get(c, ts.URL, "/data/keys")
	for _, want := range []string{`<nav class="subtabs" aria-label="Access">`, `<a href="/data/keys" aria-current="page">API keys</a>`} {
		if !strings.Contains(page, want) {
			t.Errorf("/data/keys has no %s", want)
		}
	}
	if _, page = get(c, ts.URL, "/features"); strings.Contains(page, `class="tabs"`) {
		t.Error("/features has a tab strip")
	}
	if res, page := get(c, ts.URL, "/logs"); res.StatusCode != 200 || strings.Contains(page, `class="tabs"`) ||
		!strings.Contains(page, `<a href="/logs" aria-current="page">`) || !strings.Contains(page, `<nav class="crumbs" aria-label="Breadcrumb"><span aria-current="page">Logs</span></nav>`) {
		t.Errorf("/logs: %d, a tab strip, or no current rail item or breadcrumb", res.StatusCode)
	}
}
