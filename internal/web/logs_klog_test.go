package web

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gopcorn/dashboard/internal/fleet"
)

func klogFeeds() []fleet.LogFeed {
	at := func(s int) time.Time { return logT0.Add(time.Duration(s) * time.Second) }
	return []fleet.LogFeed{
		{Kernel: "eu-1", Lines: []fleet.LogLine{
			{Seq: 3, Time: at(-1), Level: "ERROR", Msg: "ledger down", RequestID: "a41166000283d523", Attrs: map[string]string{"code": "e1", "attempt": "3"}},
			{Seq: 2, Time: at(-6), Level: "WARN", Msg: "slow call"},
			{Seq: 1, Time: at(-4000), Level: "DEBUG", Msg: "tick"},
		}},
		{Kernel: "eu-2", Lines: []fleet.LogLine{{Seq: 1, Time: at(-15), Level: "INFO", Msg: "started"}}},
		{Kernel: "eu-3", Status: fleet.LogsOff},
	}
}

func TestKernelLogEntries(t *testing.T) {
	got := mergeLogsWith(logStates(), klogFeeds(), logRows(), logFilter{}, logT0)
	var order []string
	for _, e := range got {
		order = append(order, e.Source+":"+e.Subject)
	}
	want := "call:shop.buy log:ledger down dashboard:act.feature-set call:orders.place log:slow call kernel:flag.set log:started kernel:alert.firing dashboard:login.ok call:wallet.debit log:tick"
	if s := strings.Join(order, " "); s != want {
		t.Fatalf("order:\n got %s\nwant %s", s, want)
	}
	for _, e := range got {
		if e.Subject == "ledger down" && (e.Message != "attempt 3, code e1" || e.Kernel != "eu-1" || e.RequestID != "a41166000283d523" || e.LevelClass() != "bad" || e.LevelWord() != "ERROR") {
			t.Errorf("entry %+v", e)
		}
	}
	classes := map[string]string{levelWarn: "warn", levelInfo: "a", levelDebug: "off", levelError: "bad"}
	for lv, c := range classes {
		if (logEntry{Level: lv}).LevelClass() != c {
			t.Errorf("class of %s", lv)
		}
	}
	count := func(f logFilter) []string {
		var out []string
		for _, e := range mergeLogsWith(logStates(), klogFeeds(), logRows(), f, logT0) {
			if e.Source == srcLog {
				out = append(out, e.Subject)
			}
		}
		return out
	}
	for f, want := range map[logFilter]string{
		{Level: levelWarn}:                  "slow call",
		{Level: levelInfo}:                  "started",
		{Level: levelError, Source: srcLog}: "ledger down",
		{Source: srcLog}:                    "ledger down|slow call|started|tick",
		{Source: srcLog, Kernel: "eu-2"}:    "started",
		{Q: "attempt 3"}:                    "ledger down",
		{Q: "A41166000283D523"}:             "ledger down",
		{Range: "1h"}:                       "ledger down|slow call|started",
		{Source: srcCall}:                   "",
	} {
		if got := strings.Join(count(f), "|"); got != want {
			t.Errorf("%+v: %q, want %q", f, got, want)
		}
	}
	if len(mergeLogs(logStates(), logRows(), logFilter{Source: srcLog}, logT0)) != 0 {
		t.Error("log entries without feeds")
	}
	if f := logFilterOf(map[string][]string{"level": {"warn"}, "source": {"log"}}); f.Level != levelWarn || f.Source != srcLog {
		t.Errorf("filter %+v", f)
	}
}

