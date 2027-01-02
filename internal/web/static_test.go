package web

import (
	"context"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gopcorn/dashboard/internal/config"
	"github.com/gopcorn/dashboard/internal/fleet"
	"github.com/gopcorn/dashboard/internal/store"
)

// bareServer has no database: it is enough for the headers and the static files.
func bareServer(t *testing.T) http.Handler {
	t.Helper()
	s := &Server{cfg: &config.Config{Dev: true, Origin: "http://localhost:1"}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	s.routes()
	return s.Handler()
}

// The policy allows only the dashboard's own scripts, styles, images and fonts. No inline code.
func TestContentSecurityPolicy(t *testing.T) {
	h := bareServer(t)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	want := "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"
	if got := rec.Header().Get("Content-Security-Policy"); got != want {
		t.Fatalf("Content-Security-Policy\n got %q\nwant %q", got, want)
	}
	for _, bad := range []string{"unsafe-inline", "unsafe-eval", "http:", "https:", "*"} {
		if strings.Contains(want, bad) {
			t.Errorf("the policy allows %q", bad)
		}
	}
}

// The stylesheets and the fonts that the layout names are served from the dashboard itself.
func TestStylesheetsAndFontsAreServed(t *testing.T) {
	h := bareServer(t)
	for path, ctype := range map[string]string{
		"/static/base.css":                        "text/css",
		"/static/shell.css":                       "text/css",
		"/static/components.css":                  "text/css",
		"/static/fonts/wix-madefor-display.woff2": "font/woff2",
		"/static/fonts/radio-canada-big.woff2":    "font/woff2",
		"/static/fonts/spline-sans-mono.woff2":    "font/woff2",
		"/static/fonts/OFL.txt":                   "text/plain",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), ctype) {
			t.Errorf("%s: %d %q, want 200 %s", path, rec.Code, rec.Header().Get("Content-Type"), ctype)
		}
	}
	css, _ := fs.ReadFile(staticFS, "static/base.css")
	for _, f := range []string{"/static/fonts/wix-madefor-display.woff2", "/static/fonts/radio-canada-big.woff2", "/static/fonts/spline-sans-mono.woff2"} {
		if !strings.Contains(string(css), f) {
			t.Errorf("base.css does not use %s", f)
		}
	}
}

