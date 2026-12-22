package opstats

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gopcorn/dashboard/internal/fleet"
	"github.com/gopcorn/dashboard/internal/store"
)

type sink struct {
	mu      sync.Mutex
	ops     []store.OpSample
	kernels []store.KernelSample
}

func (s *sink) AddOpSamples(_ context.Context, in []store.OpSample) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ops = append(s.ops, in...)
	return nil
}

func (s *sink) AddKernelSamples(_ context.Context, in []store.KernelSample) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kernels = append(s.kernels, in...)
	return nil
}

// take returns the rows stored since the last call, short, and the kernel rows.
func (s *sink) take(kernel string) (string, []store.KernelSample) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, x := range s.ops {
		if x.Kernel == kernel {
			out = append(out, fmt.Sprintf("%s %s.%s calls=%d 5xx=%d buckets=%v span=%.0f restarted=%v", x.Minute.Format("15:04"), x.Feature, x.Op, x.Calls, x.E5, x.Buckets, x.SpanSeconds, x.Restarted))
		}
	}
	var ks []store.KernelSample
	for _, x := range s.kernels {
		if x.Kernel == kernel {
			ks = append(ks, x)
		}
	}
	s.ops, s.kernels = nil, nil
	sort.Strings(out)
	return strings.Join(out, "; "), ks
}

// recorder keeps "LEVEL kernel" for each log line.
type recorder struct {
	mu    sync.Mutex
	lines []string
}

func (r *recorder) Enabled(context.Context, slog.Level) bool { return true }
func (r *recorder) WithAttrs([]slog.Attr) slog.Handler       { return r }
func (r *recorder) WithGroup(string) slog.Handler            { return r }
func (r *recorder) Handle(_ context.Context, rec slog.Record) error {
	kernel := ""
	rec.Attrs(func(a slog.Attr) bool {
		if a.Key == "kernel" {
			kernel = a.Value.String()
		}
		return true
	})
	r.mu.Lock()
	r.lines = append(r.lines, rec.Level.String()+" "+kernel)
	r.mu.Unlock()
	return nil
}

func (r *recorder) text() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.lines, ", ")
}

type op struct {
	feature, op string
	ok, bad     int64
	buckets     [3]int64 // bounds 0.01 and 0.1, then +Inf
}

// promText writes the Prometheus text of a kernel with these operations.
func promText(ops ...op) string {
	var b strings.Builder
	b.WriteString("# TYPE kernel_requests_total counter\n")
	for _, o := range ops {
		fmt.Fprintf(&b, "kernel_requests_total{feature=%q,op=%q,status=\"200\"} %d\n", o.feature, o.op, o.ok)
		if o.bad > 0 {
			fmt.Fprintf(&b, "kernel_requests_total{feature=%q,op=%q,status=\"503\"} %d\n", o.feature, o.op, o.bad)
			fmt.Fprintf(&b, "kernel_request_errors_total{feature=%q,op=%q,status=\"503\",code=\"down\"} %d\n", o.feature, o.op, o.bad)
		}
		c0, c1, c2 := o.buckets[0], o.buckets[0]+o.buckets[1], o.buckets[0]+o.buckets[1]+o.buckets[2]
		fmt.Fprintf(&b, "kernel_request_duration_seconds_bucket{feature=%q,op=%q,le=\"0.01\"} %d\n", o.feature, o.op, c0)
		fmt.Fprintf(&b, "kernel_request_duration_seconds_bucket{feature=%q,op=%q,le=\"0.1\"} %d\n", o.feature, o.op, c1)
		fmt.Fprintf(&b, "kernel_request_duration_seconds_bucket{feature=%q,op=%q,le=\"+Inf\"} %d\n", o.feature, o.op, c2)
		fmt.Fprintf(&b, "kernel_request_duration_seconds_sum{feature=%q,op=%q} %g\n", o.feature, o.op, float64(o.ok+o.bad)*0.01)
		fmt.Fprintf(&b, "kernel_request_duration_seconds_count{feature=%q,op=%q} %d\n", o.feature, o.op, o.ok+o.bad)
	}
	b.WriteString("kernel_in_flight 0\n")
	return b.String()
}

