package web

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gopcorn/dashboard/internal/fleet"
)

// The files in testdata/data are answers of scratch kernels: info, calls, catalog, limits, policy, security,
// tokens, keys, log-level, events, storage and processes from the survey kernel (out/), and *_eu1.json,
// *_eu2.json, audit_eu1.json and workflows_501.json from the two kernels of the screenshots, which have event,
// storage and key sources. runners, processes and workflows were empty on every scratch kernel: their
// *_sample.json files follow the JSON tags of the kernel structs (runner.Info, the processes list, the
// workflow rows).
func readData(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/data/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func okResult(kernel string, body []byte) fleet.Result {
	return fleet.Result{Kernel: kernel, Status: 200, Body: body}
}

// renderData draws the template data_body for a page, as the fragment route does.
func renderData(t *testing.T, what, role string, results ...fleet.Result) string {
	t.Helper()
	pages, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)
	data := map[string]any{"What": what, "Src": dataSources[what], "Cards": buildDataCards(what, results, nil, now),
		"Wide": dataWide[what], "Change": changeFor(what, role), "User": nil}
	var buf bytes.Buffer
	if err := pages["data"].ExecuteTemplate(&buf, "data_body", data); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if strings.Contains(out, " style=") {
		t.Errorf("%s: the HTML has a style attribute", what)
	}
	return out
}

var trRE = regexp.MustCompile(`<tr>`)

// rowsOf counts the body rows of the tables in a piece of HTML (the head row has no plain <tr> in a tbody).
func rowsOf(html string) int {
	n := 0
	for _, part := range strings.Split(html, "<tbody>")[1:] {
		body, _, _ := strings.Cut(part, "</tbody>")
		n += len(trRE.FindAllString(body, -1))
	}
	return n
}

func wantAll(t *testing.T, what, html string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(html, w) {
			t.Errorf("%s: no %q in\n%s", what, w, html)
		}
	}
}

// Version and config: a card for each kernel, and the kernel that runs another version and config is marked.
func TestDataInfo(t *testing.T) {
	html := renderData(t, "info", RoleViewer, okResult("eu-1", readData(t, "info_eu1.json")), okResult("eu-2", readData(t, "info_eu2.json")),
		okResult("eu-4", readData(t, "info_eu1.json")))
	wantAll(t, "info", html, `<h2 id="dk-eu-1"><a href="/kernels/eu-1">eu-1</a></h2>`, `<span class="mono">v1.7.0</span>`, `<span class="mono">cfg-b7</span>`,
		`Most kernels run <span class="mono">v1.7.0</span>.`, `Most kernels run <span class="mono">cfg-ops</span>.`, `Read at <time datetime="2026-12-20T15:00:00Z">15:00:00</time> UTC`,
		`2026-12-20 14:44:41 UTC`)
	if n := strings.Count(html, `<span class="pill warn">differs</span>`); n != 2 {
		t.Errorf("info: %d marks differs, want 2 (the version and the config of eu-2)", n)
	}
}

// Calls: a row for each pair, most calls first, with links to the operation of that kernel.
func TestDataCalls(t *testing.T) {
	html := renderData(t, "calls", RoleViewer, okResult("eu-1", readData(t, "calls.json")))
	if n := rowsOf(html); n != 2 {
		t.Errorf("calls: %d rows, want 2", n)
	}
	debit, place := strings.Index(html, `href="/operations/wallet/debit?kernel=eu-1"`), strings.Index(html, `href="/operations/orders/place?kernel=eu-1"`)
	if debit < 0 || place < 0 || debit > place {
		t.Error("calls: wallet.debit (432 calls) does not come before orders.place (348 calls)")
	}
	wantAll(t, "calls", html, `<td class="num">432</td><td class="num">60</td><td class="num"><span class="badtext">24</span></td><td class="num">7.0 ms</td>`,
		`The kernel keeps at most 1000 pairs.`)
	empty := renderData(t, "calls", RoleViewer, okResult("eu-2", []byte(`{"edges":[],"max_edges":1000}`)))
	wantAll(t, "calls", empty, `No feature called another feature yet.`)
}