func TestLogNote(t *testing.T) {
	for name, tc := range map[string]struct {
		feeds   []fleet.LogFeed
		canRead bool
		want    string
	}{
		"viewer": {klogFeeds(), false, "Kernel log lines need the operator role."},
		"off":    {[]fleet.LogFeed{{Kernel: "eu-3", Status: fleet.LogsOff}}, true, "Kernel eu-3 serves no log lines (it runs in production or an older version)."},
		"offs":   {[]fleet.LogFeed{{Kernel: "a", Status: fleet.LogsOff}, {Kernel: "b", Status: fleet.LogsOff}}, true, "Kernels a, b serve no log lines (they run in production or an older version)."},
		"scope":  {[]fleet.LogFeed{{Kernel: "eu-2", Status: fleet.LogsNoScope}}, true, "The token of kernel eu-2 needs the scope log:read."},
		"failed": {[]fleet.LogFeed{{Kernel: "eu-2", Status: fleet.LogsFailed}}, true, "The dashboard could not read the log lines of kernel eu-2."},
		"mixed":  {klogFeeds(), true, "Log lines shown from eu-1, eu-2. Kernel eu-3 serves no log lines (it runs in production or an older version)."},
		"none":   {nil, true, ""},
		"file": {[]fleet.LogFeed{{Kernel: "p1", Source: fleet.LogSourceFile}, {Kernel: "d1", Source: fleet.LogSourceBuffer}}, true,
			"Log lines shown from p1, d1. p1: the end of its log file."},
		"reason": {[]fleet.LogFeed{{Kernel: "p2", Status: fleet.LogsOff, Reason: "the log file cannot be read"}, {Kernel: "p3", Status: fleet.LogsOff}}, true,
			"p2: the log file cannot be read. Kernel p3 serves no log lines (it runs in production or an older version)."},
	} {
		if got := logNote(tc.feeds, tc.canRead); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// klogKernel is a kernel with a stream and a log route; mode is 200, 404 or 403.
func klogKernel(t *testing.T, mode int, reads *atomic.Int32) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/admin/logs":
			reads.Add(1)
			if mode != 200 {
				http.Error(w, `{"error":"no"}`, mode)
				return
			}
			fmt.Fprintf(w, `{"dropped":0,"size":500,"cursor":1,"lines":[{"seq":1,"time":%q,"level":"WARN","msg":"pool nearly full","request_id":"req-klog","attrs":{"used":"98"}}]}`, time.Now().UTC().Format(time.RFC3339Nano))
		case "/admin/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "event: hello\ndata: {\"instance_id\":\"k\",\"version\":\"v1.7.0\"}\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestLogsPageKernelLines(t *testing.T) {
	for mode, note := range map[int]string{200: "Log lines shown from kx.", 404: "kx: no.",
		403: "The token of kernel kx needs the scope log:read."} {
		var reads atomic.Int32
		k := klogKernel(t, mode, &reads)
		fl := fleet.NewFleet(nil)
		n, err := fleet.New(fleet.Options{Name: "kx", URL: k.URL, Token: "secret-kernel-token-0123", Insecure: true})
		if err != nil {
			t.Fatal(err)
		}
		fl.Add(n)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go fl.Run(ctx)
		ts, st := testServerWith(t, fl)

		viewer, _ := signIn(t, ts, st, "vera", RoleViewer)
		_, page := get(viewer, ts.URL, "/logs?source=log")
		wantAll(t, "viewer", page, `Kernel log lines need the operator role.`)
		if strings.Contains(page, "pool nearly full") || reads.Load() != 0 {
			t.Errorf("mode %d: a viewer sees log lines or causes a read (%d)", mode, reads.Load())
		}
		if ev := firstEvent(t, viewer, ts.URL+"/live/logs?source=log"); strings.Contains(ev, "pool nearly full") || reads.Load() != 0 {
			t.Errorf("mode %d: the live stream of a viewer reads", mode)
		}

		op, _ := signIn(t, ts, st, "olga", RoleOperator)
		_, page = get(op, ts.URL, "/logs?source=log")
		wantAll(t, "operator", page, note, `<option value="">All kernels</option>`)
		_, live := get(op, ts.URL, "/logs?level=warn")
		ev := firstEvent(t, op, ts.URL+"/live/logs?level=warn")
		if mode == 200 {
			wantAll(t, "operator lines", page, `<b>pool nearly full</b> used 98`, `<span class="pill warn">WARN</span>`,
				`<a class="req-link" href="/logs?q=req-klog"`)
			wantAll(t, "operator warn", live, `<b>pool nearly full</b> used 98`)
			wantAll(t, "live", ev, `<b>pool nearly full</b> used 98`)
		} else if strings.Contains(page, "pool nearly full") {
			t.Errorf("mode %d: lines on the page", mode)
		}
		if got := reads.Load(); got != 1 {
			t.Errorf("mode %d: %d reads of the kernel for several views within 3 seconds, want 1", mode, got)
		}
		if strings.Contains(page, "secret-kernel-token-0123") {
			t.Error("the page shows the token")
		}
	}
}

// A line with no level shows as LOG, and only the All chip shows it.
func TestKernelLogNoLevel(t *testing.T) {
	feeds := []fleet.LogFeed{{Kernel: "p1", Source: fleet.LogSourceFile, Lines: []fleet.LogLine{{Seq: 4096, Time: logT0, Msg: "plain text"}}}}
	has := func(f logFilter) *logEntry {
		for _, e := range mergeLogsWith(nil, feeds, nil, f, logT0) {
			if e.Subject == "plain text" {
				return &e
			}
		}
		return nil
	}
	e := has(logFilter{})
	if e == nil || e.LevelWord() != "LOG" || e.LevelClass() != "off" {
		t.Fatalf("all: %+v", e)
	}
	for _, lv := range []string{levelError, levelWarn, levelInfo, levelAudit} {
		if has(logFilter{Level: lv}) != nil {
			t.Errorf("the %s chip shows a line with no level", lv)
		}
	}
}

// The page shows the 404 message of the kernel as text, and says when the lines come from a log file.
func TestLogsPageKernelSource(t *testing.T) {
	for name, tc := range map[string]struct {
		h    http.HandlerFunc
		want []string
		not  string
	}{
		"404": {func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(404)
			w.Write([]byte(`{"error":"the kernel writes no log file: <b>set</b> KERNEL_LOG_OUTPUT=both"}`))
		}, []string{"kx: the kernel writes no log file: &lt;b&gt;set&lt;/b&gt; KERNEL_LOG_OUTPUT=both."}, "<b>set</b>"},
		"file": {func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"source":"file","file_id":"f1","lines":[{"seq":77,"time":%q,"level":"","msg":"text line"}]}`, time.Now().UTC().Format(time.RFC3339Nano))
		}, []string{"Log lines shown from kx. kx: the end of its log file.", `<span class="pill off">LOG</span>`, `<b>text line</b>`}, "Kernel kx serves no log lines"},
	} {
		k := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/admin/logs":
				tc.h(w, r)
			case "/admin/stream":
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "event: hello\ndata: {\"instance_id\":\"k\",\"version\":\"v1.7.0\"}\n\n")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(k.Close)
		fl := fleet.NewFleet(nil)
		n, err := fleet.New(fleet.Options{Name: "kx", URL: k.URL, Token: "tok", Insecure: true})
		if err != nil {
			t.Fatal(err)
		}
		fl.Add(n)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go fl.Run(ctx)
		ts, st := testServerWith(t, fl)
		op, _ := signIn(t, ts, st, "olga", RoleOperator)
		_, page := get(op, ts.URL, "/logs")
		wantAll(t, name, page, tc.want...)
		if strings.Contains(page, tc.not) {
			t.Errorf("%s: the page has %q", name, tc.not)
		}
	}
}
