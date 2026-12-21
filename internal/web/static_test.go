package web

import (
	"context"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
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
		"/static/base.css":                               "text/css",
		"/static/shell.css":                              "text/css",
		"/static/components.css":                         "text/css",
		"/static/fonts/atkinson-hyperlegible-next.woff2": "font/woff2",
		"/static/fonts/atkinson-hyperlegible-mono.woff2": "font/woff2",
		"/static/fonts/OFL.txt":                          "text/plain",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), ctype) {
			t.Errorf("%s: %d %q, want 200 %s", path, rec.Code, rec.Header().Get("Content-Type"), ctype)
		}
	}
	css, _ := fs.ReadFile(staticFS, "static/base.css")
	for _, f := range []string{"/static/fonts/atkinson-hyperlegible-next.woff2", "/static/fonts/atkinson-hyperlegible-mono.woff2"} {
		if !strings.Contains(string(css), f) {
			t.Errorf("base.css does not use %s", f)
		}
	}
}

// The scripts of the palette, the toasts and the preferences are files of the dashboard, served as JavaScript,
// loaded with defer, and use no eval, no inline HTML and no dialog boxes of the browser.
func TestScriptsAreFilesWithNoEval(t *testing.T) {
	h := bareServer(t)
	for _, name := range []string{"palette.js", "toast.js", "prefs.js", "live.js"} {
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
	for _, want := range []string{`<script src="/static/toast.js" defer></script>`, `<script src="/static/palette.js" defer></script>`, `<script src="/static/live.js" defer></script>`} {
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
	paths := []string{"/", "/kernels/k1", "/kernels/nope", "/features", "/features?feature=shop", "/operations", "/operations/shop/buy",
		"/failures", "/kernel-audit", "/alerts", "/history", "/audit", "/actions", "/users", "/account", "/account/password",
		"/search", "/search?q=shop"}
	for _, d := range []string{"info", "features", "catalog", "calls", "processes", "runners", "workflows", "events", "storage",
		"security", "tokens", "keys", "limits", "log-level", "policy", "audit", "metrics"} {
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

// The metrics pages (every range, both comparisons, one operation, the filters, the empty states), the fleet page
// with the metrics strip, and the strip itself follow the same rules as the other pages.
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

	// The strip, as htmx asks for it: a heading, names for the chart, no live region, no style.
	req, _ := http.NewRequest("GET", ts.URL+"/fragments/metrics-strip", nil)
	req.Header.Set("HX-Request", "true")
	res, err := viewer.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	strip := string(b)
	if res.StatusCode != 200 || !strings.Contains(strip, `<h2 id="strip-title">`) || !strings.Contains(strip, `<dl class="strip">`) {
		t.Fatalf("strip: %d %s", res.StatusCode, strip)
	}
	for _, el := range roleImgRE.FindAllString(strip, -1) {
		if !strings.Contains(el, "aria-label=") {
			t.Errorf("strip: an image with no name: %q", el)
		}
	}
	// A dl holds only dt and dd (in a div): the line under a number is a second dd.
	if dl := strip[strings.Index(strip, `<dl class="strip">`):]; regexp.MustCompile(`</d[dt]>\s*<(?:[^d/]|d[^dt])`).MatchString(dl[:strings.Index(dl, "</dl>")]) {
		t.Errorf("strip: the dl holds an element that is not dt or dd: %s", dl)
	}
	if strings.Contains(strip, "aria-live=") || styleAttrRE.MatchString(strip) || strings.Contains(strip, "<h1") {
		t.Errorf("strip: a live region, a style attribute or an h1: %s", strip)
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