func TestDataEventsAndStorage(t *testing.T) {
	html := renderData(t, "events", RoleViewer, okResult("eu-1", readData(t, "events_eu1.json")), okResult("eu-2", readData(t, "events.json")))
	if n := rowsOf(html); n != 2 {
		t.Errorf("events: %d topic rows, want 2", n)
	}
	wantAll(t, "events", html, `<span class="pill ok">durable</span>`, `<dt>Oldest waiting</dt><dd>1.84 s</dd>`, `<td class="mono">order.placed</td>`,
		`<span class="pill warn">needs attention</span>`, `<span class="pill off">in memory</span>`, `No topics yet.`)

	html = renderData(t, "storage", RoleViewer, okResult("eu-1", readData(t, "storage_eu1.json")), okResult("eu-2", readData(t, "storage.json")))
	if n := rowsOf(html); n != 5 {
		t.Errorf("storage: %d rows, want 3 backends and 2 migrations", n)
	}
	wantAll(t, "storage", html, `<span class="pill ok">healthy</span>`, `<span class="pill bad">not healthy</span>`, `dial tcp: connection refused`,
		`<td class="num">6 of 20</td>`, `<td class="mono">001_orders.sql</td>`, `title="9f2c4be17a0d55e3c1">9f2c4be17a0d</span>`,
		`The kernel says: the data is in memory.`, `This kernel has no backend to check.`, `No migration ran on this kernel.`)
}

func TestDataListsWithRawData(t *testing.T) {
	for _, tc := range []struct {
		what, file string
		rows       int
		wants      []string
	}{
		{"catalog", "catalog.json", 3, []string{`<td><b>shop</b></td><td class="mono">1.2.0</td>`, `<span class="tag">refund</span>`}},
		{"runners", "runners_sample.json", 2, []string{`<span class="pill ok">running</span>`, `<span class="pill warn">backing_off</span>`, `dial tcp 10.0.0.7:5432: connection refused`, `needed for ready`}},
		{"processes", "processes_sample.json", 1, []string{`<b>payments-proc</b>`, `<span class="tag">refunds</span>`}},
		{"workflows", "workflows_sample.json", 2, []string{`<span class="pill ok">Running</span>`, `<span class="pill bad">Failed</span>`, `payment declined`}},
	} {
		html := renderData(t, tc.what, RoleViewer, okResult("eu-1", readData(t, tc.file)))
		if n := strings.Count(strings.SplitN(html, "<details", 2)[0], "<tr><td"); n != tc.rows {
			t.Errorf("%s: %d rows, want %d", tc.what, n, tc.rows)
		}
		wantAll(t, tc.what, html, append(tc.wants, `<details class="raw"><summary>Raw data</summary>`)...)
	}
	empty := renderData(t, "runners", RoleViewer, okResult("eu-1", readData(t, "runners.json")))
	wantAll(t, "runners", empty, `This kernel has no runners.`)
	empty = renderData(t, "processes", RoleViewer, okResult("eu-1", readData(t, "processes.json")))
	wantAll(t, "processes", empty, `This kernel runs all its features in its own process.`)
}

// Tokens and keys: names, scopes as chips, the state as a word. A value that a kernel sends never shows.
func TestDataTokensNeverShowAValue(t *testing.T) {
	body := strings.Replace(string(readData(t, "tokens.json")), `"name":"reader"`, `"name":"reader","token":"reader-token-0123456789","value":"s3cr3t-value"`, 1)
	body = strings.Replace(body, `{"name":"dev"`, `{"name":"old","scopes":["read"],"expires":"2026-01-01T00:00:00Z"},{"name":"gone","scopes":["read"],"revoked":true},{"name":"dev"`, 1)
	html := renderData(t, "tokens", RoleAdmin, okResult("eu-1", []byte(body)))
	for _, secret := range []string{"reader-token-0123456789", "s3cr3t-value", "change-me-please-0123", "Raw data"} {
		if strings.Contains(html, secret) {
			t.Errorf("tokens: the page shows %q", secret)
		}
	}
	if n := rowsOf(html); n != 4 {
		t.Errorf("tokens: %d rows, want 4", n)
	}
	wantAll(t, "tokens", html, `<td><b>dev</b></td>`, `<span class="tag">* all scopes</span>`, `<span class="tag">read</span>`, `2026-12-20 11:24:16`,
		`from 127.0.0.1`, `<span class="muted">no end date</span>`, `<span class="pill ok">active</span>`, `<span class="pill warn">ended</span>`,
		`<span class="pill bad">revoked</span>`, `The kernel never sends the value of a token.`)

	keys := strings.Replace(string(readData(t, "keys_eu1.json")), `"name":"ci-bot"`, `"name":"ci-bot","key":"sk_live_abcdef"`, 1)
	html = renderData(t, "keys", RoleAdmin, okResult("eu-1", []byte(keys)))
	if strings.Contains(html, "sk_live_abcdef") {
		t.Error("keys: the page shows a key")
	}
	wantAll(t, "keys", html, `<td><b>partner-acme</b></td>`, `<span class="tag">orders:read</span>`, `<td class="num">1,204</td>`, `<span class="pill">operator</span>`,
		`<span class="pill bad">revoked</span>`)
}

