package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gopcorn/dashboard/internal/fleet"
)

// The history comes from the alert events in the audit logs of the kernels, newest first.
func TestAlertHistoryOf(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)
	ev := map[string][]fleet.AuditEvent{
		"eu-1": {{Time: t0.Add(2 * time.Minute), Action: "alert.resolved", Detail: map[string]string{"rule": "shop-p95", "metric": "p95_seconds", "value": "0.1"}},
			{Time: t0, Action: "alert.firing", Detail: map[string]string{"rule": "shop-p95", "metric": "p95_seconds", "value": "2.5"}},
			{Time: t0.Add(time.Minute), Action: "flag.set"}},
		"eu-2": {{Time: t0.Add(time.Minute), Action: "alert.firing", Detail: map[string]string{"rule": "errors", "value": "0.2999349965878645"}}},
	}
	h := alertHistoryOf(ev, 10)
	if len(h) != 3 || h[0].State != "resolved" || h[1].Kernel != "eu-2" || h[1].Value != "0.2999" || h[2].Value != "2.5" {
		t.Fatalf("history %+v", h)
	}
	if len(alertHistoryOf(ev, 2)) != 2 {
		t.Error("the history keeps more than n changes")
	}
}

// alertKernel answers /admin/alerts with one rule that fires and /admin/audit with its alert event.
func alertKernel(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/admin/alerts":
			_, _ = w.Write([]byte(`{"alerts":[{"rule":{"name":"errors","metric":"server_errors","above":0.01,"for_seconds":10},"state":"firing","value":1.3,"since":"2026-12-20T14:44:51Z"},` +
				`{"rule":{"name":"slow","metric":"p95_seconds","feature":"shop","above":0.5},"state":"ok","value":0.1}]}`))
		case "/admin/audit":
			if r.URL.Query().Get("action") != "alert." {
				t.Errorf("audit query %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`[{"time":"2026-12-20T14:44:51Z","actor":"kernel","action":"alert.firing","outcome":"ok","detail":{"metric":"server_errors","rule":"errors","value":"1.3"}}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestAlertsPage(t *testing.T) {
	k := alertKernel(t)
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
	if _, err := st.Exec(context.Background(), "DELETE FROM silences"); err != nil { // testServerWith keeps the silences of other runs
		t.Fatal(err)
	}
	viewer, _ := signIn(t, ts, st, "vera", RoleViewer)
	op, csrf := signIn(t, ts, st, "olga", RoleOperator)

	_, body := get(viewer, ts.URL, "/alerts")
	wantAll(t, "viewer alerts", body, `Firing now <span class="muted small">1</span>`, `<h3 id="fa-0">errors</h3><span class="pill bad">firing</span>`,
		`<dt>Since</dt><dd>2026-12-20 14:44:51 UTC`, `<b>No alerts from <a href="/kernels/k2">k2</a>.</b>`, `<span class="pill a ok" data-a="ok">ok</span>`,
		`<span class="pill bad">fired</span>`, `No silences now.`, `hx-get="/fragments/alerts" hx-trigger="every 5s"`)
	for _, no := range []string{`action="/alerts/silence"`, `Add a silence`, ` style=`} {
		if strings.Contains(body, no) {
			t.Errorf("a viewer's alerts page has %s", no)
		}
	}

	_, body = get(op, ts.URL, "/alerts")
	wantAll(t, "operator alerts", body, `<form method="post" action="/alerts/silence" class="inline">`, `<h2 id="add-silence">Add a silence</h2>`,
		`<datalist id="rule-names"><option value="errors"></option><option value="slow"></option></datalist>`)
	if res := post(op, ts.URL, "/alerts/silence", url.Values{"csrf": {csrf}, "kernel": {"k1"}, "rule": {"errors"}, "minutes": {"120"}, "reason": {"Planned database work"}}); res.StatusCode != 303 {
		t.Fatalf("silence: %d", res.StatusCode)
	}
	if res := post(op, ts.URL, "/alerts/silence", url.Values{"csrf": {csrf}, "kernel": {"k1"}, "rule": {"errors"}, "minutes": {"120"}, "reason": {strings.Repeat("x", 301)}}); res.StatusCode != 400 {
		t.Errorf("a long reason: %d", res.StatusCode)
	}
	_, frag := get(viewer, ts.URL, "/fragments/alerts")
	wantAll(t, "fragment", frag, `<span class="pill off">silenced</span>`, `<td class="wrap">Planned database work</td>`, `Silences <span class="muted small">1</span>`)
	if strings.Contains(frag, "Remove") {
		t.Error("a viewer can remove a silence")
	}
	rows, _ := st.ListAudit(context.Background(), "olga", "alert.silence", 5)
	if len(rows) != 1 || !strings.Contains(string(rows[0].Detail), `"reason": "Planned database work"`) {
		t.Errorf("audit of the silence: %+v", rows)
	}
}

// The live tables of failures and kernel audit events: mono request ids, UTC times, and an empty state that
// says whether the filter hides the rows.
func TestLiveTables(t *testing.T) {
	pages, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	run := func(page, name string, data map[string]any) string {
		var b strings.Builder
		if err := pages[page].ExecuteTemplate(&b, name, data); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	t0 := time.Date(2026, 12, 20, 14, 47, 46, 0, time.UTC)
	html := run("failures", "failures_body", map[string]any{"Failures": []fleet.Failure{{Kernel: "eu-1", Time: t0, Feature: "shop", Op: "buy", Status: 503, Code: "ledger_unavailable", DurationMs: 44, Caller: "anonymous", RequestID: "a41166000283d523"}}})
	wantAll(t, "failures", html, `<td class="nowrap">2026-12-20 14:47:46</td>`, `<td class="mono">a41166000283d523</td>`, `<span class="pill bad">503</span>`,
		`href="/operations/shop/buy?kernel=eu-1"`, `<div class="scroll tall" tabindex="0" role="region" aria-label="Table of the failed calls">`, `1 failed call, newest first.`)
	wantAll(t, "failures", run("failures", "failures_body", map[string]any{"Filtered": true}), `No failed call matches the filter. <a href="/failures">Show all failed calls</a>`)
	wantAll(t, "failures", run("failures", "failures_body", map[string]any{}), `No failed calls since the dashboard connected.`)

	html = run("kernel_audit", "kernel_audit_body", map[string]any{"Events": []fleet.AuditEvent{{Kernel: "eu-2", Time: t0, Actor: "dashboard", OnBehalf: "olga", Action: "flag.set", Feature: "shop", Outcome: "ok", Request: "c4047520742420d5"}}})
	wantAll(t, "kernel audit", html, `<td class="mono">c4047520742420d5</td>`, `<span class="muted">for</span> <b>olga</b>`, `<span class="pill ok">ok</span>`, `1 event, newest first.`)
	wantAll(t, "kernel audit", run("kernel_audit", "kernel_audit_body", map[string]any{"Filtered": true}), `No audit event matches the filter.`)
}