// testKernel serves the stream (a hello, then a snapshot every 50 ms; the first snapshot of each stream
// says 4 events were dropped) and /metrics (the next answer of the list at each read, then the last one).
type testKernel struct {
	srv *httptest.Server

	mu      sync.Mutex
	started string
	answers []string // "500" for an error, else the text
	reads   int
	delay   time.Duration
	end     chan struct{} // closed to end the open stream, as a kernel that stops
}

func newTestKernel(t *testing.T, started string, answers ...string) *testKernel {
	k := &testKernel{started: started, answers: answers, end: make(chan struct{})}
	k.srv = httptest.NewServer(http.HandlerFunc(k.serve))
	t.Cleanup(k.srv.Close)
	return k
}

func (k *testKernel) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer tok" {
		http.Error(w, `{"error":"unauthorized"}`, 401)
		return
	}
	switch r.URL.Path {
	case "/admin/stream":
		k.mu.Lock()
		started, end := k.started, k.end
		k.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		fmt.Fprintf(w, "event: hello\ndata: {\"instance_id\":\"k\",\"started_at\":%q}\n\n", started)
		dropped := 4
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			fmt.Fprintf(w, "event: snapshot\ndata: {\"time\":%q,\"ready\":true,\"uptime_seconds\":42,\"alerts_firing\":1,\"dropped\":%d,\"features\":[]}\n\n", time.Now().Format(time.RFC3339Nano), dropped)
			f.Flush()
			dropped = 0
			select {
			case <-r.Context().Done():
				return
			case <-end:
				return
			case <-tick.C:
			}
		}
	case "/metrics":
		k.mu.Lock()
		a := k.answers[min(k.reads, len(k.answers)-1)]
		k.reads++
		delay := k.delay
		k.mu.Unlock()
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
		if a == "500" {
			http.Error(w, `{"error":"boom"}`, 500)
			return
		}
		fmt.Fprint(w, a)
	default:
		http.NotFound(w, r)
	}
}

