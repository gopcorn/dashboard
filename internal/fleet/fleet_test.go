package fleet

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func snap(t time.Time, calls, c5 int64, flight int64) string {
	return fmt.Sprintf(`{"time":%q,"ready":true,"in_flight":%d,"uptime_seconds":5,"features":[{"name":"shop","enabled":true,"calls":%d,"client_errors":0,"server_errors":%d}]}`,
		t.Format(time.RFC3339Nano), flight, calls, c5)
}

func fakeKernel(t *testing.T, events func(w http.ResponseWriter, f http.Flusher, done <-chan struct{})) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, `{"error":"unauthorized"}`, 401)
			return
		}
		switch r.URL.Path {
		case "/admin/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			f := w.(http.Flusher)
			events(w, f, r.Context().Done())
		case "/admin/features/shop":
			fmt.Fprintf(w, `{"actor":%q,"method":%q}`, r.Header.Get("X-Admin-Actor"), r.Method)
		default:
			http.NotFound(w, r)
		}
	}))
}

func send(w http.ResponseWriter, f http.Flusher, event, data string) {
	fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
	f.Flush()
}

func TestStreamRatesFailuresAndSamples(t *testing.T) {
	t0 := time.Now().Truncate(time.Second)
	srv := fakeKernel(t, func(w http.ResponseWriter, f http.Flusher, done <-chan struct{}) {
		send(w, f, "hello", `{"instance_id":"k1","version":"v1.7.0","config_hash":"abc"}`)
		send(w, f, "snapshot", snap(t0, 100, 0, 1))
		send(w, f, "snapshot", snap(t0.Add(time.Second), 150, 5, 2))
		send(w, f, "failure", `{"time":"2026-12-19T10:00:00Z","feature":"shop","op":"buy","status":503,"duration_ms":12.5,"caller":"user"}`)
		send(w, f, "audit", `{"time":"2026-12-19T10:00:01Z","actor":"dash","on_behalf_of":"alice","action":"flag.set","outcome":"ok"}`)
		// a counter that falls means the kernel restarted
		send(w, f, "snapshot", snap(t0.Add(2*time.Second), 20, 0, 0))
		<-done
	})
	defer srv.Close()
	var mu sync.Mutex
	var got []Sample
	fl := NewFleet(func(s Sample) { mu.Lock(); got = append(got, s); mu.Unlock() })
	n, err := New(Options{Name: "k1", URL: srv.URL, Token: "tok", Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	fl.Add(n)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go fl.Run(ctx)

	deadline := time.Now().Add(5 * time.Second)
	var st State
	for time.Now().Before(deadline) {
		st = n.State()
		if len(st.History) == 2 && len(st.Failures) == 1 && len(st.Audit) == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !st.Connected || st.Hello.Version != "v1.7.0" || len(st.History) != 2 {
		t.Fatalf("state = %+v", st)
	}
	if st.History[0].Rate.Calls != 50 || st.History[0].Rate.C5 != 5 || st.History[0].InFlight != 2 {
		t.Errorf("first rate = %+v", st.History[0])
	}
	if st.History[1].Rate.Calls != 20 { // after a restart the new value is the growth
		t.Errorf("rate after restart = %+v", st.History[1].Rate)
	}
	if st.Failures[0].Kernel != "k1" || st.Failures[0].Status != 503 || st.Audit[0].OnBehalf != "alice" {
		t.Errorf("failure %+v audit %+v", st.Failures[0], st.Audit[0])
	}
	mu.Lock()
	defer mu.Unlock()
	var kernelRows int
	for _, s := range got {
		if s.Feature == "" {
			kernelRows++
		}
	}
	if len(got) != 4 || kernelRows != 2 {
		t.Errorf("samples = %d (kernel rows %d), want 4 (2)", len(got), kernelRows)
	}
}

func TestCallSendsTheTokenAndThePerson(t *testing.T) {
	srv := fakeKernel(t, func(http.ResponseWriter, http.Flusher, <-chan struct{}) {})
	defer srv.Close()
	fl := NewFleet(nil)
	for _, name := range []string{"a", "b"} {
		n, _ := New(Options{Name: name, URL: srv.URL, Token: "tok", Insecure: true})
		fl.Add(n)
	}
	bad, _ := New(Options{Name: "c", URL: srv.URL, Token: "wrong", Insecure: true})
	fl.Add(bad)
	res := fl.FanOut(context.Background(), []string{"a", "b", "c", "zzz"}, "PUT", "/admin/features/shop", []byte(`{"enabled":false}`), "alice")
	if !res[0].OK() || !res[1].OK() || string(res[0].Body) != `{"actor":"alice","method":"PUT"}` {
		t.Errorf("results = %+v", res[:2])
	}
	if res[2].OK() || res[2].Status != 401 {
		t.Errorf("a wrong token: %+v", res[2])
	}
	if res[3].Error != "unknown kernel" {
		t.Errorf("unknown kernel: %+v", res[3])
	}
}

func TestStreamReconnectsAfterAnError(t *testing.T) {
	var mu sync.Mutex
	tries := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tries++
		n := tries
		mu.Unlock()
		if n == 1 {
			http.Error(w, "boom", 500)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send(w, w.(http.Flusher), "hello", `{"instance_id":"k1","version":"v2"}`)
		<-r.Context().Done()
	}))
	defer srv.Close()
	fl := NewFleet(nil)
	n, _ := New(Options{Name: "k1", URL: srv.URL, Token: "tok", Insecure: true})
	fl.Add(n)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go fl.Run(ctx)
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) && !n.State().Connected {
		time.Sleep(50 * time.Millisecond)
	}
	if !n.State().Connected {
		t.Fatalf("never reconnected: %+v", n.State())
	}
}

