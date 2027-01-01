// Package fleet connects the dashboard to the kernels: one server-sent events stream for each kernel for
// live numbers, and plain admin API calls for everything else, over mutual TLS with an admin token.
package fleet

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// Hello is the first event of a stream.
type Hello struct {
	Instance   string    `json:"instance_id"`
	Hostname   string    `json:"hostname"`
	Version    string    `json:"version"`
	ConfigHash string    `json:"config_hash"`
	StartedAt  time.Time `json:"started_at"`
}

// FeatureTotals are the running totals of one feature.
type FeatureTotals struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	Circuit string `json:"circuit,omitempty"`
	Calls   int64  `json:"calls"`
	C4xx    int64  `json:"client_errors"`
	C5xx    int64  `json:"server_errors"`
}

// Snapshot is the event that comes every second.
type Snapshot struct {
	Time          time.Time       `json:"time"`
	Ready         bool            `json:"ready"`
	Draining      bool            `json:"draining"`
	InFlight      int64           `json:"in_flight"`
	UptimeSeconds float64         `json:"uptime_seconds"`
	Firing        int             `json:"alerts_firing"`
	Dropped       int64           `json:"dropped"`
	Features      []FeatureTotals `json:"features"`
}

// Failure is a call that ended with status 500 or more.
type Failure struct {
	Kernel     string    `json:"kernel"`
	Time       time.Time `json:"time"`
	Feature    string    `json:"feature"`
	Op         string    `json:"op"`
	Status     int       `json:"status"`
	Code       string    `json:"code,omitempty"`
	DurationMs float64   `json:"duration_ms"`
	Caller     string    `json:"caller"`
	Tenant     string    `json:"tenant,omitempty"`
	RequestID  string    `json:"request_id,omitempty"`
}

// AuditEvent is an audit event of a kernel.
type AuditEvent struct {
	Kernel   string            `json:"kernel"`
	Time     time.Time         `json:"time"`
	Actor    string            `json:"actor"`
	OnBehalf string            `json:"on_behalf_of,omitempty"`
	Action   string            `json:"action"`
	Feature  string            `json:"feature,omitempty"`
	Outcome  string            `json:"outcome"`
	Remote   string            `json:"remote,omitempty"`
	Request  string            `json:"request_id,omitempty"`
	Detail   map[string]string `json:"detail,omitempty"`
}

// Rate is a number of calls a second.
type Rate struct{ Calls, C4, C5 float64 }

// Point is one second of a kernel.
type Point struct {
	T        time.Time
	Rate     Rate
	InFlight int64
}

// State is what the dashboard knows about one kernel right now. It is a copy: the caller may keep it.
type State struct {
	Name      string
	URL       string
	Connected bool
	LastError string
	Since     time.Time // when the stream connected
	LastSeen  time.Time // the last event of any kind
	Hello     Hello
	Snap      Snapshot
	Rates     map[string]Rate // by feature
	Total     Rate
	History   []Point // the last hour, one point a second
	Failures  []Failure
	Audit     []AuditEvent
	Dropped   int64 // stream events that the kernel dropped for this dashboard, summed since the dashboard started
	Restarts  int64 // restarts seen since the dashboard started: a hello with another instance or start time
}

// Stale reports whether the numbers are old: nothing arrived for 5 seconds.
func (s State) Stale(now time.Time) bool { return !s.Connected || now.Sub(s.LastSeen) > 5*time.Second }

// Sample is what the history store gets: the rates of one feature in one second.
type Sample struct {
	Kernel, Feature string
	T               time.Time
	Rate            Rate
	InFlight        int64
}

// Node is one kernel.
type Node struct {
	Name, URL   string
	MetricsPath string // where the kernel serves its Prometheus text
	token       string
	hc          *http.Client // for calls
	sc          *http.Client // for the stream, with no overall timeout

	mu sync.RWMutex
	st State

	logs    logCache // the log lines, read on demand (logs.go)
	feature []*Node  // the features processes that serve their own log lines
}

// AddFeatureLogs makes Logs read the log lines of a features process too.
func (n *Node) AddFeatureLogs(p *Node) { n.feature = append(n.feature, p) }

// Options say how to reach a kernel.
type Options struct {
	Name, URL, Token  string
	CAFile, Cert, Key string
	Insecure          bool
	MetricsPath       string // "" means /metrics
}