// restart makes the kernel start again: a new start time, lower totals, and the open stream ends.
func (k *testKernel) restart(started string, answer string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.started, k.answers, k.reads = started, []string{answer}, 0
	close(k.end)
	k.end = make(chan struct{})
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("waited too long for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestPoller(t *testing.T) {
	a := newTestKernel(t, "2026-12-20T09:00:00Z",
		promText(op{"shop", "buy", 10, 2, [3]int64{5, 6, 1}}),
		promText(op{"shop", "buy", 13, 3, [3]int64{7, 7, 2}}, op{"shop", "browse", 7, 0, [3]int64{7, 0, 0}}),
		"500", "500",
		promText(op{"shop", "buy", 30, 3, [3]int64{20, 11, 2}}, op{"shop", "browse", 9, 0, [3]int64{9, 0, 0}}),
	)
	slow := newTestKernel(t, "2026-12-20T09:00:00Z", promText(op{"shop", "buy", 1, 0, [3]int64{1, 0, 0}}))
	slow.delay = 3 * time.Second
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close() // a kernel that is not connected is not read

	fl := fleet.NewFleet(nil)
	for name, url := range map[string]string{"a": a.srv.URL, "slow": slow.srv.URL, "gone": gone.URL} {
		n, err := fleet.New(fleet.Options{Name: name, URL: url, Token: "tok", Insecure: true})
		if err != nil {
			t.Fatal(err)
		}
		fl.Add(n)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go fl.Run(ctx)
	waitFor(t, "the streams", func() bool {
		return !fl.Node("a").State().Snap.Time.IsZero() && !fl.Node("slow").State().Snap.Time.IsZero()
	})

	out := &sink{}
	logs := &recorder{}
	p := New(fl, out, slog.New(logs))
	p.Timeout = 300 * time.Millisecond
	var clockMu sync.Mutex
	clock := time.Date(2026, 12, 20, 10, 0, 55, 0, time.UTC)
	p.now = func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return clock }
	poll := func(minute int) {
		t.Helper()
		clockMu.Lock()
		clock = time.Date(2026, 12, 20, 10, minute, 55, 0, time.UTC)
		clockMu.Unlock()
		start := time.Now()
		p.Poll(ctx, time.Date(2026, 12, 20, 10, minute, 0, 0, time.UTC))
		if took := time.Since(start); took > 2*time.Second { // the slow kernel is cut at the timeout
			t.Errorf("poll %d took %v", minute, took)
		}
	}

	// The first read stores no operation rows, only the kernel row from the stream.
	poll(0)
	rows, ks := out.take("a")
	if rows != "" || len(ks) != 1 || ks[0].DroppedEvents != 4 || ks[0].UptimeSeconds != 42 || ks[0].AlertsFiring != 1 || ks[0].Restarts != 0 {
		t.Fatalf("first poll: rows %q kernel rows %+v", rows, ks)
	}
	// The second read: the growth, and a new operation with all of its totals.
	poll(1)
	rows, ks = out.take("a")
	if want := "10:01 shop.browse calls=7 5xx=0 buckets=[7 0 0] span=60 restarted=false; 10:01 shop.buy calls=4 5xx=1 buckets=[2 1 1] span=60 restarted=false"; rows != want {
		t.Errorf("second poll:\n got %s\nwant %s", rows, want)
	}
	if len(ks) != 1 || ks[0].DroppedEvents != 0 {
		t.Errorf("second poll kernel rows %+v", ks)
	}
	// Two reads fail: nothing is stored, and one line is logged.
	poll(2)
	poll(3)
	if rows, _ := out.take("a"); rows != "" {
		t.Errorf("failed reads stored %s", rows)
	}
	// The next good read spans three minutes and goes on its own minute.
	poll(4)
	rows, _ = out.take("a")
	if want := "10:04 shop.browse calls=2 5xx=0 buckets=[2 0 0] span=180 restarted=false; 10:04 shop.buy calls=17 5xx=0 buckets=[13 4 0] span=180 restarted=false"; rows != want {
		t.Errorf("after missed reads:\n got %s\nwant %s", rows, want)
	}
	// The kernel restarts with lower totals: they are the growth, with no negative or huge number.
	a.restart("2026-12-20T10:04:30Z", promText(op{"shop", "buy", 3, 1, [3]int64{2, 2, 0}}))
	waitFor(t, "the new hello", func() bool { st := fl.Node("a").State(); return st.Restarts == 1 && st.Dropped == 8 })
	poll(5)
	rows, ks = out.take("a")
	if want := "10:05 shop.buy calls=4 5xx=1 buckets=[2 2 0] span=60 restarted=true"; rows != want {
		t.Errorf("after a restart:\n got %s\nwant %s", rows, want)
	}
	if len(ks) != 1 || ks[0].Restarts != 1 || ks[0].DroppedEvents != 4 {
		t.Errorf("kernel row after a restart: %+v", ks)
	}
	// The next read after the restart is a plain difference, not a second restart.
	a.mu.Lock()
	a.answers = []string{promText(op{"shop", "buy", 5, 1, [3]int64{3, 3, 0}})}
	a.mu.Unlock()
	poll(6)
	if rows, _ := out.take("a"); rows != "10:06 shop.buy calls=2 5xx=0 buckets=[1 1 0] span=60 restarted=false" {
		t.Errorf("after the restart: %s", rows)
	}

	// The slow kernel never answered in time: no rows, one line. The kernel that is away: nothing at all.
	if rows, _ := out.take("slow"); rows != "" {
		t.Errorf("the slow kernel stored %s", rows)
	}
	if rows, ks := out.take("gone"); rows != "" || len(ks) != 0 {
		t.Errorf("the kernel that is away stored %s %v", rows, ks)
	}
	got := logs.text()
	for _, want := range []string{"WARN slow", "WARN a", "INFO a"} {
		if strings.Count(got, want) != 1 {
			t.Errorf("log lines %q: want %q once", got, want)
		}
	}
	if strings.Contains(got, "gone") {
		t.Errorf("a line for the kernel that is away: %q", got)
	}
}

func TestRunStops(t *testing.T) {
	fl := fleet.NewFleet(nil)
	p := New(fl, &sink{}, slog.New(&recorder{}))
	p.Every, p.Offset = 20*time.Millisecond, 0
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop")
	}
}