// GetJSON decodes a 2xx answer, and says in words why there is no value otherwise. It sends no actor.
func TestGetJSON(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("X-Admin-Actor") != "" {
			http.Error(w, `{"error":"bad request"}`, 400)
			return
		}
		switch r.URL.Path {
		case "/admin/limits":
			fmt.Fprint(w, `{"timeout_ms":2000}`)
		case "/admin/metrics":
			w.WriteHeader(403)
			fmt.Fprint(w, `{"error":"forbidden"}`)
		case "/admin/text":
			fmt.Fprint(w, "not json")
		case "/admin/moved":
			w.WriteHeader(304)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	n, err := New(Options{Name: "k", URL: ts.URL, Token: "tok", Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var lim struct {
		TimeoutMs int `json:"timeout_ms"`
	}
	if err := n.GetJSON(ctx, "/admin/limits", &lim); err != nil || lim.TimeoutMs != 2000 {
		t.Errorf("limits: %v %+v", err, lim)
	}
	var m map[string]any
	if err := n.GetJSON(ctx, "/admin/metrics", &m); err == nil || err.Error() != "the kernel answered 403: forbidden" {
		t.Errorf("403: %v", err)
	}
	if err := n.GetJSON(ctx, "/admin/text", &m); err == nil || !strings.Contains(err.Error(), "cannot read") {
		t.Errorf("text: %v", err)
	}
	if err := n.GetJSON(ctx, "/admin/moved", &m); err == nil || err.Error() != "the kernel answered 304" {
		t.Errorf("304: %v", err)
	}
	ts.Close()
	if err := n.GetJSON(ctx, "/admin/limits", &lim); err == nil {
		t.Error("no error from a kernel that is gone")
	}
}

// The poller of latency reads the Prometheus text as it is, and needs the dropped events and the restarts.
func TestFetchDroppedAndRestarts(t *testing.T) {
	t0 := time.Now().Truncate(time.Second)
	drop := func(t time.Time, n int) string {
		return fmt.Sprintf(`{"time":%q,"ready":true,"uptime_seconds":5,"dropped":%d,"features":[]}`, t.Format(time.RFC3339Nano), n)
	}
	var mu sync.Mutex
	conn := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("Authorization") != "Bearer tok":
			http.Error(w, `{"error":"forbidden"}`, 403)
		case r.URL.Path == "/internal/metrics":
			fmt.Fprint(w, "kernel_in_flight 0\n")
		case r.URL.Path == "/admin/stream":
			mu.Lock()
			conn++
			c := conn
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			f := w.(http.Flusher)
			if c == 1 {
				send(w, f, "hello", `{"instance_id":"k1","started_at":"2026-12-20T10:00:00Z"}`)
				send(w, f, "snapshot", drop(t0, 2))
				send(w, f, "snapshot", drop(t0.Add(time.Second), 3))
				return // the stream ends: the kernel restarted
			}
			send(w, f, "hello", `{"instance_id":"k1","started_at":"2026-12-20T10:05:00Z"}`)
			send(w, f, "snapshot", drop(t0.Add(2*time.Second), 1))
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	n, _ := New(Options{Name: "k1", URL: srv.URL, Token: "tok", Insecure: true, MetricsPath: "/internal/metrics"})
	if n.MetricsPath != "/internal/metrics" {
		t.Errorf("metrics path = %q", n.MetricsPath)
	}
	if d, _ := New(Options{Name: "d", URL: srv.URL, Insecure: true}); d.MetricsPath != "/metrics" {
		t.Errorf("default metrics path = %q", d.MetricsPath)
	}
	b, err := n.Fetch(context.Background(), n.MetricsPath)
	if err != nil || string(b) != "kernel_in_flight 0\n" {
		t.Errorf("fetch = %q %v", b, err)
	}
	bad, _ := New(Options{Name: "k2", URL: srv.URL, Token: "wrong", Insecure: true})
	var se *StatusError
	if _, err := bad.Fetch(context.Background(), "/metrics"); !errors.As(err, &se) || se.Status != 403 || err.Error() != "the kernel answered 403: forbidden" {
		t.Errorf("fetch with a wrong token: %v", err)
	}

	fl := NewFleet(nil)
	fl.Add(n)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go fl.Run(ctx)
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) && n.State().Dropped < 6 {
		time.Sleep(20 * time.Millisecond)
	}
	if st := n.State(); st.Dropped != 6 || st.Restarts != 1 {
		t.Errorf("dropped %d restarts %d, want 6 and 1", st.Dropped, st.Restarts)
	}
}