func TestDataSecurityLimitsPolicy(t *testing.T) {
	html := renderData(t, "security", RoleViewer, okResult("eu-1", readData(t, "security_eu1.json")), okResult("eu-2", readData(t, "security.json")))
	wantAll(t, "security", html, `<span class="pill bad">in use</span> Anyone can read the default token. Replace it.`, `<dt>Admin tokens</dt><dd>2</dd>`,
		`<dt>Own admin address</dt><dd><span class="pill ok">yes</span></dd>`, `<dt>Storage isolation</dt><dd>role</dd>`)
	if n := strings.Count(html, `<h3 class="data-sub">Set-up</h3>`); n != 1 {
		t.Errorf("security: %d set-up parts, want 1: only eu-1 sends facts", n)
	}
	html = renderData(t, "limits", RoleViewer, okResult("eu-1", readData(t, "limits.json")))
	wantAll(t, "limits", html, `<dt>Time limit of a call</dt><dd>2 s</dd>`, `<dt>Calls at the same time</dt><dd><span class="muted">no limit</span></dd>`,
		`<span class="pill off">off</span> for the whole kernel`, `<td class="mono">shop.browse</td><td class="num">20</td><td class="num">10</td>`)
	html = renderData(t, "policy", RoleViewer, okResult("eu-1", readData(t, "policy.json")))
	wantAll(t, "policy", html, `<td class="mono">orders.list</td><td><span class="pill">user</span></td>`, `<span class="tag">wallet:read</span>`, `c3f9e0bcfb77`)
	html = renderData(t, "log-level", RoleViewer, okResult("eu-1", readData(t, "log-level.json")))
	wantAll(t, "log-level", html, `<dd><span class="pill">warn</span></dd>`)
	html = renderData(t, "audit", RoleViewer, okResult("eu-1", readData(t, "audit_eu1.json")))
	wantAll(t, "audit", html, `<td class="mono">alert.firing</td>`, `<span class="muted">rule</span> shop-p95`, `1 event.`)
}

// A kernel that is down, refuses the token or has no such route: a sentence in its card, never a blank.
// A shape the dashboard does not know shows as nested tables.
func TestDataErrorsAndFallback(t *testing.T) {
	html := renderData(t, "tokens", RoleViewer,
		fleet.Result{Kernel: "eu-3", Error: "dial tcp 127.0.0.1:19339: connect: connection refused"},
		fleet.Result{Kernel: "eu-2", Status: 403, Error: "the kernel answered 403: forbidden", Body: []byte(`{"error":"forbidden"}`)})
	wantAll(t, "tokens", html, `<b>No data from eu-3.</b> The dashboard cannot reach this kernel: dial tcp 127.0.0.1:19339: connect: connection refused. The dashboard asks again in 5 seconds.`,
		`<b>No data from eu-2.</b> The kernel refused the token of the dashboard (the kernel answered 403: forbidden). The token needs the scope tokens:read.`)
	html = renderData(t, "workflows", RoleViewer, fleet.Result{Kernel: "eu-1", Status: 501, Error: "the kernel answered 501: no engine", Body: readData(t, "workflows_501.json")})
	wantAll(t, "workflows", html, `<div class="note warn" role="status">`, `<b>Not available on eu-1.</b> This kernel does not offer this view: this kernel has no workflow engine`)
	html = renderData(t, "features", RoleViewer, okResult("eu-1", []byte(`[{"name":"shop","enabled":true,"ops":4}]`)))
	wantAll(t, "features", html, `<table class="grid">`, `<td>shop</td>`)
	// A known page whose answer has another shape falls back to the nested tables too.
	html = renderData(t, "calls", RoleViewer, okResult("eu-1", []byte(`["not","edges"]`)))
	wantAll(t, "calls", html, `<div class="raw-json"><ul><li>not</li>`)
	if html := renderData(t, "info", RoleViewer); !strings.Contains(html, "No kernels are set up.") {
		t.Error("no kernels: no empty state")
	}
}