// New builds a node. It does not connect.
func New(o Options) (*Node, error) {
	tr := &http.Transport{
		MaxIdleConnsPerHost: 4, IdleConnTimeout: 60 * time.Second, ResponseHeaderTimeout: 15 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second, ForceAttemptHTTP2: false, // one connection for each stream, so a slow kernel never blocks another call
	}
	if !o.Insecure || strings.HasPrefix(o.URL, "https://") {
		cfg := &tls.Config{MinVersion: tls.VersionTLS12}
		if o.CAFile != "" {
			pem, err := os.ReadFile(o.CAFile)
			if err != nil {
				return nil, fmt.Errorf("kernel %s: ca_file: %w", o.Name, err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("kernel %s: ca_file has no certificate", o.Name)
			}
			cfg.RootCAs = pool
		}
		if (o.Cert == "") != (o.Key == "") {
			return nil, fmt.Errorf("kernel %s: client_cert and client_key go together", o.Name)
		}
		if o.Cert != "" {
			// Read the pair at each handshake, so a renewed certificate is used without a restart.
			cert, key := o.Cert, o.Key
			if _, err := tls.LoadX509KeyPair(cert, key); err != nil {
				return nil, fmt.Errorf("kernel %s: client certificate: %w", o.Name, err)
			}
			cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
				c, err := tls.LoadX509KeyPair(cert, key)
				return &c, err
			}
		}
		tr.TLSClientConfig = cfg
	}
	if o.MetricsPath == "" {
		o.MetricsPath = "/metrics"
	}
	n := &Node{Name: o.Name, URL: strings.TrimRight(o.URL, "/"), MetricsPath: o.MetricsPath, token: o.Token,
		hc: &http.Client{Transport: tr, Timeout: 20 * time.Second},
		sc: &http.Client{Transport: tr.Clone()}}
	n.st = State{Name: o.Name, URL: n.URL, LastError: "not connected yet"}
	return n, nil
}

// State returns a copy of the state.
func (n *Node) State() State {
	n.mu.RLock()
	defer n.mu.RUnlock()
	s := n.st
	s.Rates = make(map[string]Rate, len(n.st.Rates))
	for k, v := range n.st.Rates {
		s.Rates[k] = v
	}
	s.History = append([]Point(nil), n.st.History...)
	s.Failures = append([]Failure(nil), n.st.Failures...)
	s.Audit = append([]AuditEvent(nil), n.st.Audit...)
	s.Snap.Features = append([]FeatureTotals(nil), n.st.Snap.Features...)
	return s
}

// Result is the answer of one kernel to a call.
type Result struct {
	Kernel string          `json:"kernel"`
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body,omitempty"`
	Error  string          `json:"error,omitempty"`
	TookMs int64           `json:"took_ms"`
}

// OK reports whether the kernel accepted the call.
func (r Result) OK() bool { return r.Error == "" && r.Status >= 200 && r.Status < 300 }

// Call sends one request to the admin API. actor is the person for whom the dashboard acts: the
// kernel records it in its audit log (the token needs the scope actor:assert).
func (n *Node) Call(ctx context.Context, method, path string, body []byte, actor string) Result {
	start := time.Now()
	res := Result{Kernel: n.Name}
	req, err := http.NewRequestWithContext(ctx, method, n.URL+path, bytes.NewReader(body))
	if err != nil {
		res.Error = err.Error()
		return res
	}
	n.setHeaders(req, actor)
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := n.hc.Do(req)
	res.TookMs = time.Since(start).Milliseconds()
	if err != nil {
		res.Error = errText(err)
		return res
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	res.Status = resp.StatusCode
	if json.Valid(b) {
		res.Body = b
	} else if len(b) > 0 {
		res.Body, _ = json.Marshal(string(b))
	}
	if res.Status >= 400 {
		res.Error = fmt.Sprintf("the kernel answered %d", res.Status)
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			res.Error += ": " + e.Error
		}
	}
	return res
}

// GetJSON sends GET path to the admin API and decodes the JSON answer into into. The error says in words
// why there is no value: no answer, a status that is not 2xx, or a body that does not decode.
func (n *Node) GetJSON(ctx context.Context, path string, into any) error {
	r := n.Call(ctx, "GET", path, nil, "")
	if !r.OK() {
		if r.Error == "" {
			r.Error = fmt.Sprintf("the kernel answered %d", r.Status)
		}
		return errors.New(r.Error)
	}
	if err := json.Unmarshal(r.Body, into); err != nil {
		return fmt.Errorf("the kernel sent an answer that the dashboard cannot read: %w", err)
	}
	return nil
}

