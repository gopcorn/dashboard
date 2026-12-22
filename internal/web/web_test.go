package web

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gopcorn/dashboard/internal/auth"
	"github.com/gopcorn/dashboard/internal/config"
	"github.com/gopcorn/dashboard/internal/fleet"
	"github.com/gopcorn/dashboard/internal/store"
	"github.com/gopcorn/dashboard/internal/testdb"
)

// These tests need a PostgreSQL database that they may fill: set DASHBOARD_TEST_DATABASE_URL.
func testServer(t *testing.T) (*httptest.Server, *store.Store) {
	t.Helper()
	return testServerWith(t, fleet.NewFleet(nil))
}

// testServerWith is testServer with a fleet that the test made.
func testServerWith(t *testing.T, fl *fleet.Fleet) (*httptest.Server, *store.Store) {
	t.Helper()
	return testServerAt(t, fl, nil)
}

// testServerAt is testServerWith with a clock (nil = the real one).
func testServerAt(t *testing.T, fl *fleet.Fleet, now func() time.Time) (*httptest.Server, *store.Store) {
	t.Helper()
	dbURL := testdb.URL(t, "web") // its own database: the store tests empty the tables of theirs
	ctx := context.Background()
	st, err := store.Open(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	for _, q := range []string{"sessions", "passkeys", "login_failures", "audit", "users"} {
		if _, err := st.Exec(ctx, "DELETE FROM "+q); err != nil {
			t.Fatal(err)
		}
	}
	policy, _ := auth.NewPolicy("")
	cfg := &config.Config{Dev: true, Origin: "http://localhost:1", RPID: "localhost", IdleTimeout: 30 * 60e9, MaxSession: 12 * 3600e9}
	srv, err := New(cfg, st, fl, policy, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if now != nil {
		srv.now = now
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, st
}

func client(t *testing.T) *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func post(c *http.Client, base, path string, form url.Values) *http.Response {
	req, _ := http.NewRequest("POST", base+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://localhost:1")
	res, err := c.Do(req)
	if err != nil {
		panic(err)
	}
	res.Body.Close()
	return res
}

func get(c *http.Client, base, path string) (*http.Response, string) {
	res, err := c.Get(base + path)
	if err != nil {
		panic(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

var csrfRE = regexp.MustCompile(`data-csrf="([^"]+)"`)

func TestFirstSignInForcesAPasswordChange(t *testing.T) {
	ts, st := testServer(t)
	ctx := context.Background()
	h, _ := auth.HashPassword("first-password-from-config")
	if _, err := st.CreateUser(ctx, "admin", h, RoleAdmin, true); err != nil {
		t.Fatal(err)
	}
	c := client(t)
	if res, _ := get(c, ts.URL, "/"); res.StatusCode != 303 || !strings.HasSuffix(res.Header.Get("Location"), "/login") {
		t.Fatalf("not signed in: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	if res := post(c, ts.URL, "/login", url.Values{"username": {"admin"}, "password": {"wrong-wrong-wrong"}}); res.StatusCode != 401 {
		t.Errorf("wrong password: %d", res.StatusCode)
	}
	if res := post(c, ts.URL, "/login", url.Values{"username": {"ADMIN"}, "password": {"first-password-from-config"}}); res.StatusCode != 303 {
		t.Fatalf("sign-in: %d", res.StatusCode)
	}
	if res, _ := get(c, ts.URL, "/"); !strings.HasSuffix(res.Header.Get("Location"), "/account/password") {
		t.Errorf("a one-time password must lead to the change page: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	_, page := get(c, ts.URL, "/account/password")
	m := csrfRE.FindStringSubmatch(page)
	if m == nil {
		t.Fatal("no csrf token on the page")
	}
	csrf := m[1]
	change := func(token, cur, next string) int {
		return post(c, ts.URL, "/account/password", url.Values{"csrf": {token}, "current": {cur}, "new": {next}, "again": {next}}).StatusCode
	}
	if code := change("wrong-token", "first-password-from-config", "purple-tractor-lamp-ninety"); code != 403 {
		t.Errorf("without the csrf token: %d", code)
	}
	if code := change(csrf, "first-password-from-config", "password12345"); code != 400 {
		t.Errorf("a common password: %d", code)
	}
	if code := change(csrf, "first-password-from-config", "short"); code != 400 {
		t.Errorf("a short password: %d", code)
	}
	if code := change(csrf, "first-password-from-config", "first-password-from-config"); code != 400 {
		t.Errorf("the same password: %d", code)
	}
	if code := change(csrf, "first-password-from-config", "purple-tractor-lamp-ninety"); code != 303 {
		t.Fatalf("a good password: %d", code)
	}
	res, body := get(c, ts.URL, "/")
	if res.StatusCode != 200 || !strings.Contains(body, "<h1>Overview</h1>") {
		t.Errorf("overview after the change: %d", res.StatusCode)
	}
	// An admin sees the five sections, and the current one is marked.
	for _, want := range []string{`href="/features"`, `href="/operations"`, `href="/logs"`, `href="/settings"`, `<a href="/" aria-current="page">`, `action="/logout"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the admin's overview has no %s", want)
		}
	}
	// In Settings, an admin sees Runtime and Users (Team).
	_, body = get(c, ts.URL, "/settings/runtime")
	_, acc := get(c, ts.URL, "/account")
	for _, want := range []string{`href="/settings/runtime"`, `<a href="/users">Users</a>`} {
		if !strings.Contains(body+acc, want) {
			t.Errorf("the admin's settings pages have no %s", want)
		}
	}
	if u, _ := st.UserByName(ctx, "admin"); u.MustChange {
		t.Error("must_change is still set")
	}
}

func TestLockoutAndRoles(t *testing.T) {
	ts, st := testServer(t)
	ctx := context.Background()
	h, _ := auth.HashPassword("viewer-password-long-enough")
	_, _ = st.CreateUser(ctx, "vera", h, RoleViewer, false)
	adminHash, _ := auth.HashPassword("admin-password-long-enough")
	_, _ = st.CreateUser(ctx, "root", adminHash, RoleAdmin, false)

	c := client(t)
	if res := post(c, ts.URL, "/login", url.Values{"username": {"vera"}, "password": {"viewer-password-long-enough"}}); res.StatusCode != 303 {
		t.Fatalf("sign-in: %d", res.StatusCode)
	}
	for _, p := range []string{"/users", "/data/tokens/revoke?name=x"} {
		if res, _ := get(c, ts.URL, p); res.StatusCode != 403 {
			t.Errorf("viewer on %s: %d", p, res.StatusCode)
		}
	}
	_, page := get(c, ts.URL, "/account")
	csrf := csrfRE.FindStringSubmatch(page)[1]
	// A viewer's settings have no Users, but keep the runtime settings and the kernel data views.
	_, policy := get(c, ts.URL, "/settings/runtime")
	_, logs := get(c, ts.URL, "/logs")
	for _, no := range []string{`href="/actions"`, `href="/users"`} {
		if strings.Contains(page+policy, no) {
			t.Errorf("a viewer's page links to %s", no)
		}
	}
	for _, want := range []string{`href="/settings/runtime"`, `href="/data/tokens"`, `href="/logs"`} {
		if !strings.Contains(page+policy+logs, want) {
			t.Errorf("a viewer's page has no %s", want)
		}
	}
	for _, p := range []string{"/act/feature-set", "/settings/runtime/log-level", "/settings/runtime/policy", "/settings/runtime/limits", "/data/events/replay"} {
		if res := post(c, ts.URL, p, url.Values{"csrf": {csrf}, "kernels": {"x"}}); res.StatusCode != 403 {
			t.Errorf("viewer posting to %s: %d", p, res.StatusCode)
		}
	}
	// Five wrong passwords lock the account, even for the right password.
	c2 := client(t)
	for i := 0; i < 5; i++ {
		post(c2, ts.URL, "/login", url.Values{"username": {"root"}, "password": {"nope-nope-nope-nope"}})
	}
	res := post(c2, ts.URL, "/login", url.Values{"username": {"root"}, "password": {"admin-password-long-enough"}})
	if res.StatusCode != 401 {
		t.Errorf("a locked account signed in: %d", res.StatusCode)
	}
	// Signing out ends the session on the server.
	if res := post(c, ts.URL, "/logout", url.Values{"csrf": {csrf}}); res.StatusCode != 303 {
		t.Errorf("logout: %d", res.StatusCode)
	}
	if res, _ := get(c, ts.URL, "/"); res.StatusCode != 303 {
		t.Errorf("after logout: %d", res.StatusCode)
	}
	if res, _ := get(c, ts.URL, "/healthz"); res.StatusCode != 200 {
		t.Errorf("healthz: %d", res.StatusCode)
	}
}

// A form posted from another address is refused, and the answer says which address the dashboard expects.
func TestWrongOriginSaysWhatIsExpected(t *testing.T) {
	ts, _ := testServer(t)
	req, _ := http.NewRequest("POST", ts.URL+"/login", strings.NewReader(url.Values{"username": {"admin"}, "password": {"x"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://127.0.0.1:1")
	res, err := client(t).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 403 || !strings.Contains(string(b), "http://127.0.0.1:1") || !strings.Contains(string(b), "expects http://localhost:1") {
		t.Fatalf("got %d %q", res.StatusCode, b)
	}
}

// With Referrer-Policy no-referrer a browser sends "Origin: null" on a form post, so the dashboard
// must not use that policy: the check on the origin would refuse its own forms.
func TestReferrerPolicyKeepsTheOriginOfForms(t *testing.T) {
	ts, _ := testServer(t)
	res, _ := get(client(t), ts.URL, "/login")
	if got := res.Header.Get("Referrer-Policy"); got != "same-origin" {
		t.Fatalf("Referrer-Policy %q, want same-origin", got)
	}
}
