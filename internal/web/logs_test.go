package web

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gopcorn/dashboard/internal/fleet"
	"github.com/gopcorn/dashboard/internal/store"
)

var logT0 = time.Date(2026, 12, 20, 14, 47, 46, 0, time.UTC)

// logStates are two kernels with failed calls and audit events, at times around logT0.
func logStates() []fleet.State {
	at := func(s int) time.Time { return logT0.Add(time.Duration(s) * time.Second) }
	return []fleet.State{
		{Name: "eu-1",
			Failures: []fleet.Failure{
				{Kernel: "eu-1", Time: at(0), Feature: "shop", Op: "buy", Status: 503, Code: "ledger_unavailable", DurationMs: 44, Caller: "anonymous", RequestID: "a41166000283d523"},
				{Kernel: "eu-1", Time: at(-3600), Feature: "wallet", Op: "debit", Status: 500, DurationMs: 9, Caller: "shop", RequestID: "a41166000283d523.1"},
			},
			Audit: []fleet.AuditEvent{{Kernel: "eu-1", Time: at(-10), Actor: "dashboard", OnBehalf: "olga", Action: "flag.set", Feature: "shop", Outcome: "ok", Request: "c4047520742420d5"}},
		},
		{Name: "eu-2",
			Failures: []fleet.Failure{{Kernel: "eu-2", Time: at(-5), Feature: "orders", Op: "place", Status: 502, DurationMs: 5000, Caller: "web", Tenant: "acme", RequestID: "b1"}},
			Audit:    []fleet.AuditEvent{{Kernel: "eu-2", Time: at(-20), Actor: "ops", Action: "alert.firing", Outcome: "ok", Detail: map[string]string{"rule": "shop-p95"}}},
		},
	}
}

// logRows are entries of the dashboard's audit log: a sign-in and a change sent to two kernels, with a body.
func logRows() []store.AuditRow {
	return []store.AuditRow{
		{ID: 2, At: logT0.Add(-2 * time.Second), Actor: "olga", Action: "act.feature-set", Target: "/admin/features/shop",
			Detail: []byte(`{"kernels": {"eu-1": "ok", "eu-2": "timeout"}, "params": {"name": "shop"}, "body": "{\"token\": \"sk-very-secret\"}"}`)},
		{ID: 1, At: logT0.Add(-30 * time.Second), Actor: "olga", Action: "login.ok", Target: "olga", Detail: []byte(`{"method": "password"}`)},
	}
}

// The three sources make one list, newest first, whatever the kernel or the source.
func TestLogsMergeOrder(t *testing.T) {
	got := mergeLogs(logStates(), logRows(), logFilter{}, logT0)
	var order []string
	for _, e := range got {
		order = append(order, e.Source+":"+e.Subject)
	}
	want := "call:shop.buy dashboard:act.feature-set call:orders.place kernel:flag.set kernel:alert.firing dashboard:login.ok call:wallet.debit"
	if s := strings.Join(order, " "); s != want {
		t.Fatalf("order:\n got %s\nwant %s", s, want)
	}
	for i := 1; i < len(got); i++ {
		if got[i].Time.After(got[i-1].Time) {
			t.Errorf("entry %d is newer than entry %d", i, i-1)
		}
	}
	e := got[0]
	if e.Level != levelError || e.Kernel != "eu-1" || e.Status != 503 || !e.HasDuration || e.RequestID != "a41166000283d523" ||
		e.Href != "/operations/shop/buy?kernel=eu-1" || e.Message != "ledger_unavailable · caller anonymous" {
		t.Errorf("the failed call: %+v", e)
	}
	d := got[1]
	if d.Level != levelAudit || d.Kernel != "" || strings.Join(d.Kernels, ",") != "eu-1,eu-2" || d.Feature != "shop" || d.Actor != "olga" ||
		d.Message != "/admin/features/shop · done on eu-1 · failed on eu-2: timeout" {
		t.Errorf("the dashboard change: %+v", d)
	}
	if k := got[3]; k.Actor != "dashboard for olga" || k.Message != "ok · feature shop" || k.RequestID != "c4047520742420d5" {
		t.Errorf("the kernel audit event: %+v", k)
	}
	if l := got[5]; l.Message != "method password" {
		t.Errorf("the sign-in names the person twice or loses the method: %+v", l)
	}
	for _, e := range got {
		if strings.Contains(e.Message, "sk-very-secret") {
			t.Errorf("an entry shows the body of a change: %+v", e)
		}
	}
}