// startFleet connects the test kernels and waits for their streams.
func startFleet(t *testing.T, ctx context.Context, kernels map[string]*testKernel) *fleet.Fleet {
	t.Helper()
	fl := fleet.NewFleet(nil)
	for name, k := range kernels {
		n, err := fleet.New(fleet.Options{Name: name, URL: k.srv.URL, Token: "tok", Insecure: true})
		if err != nil {
			t.Fatal(err)
		}
		fl.Add(n)
	}
	go fl.Run(ctx)
	waitFor(t, "the streams", func() bool {
		for name := range kernels {
			if fl.Node(name).State().Snap.Time.IsZero() {
				return false
			}
		}
		return true
	})
	return fl
}

func (k *testKernel) readCount() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.reads
}

func TestBaseline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	short := newTestKernel(t, "2026-12-20T09:00:00Z",
		promText(op{"shop", "buy", 10, 0, [3]int64{10, 0, 0}}), // the baseline at 10:00:30
		promText(op{"shop", "buy", 12, 0, [3]int64{12, 0, 0}}), // 10:00:55: 25 s, too short
		promText(op{"shop", "buy", 20, 1, [3]int64{20, 1, 0}}), // 10:01:55: 85 s since the baseline
		promText(op{"shop", "buy", 26, 1, [3]int64{26, 1, 0}}), // 10:02:55: a plain minute
	)
	fl := startFleet(t, ctx, map[string]*testKernel{"short": short})

	out := &sink{}
	p := New(fl, out, slog.New(&recorder{}))
	var clockMu sync.Mutex
	var clock time.Time
	set := func(m, s int) {
		clockMu.Lock()
		clock = time.Date(2026, 12, 20, 10, m, s, 0, time.UTC)
		clockMu.Unlock()
	}
	p.now = func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return clock }
	poll := func(m int) { set(m, 55); p.Poll(ctx, time.Date(2026, 12, 20, 10, m, 0, 0, time.UTC)) }

	// The baseline reads each kernel once and stores nothing; a second call reads nothing.
	set(0, 30)
	p.Baseline(ctx)
	p.Baseline(ctx)
	if n := short.readCount(); n != 1 {
		t.Fatalf("baseline reads: %d, want 1", n)
	}
	if rows, ks := out.take("short"); rows != "" || len(ks) != 0 {
		t.Fatalf("the baseline stored %q %v", rows, ks)
	}
	// 25 s after the baseline is too short for a row: only the kernel row.
	poll(0)
	if rows, ks := out.take("short"); rows != "" || len(ks) != 1 {
		t.Errorf("short first difference stored %q %v", rows, ks)
	}
	// The next poll stores one row over the whole time since the baseline.
	poll(1)
	if rows, _ := out.take("short"); rows != "10:01 shop.buy calls=11 5xx=1 buckets=[10 1 0] span=85 restarted=false" {
		t.Errorf("first row: %s", rows)
	}
	// Then plain minutes, with no duplicate rows.
	poll(2)
	if rows, _ := out.take("short"); rows != "10:02 shop.buy calls=6 5xx=0 buckets=[6 0 0] span=60 restarted=false" {
		t.Errorf("next row: %s", rows)
	}
}

