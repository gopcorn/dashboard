package web

import (
	"context"
	"fmt"
	"html"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gopcorn/dashboard/internal/fleet"
	"github.com/gopcorn/dashboard/internal/store"
)

// rtKernel is a fake kernel for the typed forms: it serves the runtime settings, the catalog, the tokens and
// whoami, and records each change that it gets as "ACTOR METHOD PATH BODY".
type rtKernel struct {
	*httptest.Server
	mu      sync.Mutex
	changes []string
}

func newRTKernel(t *testing.T, name, limits string) *rtKernel {
	t.Helper()
	k := &rtKernel{}
	files := map[string][]byte{
		"/admin/limits":    []byte(limits),
		"/admin/log-level": []byte(`{"level":"info"}`),
		"/admin/policy":    readData(t, "policy.json"),
		"/admin/catalog":   readOps(t, "catalog.json"),
		"/admin/whoami":    []byte(`{"name":"dashboard","scopes":["*"]}`),
		"/admin/tokens":    []byte(`[{"name":"dev","scopes":["*"]},{"name":"dashboard","scopes":["*"]},{"name":"old","scopes":["read"],"revoked":true}]`),
		"/admin/keys":      readData(t, "keys.json"),
		"/admin/events":    readData(t, "events_eu1.json"),
	}
	k.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/admin/stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			fl := w.(http.Flusher)
			fmt.Fprintf(w, "event: hello\ndata: {\"instance_id\":%q,\"version\":\"v1.7.0\",\"config_hash\":\"abc\",\"started_at\":\"2026-12-20T11:22:20Z\"}\n\n", name)
			tick := time.NewTicker(100 * time.Millisecond)
			defer tick.Stop()
			for {
				fmt.Fprintf(w, "event: snapshot\ndata: {\"time\":%q,\"ready\":true,\"features\":[{\"name\":\"shop\",\"enabled\":true}]}\n\n", time.Now().Format(time.RFC3339Nano))
				fl.Flush()
				select {
				case <-r.Context().Done():
					return
				case <-tick.C:
				}
			}
		}
		if r.Method != "GET" {
			b, _ := io.ReadAll(r.Body)
			k.mu.Lock()
			k.changes = append(k.changes, r.Header.Get("X-Admin-Actor")+" "+r.Method+" "+r.URL.EscapedPath()+" "+string(b))
			k.mu.Unlock()
			fmt.Fprint(w, `{"status":"ok"}`)
			return
		}
		if b, ok := files[r.URL.Path]; ok {
			_, _ = w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(k.Close)
	return k
}

func (k *rtKernel) got() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string(nil), k.changes...)
}