// Fetch reads a path of the kernel as it is (for example the Prometheus text), up to 8 MiB.
// An answer other than 200 is an error that says the status and the kernel's error text.
func (n *Node) Fetch(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", n.URL+path, nil)
	if err != nil {
		return nil, err
	}
	n.setHeaders(req, "")
	resp, err := n.hc.Do(req)
	if err != nil {
		return nil, err // it names the address, and errors.Is finds a deadline in it
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode != http.StatusOK {
		msg := fmt.Sprintf("the kernel answered %d", resp.StatusCode)
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			msg += ": " + e.Error
		}
		return nil, &StatusError{Status: resp.StatusCode, Msg: msg}
	}
	if err != nil {
		return nil, err
	}
	return b, nil
}

// StatusError is an answer of the kernel with a status other than 200.
type StatusError struct {
	Status int
	Msg    string
}

func (e *StatusError) Error() string { return e.Msg }

func (n *Node) setHeaders(req *http.Request, actor string) {
	req.Header.Set("Authorization", "Bearer "+n.token)
	req.Header.Set("User-Agent", "gopcorn-dashboard")
	if actor != "" {
		req.Header.Set("X-Admin-Actor", actor)
	}
}

func errText(err error) string {
	var ue interface{ Unwrap() error }
	if errors.As(err, &ue) && ue.Unwrap() != nil {
		err = ue.Unwrap()
	}
	return err.Error()
}

// ---------- the fleet ----------

// Fleet is all the kernels, and the people who wait for them to change.
type Fleet struct {
	mu    sync.RWMutex
	nodes map[string]*Node
	order []string

	subMu sync.Mutex
	subs  map[chan struct{}]struct{}

	sink func(Sample)
	now  func() time.Time
}

// NewFleet makes a fleet. sink (may be nil) gets one sample for each feature of each kernel each second.
func NewFleet(sink func(Sample)) *Fleet {
	return &Fleet{nodes: map[string]*Node{}, subs: map[chan struct{}]struct{}{}, sink: sink, now: time.Now}
}

// Add puts a node in the fleet.
func (f *Fleet) Add(n *Node) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nodes[n.Name] = n
	f.order = append(f.order, n.Name)
	sort.Strings(f.order)
}

// Nodes returns the kernels, by name.
func (f *Fleet) Nodes() []*Node {
	f.mu.RLock()
	defer f.mu.RUnlock()
	out := make([]*Node, 0, len(f.order))
	for _, name := range f.order {
		out = append(out, f.nodes[name])
	}
	return out
}

// Node finds a kernel by name.
func (f *Fleet) Node(name string) *Node {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.nodes[name]
}

// States returns the state of every kernel.
func (f *Fleet) States() []State {
	nodes := f.Nodes()
	out := make([]State, len(nodes))
	for i, n := range nodes {
		out[i] = n.State()
	}
	return out
}

// Subscribe returns a channel that gets a signal when any kernel changed. Signals merge: a slow
// reader sees one signal for many changes. Call cancel when done.
func (f *Fleet) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	f.subMu.Lock()
	f.subs[ch] = struct{}{}
	f.subMu.Unlock()
	return ch, func() { f.subMu.Lock(); delete(f.subs, ch); f.subMu.Unlock() }
}

func (f *Fleet) notify() {
	f.subMu.Lock()
	defer f.subMu.Unlock()
	for ch := range f.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// Run keeps one stream open to each kernel until ctx ends.
func (f *Fleet) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, n := range f.Nodes() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.watch(ctx, n)
		}()
	}
	// A kernel that went quiet changes on screen, without any event to say so.
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case <-t.C:
			f.notify()
		}
	}
}