// Each part of the filter: level, source, kernel, feature, operation, search and time.
func TestLogsFilters(t *testing.T) {
	subjects := func(f logFilter) string {
		var out []string
		for _, e := range mergeLogs(logStates(), logRows(), f, logT0) {
			out = append(out, e.Subject)
		}
		return strings.Join(out, " ")
	}
	for _, tc := range []struct {
		f    logFilter
		want string
	}{
		{logFilter{Level: levelError}, "shop.buy orders.place wallet.debit"},
		{logFilter{Level: levelAudit}, "act.feature-set flag.set alert.firing login.ok"},
		{logFilter{Level: levelAudit, Source: srcDashboard}, "act.feature-set login.ok"},
		{logFilter{Source: srcKernel}, "flag.set alert.firing"},
		{logFilter{Kernel: "eu-2"}, "act.feature-set orders.place alert.firing"}, // a change sent to eu-2 counts
		{logFilter{Feature: "shop"}, "shop.buy act.feature-set flag.set"},
		{logFilter{Feature: "SHOP", Op: "buy"}, "shop.buy"},
		{logFilter{Q: "a41166000283d523"}, "shop.buy wallet.debit"}, // the call and the call it made
		{logFilter{Q: "OLGA"}, "act.feature-set flag.set login.ok"},
		{logFilter{Q: "tenant acme"}, "orders.place"},
		{logFilter{Q: "wallet.deb"}, "wallet.debit"},
		{logFilter{Range: "15m"}, "shop.buy act.feature-set orders.place flag.set alert.firing login.ok"},
		{logFilter{Range: "15m", Level: levelError, Kernel: "eu-1"}, "shop.buy"},
		{logFilter{Q: "nothing-like-this"}, ""},
	} {
		if got := subjects(tc.f); got != tc.want {
			t.Errorf("%+v:\n got %q\nwant %q", tc.f, got, tc.want)
		}
	}
	// The URL: unknown values fall away, and a chip keeps the rest of the filter.
	f := logFilterOf(map[string][]string{"level": {"loud"}, "source": {"mars"}, "range": {"7d"}, "kernel": {"eu-1"}, "q": {" req 1 "}})
	if f != (logFilter{Kernel: "eu-1", Q: "req 1"}) {
		t.Errorf("filter of the URL: %+v", f)
	}
	if got := f.with("level", levelError); got != "/logs?kernel=eu-1&level=error&q=req+1" {
		t.Errorf("chip: %s", got)
	}
	if got := (logFilter{Level: levelAudit}).with("level", ""); got != "/logs" {
		t.Errorf("the All chip: %s", got)
	}
}

