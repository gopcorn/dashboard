package fleet

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func logNode(t *testing.T, h http.HandlerFunc) (*Node, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer tok" || r.URL.Path != "/admin/logs" || r.URL.Query().Get("limit") != "200" {
			http.Error(w, `{"error":"bad request"}`, 400)
			return
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	n, err := New(Options{Name: "k1", URL: srv.URL, Token: "tok", Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	return n, &hits
}

func TestLogsStates(t *testing.T) {
	ok := `{"dropped":0,"size":500,"cursor":2,"lines":[{"seq":2,"time":"2026-12-20T14:47:46.5Z","level":"WARN","msg":"slow","request_id":"r1","attrs":{"ms":"900"}},{"seq":1,"time":"2026-12-20T14:47:45Z","level":"INFO","msg":"up"}]}`
	for name, tc := range map[string]struct {
		h    http.HandlerFunc
		want LogStatus
	}{
		"ok":       {func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(ok)) }, LogsOK},
		"off":      {func(w http.ResponseWriter, r *http.Request) { http.Error(w, `{"error":"no buffer"}`, 404) }, LogsOff},
		"no scope": {func(w http.ResponseWriter, r *http.Request) { http.Error(w, `{"error":"scope"}`, 403) }, LogsNoScope},
		"failed":   {func(w http.ResponseWriter, r *http.Request) { http.Error(w, `{"error":"boom"}`, 500) }, LogsFailed},
		"bad json": {func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`nope`)) }, LogsFailed},
	} {
		n, _ := logNode(t, tc.h)
		f := n.Logs(context.Background())
		if f.Status != tc.want || f.Kernel != "k1" {
			t.Errorf("%s: status %d, want %d (%q)", name, f.Status, tc.want, f.Err)
		}
		if tc.want == LogsOK {
			if len(f.Lines) != 2 || f.Lines[0].Msg != "slow" || f.Lines[0].RequestID != "r1" || f.Lines[0].Attrs["ms"] != "900" || f.Lines[0].Time.Second() != 46 {
				t.Errorf("lines: %+v", f.Lines)
			}
		} else if len(f.Lines) != 0 {
			t.Errorf("%s: lines %+v", name, f.Lines)
		}
	}
}

func TestLogsTimeout(t *testing.T) {
	n, _ := logNode(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	start := time.Now()
	f := n.Logs(context.Background())
	if f.Status != LogsFailed || f.Err == "" {
		t.Errorf("status %d err %q", f.Status, f.Err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("took %s, want about 2 seconds", d)
	}
}

// Many callers cause one read for 3 seconds; after that, a new read.
func TestLogsCache(t *testing.T) {
	n, hits := logNode(t, func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"lines":[]}`)) })
	fl := NewFleet(nil)
	fl.Add(n)
	for range 5 {
		if got := fl.Logs(context.Background()); len(got) != 1 || got[0].Status != LogsOK {
			t.Fatalf("fleet logs: %+v", got)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("%d reads within 3 seconds, want 1", hits.Load())
	}
	n.logs.mu.Lock()
	n.logs.at = time.Now().Add(-4 * time.Second)
	n.logs.mu.Unlock()
	n.Logs(context.Background())
	if hits.Load() != 2 {
		t.Fatalf("%d reads after the cache ended, want 2", hits.Load())
	}
}

// No viewer, no read.
func TestLogsNoBackgroundRead(t *testing.T) {
	_, hits := logNode(t, func(w http.ResponseWriter, r *http.Request) {})
	time.Sleep(50 * time.Millisecond)
	if hits.Load() != 0 {
		t.Fatal("a read with no viewer")
	}
}

// The source of the lines, and the message of a 404 answer.
func TestLogsSourceAndReason(t *testing.T) {
	for name, tc := range map[string]struct {
		h           http.HandlerFunc
		source, why string
		status      LogStatus
	}{
		"no source": {func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"lines":[]}`)) }, LogSourceBuffer, "", LogsOK},
		"buffer":    {func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"source":"buffer","lines":[]}`)) }, LogSourceBuffer, "", LogsOK},
		"file": {func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"source":"file","file_id":"abc","lines":[{"seq":4096,"time":"2026-12-20T14:47:45Z","level":"","msg":"plain text"}]}`))
		}, LogSourceFile, "", LogsOK},
		"404 message": {func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, `{"error":"  the log file cannot be read  "}`, 404)
		}, "", "the log file cannot be read", LogsOff},
		"404 plain": {func(w http.ResponseWriter, r *http.Request) { http.Error(w, `not found`, 404) }, "", "", LogsOff},
	} {
		n, _ := logNode(t, tc.h)
		f := n.Logs(context.Background())
		if f.Status != tc.status || f.Source != tc.source || f.Reason != tc.why {
			t.Errorf("%s: %+v", name, f)
		}
		if name == "file" && (len(f.Lines) != 1 || f.Lines[0].Seq != 4096 || f.Lines[0].Level != "") {
			t.Errorf("file lines: %+v", f.Lines)
		}
	}
}

// The lines of the features processes come with the lines of the kernel. One that does not answer is named, and
// the other lines still show.
func TestLogsOfFeaturesProcesses(t *testing.T) {
	line := func(msg string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"lines":[{"seq":1,"time":"2026-12-20T14:47:45Z","level":"INFO","msg":"` + msg + `","attrs":{"feature":"orders"}}]}`))
		}
	}
	k, kHits := logNode(t, line("kernel"))
	f1, fHits := logNode(t, line("feature"))
	down, _ := logNode(t, func(w http.ResponseWriter, r *http.Request) { http.Error(w, `{"error":"no"}`, 401) })
	k.AddFeatureLogs(f1)
	k.AddFeatureLogs(down)
	for range 2 {
		f := k.Logs(context.Background())
		if f.Status != LogsOK || len(f.Lines) != 2 || f.Lines[0].Msg != "kernel" || f.Lines[1].Msg != "feature" || f.Lines[1].Attrs["feature"] != "orders" {
			t.Fatalf("feed: %+v", f)
		}
		if len(f.Missing) != 1 || f.Missing[0] != down.URL {
			t.Errorf("missing: %v", f.Missing)
		}
	}
	if kHits.Load() != 1 || fHits.Load() != 1 {
		t.Errorf("%d and %d reads within 3 seconds, want 1 each", kHits.Load(), fHits.Load())
	}

	// A kernel that serves no lines does not hide the lines of its features.
	off, _ := logNode(t, func(w http.ResponseWriter, r *http.Request) { http.Error(w, `{"error":"no log file"}`, 404) })
	off.AddFeatureLogs(f1)
	if f := off.Logs(context.Background()); f.Status != LogsOff || len(f.Lines) != 1 || f.Reason != "no log file" {
		t.Errorf("feed of a kernel with no lines: %+v", f)
	}
}