func (f *Fleet) watch(ctx context.Context, n *Node) {
	backoff := time.Second
	for ctx.Err() == nil {
		started := f.now()
		err := f.stream(ctx, n)
		n.mu.Lock()
		n.st.Connected = false
		if err != nil {
			n.st.LastError = errText(err)
		}
		n.mu.Unlock()
		f.notify()
		if f.now().Sub(started) > 30*time.Second {
			backoff = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

// stream reads one connection until it ends. It gives up when nothing arrives for 10 seconds
// (a snapshot comes every second, a comment every 15 seconds only matters to proxies).
func (f *Fleet) stream(ctx context.Context, n *Node) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", n.URL+"/admin/stream", nil)
	if err != nil {
		return err
	}
	n.setHeaders(req, "")
	req.Header.Set("Accept", "text/event-stream")
	resp, err := n.sc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("the kernel answered %d to the stream (the token needs the scope read, and the kernel must be v1.7.0 or later)", resp.StatusCode)
	}
	timer := time.AfterFunc(10*time.Second, cancel)
	defer timer.Stop()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	var event, data string
	var prev *Snapshot
	for sc.Scan() {
		timer.Reset(10 * time.Second)
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			data = strings.TrimPrefix(line, "data: ")
		case line == "":
			if event != "" {
				f.handle(n, event, []byte(data), &prev)
			}
			event, data = "", ""
		}
	}
	if err := sc.Err(); err != nil && ctx.Err() == nil {
		return err
	}
	return errors.New("the stream ended")
}

const keepPoints = 3600

func (f *Fleet) handle(n *Node, event string, data []byte, prev **Snapshot) {
	now := f.now()
	n.mu.Lock()
	n.st.LastSeen = now
	var samples []Sample
	switch event {
	case "hello":
		var h Hello
		if json.Unmarshal(data, &h) == nil {
			if old := n.st.Hello; (old.Instance != "" || !old.StartedAt.IsZero()) && (old.Instance != h.Instance || !old.StartedAt.Equal(h.StartedAt)) {
				n.st.Restarts++
			}
			n.st.Hello, n.st.Connected, n.st.Since, n.st.LastError = h, true, now, ""
			*prev = nil
		}
	case "snapshot":
		var s Snapshot
		if json.Unmarshal(data, &s) != nil {
			break
		}
		n.st.Connected, n.st.LastError = true, ""
		n.st.Dropped += s.Dropped // each snapshot says how many events were dropped since the one before
		rates, total := map[string]Rate{}, Rate{}
		if p := *prev; p != nil && s.Time.After(p.Time) {
			secs := s.Time.Sub(p.Time).Seconds()
			before := map[string]FeatureTotals{}
			for _, ft := range p.Features {
				before[ft.Name] = ft
			}
			for _, ft := range s.Features {
				b := before[ft.Name]
				r := Rate{grow(ft.Calls, b.Calls) / secs, grow(ft.C4xx, b.C4xx) / secs, grow(ft.C5xx, b.C5xx) / secs}
				rates[ft.Name] = r
				total.Calls += r.Calls
				total.C4 += r.C4
				total.C5 += r.C5
				samples = append(samples, Sample{n.Name, ft.Name, s.Time, r, 0})
			}
			samples = append(samples, Sample{n.Name, "", s.Time, Rate{}, s.InFlight}) // the in-flight number belongs to the kernel
			n.st.History = append(n.st.History, Point{s.Time, total, s.InFlight})
			if len(n.st.History) > keepPoints {
				n.st.History = n.st.History[len(n.st.History)-keepPoints:]
			}
		}
		cp := s
		*prev = &cp
		n.st.Snap, n.st.Rates, n.st.Total = s, rates, total
	case "failure":
		var x Failure
		if json.Unmarshal(data, &x) == nil {
			x.Kernel = n.Name
			n.st.Failures = append([]Failure{x}, n.st.Failures...)
			if len(n.st.Failures) > 200 {
				n.st.Failures = n.st.Failures[:200]
			}
		}
	case "audit":
		var x AuditEvent
		if json.Unmarshal(data, &x) == nil {
			x.Kernel = n.Name
			n.st.Audit = append([]AuditEvent{x}, n.st.Audit...)
			if len(n.st.Audit) > 200 {
				n.st.Audit = n.st.Audit[:200]
			}
		}
	}
	n.mu.Unlock()
	if f.sink != nil {
		for _, s := range samples {
			f.sink(s)
		}
	}
	f.notify()
}

// grow is how much a counter grew. A counter that fell means the kernel restarted, so the new value is the growth.
func grow(cur, prev int64) float64 {
	if cur < prev {
		return float64(cur)
	}
	return float64(cur - prev)
}

// FanOut sends the same request to the named kernels at once and returns the answers in the order of names.
func (f *Fleet) FanOut(ctx context.Context, names []string, method, path string, body []byte, actor string) []Result {
	out := make([]Result, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n := f.Node(name)
			if n == nil {
				out[i] = Result{Kernel: name, Error: "unknown kernel"}
				return
			}
			out[i] = n.Call(ctx, method, path, body, actor)
		}()
	}
	wg.Wait()
	return out
}