// Only a person with the role of the change sees the link to its card on /actions.
func TestDataChangeLinks(t *testing.T) {
	for _, tc := range []struct{ what, role, href string }{
		{"limits", RoleAdmin, "/actions#limits"}, {"limits", RoleOperator, ""}, {"limits", RoleViewer, ""},
		{"tokens", RoleAdmin, "/actions#token-revoke"}, {"keys", RoleOperator, ""},
		{"events", RoleOperator, "/actions#events-replay"}, {"events", RoleViewer, ""}, {"info", RoleAdmin, ""},
	} {
		c := changeFor(tc.what, tc.role)
		got := ""
		if c != nil {
			got = c.Href
			if _, ok := findAction(strings.TrimPrefix(c.Href, "/actions#")); !ok {
				t.Errorf("%s: the link goes to no action card: %s", tc.what, c.Href)
			}
		}
		if got != tc.href {
			t.Errorf("%s as %s: link %q, want %q", tc.what, tc.role, got, tc.href)
		}
	}
}

// The data pages with real routes: a viewer and an admin, a kernel that answers and one that is down.
func TestDataPages(t *testing.T) {
	k := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		files := map[string]string{"/admin/limits": "limits.json", "/admin/tokens": "tokens.json", "/admin/info": "info_eu1.json"}
		f, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		b, _ := os.ReadFile("testdata/data/" + f)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	}))
	t.Cleanup(k.Close)
	fl := fleet.NewFleet(nil)
	for _, o := range []fleet.Options{{Name: "k1", URL: k.URL}, {Name: "k2", URL: "http://127.0.0.1:1"}} {
		o.Token, o.Insecure = "tok", true
		n, err := fleet.New(o)
		if err != nil {
			t.Fatal(err)
		}
		fl.Add(n)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go fl.Run(ctx)
	ts, st := testServerWith(t, fl)
	viewer, _ := signIn(t, ts, st, "vera", RoleViewer)
	admin, _ := signIn(t, ts, st, "ada", RoleAdmin)

	_, body := get(viewer, ts.URL, "/data/limits")
	wantAll(t, "viewer limits", body, `<a href="/data/limits" aria-current="page">`, `<dt>Time limit of a call</dt><dd>2 s</dd>`, `<b>No data from k2.</b>`,
		`hx-get="/fragments/data/limits" hx-trigger="every 5s"`, `<a href="/data/limits?kernel=k1">k1</a>`)
	if strings.Contains(body, `/actions#limits`) {
		t.Error("a viewer sees the link to change the limits")
	}
	_, body = get(admin, ts.URL, "/data/limits")
	wantAll(t, "admin limits", body, `<a class="btn" href="/actions#limits">`, `Change the rate limits`)
	_, body = get(admin, ts.URL, "/data/tokens?kernel=k1")
	wantAll(t, "admin tokens", body, `<td><b>dev</b></td>`, `<a href="/data/tokens?kernel=k1" aria-current="true">k1</a>`, `hx-get="/fragments/data/tokens?kernel=k1"`)
	if strings.Contains(body, "No data from k2") {
		t.Error("the kernel filter still shows k2")
	}
	res, frag := get(viewer, ts.URL, "/fragments/data/info?kernel=k1")
	if res.StatusCode != 200 || strings.Contains(frag, "<html") || !strings.Contains(frag, `<span class="mono">v1.7.0</span>`) {
		t.Errorf("fragment: %d\n%.300s", res.StatusCode, frag)
	}
}