func TestBaselineFullPeriod(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	k := newTestKernel(t, "2026-12-20T09:00:00Z",
		promText(op{"shop", "buy", 5, 0, [3]int64{5, 0, 0}}),
		promText(op{"shop", "buy", 9, 0, [3]int64{9, 0, 0}}),
	)
	fl := startFleet(t, ctx, map[string]*testKernel{"k": k})
	out := &sink{}
	p := New(fl, out, slog.New(&recorder{}))
	clock := time.Date(2026, 12, 20, 9, 59, 55, 0, time.UTC)
	p.now = func() time.Time { return clock }
	p.Baseline(ctx)
	// A baseline a full period before the poll gives the first row at the first poll.
	clock = time.Date(2026, 12, 20, 10, 0, 55, 0, time.UTC)
	p.Poll(ctx, time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	if rows, _ := out.take("k"); rows != "10:00 shop.buy calls=4 5xx=0 buckets=[4 0 0] span=60 restarted=false" {
		t.Errorf("first row: %s", rows)
	}
}

func TestBaselineRestart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	k := newTestKernel(t, "2026-12-20T09:00:00Z", promText(op{"shop", "buy", 50, 0, [3]int64{50, 0, 0}}))
	fl := startFleet(t, ctx, map[string]*testKernel{"k": k})
	out := &sink{}
	p := New(fl, out, slog.New(&recorder{}))
	var clockMu sync.Mutex
	clock := time.Date(2026, 12, 20, 10, 0, 30, 0, time.UTC)
	p.now = func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return clock }
	p.Baseline(ctx)
	// The kernel restarts before the short first poll: that read becomes the new start.
	k.restart("2026-12-20T10:00:40Z", promText(op{"shop", "buy", 3, 0, [3]int64{3, 0, 0}}))
	waitFor(t, "the new hello", func() bool { return fl.Node("k").State().Restarts == 1 })
	clockMu.Lock()
	clock = time.Date(2026, 12, 20, 10, 0, 55, 0, time.UTC)
	clockMu.Unlock()
	p.Poll(ctx, time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	if rows, _ := out.take("k"); rows != "" {
		t.Errorf("short poll after a restart stored %s", rows)
	}
	k.mu.Lock()
	k.answers = []string{promText(op{"shop", "buy", 7, 0, [3]int64{7, 0, 0}})}
	k.mu.Unlock()
	clockMu.Lock()
	clock = time.Date(2026, 12, 20, 10, 1, 55, 0, time.UTC)
	clockMu.Unlock()
	p.Poll(ctx, time.Date(2026, 12, 20, 10, 1, 0, 0, time.UTC))
	if rows, _ := out.take("k"); rows != "10:01 shop.buy calls=4 5xx=0 buckets=[4 0 0] span=60 restarted=false" {
		t.Errorf("row after the restart: %s", rows)
	}
}

func TestRunBaselines(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	up := newTestKernel(t, "2026-12-20T09:00:00Z", promText(op{"shop", "buy", 1, 0, [3]int64{1, 0, 0}}))
	late := newTestKernel(t, "2026-12-20T09:00:00Z", "500", promText(op{"shop", "buy", 1, 0, [3]int64{1, 0, 0}}))
	fl := startFleet(t, ctx, map[string]*testKernel{"up": up, "late": late})
	out := &sink{}
	p := New(fl, out, slog.New(&recorder{}))
	p.Every, p.Scan = time.Hour, 50*time.Millisecond
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	// Read at once at start, and the kernel whose first read failed is read again at the next scan.
	waitFor(t, "the baseline reads", func() bool { return up.readCount() >= 1 && late.readCount() >= 2 })
	time.Sleep(200 * time.Millisecond)
	if up.readCount() != 1 || late.readCount() != 2 {
		t.Errorf("reads after the baseline: up %d late %d, want 1 and 2", up.readCount(), late.readCount())
	}
	cancel()
	<-done
	if rows, ks := out.take("up"); rows != "" || len(ks) != 0 {
		t.Errorf("the baseline stored %q %v", rows, ks)
	}
}