func renderLogs(t *testing.T, name string, data map[string]any) string {
	t.Helper()
	pages, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	if err := pages["logs"].ExecuteTemplate(&b, name, data); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// A row: UTC time, the level word in a pill, the kernel, the operation in bold with its status, and the request
// id that opens the logs of that request. Error rows are marked; the body of a change never shows.
func TestLogsRows(t *testing.T) {
	all := mergeLogs(logStates(), logRows(), logFilter{}, logT0)
	html := renderLogs(t, "logs_body", map[string]any{"Entries": all, "Hist": histOf(all, logFilter{}, logT0), "Foot": "7 entries, newest first."})
	wantAll(t, "logs", html,
		`<tr class="log-error"><td class="log-x">`, `<td class="mono nowrap">2026-12-20 14:47:46</td><td><span class="pill bad">ERROR</span></td><td class="nowrap"><a href="/kernels/eu-1">eu-1</a></td>`,
		`<a class="op-link" href="/operations/shop/buy?kernel=eu-1">shop.buy</a> <b class="badtext">503</b> ledger_unavailable · caller anonymous <span class="muted">· 44 ms</span>`,
		`<a class="req-link" href="/logs?q=a41166000283d523" title="Show this call and the calls it made">a41166000283d523</a>`,
		`<tr><td class="log-x">`, `<td class="mono nowrap">2026-12-20 14:47:44</td><td><span class="pill off">AUDIT</span></td><td class="nowrap">eu-1, eu-2</td>`,
		`olga <b>act.feature-set</b> /admin/features/shop`,
		`<td class="nowrap"><span class="muted">dashboard</span></td>`,
		`dashboard for olga <b>flag.set</b> ok · feature shop`,
		`<div class="scroll tall" tabindex="0" role="region" aria-label="Table of the log entries">`, `<th scope="col">Time (UTC)</th>`,
		`7 entries, newest first. The list updates live.`, `<svg class="log-hist-svg"`, `role="img" aria-label="Entries over time`)
	for _, no := range []string{"sk-very-secret", `style=`, "<script"} {
		if strings.Contains(html, no) {
			t.Errorf("the logs have %s", no)
		}
	}
	// The empty states say what is missing and why, and offer the whole list when a filter hides the rows.
	wantAll(t, "empty, filtered", renderLogs(t, "logs_body", map[string]any{"Empty": "No entry matches the filter.", "Filtered": true}),
		`<p class="empty">No entry matches the filter. <a href="/logs">Show every entry</a></p>`)
	s := &Server{fleet: fleet.NewFleet(nil), now: func() time.Time { return logT0 }}
	for f, want := range map[logFilter]string{
		{}:                  "No entries yet. The list shows failed calls, audit entries and kernel log lines. A failed call has status 500 or more.",
		{Level: levelError}: "No failed calls since the dashboard connected. A failed call has status 500 or more.",
		{Level: levelAudit}: "No audit entries yet.",
		{Kernel: "eu-1"}:    "No entry matches the filter.",
	} {
		html := renderLogs(t, "logs_body", s.logsData(f, nil, nil, nil))
		wantAll(t, fmt.Sprintf("empty %+v", f), html, `<p class="empty">`+want)
		if strings.Contains(html, "<svg") || strings.Contains(html, "<table") {
			t.Errorf("empty %+v: a chart or a table with no entries", f)
		}
	}
	if html := renderLogs(t, "logs_body", s.logsData(logFilter{}, nil, fmt.Errorf("down"), nil)); !strings.Contains(html, `The dashboard cannot read its audit log now.`) {
		t.Error("no word when the audit log cannot be read")
	}
	if html := renderLogs(t, "logs_body", s.logsData(logFilter{Level: levelError}, nil, fmt.Errorf("down"), nil)); strings.Contains(html, `cannot read its audit log`) {
		t.Error("the errors say that the audit log cannot be read: they do not use it")
	}
}

// The histogram: one bar a bucket, the errors in their own colour at the foot of the bar.
func TestLogsHistogram(t *testing.T) {
	all := mergeLogs(logStates(), logRows(), logFilter{Range: "15m"}, logT0)
	h := histOf(all, logFilter{Range: "15m"}, logT0)
	if h == nil {
		t.Fatal("no histogram")
	}
	svg := string(h.SVG)
	if n := strings.Count(svg, `<rect class="e"`); n != 1 {
		t.Errorf("%d error bars, want 1 (two failed calls 5 seconds apart share the last bucket): %s", n, svg)
	}
	if n := strings.Count(svg, `<rect class="a"`); n != 2 {
		t.Errorf("%d bars of other entries, want 2: %s", n, svg)
	}
	if !strings.Contains(svg, `6 entries, 2 errors`) || h.From != "14:32" || h.To != "14:47 UTC" {
		t.Errorf("histogram: %s %s %s", svg, h.From, h.To)
	}
	if n := strings.Count(svg, `<rect class="z"`); n != 29 {
		t.Errorf("%d empty buckets, want 29 (31 buckets of 30 seconds, 2 with entries): %s", n, svg)
	}
	if !strings.Contains(svg, `one bar for each 30 seconds`) {
		t.Errorf("the label does not tell the bucket width: %s", svg)
	}
	if histOf(nil, logFilter{}, logT0) != nil {
		t.Error("a histogram of nothing")
	}
	// All kept, with entries over 30 hours: buckets of 1 hour, so a bar for each hour and a tick for an empty hour.
	wide := []logEntry{{Time: logT0, Level: levelError}, {Time: logT0.Add(-30 * time.Hour)}}
	w := histOf(wide, logFilter{}, logT0)
	if n := strings.Count(string(w.SVG), `<rect class="z"`); n != 29 || !strings.Contains(string(w.SVG), `one bar for each hour`) || w.From != "Dec 19 08:00" {
		t.Errorf("30 hours: %d empty buckets, from %s: %s", n, w.From, w.SVG)
	}
}

// The width of a bucket gives about 24 to 48 bars for each span.
func TestHistStep(t *testing.T) {
	for _, c := range []struct {
		span, want time.Duration
	}{
		{time.Minute, 2 * time.Second}, {15 * time.Minute, 30 * time.Second}, {time.Hour, 2 * time.Minute},
		{4 * time.Hour, 5 * time.Minute}, {12 * time.Hour, 15 * time.Minute}, {24 * time.Hour, 30 * time.Minute},
		{30 * time.Hour, time.Hour}, {7 * 24 * time.Hour, 6 * time.Hour}, {60 * 24 * time.Hour, 48 * time.Hour},
	} {
		got := histStep(c.span)
		if got != c.want {
			t.Errorf("histStep(%v) = %v, want %v", c.span, got, c.want)
		}
		if n := c.span / got; n > histMaxBars || n < 12 {
			t.Errorf("histStep(%v): %d bars", c.span, n)
		}
	}
}

// logKernel streams a hello, one failed call, one audit event and then a snapshot every 100 ms.
func logKernel(t *testing.T, name string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/admin/stream" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		now := time.Now().UTC().Format(time.RFC3339Nano)
		fmt.Fprintf(w, "event: hello\ndata: {\"instance_id\":%q,\"version\":\"v1.7.0\",\"config_hash\":\"abc\"}\n\n", name)
		fmt.Fprintf(w, "event: failure\ndata: {\"time\":%q,\"feature\":\"shop\",\"op\":\"buy\",\"status\":503,\"code\":\"ledger_unavailable\",\"duration_ms\":44,\"caller\":\"anonymous\",\"request_id\":\"req-7f3a\"}\n\n", now)
		fmt.Fprintf(w, "event: audit\ndata: {\"time\":%q,\"actor\":\"dashboard\",\"on_behalf_of\":\"olga\",\"action\":\"flag.set\",\"feature\":\"shop\",\"outcome\":\"ok\",\"request_id\":\"req-9b1c\"}\n\n", now)
		f.Flush()
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			fmt.Fprintf(w, "event: snapshot\ndata: {\"time\":%q,\"ready\":true,\"features\":[{\"name\":\"shop\",\"enabled\":true}]}\n\n", time.Now().Format(time.RFC3339Nano))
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

// firstEvent reads the first event of a live stream.
func firstEvent(t *testing.T, c *http.Client, url string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("%s: %d %s", url, res.StatusCode, res.Header.Get("Content-Type"))
	}
	var ev strings.Builder
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() && sc.Text() != "" {
		ev.WriteString(strings.TrimPrefix(sc.Text(), "data: ") + "\n")
	}
	return ev.String()
}

// The page as a viewer sees it, with a kernel that sent a failed call and an audit event: all three sources,
// the filter in the URL, the live stream, the old addresses, the overview card, and no secrets.
func TestLogsPage(t *testing.T) {
	k := logKernel(t, "lk1")
	fl := fleet.NewFleet(nil)
	n, err := fleet.New(fleet.Options{Name: "lk1", URL: k.URL, Token: "secret-kernel-token-0123", Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	fl.Add(n)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go fl.Run(ctx)
	ts, st := testServerWith(t, fl)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && (len(n.State().Failures) == 0 || len(n.State().Audit) == 0) {
		time.Sleep(20 * time.Millisecond)
	}
	if err := st.AddAudit(ctx, "olga", "act.feature-set", "/admin/features/shop", "127.0.0.1",
		[]byte(`{"kernels": {"lk1": "ok"}, "params": {"name": "shop"}, "body": "{\"api_key\": \"sk-very-secret\"}"}`)); err != nil {
		t.Fatal(err)
	}
	if err := st.AddAudit(ctx, "ada", "user.create", "vera", "127.0.0.1", []byte(`{"role": "viewer"}`)); err != nil {
		t.Fatal(err)
	}
	viewer, _ := signIn(t, ts, st, "vera", RoleViewer) // the sign-in writes login.ok, and the next read sees both

	_, page := get(viewer, ts.URL, "/logs")
	wantAll(t, "/logs", page, `<h1>Logs</h1>`, `<title>Logs · Dashboard</title>`,
		`<a class="op-link" href="/operations/shop/buy?kernel=lk1">shop.buy</a> <b class="badtext">503</b>`,
		`<a class="req-link" href="/logs?q=req-7f3a"`, `dashboard for olga <b>flag.set</b> ok · feature shop`,
		`olga <b>act.feature-set</b> /admin/features/shop · done on lk1`, `vera <b>login.ok</b>`,
		`<nav class="chips" aria-label="Level"><a href="/logs" aria-current="true">All</a><a href="/logs?level=error">Errors</a><a href="/logs?level=warn">Warn</a><a href="/logs?level=info">Info</a><a href="/logs?level=debug">Debug</a><a href="/logs?level=audit">Audit</a></nav>`,
		`Kernel log lines need the operator role.`, `<option>lk1</option>`, `<option value="15m">Last 15 minutes</option>`,
		`sse-connect="/live/logs"`, `<span class="live-note muted small">Live</span>`, `The dashboard keeps no bodies and no error text.`)
	for _, no := range []string{"sk-very-secret", "secret-kernel-token-0123", `class="tabs"`} {
		if strings.Contains(page, no) {
			t.Errorf("/logs has %s", no)
		}
	}

	// The filter stays in the URL: in the chips, the fields and the live stream.
	_, page = get(viewer, ts.URL, "/logs?level=error&kernel=lk1&range=1h&q=req-7f3a")
	wantAll(t, "/logs filtered", page, `<a href="/logs?kernel=lk1&amp;level=error&amp;q=req-7f3a&amp;range=1h" aria-current="true">Errors</a>`,
		`<input type="hidden" name="level" value="error">`, `value="req-7f3a"`, `<option selected>lk1</option>`, `<option value="1h" selected>Last hour</option>`,
		`sse-connect="/live/logs?kernel=lk1&amp;level=error&amp;q=req-7f3a&amp;range=1h"`, `<a class="clear-link" href="/logs">Clear the filter</a>`, `shop.buy`)
	if strings.Contains(page, "flag.set") || strings.Contains(page, "login.ok") {
		t.Error("the errors show audit entries")
	}
	_, page = get(viewer, ts.URL, "/logs?level=audit&source=dashboard")
	wantAll(t, "/logs dashboard", page, `<p class="filter-chip">Only dashboard entries. <a href="/logs?level=audit">Show every source</a></p>`,
		`<input type="hidden" name="source" value="dashboard">`, `login.ok`)
	if strings.Contains(page, "flag.set") || strings.Contains(page, "shop.buy") {
		t.Error("the dashboard entries show kernel entries")
	}
	if _, page = get(viewer, ts.URL, "/logs?q=no-such-request"); !strings.Contains(page, `No entry matches the filter. <a href="/logs">Show every entry</a>`) {
		t.Error("no empty state for a filter that hides every entry")
	}

	// The live stream draws the list with the same filter.
	ev := firstEvent(t, viewer, ts.URL+"/live/logs?level=error")
	wantAll(t, "/live/logs", ev, "event: update", `shop.buy`, `<table class="logs-table">`)
	if strings.Contains(ev, "flag.set") || strings.Contains(ev, "<html") {
		t.Errorf("the stream of the errors: %s", ev)
	}

	// The old addresses go to the logs page with their filter, for good.
	for from, to := range map[string]string{
		"/failures": "/logs?level=error", "/failures?kernel=lk1&feature=shop&op=buy": "/logs?feature=shop&kernel=lk1&level=error&op=buy",
		"/audit": "/logs?level=audit&source=dashboard", "/data/audit": "/logs?level=audit", "/kernel-audit": "/logs?level=audit",
		"/kernel-audit?kernel=lk1&action=flag": "/logs?kernel=lk1&level=audit&q=flag",
	} {
		if res, _ := get(viewer, ts.URL, from); res.StatusCode != http.StatusMovedPermanently || res.Header.Get("Location") != to {
			t.Errorf("%s: %d %q, want 301 %s", from, res.StatusCode, res.Header.Get("Location"), to)
		}
	}
	// The operation filter of an old link shows as a chip that removes it.
	_, page = get(viewer, ts.URL, "/logs?level=error&kernel=lk1&feature=shop&op=buy")
	wantAll(t, "/logs op", page, `<p class="filter-chip">Only the operation buy. <a href="/logs?feature=shop&amp;kernel=lk1&amp;level=error">Show every operation</a></p>`, `shop.buy`)
	for _, gone := range []string{"/live/failures", "/live/kernel-audit", "/fragments/data/audit"} {
		if res, _ := get(viewer, ts.URL, gone); res.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", gone, res.StatusCode)
		}
	}
	if res, _ := get(client(t), ts.URL, "/logs"); res.StatusCode != http.StatusSeeOther {
		t.Errorf("/logs, not signed in: %d", res.StatusCode)
	}

	// The overview card: the newest entries, on the page and in the live stream, with a link to the logs.
	_, page = get(viewer, ts.URL, "/")
	wantAll(t, "overview", page, `<h2 id="latest-logs-title">Latest errors and changes</h2><a href="/logs">Open logs</a>`,
		`<span class="pill bad">ERROR</span>`, `<b>shop.buy</b> <b class="badtext">503</b>`)
	if strings.Count(page[strings.Index(page, `id="latest-logs"`):strings.Index(page, `id="fleet-table"`)], "<li>") != 5 {
		t.Error("the overview card does not show the 5 entries") // a failed call, a kernel audit event, three dashboard entries
	}
	if strings.Contains(page, "sk-very-secret") {
		t.Error("the overview shows the body of a change")
	}
	ev = firstEvent(t, viewer, ts.URL+"/live/fleet")
	wantAll(t, "/live/fleet", ev, `id="latest-logs" aria-labelledby="latest-logs-title" hx-swap-oob="true"`, `shop.buy`)
}
