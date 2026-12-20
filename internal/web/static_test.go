package web

import (
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/gopcorn/dashboard/internal/config"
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
	for _, name := range []string{"palette.js", "toast.js", "prefs.js"} {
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
	for _, want := range []string{`<script src="/static/toast.js" defer></script>`, `<script src="/static/palette.js" defer></script>`} {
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