// rtFleet starts a fleet of fake kernels and waits until they are up.
func rtFleet(t *testing.T, ks map[string]*rtKernel) (*httptest.Server, *store.Store) {
	t.Helper()
	fl := fleet.NewFleet(nil)
	var nodes []*fleet.Node
	for name, k := range ks {
		n, err := fleet.New(fleet.Options{Name: name, URL: k.URL, Token: "secret-kernel-token-0123", Insecure: true})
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
	for _, n := range nodes {
		for time.Now().Before(deadline) && !n.State().Connected {
			time.Sleep(20 * time.Millisecond)
		}
	}
	return ts, st
}

var hiddenRE = regexp.MustCompile(`<input type="hidden" name="(body|exp|sig|action)" value="([^"]*)">`)

// reviewFields reads the hidden fields of the Confirm form of a review page.
func reviewFields(t *testing.T, page string) url.Values {
	t.Helper()
	out := url.Values{}
	for _, m := range hiddenRE.FindAllStringSubmatch(page, -1) {
		out.Set(m[1], html.UnescapeString(m[2]))
	}
	if out.Get("sig") == "" || out.Get("body") == "" {
		t.Fatalf("the review has no signed fields:\n%s", page)
	}
	return out
}

const limitsK2 = `{"timeout_ms":3000,"max_in_flight":0,"in_flight":0,"rate_limit":{"per_second":0,"burst":0,"ops":{"shop.browse":{"per_second":20,"burst":10}}}}`

// The typed form of the limits: the review shows old and new values, the kernels and the person; Confirm sends
// exactly the reviewed JSON to each kernel, in the name of the person, and writes the audit log.
func TestRuntimeLimitsReviewAndConfirm(t *testing.T) {
	k1, k2 := newRTKernel(t, "k1", string(readOps(t, "limits.json"))), newRTKernel(t, "k2", limitsK2)
	ts, st := rtFleet(t, map[string]*rtKernel{"k1": k1, "k2": k2})
	admin, csrf := signIn(t, ts, st, "ada", RoleAdmin)
	op, ocsrf := signIn(t, ts, st, "olga", RoleOperator)

	_, page := get(admin, ts.URL, "/settings/runtime")
	wantAll(t, "runtime page", page, `<form method="post" action="/settings/runtime/limits" class="rt-form limits-form">`,
		`<input type="checkbox" name="kernels" value="k1" checked>`, `<input type="checkbox" name="kernels" value="k2" checked>`,
		`<option value="shop.buy">shop.buy</option>`, `name="rule0_op" value="shop.browse"`, `Applies to the kernels that you tick`,
		`The fields show the limits of k1. The other kernels have other limits.`, `<a href="https://gopcorn.github.io/operate/admin-api/">API reference</a>`,
		`<h2 id="dz-title">Danger zone</h2>`, `href="/data/tokens"`, `href="/data/events#replay"`, `href="/data/keys"`)
	if strings.Contains(page, `option value="shop.browse"`) {
		t.Error("the select offers an operation that has a rule already")
	}

	form := url.Values{"timeout_ms": {"5000"}, "max_in_flight": {"0"}, "per_second": {"0"}, "burst": {"0"}, "from_kernel": {"k1"},
		"rules": {"1"}, "rule0_op": {"shop.browse"}, "rule0_rate": {"20"}, "rule0_burst": {"10"},
		"new_op": {"shop.buy"}, "new_rate": {"2.5"}, "new_burst": {"5"}, "kernels": {"k1", "k2"}}
	res, page := postBody(admin, ts.URL, "/settings/runtime/limits", withCSRF(form, csrf))
	if res.StatusCode != 200 {
		t.Fatalf("review: %d\n%s", res.StatusCode, page)
	}
	wantAll(t, "review", page, `<h1>Review changes</h1>`,
		`<td>Call timeout</td><td class="mono old-val">k1: 2000 ms · k2: 3000 ms</td><td class="mono new-val"><span aria-hidden="true">→ </span>5000 ms</td>`,
		`<td>Rule of shop.buy</td><td class="mono old-val">no rule</td><td class="mono new-val"><span aria-hidden="true">→ </span>2.5 calls/s, burst 5</td>`,
		`<dt>Kernels</dt><dd><span class="kname">k1</span>, <span class="kname">k2</span></dd>`, `<dt>Sent as</dt><dd><b>ada</b></dd>`,
		`<form method="post" action="/settings/runtime/confirm" class="inline review-form">`, `<a class="btn" href="/settings/runtime">Cancel</a>`)
	for _, no := range []string{"Concurrent calls", "Rule of shop.browse", "<td>Rate</td>"} {
		if strings.Contains(page, no) {
			t.Errorf("the review shows %q, which does not change", no)
		}
	}
	if len(k1.got())+len(k2.got()) != 0 {
		t.Fatalf("the review sent a change: %v %v", k1.got(), k2.got())
	}

	confirm := reviewFields(t, page)
	confirm["kernels"] = []string{"k1", "k2"}
	// The signature binds the body, the kernels and the person.
	bad := withCSRF(confirm, csrf)
	bad.Set("body", `{"timeout_ms":100}`)
	if res, page := postBody(admin, ts.URL, "/settings/runtime/confirm", bad); res.StatusCode != 400 || !strings.Contains(page, "This review is not valid.") {
		t.Errorf("a changed body: %d", res.StatusCode)
	}
	bad = withCSRF(confirm, csrf)
	bad["kernels"] = []string{"k1"}
	if res := post(admin, ts.URL, "/settings/runtime/confirm", bad); res.StatusCode != 400 {
		t.Errorf("other kernels: %d", res.StatusCode)
	}
	admin2, csrf2 := signIn(t, ts, st, "abe", RoleAdmin)
	if res := post(admin2, ts.URL, "/settings/runtime/confirm", withCSRF(confirm, csrf2)); res.StatusCode != 400 {
		t.Errorf("another admin: %d", res.StatusCode)
	}
	if res := post(op, ts.URL, "/settings/runtime/confirm", withCSRF(confirm, ocsrf)); res.StatusCode != 403 {
		t.Errorf("an operator confirms the limits: %d", res.StatusCode)
	}
	if res := post(op, ts.URL, "/settings/runtime/limits", withCSRF(form, ocsrf)); res.StatusCode != 403 {
		t.Errorf("an operator changes the limits: %d", res.StatusCode)
	}
	if res := post(admin, ts.URL, "/settings/runtime/confirm", confirm); res.StatusCode != 403 {
		t.Errorf("no CSRF token: %d", res.StatusCode)
	}
	if len(k1.got())+len(k2.got()) != 0 {
		t.Fatalf("a refused confirm sent a change: %v %v", k1.got(), k2.got())
	}

	res, page = postBody(admin, ts.URL, "/settings/runtime/confirm", withCSRF(confirm, csrf))
	if res.StatusCode != 200 {
		t.Fatalf("confirm: %d\n%s", res.StatusCode, page)
	}
	wantAll(t, "result", page, `<h1>Result</h1>`, `<b>2 of 2 kernels</b> accepted the change.`, `<a class="btn" href="/settings/runtime">Back to Runtime</a>`,
		`<a href="/settings/runtime" aria-current="page">Runtime</a>`)
	want := `ada PUT /admin/limits {"timeout_ms":5000,"rate_limit":{"per_second":0,"burst":0,"ops":{"shop.browse":{"per_second":20,"burst":10},"shop.buy":{"per_second":2.5,"burst":5}}}}`
	for name, k := range map[string]*rtKernel{"k1": k1, "k2": k2} {
		if got := k.got(); len(got) != 1 || got[0] != want {
			t.Errorf("%s got %q, want %q", name, got, want)
		}
	}
	rows, err := st.ListAudit(context.Background(), "ada", "act.limits", 5)
	if err != nil || len(rows) != 1 || rows[0].Target != "/admin/limits" {
		t.Fatalf("audit: %v %+v", err, rows)
	}
}

// A form with bad values comes back with the values as typed and a message at each field; nothing is sent.
// A form that changes nothing says so.
func TestRuntimeLimitsValidation(t *testing.T) {
	k1 := newRTKernel(t, "k1", string(readOps(t, "limits.json")))
	ts, st := rtFleet(t, map[string]*rtKernel{"k1": k1})
	admin, csrf := signIn(t, ts, st, "ada", RoleAdmin)

	_, page := get(admin, ts.URL, "/settings/runtime")
	wantAll(t, "one kernel", page, `<input type="hidden" name="kernels" value="k1">`, `Applies to k1`)
	if strings.Contains(page, `type="checkbox" name="kernels"`) {
		t.Error("one kernel has a kernel picker")
	}
	form := url.Values{"timeout_ms": {"50"}, "max_in_flight": {"-1"}, "per_second": {"5"}, "burst": {"abc"},
		"rules": {"1"}, "rule0_op": {"shop.browse"}, "rule0_rate": {"0"}, "rule0_burst": {"10"},
		"new_op": {"shop.browse"}, "new_rate": {"-1"}, "new_burst": {"2.5"}, "kernels": {"k1"}}
	res, page := postBody(admin, ts.URL, "/settings/runtime/limits", withCSRF(form, csrf))
	if res.StatusCode != 400 {
		t.Fatalf("bad form: %d", res.StatusCode)
	}
	wantAll(t, "bad form", page, `Some fields are not good. Nothing was sent.`,
		`value="50" required aria-invalid="true" aria-describedby="timeout_ms-err"`, `<span class="field-err" id="timeout_ms-err">The call timeout is a whole number of milliseconds from 100 to 300000.</span>`,
		`value="-1" required aria-invalid="true" aria-describedby="max_in_flight-err"`, `value="abc" required aria-invalid="true"`,
		`id="burst-err">The burst is a whole number from 0 to 1000000.`, `id="rule0_rate-err">Calls a second is a number above 0.`,
		`id="new_op-err">This operation has a rule already. Change it in its row.`, `id="new_burst-err">`, `value="2.5"`)
	// With a rate, the burst must be 1 or more.
	form = url.Values{"timeout_ms": {"2000"}, "max_in_flight": {"0"}, "per_second": {"5"}, "burst": {"0"}, "rules": {"1"},
		"rule0_op": {"shop.browse"}, "rule0_rate": {"20"}, "rule0_burst": {"10"}, "kernels": {"k1"}}
	if _, page = postBody(admin, ts.URL, "/settings/runtime/limits", withCSRF(form, csrf)); !strings.Contains(page, `With a rate, the burst is 1 or more.`) {
		t.Error("a rate with a burst of 0 is not refused")
	}
	// The same values as now: nothing to review.
	form.Set("per_second", "0")
	if res, page = postBody(admin, ts.URL, "/settings/runtime/limits", withCSRF(form, csrf)); res.StatusCode != 200 || !strings.Contains(page, "Nothing changed. The kernels have these limits already.") {
		t.Errorf("no change: %d", res.StatusCode)
	}
	// No kernel ticked.
	form.Del("kernels")
	form.Set("timeout_ms", "4000")
	if res, page = postBody(admin, ts.URL, "/settings/runtime/limits", withCSRF(form, csrf)); res.StatusCode != 400 || !strings.Contains(page, "Choose at least one kernel.") || !strings.Contains(page, `value="4000"`) {
		t.Errorf("no kernel: %d", res.StatusCode)
	}
	// Remove the rule: the review shows it, and the body has no ops.
	form.Set("kernels", "k1")
	form.Set("rule0_remove", "1")
	form.Set("timeout_ms", "2000")
	res, page = postBody(admin, ts.URL, "/settings/runtime/limits", withCSRF(form, csrf))
	wantAll(t, "remove a rule", page, `<td>Rule of shop.browse</td><td class="mono old-val">20 calls/s, burst 10</td><td class="mono new-val"><span aria-hidden="true">→ </span>removed</td>`)
	if f := reviewFields(t, page); f.Get("body") != `{"rate_limit":{"per_second":0,"burst":0}}` {
		t.Errorf("remove a rule: body %s", f.Get("body"))
	}
	if got := k1.got(); len(got) != 0 {
		t.Errorf("the checks sent a change: %v", got)
	}
}

// The log level and the reload of the policy are one click each, for an operator; a viewer cannot post.
func TestRuntimeLogLevelAndPolicy(t *testing.T) {
	k1, k2 := newRTKernel(t, "k1", string(readOps(t, "limits.json"))), newRTKernel(t, "k2", limitsK2)
	ts, st := rtFleet(t, map[string]*rtKernel{"k1": k1, "k2": k2})
	op, csrf := signIn(t, ts, st, "olga", RoleOperator)
	viewer, vcsrf := signIn(t, ts, st, "vera", RoleViewer)

	_, page := get(op, ts.URL, "/settings/runtime")
	wantAll(t, "operator runtime", page, `<form method="post" action="/settings/runtime/log-level" class="rt-form">`,
		`<button type="submit" class="btn current" name="level" value="info">info<span class="sr-only"> (now)</span></button>`,
		`<button type="submit" class="btn" name="level" value="debug">debug</button>`, `<button class="btn">Reload policy</button>`,
		`Only an admin can change the limits.`, `href="/data/events#replay"`)
	for _, no := range []string{`action="/settings/runtime/limits"`, `<a class="btn danger-text" href="/data/tokens">`} {
		if strings.Contains(page, no) {
			t.Errorf("an operator sees %s", no)
		}
	}
	_, page = get(viewer, ts.URL, "/settings/runtime")
	for _, no := range []string{`action="/settings/runtime/log-level"`, `action="/settings/runtime/policy"`, `id="danger"`} {
		if strings.Contains(page, no) {
			t.Errorf("a viewer sees %s", no)
		}
	}
	if res := post(viewer, ts.URL, "/settings/runtime/log-level", withCSRF(url.Values{"level": {"debug"}, "kernels": {"k1"}}, vcsrf)); res.StatusCode != 403 {
		t.Errorf("viewer log level: %d", res.StatusCode)
	}
	if res := post(op, ts.URL, "/settings/runtime/log-level", withCSRF(url.Values{"level": {"trace"}, "kernels": {"k1"}}, csrf)); res.StatusCode != 400 {
		t.Errorf("a bad level: %d", res.StatusCode)
	}
	res := post(op, ts.URL, "/settings/runtime/log-level", withCSRF(url.Values{"level": {"debug"}, "kernels": {"k1"}}, csrf))
	if res.StatusCode != 303 || res.Header.Get("Location") != "/settings/runtime#log-level" {
		t.Errorf("log level: %d %q", res.StatusCode, res.Header.Get("Location"))
	}
	if got := k1.got(); len(got) != 1 || got[0] != `olga PUT /admin/log-level {"level":"debug"}` || len(k2.got()) != 0 {
		t.Errorf("log level sent %v and %v", got, k2.got())
	}
	if _, page = get(op, ts.URL, "/settings/runtime"); !strings.Contains(page, "The log level is debug on k1.") {
		t.Error("no toast after the log level")
	}
	if res := post(op, ts.URL, "/settings/runtime/policy", withCSRF(url.Values{"kernels": {"k1", "k2"}}, csrf)); res.StatusCode != 303 {
		t.Errorf("policy: %d", res.StatusCode)
	}
	if got := k2.got(); len(got) != 1 || got[0] != `olga POST /admin/policy/reload ` {
		t.Errorf("policy sent %q", got)
	}
	// The old JSON flow is gone: /act takes the switches only.
	if res := post(op, ts.URL, "/act/log-level", withCSRF(url.Values{"body": {`{"level":"error"}`}, "kernels": {"k1"}}, csrf)); res.StatusCode != 404 {
		t.Errorf("/act/log-level: %d", res.StatusCode)
	}
	rows, err := st.ListAudit(context.Background(), "olga", "act.log-level", 5)
	if err != nil || len(rows) != 1 {
		t.Errorf("audit of the log level: %v %d", err, len(rows))
	}
}

// Revoking a token or a key needs an admin and the name typed again; the token of the dashboard cannot be revoked.
func TestRevokeNeedsTypedName(t *testing.T) {
	k1 := newRTKernel(t, "k1", string(readOps(t, "limits.json")))
	ts, st := rtFleet(t, map[string]*rtKernel{"k1": k1})
	admin, csrf := signIn(t, ts, st, "ada", RoleAdmin)
	op, ocsrf := signIn(t, ts, st, "olga", RoleOperator)

	_, page := get(admin, ts.URL, "/data/tokens")
	wantAll(t, "tokens", page, `<a class="btn danger-text" href="/data/tokens/revoke?kernel=k1&amp;name=dev">Revoke<span class="sr-only"> dev</span></a>`,
		`<span class="small muted">this dashboard</span>`)
	if strings.Contains(page, "name=dashboard") || strings.Contains(page, "name=old") {
		t.Error("the token of the dashboard or a revoked token has a Revoke link")
	}
	if _, page = get(op, ts.URL, "/data/tokens"); strings.Contains(page, "/revoke") {
		t.Error("an operator sees Revoke")
	}
	if res, _ := get(op, ts.URL, "/data/tokens/revoke?name=dev&kernel=k1"); res.StatusCode != 403 {
		t.Errorf("operator revoke page: %d", res.StatusCode)
	}
	if res := post(op, ts.URL, "/data/tokens/revoke", withCSRF(url.Values{"name": {"dev"}, "confirm": {"dev"}, "kernels": {"k1"}}, ocsrf)); res.StatusCode != 403 {
		t.Errorf("operator revoke: %d", res.StatusCode)
	}
	_, page = get(admin, ts.URL, "/data/tokens/revoke?name=dev&kernel=k1")
	wantAll(t, "revoke page", page, `<h1>Revoke the admin token dev</h1>`, `Do not revoke the token that this dashboard uses.`,
		`<input type="hidden" name="name" value="dev">`, `<label for="rk-confirm">Type <span class="mono">dev</span> to confirm`)
	res, page := postBody(admin, ts.URL, "/data/tokens/revoke", withCSRF(url.Values{"name": {"dev"}, "confirm": {"de"}, "kernels": {"k1"}}, csrf))
	if res.StatusCode != 400 || !strings.Contains(page, "Type the name dev to confirm.") || !strings.Contains(page, `value="de"`) {
		t.Errorf("a wrong name: %d", res.StatusCode)
	}
	res, page = postBody(admin, ts.URL, "/data/tokens/revoke", withCSRF(url.Values{"name": {"dashboard"}, "confirm": {"dashboard"}, "kernels": {"k1"}}, csrf))
	if res.StatusCode != 400 || !strings.Contains(page, "This dashboard uses the token dashboard on k1.") {
		t.Errorf("the token of the dashboard: %d", res.StatusCode)
	}
	if got := k1.got(); len(got) != 0 {
		t.Fatalf("a refused revoke sent %v", got)
	}
	res, page = postBody(admin, ts.URL, "/data/tokens/revoke", withCSRF(url.Values{"name": {"dev"}, "confirm": {"dev"}, "kernels": {"k1"}}, csrf))
	if res.StatusCode != 200 || !strings.Contains(page, `<b>1 of 1 kernel</b> accepted the change.`) || !strings.Contains(page, `<a href="/data/tokens?kernel=k1">Tokens</a>`) {
		t.Errorf("revoke: %d", res.StatusCode)
	}
	if got := k1.got(); len(got) != 1 || got[0] != "ada POST /admin/tokens/dev/revoke " {
		t.Errorf("revoke sent %q", got)
	}
	// A key: the same typed name.
	if res := post(admin, ts.URL, "/data/keys/revoke", withCSRF(url.Values{"name": {"shop-app"}, "confirm": {"shop"}, "kernels": {"k1"}}, csrf)); res.StatusCode != 400 {
		t.Errorf("a key with a wrong name: %d", res.StatusCode)
	}
	if res := post(admin, ts.URL, "/data/keys/revoke", withCSRF(url.Values{"name": {"shop app"}, "confirm": {"shop app"}, "kernels": {"k1"}}, csrf)); res.StatusCode != 200 {
		t.Errorf("a key: %d", res.StatusCode)
	}
	if got := k1.got(); len(got) != 2 || got[1] != "ada POST /admin/keys/shop%20app/revoke " {
		t.Errorf("key revoke sent %q", got)
	}
}

// The forms of the workflows and events pages build the body from typed fields. Ending a workflow needs the id
// typed again; a payload must be JSON; a form with an error keeps the values.
func TestWorkflowAndEventForms(t *testing.T) {
	k1 := newRTKernel(t, "k1", string(readOps(t, "limits.json")))
	ts, st := rtFleet(t, map[string]*rtKernel{"k1": k1})
	op, csrf := signIn(t, ts, st, "olga", RoleOperator)
	viewer, vcsrf := signIn(t, ts, st, "vera", RoleViewer)

	_, page := get(op, ts.URL, "/data/workflows")
	wantAll(t, "workflows forms", page, `<form method="post" action="/data/workflows/signal">`, `<form method="post" action="/data/workflows/end">`,
		`<textarea id="signal-payload" name="payload"`, `<label for="end-confirm">Type the id again to confirm`)
	if _, page = get(viewer, ts.URL, "/data/workflows"); strings.Contains(page, `action="/data/workflows/`) {
		t.Error("a viewer sees the workflow forms")
	}
	if res := post(viewer, ts.URL, "/data/workflows/end", withCSRF(url.Values{"id": {"w1"}, "confirm": {"w1"}, "kernels": {"k1"}}, vcsrf)); res.StatusCode != 403 {
		t.Errorf("viewer end: %d", res.StatusCode)
	}
	res, page := postBody(op, ts.URL, "/data/workflows/end", withCSRF(url.Values{"id": {"w1"}, "confirm": {"w2"}, "reason": {"stuck"}, "kernels": {"k1"}}, csrf))
	if res.StatusCode != 400 || !strings.Contains(page, "Type the id of the workflow again to confirm.") || !strings.Contains(page, `name="reason" value="stuck"`) {
		t.Errorf("end with a wrong id: %d", res.StatusCode)
	}
	res, page = postBody(op, ts.URL, "/data/workflows/signal", withCSRF(url.Values{"id": {"w1"}, "signal": {"go"}, "payload": {"{not json"}, "kernels": {"k1"}}, csrf))
	if res.StatusCode != 400 || !strings.Contains(page, "The payload is not valid JSON.") || !strings.Contains(page, `>{not json</textarea>`) {
		t.Errorf("signal with a bad payload: %d", res.StatusCode)
	}
	if got := k1.got(); len(got) != 0 {
		t.Fatalf("a refused form sent %v", got)
	}
	if res := post(op, ts.URL, "/data/workflows/end", withCSRF(url.Values{"id": {"w1"}, "confirm": {"w1"}, "reason": {"stuck"}, "kernels": {"k1"}}, csrf)); res.StatusCode != 200 {
		t.Errorf("end: %d", res.StatusCode)
	}
	if res := post(op, ts.URL, "/data/workflows/signal", withCSRF(url.Values{"id": {"w1"}, "signal": {"go"}, "payload": {`{"n":1}`}, "kernels": {"k1"}}, csrf)); res.StatusCode != 200 {
		t.Errorf("signal: %d", res.StatusCode)
	}
	if res := post(op, ts.URL, "/data/events/replay", withCSRF(url.Values{"topic": {""}, "kernels": {"k1"}}, csrf)); res.StatusCode != 400 {
		t.Errorf("replay with no topic: %d", res.StatusCode)
	}
	res, page = postBody(op, ts.URL, "/data/events/replay", withCSRF(url.Values{"topic": {"order.placed"}, "kernels": {"k1"}}, csrf))
	if res.StatusCode != 200 || !strings.Contains(page, `<a class="btn" href="/data/events">Back to Events</a>`) {
		t.Errorf("replay: %d", res.StatusCode)
	}
	want := []string{`olga POST /admin/workflows/w1/terminate {"reason":"stuck"}`, `olga POST /admin/workflows/w1/signal/go {"n":1}`, `olga POST /admin/events/replay {"topic":"order.placed"}`}
	if got := k1.got(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("sent\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// The audit log keeps the signal, but not its payload: a payload can hold anything.
	rows, err := st.ListAudit(context.Background(), "olga", "act.workflow-signal", 5)
	if err != nil || len(rows) != 1 || strings.Contains(string(rows[0].Detail), `\"n\"`) || !strings.Contains(string(rows[0].Detail), "not stored") {
		t.Errorf("audit of the signal: %v %+v", err, rows)
	}
	if _, page = get(op, ts.URL, "/data/events"); !strings.Contains(page, `<form method="post" action="/data/events/replay">`) || !strings.Contains(page, `<datalist id="replay-topics"><option value=`) {
		t.Error("the events page has no replay form with the topics")
	}
}

var actFormRE = regexp.MustCompile(`/act/([a-z-]+)`)

// No template links to the old actions page, and the forms that post to /act are the switches only.
func TestNothingLinksToActions(t *testing.T) {
	_ = fs.WalkDir(templateFS, "templates", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, _ := fs.ReadFile(templateFS, p)
		if strings.Contains(string(b), `"/actions`) || strings.Contains(string(b), "/actions#") {
			t.Errorf("%s links to /actions", p)
		}
		for _, m := range actFormRE.FindAllStringSubmatch(string(b), -1) {
			if !switchActions[m[1]] {
				t.Errorf("%s posts to /act/%s", p, m[1])
			}
		}
		return nil
	})
	for _, a := range actionList {
		if !strings.HasPrefix(a.Home, "/") || strings.HasPrefix(a.Home, "/actions") {
			t.Errorf("%s has no home: %q", a.ID, a.Home)
		}
	}
}
