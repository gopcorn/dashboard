package web

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gopcorn/dashboard/internal/config"
	"github.com/gopcorn/dashboard/internal/fleet"
)

// The rules of paletteScore. static/palette.js has the same rules; the browser check compares the two lists.
func TestPaletteScore(t *testing.T) {
	for _, tc := range []struct {
		label, q string
		want     int
	}{
		{"orders", "orders", 1000},
		{"Orders", "  ORDERS ", 1000},  // case and outer spaces do not count
		{"orders.hook", "orders", 895}, // starts with: 900 less 5 extra characters
		{"Turn orders on or off", "orders", 700 - 15},
		{"shop.orders", "orders", 700 - 5}, // a word starts after "."
		{"reorders", "orders", 500 - 2},    // holds it at index 2, not at a word start
		{"wallet.balance", "wlt", 100 + 1 + 1 + 1},
		{"wallet", "wal", 900 - 3},
		{"wallet.debit", "wdb", 100 + 1 + 1 + 1},
		{"Version and config", "vac", 100 + 3},
		{"Version and config", "conf", 700 - 14},
		{"Events", "ev", 900 - 4},
		{"shop.buy", "shpb", 100 + (1 + 1 + 2 + 1 + 1)}, // s,h follow each other: +2
		{"shop", "", 0},
		{"shop", "x", -1},
		{"shop", "pohs", -1}, // order counts
		{"ab", "abc", -1},
	} {
		if got := paletteScore(tc.label, tc.q); got != tc.want {
			t.Errorf("paletteScore(%q, %q) = %d, want %d", tc.label, tc.q, got, tc.want)
		}
	}
}

func labels(items []paletteItem) string {
	var out []string
	for _, it := range items {
		out = append(out, it.Label)
	}
	return strings.Join(out, ",")
}

func TestPaletteRank(t *testing.T) {
	items := []paletteItem{
		{"Operations", groupPages, "/operations", ""},
		{"eu-1", groupKernels, "/kernels/eu-1", ""},
		{"orders", groupFeatures, "/features?feature=orders", ""},
		{"shop", groupFeatures, "/features?feature=shop", ""},
		{"orders.place", groupOperations, "/operations/orders/place", ""},
		{"orders.list", groupOperations, "/operations/orders/list", ""},
		{"Turn orders on or off", groupActions, "/features?feature=orders", ""},
		{"Events", groupPages, "/data/events", ""},
	}
	for _, tc := range []struct {
		q     string
		limit int
		want  string
	}{
		// The exact match first, then "starts with" (shorter first), then a word start; letters in order come last.
		{"orders", 0, "orders,orders.list,orders.place,Turn orders on or off"},
		{"ORD", 0, "orders,orders.list,orders.place,Turn orders on or off"},
		{"op", 0, "Operations,shop,orders.place"}, // starts with, then holds it, then the letters in order
		{"e", 2, "eu-1,Events"}, // equal scores keep the order of the groups: Pages before Kernels only when the score is the same
		{"", 3, "Operations,eu-1,orders"},
		{"zzz", 0, ""},
	} {
		if got := labels(paletteRank(items, tc.q, tc.limit)); got != tc.want {
			t.Errorf("paletteRank(%q) = %s, want %s", tc.q, got, tc.want)
		}
	}
}

// flashServer has the templates and a flash key, and no database.
func flashServer(t *testing.T, dev bool) *Server {
	t.Helper()
	s := &Server{cfg: &config.Config{Dev: dev, Origin: "http://localhost:1"}, log: slog.New(slog.NewTextHandler(io.Discard, nil)), now: time.Now,
		flashKey: flashKeyFrom([]byte(strings.Repeat("k", 32)))}
	var err error
	if s.pages, err = parseTemplates(); err != nil {
		t.Fatal(err)
	}
	s.routes()
	return s
}