// The scripts of the palette, the toasts and the preferences are files of the dashboard, served as JavaScript,
// loaded with defer, and use no eval, no inline HTML and no dialog boxes of the browser.
func TestScriptsAreFilesWithNoEval(t *testing.T) {
	h := bareServer(t)
	for _, name := range []string{"palette.js", "toast.js", "prefs.js", "live.js", "keys.js", "motion.js", "logs.js"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/static/"+name, nil))
		if rec.Code != 200 || !strings.Contains(rec.Header().Get("Content-Type"), "javascript") || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: %d %q", name, rec.Code, rec.Header().Get("Content-Type"))
		}
		body := rec.Body.String()
		for _, bad := range []string{"eval(", "new Function", "innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "alert(", "confirm(", "prompt(", "setTimeout(\"", "style.", "setAttribute(\"style\"", "http://", "https://"} {
			if strings.Contains(body, bad) {
				t.Errorf("%s uses %s", name, bad)
			}
		}
	}
	b, _ := fs.ReadFile(templateFS, "templates/_layout.html")
	for _, want := range []string{`<script src="{{asset "toast.js"}}" defer></script>`, `<script src="{{asset "palette.js"}}" defer></script>`, `<script src="{{asset "live.js"}}" defer></script>`, `<script src="{{asset "keys.js"}}" defer></script>`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("the layout does not load %s", want)
		}
	}
	if lines := strings.Count(mustRead(t, "static/palette.js"), "\n"); lines > 260 {
		t.Errorf("palette.js has %d lines: keep it small", lines)
	}
}

func mustRead(t *testing.T, name string) string {
	t.Helper()
	b, err := fs.ReadFile(staticFS, name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

var scriptTag = regexp.MustCompile(`(?i)<script[^>]*>`)

// The policy refuses inline styles, inline scripts and event handlers, so the templates must not have them.
func TestTemplatesHaveNoInlineStyleOrScript(t *testing.T) {
	bad := map[string]*regexp.Regexp{
		"a style attribute":  regexp.MustCompile(`(?i)\sstyle\s*=`),
		"a style element":    regexp.MustCompile(`(?i)<style[\s>]`),
		"an inline script":   regexp.MustCompile(`(?i)<script(\s[^>]*)?>\s*[^<\s]`),
		"an event handler":   regexp.MustCompile(`(?i)\son[a-z]+\s*=`),
		"a javascript: link": regexp.MustCompile(`(?i)javascript:`),
	}
	files, err := fs.Glob(templateFS, "templates/*.html")
	if err != nil || len(files) == 0 {
		t.Fatalf("no templates: %v", err)
	}
	for _, f := range files {
		b, _ := fs.ReadFile(templateFS, f)
		for what, re := range bad {
			if loc := re.FindIndex(b); loc != nil {
				t.Errorf("%s has %s: %q", f, what, b[loc[0]:min(len(b), loc[1]+40)])
			}
		}
		for _, tag := range scriptTag.FindAll(b, -1) {
			if !strings.Contains(string(tag), " src=") {
				t.Errorf("%s has a script without src: %q", f, tag)
			}
		}
	}
}

var (
	firstControlRE = regexp.MustCompile(`(?i)<(a|button|select|textarea)[\s>]|<input(?:\s[^>]*)?>`)
	thRE           = regexp.MustCompile(`(?i)<th[\s>][^>]*>|<th>`)
	roleImgRE      = regexp.MustCompile(`(?i)<[a-z]+[^>]*\srole="img"[^>]*>`)
	imgRE          = regexp.MustCompile(`(?i)<img\s[^>]*>`)
	styleAttrRE    = regexp.MustCompile(`(?i)<[a-z][^>]*\sstyle\s*=`)
)

// checkPageStructure checks the parts of a page that a keyboard and a screen reader need: the skip link first, one
// main landmark that it points to, one h1, table heads with a scope, a name for each image, and no style attribute.
func checkPageStructure(t *testing.T, path, page string) {
	t.Helper()
	const skip = `<a class="skip" href="#main">Skip to the main content</a>`
	if i := strings.Index(page, "<body"); i < 0 {
		t.Errorf("%s: no body", path)
	} else {
		body := page[i:]
		for _, m := range firstControlRE.FindAllStringIndex(body, -1) {
			tag := body[m[0]:m[1]]
			if strings.Contains(tag, `type="hidden"`) {
				continue
			}
			if !strings.HasPrefix(body[m[0]:], skip) {
				t.Errorf("%s: the first control is %q, not the skip link", path, body[m[0]:min(len(body), m[0]+80)])
			}
			break
		}
	}
	if n := strings.Count(page, "<h1"); n != 1 {
		t.Errorf("%s: %d h1 elements, want 1", path, n)
	}
	if n := strings.Count(page, "<main"); n != 1 || !regexp.MustCompile(`<main [^>]*id="main"`).MatchString(page) {
		t.Errorf("%s: %d main elements, or main has no id=\"main\"", path, n)
	}
	for _, th := range thRE.FindAllString(page, -1) {
		if !strings.Contains(th, "scope=") {
			t.Errorf("%s: a table head with no scope: %q", path, th)
			break
		}
	}
	for _, el := range roleImgRE.FindAllString(page, -1) {
		if !strings.Contains(el, "aria-label=") && !strings.Contains(el, "aria-labelledby=") {
			t.Errorf("%s: an image with no name: %q", path, el)
		}
	}
	for _, el := range imgRE.FindAllString(page, -1) {
		if !strings.Contains(el, "alt=") {
			t.Errorf("%s: an img with no alt: %q", path, el)
		}
	}
	if loc := styleAttrRE.FindStringIndex(page); loc != nil {
		t.Errorf("%s: a style attribute: %q", path, page[loc[0]:min(len(page), loc[1]+40)])
	}
	// The live parts change every second: only the toasts, the palette count and #live-status speak.
	if n := strings.Count(page, "aria-live="); n > 2 {
		t.Errorf("%s: %d aria-live attributes", path, n)
	}
}

// The signed-out page has the same structure.
func TestSignInPageStructure(t *testing.T) {
	rec := httptest.NewRecorder()
	pageServer(t).ServeHTTP(rec, httptest.NewRequest("GET", "/login", nil))
	checkPageStructure(t, "/login", rec.Body.String())
}

// Every page of a signed-in admin, with two kernels: skip link, landmarks, headings, table heads, names.
func TestPagesStructureForKeyboardAndScreenReaders(t *testing.T) {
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
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !(nodes[0].State().Connected && nodes[1].State().Connected) {
		time.Sleep(20 * time.Millisecond)
	}
	admin, _ := signIn(t, ts, st, "ada", RoleAdmin)
	paths := []string{"/", "/kernels/k1", "/kernels/nope", "/features", "/features?feature=shop", "/features?feature=shop&tab=operations", "/features?feature=shop&tab=activity", "/features?q=sh", "/operations", "/operations/shop/buy",
		"/operations?kernel=k1&op=shop.buy", "/operations?kernel=k1&op=shop.buy&tab=callers", "/operations?kernel=k1&op=shop.buy&tab=failures",
		"/logs", "/logs?level=error&q=shop", "/alerts", "/?range=15m", "/settings/runtime", "/data/tokens/revoke?name=dev&kernel=k1", "/users", "/account", "/account/password",
		"/search", "/search?q=shop"}
	for _, d := range []string{"info", "features", "catalog", "calls", "processes", "runners", "workflows", "events", "storage",
		"security", "tokens", "keys", "metrics"} {
		paths = append(paths, "/data/"+d)
	}
	for _, p := range paths {
		res, page := get(admin, ts.URL, p)
		if res.StatusCode != 200 && p != "/kernels/nope" {
			t.Errorf("%s: %d", p, res.StatusCode)
			continue
		}
		checkPageStructure(t, p, page)
		if !strings.Contains(page, `<p class="sr-only" id="live-status" role="status"></p>`) {
			t.Errorf("%s: no #live-status region", p)
		}
		checkControls(t, p, page)
	}
}

var (
	switchRE     = regexp.MustCompile(`<button[^>]*class="tgl"[^>]*>`)
	drawerRE     = regexp.MustCompile(`<aside class="card feature-panel"[^>]*>`)
	drawerTabsRE = regexp.MustCompile(`<nav class="drawer-tabs"[^>]*>`)
)

// checkControls checks the switches, the drawers and their tab strips: each switch has a name and says its state
// in aria-pressed; a drawer is a labelled landmark with a Close link and a labelled tab strip.
func checkControls(t *testing.T, path, page string) {
	t.Helper()
	for _, b := range switchRE.FindAllString(page, -1) {
		if !strings.Contains(b, `aria-label="Turn `) || !strings.Contains(b, `aria-pressed="`) {
			t.Errorf("%s: a switch with no name or no state: %q", path, b)
		}
	}
	for _, a := range drawerRE.FindAllString(page, -1) {
		if !strings.Contains(a, `aria-labelledby="panel-title"`) || !strings.Contains(page, `<a class="drawer-close" href=`) {
			t.Errorf("%s: a drawer with no name or no Close link: %q", path, a)
		}
	}
	for _, n := range drawerTabsRE.FindAllString(page, -1) {
		if !strings.Contains(n, `aria-label="Parts of `) {
			t.Errorf("%s: a tab strip with no name: %q", path, n)
		}
	}
	if (strings.Contains(path, "op=") || strings.Contains(path, "feature=")) && len(drawerRE.FindAllString(page, -1)) != 1 {
		t.Errorf("%s: no drawer", path)
	}
}

// sortHeadRE finds the head of a column that sorts: a th with a sort link in it.
var sortHeadRE = regexp.MustCompile(`<th[^>]*><a class="sort"[^>]*>`)

// checkSortHeads checks the heads that sort a table: each says its state in aria-sort, and one says the order.
func checkSortHeads(t *testing.T, path, page string, want int) {
	t.Helper()
	heads := sortHeadRE.FindAllString(page, -1)
	if len(heads) != want {
		t.Errorf("%s: %d sortable heads, want %d", path, len(heads), want)
	}
	sorted := 0
	for _, th := range heads {
		switch {
		case strings.Contains(th, `aria-sort="ascending"`), strings.Contains(th, `aria-sort="descending"`):
			sorted++
		case !strings.Contains(th, `aria-sort="none"`):
			t.Errorf("%s: a sortable head with no aria-sort: %q", path, th)
		}
	}
	if want > 0 && sorted != 1 {
		t.Errorf("%s: %d heads say the order, want 1", path, sorted)
	}
}

// The metrics pages (every range, both comparisons, one operation, the filters, the empty states), the overview
// with the stored hour, and the busiest operations card follow the same rules as the other pages.
func TestMetricsPagesStructure(t *testing.T) {
	ts, st := testServerWith(t, metricsFleet(t, "ck1", "ck2"))
	cleanOps(t, st)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Minute)
	var in []store.OpSample
	var ks []store.KernelSample
	for i := 0; i < 26*60; i++ { // the 24 hours range and 24 hours ago for the first two hours of it
		m := now.Add(-time.Duration(i) * time.Minute)
		in = append(in,
			store.OpSample{Kernel: "ck1", Feature: "shop", Op: "buy", Minute: m, SpanSeconds: 60, Calls: 120, E4: 2, E5: 6, SumSeconds: 4, Bounds: testBounds, Buckets: tb(4, 120),
				Codes: map[string]int64{"503 ledger_unavailable": 6, "409 insufficient_funds": 2}},
			store.OpSample{Kernel: "ck1", Feature: "shop", Op: "browse", Minute: m, SpanSeconds: 60, Calls: 60, E4: 3, SumSeconds: 0.3, Bounds: testBounds, Buckets: tb(1, 60),
				Codes: map[string]int64{"429 rate_limited": 3}})
		ks = append(ks, store.KernelSample{Kernel: "ck1", Minute: m, UptimeSeconds: 1e6 - float64(i)*60, AlertsFiring: map[bool]int{true: 1}[i < 5]})
		if i < 90 {
			in = append(in, store.OpSample{Kernel: "ck2", Feature: "shop", Op: "buy", Minute: m, SpanSeconds: 60, Calls: 50, SumSeconds: 8, Bounds: testBounds, Buckets: tb(6, 50)})
			ks = append(ks, store.KernelSample{Kernel: "ck2", Minute: m, UptimeSeconds: float64(90-i) * 60})
		}
	}
	if err := st.AddOpSamples(ctx, in); err != nil {
		t.Fatal(err)
	}
	if err := st.AddKernelSamples(ctx, ks); err != nil {
		t.Fatal(err)
	}
	viewer, _ := signIn(t, ts, st, "vic", RoleViewer)

	paths := []string{"/", "/metrics", "/metrics?kernel=all", "/metrics?kernel=ck1&op=shop.buy", "/metrics?kernel=ck1&op=shop.buy&compare=yesterday",
		"/metrics?kernel=ck1&sort=p95&dir=asc", "/metrics?kernel=ck1&q=nothing", "/metrics?kernel=ck1&code=503+ledger_unavailable",
		"/metrics?kernel=ck2&range=15m&compare=yesterday", "/metrics?kernel=ck1&op=shop.nothing"}
	for _, r := range []string{"15m", "1h", "6h", "24h"} {
		paths = append(paths, "/metrics?kernel=ck1&range="+r, "/metrics?kernel=ck1&compare=yesterday&range="+r, "/metrics?compare=kernels&range="+r)
	}
	for _, p := range paths {
		res, page := get(viewer, ts.URL, p)
		if res.StatusCode != 200 {
			t.Errorf("%s: %d", p, res.StatusCode)
			continue
		}
		checkPageStructure(t, p, page)
		if !strings.Contains(page, `<p class="sr-only" id="live-status" role="status"></p>`) {
			t.Errorf("%s: no #live-status region", p)
		}
		if strings.HasPrefix(p, "/metrics") {
			want := 5 // operation, calls, error rate, p95, mean
			if strings.Contains(p, "q=nothing") {
				want = 0 // no operation matches: no table
			}
			checkSortHeads(t, p, page, want)
			if !strings.Contains(page, `<a href="/metrics" aria-current="page">`) {
				t.Errorf("%s: the rail does not mark Metrics", p)
			}
		}
	}

	// The busiest operations card, as htmx asks for it: a heading, a table with column heads, no live region, no style.
	req, _ := http.NewRequest("GET", ts.URL+"/fragments/busiest", nil)
	req.Header.Set("HX-Request", "true")
	res, err := viewer.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	busy := string(b)
	if res.StatusCode != 200 || !strings.Contains(busy, `<h2 id="busiest-title">`) || !strings.Contains(busy, `<th scope="col">Operation</th>`) {
		t.Fatalf("busiest: %d %s", res.StatusCode, busy)
	}
	if strings.Contains(busy, "aria-live=") || styleAttrRE.MatchString(busy) || strings.Contains(busy, "<h1") {
		t.Errorf("busiest: a live region, a style attribute or an h1: %s", busy)
	}

	// The CSV export: a file to save, with the headers of every answer; a wrong query gets plain text.
	for _, tc := range []struct{ path, ctype, disp string }{
		{"/metrics.csv?kernel=ck1&range=1h", "text/csv; charset=utf-8", `attachment; filename="metrics-ck1-1h-`},
		{"/metrics.csv?kernel=all&range=15m&op=shop.buy", "text/csv; charset=utf-8", `attachment; filename="metrics-all-15m-`},
		{"/metrics.csv?compare=kernels&range=6h&feature=shop", "text/csv; charset=utf-8", `attachment; filename="metrics-ck1-6h-`},
		{"/metrics.csv?kernel=nope", "text/plain; charset=utf-8", ""},
		{"/metrics.csv?range=2d", "text/plain; charset=utf-8", ""},
		{"/metrics.csv?op=nodot", "text/plain; charset=utf-8", ""},
	} {
		res, body := get(viewer, ts.URL, tc.path)
		h := res.Header
		if h.Get("Content-Type") != tc.ctype || !strings.HasPrefix(h.Get("Content-Disposition"), tc.disp) || (tc.disp == "") != (h.Get("Content-Disposition") == "") {
			t.Errorf("%s: %d %q %q", tc.path, res.StatusCode, h.Get("Content-Type"), h.Get("Content-Disposition"))
		}
		if tc.disp != "" && (res.StatusCode != 200 || !strings.HasSuffix(h.Get("Content-Disposition"), `.csv"`) || !strings.HasPrefix(body, "time_utc,step_seconds,kernel,operation,")) {
			t.Errorf("%s: %d, the file does not start with the header row: %.80q", tc.path, res.StatusCode, body)
		}
		if tc.disp == "" && res.StatusCode != 400 && res.StatusCode != 404 {
			t.Errorf("%s: %d, want 400 or 404", tc.path, res.StatusCode)
		}
		if h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Cache-Control") != "no-store" || !strings.HasPrefix(h.Get("Content-Security-Policy"), "default-src 'none'") {
			t.Errorf("%s: the headers of every answer are missing: %v", tc.path, h)
		}
	}
}

// themeTokens reads the colour tokens (--name: #RRGGBB) of the first CSS block that starts with sel.
func themeTokens(t *testing.T, css, sel string) map[string]string {
	t.Helper()
	i := strings.Index(css, sel+" {")
	if i < 0 {
		t.Fatalf("base.css has no block %q", sel)
	}
	block := css[i : i+strings.Index(css[i:], "}")]
	m := map[string]string{}
	for _, kv := range regexp.MustCompile(`--([a-z0-9-]+):\s*(#[0-9A-Fa-f]{6})\b`).FindAllStringSubmatch(block, -1) {
		m[kv[1]] = strings.ToUpper(kv[2])
	}
	return m
}

// contrast gives the WCAG contrast ratio of two #RRGGBB colours.
func contrast(a, b string) float64 {
	lum := func(h string) float64 {
		var rgb [3]float64
		for i := range rgb {
			var v int
			for _, c := range h[1+2*i : 3+2*i] {
				v = v*16 + strings.IndexRune("0123456789ABCDEF", c)
			}
			s := float64(v) / 255
			if s <= 0.03928 {
				rgb[i] = s / 12.92
			} else {
				rgb[i] = math.Pow((s+0.055)/1.055, 2.4)
			}
		}
		return 0.2126*rgb[0] + 0.7152*rgb[1] + 0.0722*rgb[2]
	}
	la, lb := lum(a), lum(b)
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

// The text and the grounds that the pages use together keep 4.5:1 in every theme; the switch, the field edges and
// the focus ring keep 3:1. The compact density changes only the spacing, never a colour.
func TestThemeContrast(t *testing.T) {
	css := mustRead(t, "static/base.css")
	themes := map[string]map[string]string{
		"gopcorn": themeTokens(t, css, ":root"),
		"night":   themeTokens(t, css, `:root[data-theme="night"]`),
	}
	// Every theme sets the same tokens, so a component never meets a missing one.
	for name, th := range themes {
		for k := range themes["gopcorn"] {
			if th[k] == "" {
				t.Errorf("%s has no --%s", name, k)
			}
		}
		if got := strings.ToUpper(themeColor(name)); got != th["side"] {
			t.Errorf("%s: the theme-color is %s, but --side is %s", name, got, th["side"])
		}
	}
	text := [][2]string{
		// page text on the page, the cards, a selected row (Features, Operations) and an error row (Logs)
		{"ink", "bg"}, {"ink", "surface"}, {"ink", "accent-soft"}, {"ink", "bad-bg"}, {"ink", "warn-bg"},
		{"text-2", "bg"}, {"text-2", "surface"}, {"text-2", "accent-soft"}, {"text-2", "bad-bg"}, {"text-2", "warn-bg"},
		{"muted", "bg"}, {"muted", "surface"}, {"muted", "accent-soft"}, {"muted", "bad-bg"}, {"muted", "warn-bg"},
		{"accent", "bg"}, {"accent", "surface"}, {"accent", "accent-soft"}, {"accent", "bad-bg"},
		{"accent-ink", "surface"}, {"accent-ink", "accent-soft"}, // the hover of a link, the current tab
		// a tinted part of a card and the head of a table; a plain pill
		{"ink", "inset"}, {"text-2", "inset"}, {"muted", "inset"}, {"accent", "inset"}, {"ink", "off-bg"},
		{"ink", "ok-bg"}, {"accent", "ok-bg"}, {"accent", "warn-bg"}, // banners and the links in them
		// the rail, the first key number and the sign-in page
		{"on-side", "side"}, {"on-side-on", "side-on"}, {"on-side", "side-hover"}, {"side-muted", "side"}, {"side-muted", "side-hover"}, {"on-lead", "lead"},
		// the filled labels, and the names at the end of the lines of a chart
		{"on-solid-ok", "solid-ok"}, {"on-solid-warn", "solid-warn"}, {"on-solid-bad", "solid-bad"}, {"chart", "surface"}, {"chart-2", "surface"},
		// status words: pills, badges, error lines, the live mark
		{"ok", "ok-bg"}, {"ok", "surface"}, {"ok", "bg"}, {"warn", "warn-bg"}, {"warn", "surface"},
		{"bad", "bad-bg"}, {"bad", "surface"}, {"bad", "bg"}, {"off", "off-bg"}, {"off", "surface"},
		// filled controls: primary and danger buttons, the current chip, the toast
		{"on-accent", "brand"}, {"on-accent", "accent"}, {"on-accent", "bad"}, {"on-strong", "strong"}, {"surface", "ink"},
	}
	ui := [][2]string{
		{"accent", "surface"}, {"accent", "bg"}, {"field", "surface"}, {"field", "bg"},
		{"switch-off", "surface"}, {"switch-on", "surface"}, {"warn-bar", "surface"},
		{"switch-off", "accent-soft"}, {"switch-on", "accent-soft"}, // the switches in a selected row
		{"brand", "surface"}, {"side-ok", "side-hover"}, {"side-warn", "side-hover"}, {"side-bad", "side-hover"}, // chart marks, the dot of the fleet line
		{"accent", "accent-soft"}, // the focus ring in a selected row, and the ring of a plain pill in a selected row
	}
	for name, th := range themes {
		for _, list := range []struct {
			pairs [][2]string
			min   float64
		}{{text, 4.5}, {ui, 3}} {
			for _, p := range list.pairs {
				fg, bg := th[p[0]], th[p[1]]
				if fg == "" || bg == "" {
					t.Errorf("%s: no token --%s or --%s", name, p[0], p[1])
					continue
				}
				if c := contrast(fg, bg); c < list.min {
					t.Errorf("%s: --%s %s on --%s %s is %.2f:1, want %.1f:1", name, p[0], fg, p[1], bg, c, list.min)
				}
			}
		}
	}
	comp := mustRead(t, "static/components.css") + mustRead(t, "static/shell.css")
	for _, line := range strings.Split(comp, "\n") {
		if strings.Contains(line, `[data-density="compact"]`) && regexp.MustCompile(`(^|[;{\s])(color|background|font-size)\s*:`).MatchString(line) {
			t.Errorf("a compact rule changes a colour or the text size: %s", strings.TrimSpace(line))
		}
	}
}

// The themes have the colours of the logo only: amber, cream, butter and brown (one warm hue), teal, and white. A red,
// a green, a blue or a violet fails here. The same goes for a colour that is written outside the tokens.
func TestThemeColours(t *testing.T) {
	css := mustRead(t, "static/base.css")
	hue := func(h string) (deg, sat float64) {
		n, err := strconv.ParseUint(h[1:], 16, 32)
		if err != nil {
			t.Fatal(err)
		}
		r, g, b := float64(n>>16), float64(n>>8&255), float64(n&255)
		hi, lo := max(r, g, b), min(r, g, b)
		if hi == lo {
			return 0, 0
		}
		switch hi {
		case r:
			deg = 60 * (g - b) / (hi - lo)
		case g:
			deg = 120 + 60*(b-r)/(hi-lo)
		default:
			deg = 240 + 60*(r-g)/(hi-lo)
		}
		return deg, (hi - lo) / hi
	}
	for _, sel := range []string{":root", `:root[data-theme="night"]`} {
		for name, c := range themeTokens(t, css, sel) {
			deg, sat := hue(c)
			warm, teal := deg >= 20 && deg <= 50, deg >= 180 && deg <= 195
			tint := sat < 0.1 // a teal so light that it is nearly white (--accent-soft)
			if sat != 0 && !warm && !teal && !tint {
				t.Errorf("%s: --%s %s is not a colour of the logo (hue %.0f)", sel, name, c, deg)
			}
		}
	}
	for _, f := range []string{"static/components.css", "static/shell.css", "static/motion.css"} {
		if m := regexp.MustCompile(`:[^;{}]*#[0-9A-Fa-f]{3,8}\b`).FindString(mustRead(t, f)); m != "" {
			t.Errorf("%s has a colour outside the tokens: %s", f, m)
		}
	}
}