func TestFlashCookie(t *testing.T) {
	s := flashServer(t, false)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }

	rec := httptest.NewRecorder()
	s.setFlash(rec, flash{Kind: "ok", Text: "Silenced the rule errors on eu-1 for 2 hours."})
	cs := rec.Result().Cookies()
	if len(cs) != 1 {
		t.Fatalf("cookies %v", cs)
	}
	c := cs[0]
	if c.Name != "flash" || c.MaxAge != 30 || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.Path != "/" {
		t.Errorf("cookie attributes %+v", c)
	}
	if strings.Contains(c.Value, "Silenced") {
		t.Error("the text is not encoded")
	}
	f := s.decodeFlash(c.Value)
	if f == nil || f.Kind != "ok" || f.Text != "Silenced the rule errors on eu-1 for 2 hours." {
		t.Fatalf("decode: %+v", f)
	}

	// A changed text with the old signature is not good.
	payload, sig, _ := strings.Cut(c.Value, ".")
	b, _ := base64.RawURLEncoding.DecodeString(payload)
	changed := strings.Replace(string(b), "Silenced", "Deleted!", 1)
	if s.decodeFlash(base64.RawURLEncoding.EncodeToString([]byte(changed))+"."+sig) != nil {
		t.Error("a changed flash was accepted")
	}
	for _, bad := range []string{"", ".", "x.y", payload, payload + ".", "." + sig, c.Value + "x"} {
		if s.decodeFlash(bad) != nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	// Another key (another server) does not accept it.
	other := flashServer(t, false)
	other.now, other.flashKey = s.now, flashKeyFrom([]byte(strings.Repeat("o", 32)))
	if other.decodeFlash(c.Value) != nil {
		t.Error("a flash of another key was accepted")
	}
	// After 30 seconds it is old.
	now = now.Add(31 * time.Second)
	if s.decodeFlash(c.Value) != nil {
		t.Error("an old flash was accepted")
	}

	// Only a path of the dashboard is a link; the kind is ok or bad; a long text is cut.
	for _, tc := range []struct{ link, want string }{{"/features?feature=orders", "/features?feature=orders"}, {"//evil.example/x", ""}, {"https://evil.example", ""}, {"javascript:alert(1)", ""}, {"/a\\b", ""}} {
		f := s.decodeFlash(s.encodeFlash(flash{Kind: "odd", Text: strings.Repeat("a", 400), Link: tc.link, LinkText: "See each kernel's answer"}))
		if f == nil || f.Link != tc.want || f.Kind != "ok" || len([]rune(f.Text)) != flashMax || (tc.want == "" && f.LinkText != "") {
			t.Errorf("link %q: %+v", tc.link, f)
		}
	}

	// In dev (plain HTTP) the cookie is not Secure, like the session cookie.
	rec = httptest.NewRecorder()
	flashServer(t, true).setFlash(rec, flash{Text: "x"})
	if rec.Result().Cookies()[0].Secure {
		t.Error("a dev flash cookie is Secure")
	}
}

// The page shows the flash once, escaped, with the right role, and clears the cookie. A changed cookie shows nothing.
func TestFlashOnThePage(t *testing.T) {
	s := flashServer(t, true)
	h := s.Handler()
	show := func(value string) (string, []*http.Cookie) {
		req := httptest.NewRequest("GET", "/login", nil)
		if value != "" {
			req.AddCookie(&http.Cookie{Name: "flash", Value: value})
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Body.String(), rec.Result().Cookies()
	}
	body, cookies := show(s.encodeFlash(flash{Kind: "bad", Text: `<script>alert(1)</script> & "x"`}))
	for _, want := range []string{`<div class="toasts" role="status" aria-live="polite">`, `<div class="toast bad" data-toast role="alert">`,
		`Not done:</span> &lt;script&gt;alert(1)&lt;/script&gt; &amp; &#34;x&#34;`, `<script src="/static/toast.js" defer></script>`, `data-toast-close aria-label="Close this message" hidden`} {
		if !strings.Contains(body, want) {
			t.Errorf("the page has no %s", want)
		}
	}
	if strings.Contains(body, "<script>alert") {
		t.Error("the flash text is not escaped")
	}
	if len(cookies) != 1 || cookies[0].Name != "flash" || cookies[0].MaxAge >= 0 {
		t.Errorf("the flash cookie is not cleared: %v", cookies)
	}

	body, _ = show(s.encodeFlash(flash{Kind: "ok", Text: "Removed the passkey.", Link: "/features", LinkText: "See each kernel's answer"}))
	if !strings.Contains(body, `<div class="toast ok" data-toast><svg`) || !strings.Contains(body, `Done:</span> Removed the passkey. <a href="/features">See each kernel&#39;s answer</a>`) {
		t.Errorf("ok toast: %s", body[strings.Index(body, `<div class="toasts"`):])
	}

	// The Undo of a switch is a form: with no session (no CSRF token, no role) the page leaves it out.
	body, _ = show(s.encodeFlash(flash{Text: "orders is off on k1.", Undo: &flashUndo{Feature: "orders", Kernels: []string{"k1"}, Back: "https://evil.example/"}}))
	if !strings.Contains(body, `orders is off on k1.`) || strings.Contains(body, `toast-undo`) {
		t.Error("a signed-out page has the Undo of a switch")
	}
	if u := s.decodeFlash(s.encodeFlash(flash{Text: "x", Undo: &flashUndo{Feature: "orders", Kernels: []string{"k1"}, Enabled: true, Back: "https://evil.example/"}})).Undo; u == nil || u.Back != "/features" || u.Body() != `{"enabled": true}` {
		t.Errorf("the undo after the cookie: %+v", u)
	}
	if f := s.decodeFlash(s.encodeFlash(flash{Text: "x", Undo: &flashUndo{Feature: "orders"}})); f.Undo != nil {
		t.Error("an undo with no kernel stays")
	}

	v := s.encodeFlash(flash{Text: "Removed the passkey."})
	body, cookies = show(v[:len(v)-2] + "AA")
	if strings.Contains(body, "data-toast") || len(cookies) != 1 || cookies[0].MaxAge >= 0 {
		t.Error("a changed flash shows, or its cookie stays")
	}
	if body, _ = show(""); strings.Contains(body, "data-toast") || !strings.Contains(body, `<div class="toasts" role="status" aria-live="polite"></div>`) {
		t.Error("no flash: want an empty region and no toast")
	}
}

func TestMinutesText(t *testing.T) {
	for m, want := range map[int]string{1: "1 minute", 30: "30 minutes", 60: "1 hour", 120: "2 hours", 90: "90 minutes", 1440: "1 day", 10080: "7 days"} {
		if got := minutesText(m); got != want {
			t.Errorf("minutesText(%d) = %q, want %q", m, got, want)
		}
	}
}

// The list of the palette follows the role, holds no secret, and never waits for a kernel; the search page ranks it;
// a change that redirects leaves a toast for the next page only.
func TestPaletteSearchAndFlash(t *testing.T) {
	k1, k2 := newOpsKernel(t, "k1", false), newOpsKernel(t, "k2", false)
	fl := fleet.NewFleet(nil)
	var nodes []*fleet.Node
	for _, o := range []fleet.Options{{Name: "k1", URL: k1.URL}, {Name: "k2", URL: k2.URL}} {
		o.Token, o.Insecure = "secret-kernel-token-0123", true
		n, err := fleet.New(o)
		if err != nil {
			t.Fatal(err)
		}
		fl.Add(n)
		nodes = append(nodes, n)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go fl.Run(ctx)
	ts, st := testServerWith(t, fl)
	if _, err := st.Exec(context.Background(), "DELETE FROM silences"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !(nodes[0].State().Connected && nodes[1].State().Connected) {
		time.Sleep(20 * time.Millisecond)
	}
	viewer, vcsrf := signIn(t, ts, st, "vera", RoleViewer)
	op, csrf := signIn(t, ts, st, "olga", RoleOperator)
	admin, _ := signIn(t, ts, st, "ada", RoleAdmin)

	list := func(c *http.Client) ([]paletteItem, string) {
		t.Helper()
		start := time.Now()
		res, body := get(c, ts.URL, "/palette.json")
		if d := time.Since(start); d > time.Second {
			t.Errorf("/palette.json took %s", d)
		}
		if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") || res.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("/palette.json: %d %q %q", res.StatusCode, res.Header.Get("Content-Type"), res.Header.Get("Cache-Control"))
		}
		var d struct{ Items []paletteItem }
		if err := json.Unmarshal([]byte(body), &d); err != nil {
			t.Fatal(err)
		}
		return d.Items, body
	}
	groups := func(items []paletteItem) map[string][]string {
		m := map[string][]string{}
		for _, it := range items {
			m[it.Group] = append(m[it.Group], it.Label+" "+it.Href)
		}
		return m
	}

	items, body := list(viewer)
	g := groups(items)
	if len(g[groupActions]) != 0 {
		t.Errorf("a viewer gets actions: %v", g[groupActions])
	}
	for _, no := range []string{"secret-kernel-token-0123", vcsrf, csrf, k1.URL, `"/users"`, `"/actions"`} {
		if strings.Contains(body, no) {
			t.Errorf("the viewer's list holds %q", no)
		}
	}
	if !strings.Contains(strings.Join(g[groupPages], "|"), "Overview /|Metrics /metrics|Alerts /alerts|Features /features") {
		t.Errorf("the pages do not follow the order of the navigation: %v", g[groupPages])
	}
	for grp, want := range map[string]string{groupPages: "Overview /", groupKernels: "k1 /kernels/k1", groupFeatures: "shop /features?feature=shop"} {
		if !strings.Contains(strings.Join(g[grp], "|"), want) {
			t.Errorf("group %s has no %q: %v", grp, want, g[grp])
		}
	}
	// The catalog comes into the cache in the background: the operations come in a later list.
	var ops []string
	for i := 0; i < 50 && len(ops) == 0; i++ {
		items, _ = list(viewer)
		ops = groups(items)[groupOperations]
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(strings.Join(ops, "|"), "shop.buy /operations/shop/buy") || len(ops) != 10 {
		t.Errorf("operations: %v", ops)
	}

	items, _ = list(op)
	acts := strings.Join(groups(items)[groupActions], "|")
	for _, want := range []string{"Change the log level /settings/runtime#log-level", "Send events again /data/events#replay", "Turn shop on or off /features?feature=shop", "Turn shop.buy on or off /operations/shop/buy"} {
		if !strings.Contains(acts, want) {
			t.Errorf("an operator's actions have no %q", want)
		}
	}
	for _, no := range []string{"/settings/runtime#limits", "/data/tokens", "/data/keys", "/act/", "/actions"} {
		if strings.Contains(acts, no) {
			t.Errorf("an operator gets the admin action %s", no)
		}
	}
	if strings.Contains(strings.Join(groups(items)[groupPages], "|"), "/users") {
		t.Error("an operator gets the users page")
	}
	items, _ = list(admin)
	if g := groups(items); !strings.Contains(strings.Join(g[groupPages], "|"), "Users /users") || !strings.Contains(strings.Join(g[groupActions], "|"), "Revoke an admin token of the kernels /data/tokens") {
		t.Error("an admin misses the users page or the admin actions")
	}

	// The search page: the same ranking, escaped, and a list of pages with no query.
	res, page := get(viewer, ts.URL, "/search?q=shop")
	if res.StatusCode != 200 {
		t.Fatalf("/search: %d", res.StatusCode)
	}
	i1, i2 := strings.Index(page, `<a href="/features?feature=shop">shop</a>`), strings.Index(page, `<a href="/operations/shop/buy">shop.buy</a>`)
	if i1 < 0 || i2 < 0 || i1 > i2 || !strings.Contains(page, `results for “shop”</h2>`) || !strings.Contains(page, `value="shop"`) {
		t.Errorf("search for shop: feature at %d, operation at %d", i1, i2)
	}
	_, page = get(viewer, ts.URL, "/search?q="+url.QueryEscape(`<b>zz`))
	if !strings.Contains(page, "No results for “&lt;b&gt;zz”") || strings.Contains(page, "<b>zz") {
		t.Error("an unknown query: no message, or not escaped")
	}
	_, page = get(viewer, ts.URL, "/search?q=metr")
	if !strings.Contains(page, `<a href="/metrics">Metrics</a>`) {
		t.Error("the search page does not find the Metrics page")
	}
	_, page = get(viewer, ts.URL, "/search")
	if !strings.Contains(page, `<a href="/metrics">Metrics</a>`) {
		t.Error("the search page with no query does not list the Metrics page")
	}
	if !strings.Contains(page, "All pages") || !strings.Contains(page, `<a href="/data/info">Version and config</a>`) || strings.Contains(page, `<a href="/users">`) {
		t.Error("the search page with no query")
	}
	for _, p := range []string{"/palette.json", "/search?q=x"} {
		if res, _ := get(client(t), ts.URL, p); res.StatusCode != 303 {
			t.Errorf("%s with no session: %d", p, res.StatusCode)
		}
	}
	// The top bar search is a form that works with no script.
	if !strings.Contains(page, `<form class="search-box" method="get" action="/search" role="search" aria-label="Quick search" data-palette-form>`) || !strings.Contains(page, `<dialog class="palette" id="palette"`) {
		t.Error("the layout has no search form or no palette")
	}

	// A silence leaves a toast for the next page, once.
	res = post(op, ts.URL, "/alerts/silence", url.Values{"csrf": {csrf}, "kernel": {"k1"}, "rule": {"errors"}, "minutes": {"120"}})
	var fc *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == "flash" {
			fc = c
		}
	}
	if res.StatusCode != 303 || fc == nil || fc.MaxAge != 30 || !fc.HttpOnly || fc.SameSite != http.SameSiteStrictMode {
		t.Fatalf("silence: %d, flash cookie %+v", res.StatusCode, fc)
	}
	_, page = get(op, ts.URL, "/alerts")
	if !strings.Contains(page, `Done:</span> Silenced the rule errors on k1 for 2 hours.`) {
		t.Error("no toast after the silence")
	}
	if _, page = get(op, ts.URL, "/alerts"); strings.Contains(page, "data-toast") {
		t.Error("the toast shows twice")
	}
	// The viewer, who did nothing, sees no toast.
	if _, page = get(viewer, ts.URL, "/alerts"); strings.Contains(page, "data-toast") {
		t.Error("another person sees the toast")
	}
	// A wrong user name: an error toast with role alert, and no text in the address.
	res = post(admin, ts.URL, "/users", url.Values{"csrf": {csrfOf(t, admin, ts.URL)}, "username": {"x"}, "role": {"viewer"}})
	if loc := res.Header.Get("Location"); res.StatusCode != 303 || loc != "/users" {
		t.Errorf("a bad user: %d %s", res.StatusCode, loc)
	}
	if _, page = get(admin, ts.URL, "/users"); !strings.Contains(page, `<div class="toast bad" data-toast role="alert">`) || !strings.Contains(page, "Use 2 to 64 letters") {
		t.Error("no error toast for a bad user name")
	}
}

func csrfOf(t *testing.T, c *http.Client, base string) string {
	t.Helper()
	_, page := get(c, base, "/account")
	m := csrfRE.FindStringSubmatch(page)
	if m == nil {
		t.Fatal("no csrf token")
	}
	return m[1]
}
