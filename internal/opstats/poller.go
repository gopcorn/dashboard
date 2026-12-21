package opstats

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/gopcorn/dashboard/internal/fleet"
	"github.com/gopcorn/dashboard/internal/store"
)

const (
	// DefaultEvery is how often the poller reads each kernel.
	DefaultEvery = time.Minute
	// DefaultOffset is when, inside each period, the read is made: at second 55, so the row of minute m
	// holds what grew from m-5s to m+55s, and the row is ready just before the minute ends.
	DefaultOffset = 55 * time.Second
	// DefaultTimeout is how long one kernel may take to answer. Kernels are read at the same time,
	// so a slow kernel never holds up the others.
	DefaultTimeout = 5 * time.Second
	writeTimeout   = 10 * time.Second
)

// Sink stores what the poller found. *store.Store is one.
type Sink interface {
	AddOpSamples(ctx context.Context, in []store.OpSample) error
	AddKernelSamples(ctx context.Context, in []store.KernelSample) error
}

// Poller reads the kernels of a fleet once a period.
type Poller struct {
	Every   time.Duration
	Offset  time.Duration
	Timeout time.Duration

	fleet *fleet.Fleet
	sink  Sink
	log   *slog.Logger
	now   func() time.Time

	mu    sync.Mutex
	state map[string]*kernelState
}

type kernelState struct {
	mu                sync.Mutex
	prev              *Scrape // the last good read
	failing           bool    // the last read failed (and that was logged)
	dropped, restarts int64   // the fleet's counters at the last poll
}

// New makes a poller with the default period, offset and timeout.
func New(fl *fleet.Fleet, sink Sink, log *slog.Logger) *Poller {
	return &Poller{Every: DefaultEvery, Offset: DefaultOffset, Timeout: DefaultTimeout, fleet: fl, sink: sink, log: log, now: time.Now, state: map[string]*kernelState{}}
}

// Run polls at each period until ctx ends. A poll that is still running when ctx ends stops its reads,
// and the rows that are ready are still written.
func (p *Poller) Run(ctx context.Context) {
	for {
		next := nextTick(p.now(), p.Every, p.Offset)
		t := time.NewTimer(next.Sub(p.now()))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		p.Poll(ctx, next.Truncate(time.Minute))
	}
}

// nextTick is the first time after now that is offset into a period.
func nextTick(now time.Time, every, offset time.Duration) time.Time {
	if every <= 0 {
		every = DefaultEvery
	}
	t := now.Truncate(every).Add(offset % every)
	if !t.After(now) {
		t = t.Add(every)
	}
	return t
}

// Poll reads every connected kernel at once and stores the rows of minute. It returns when every
// kernel is done: at most Timeout for the reads, plus the time to write.
func (p *Poller) Poll(ctx context.Context, minute time.Time) {
	var wg sync.WaitGroup
	for _, n := range p.fleet.Nodes() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.pollKernel(ctx, n, minute)
		}()
	}
	wg.Wait()
}

func (p *Poller) kernel(name string) *kernelState {
	p.mu.Lock()
	defer p.mu.Unlock()
	ks := p.state[name]
	if ks == nil {
		ks = &kernelState{}
		p.state[name] = ks
	}
	return ks
}

func (p *Poller) pollKernel(ctx context.Context, n *fleet.Node, minute time.Time) {
	st := n.State()
	if !st.Connected { // the fleet page says why; the next read spans the time away
		return
	}
	ks := p.kernel(n.Name)
	ks.mu.Lock()
	defer ks.mu.Unlock()

	var kernelRows []store.KernelSample
	if !st.Snap.Time.IsZero() {
		kernelRows = append(kernelRows, store.KernelSample{
			Kernel: n.Name, Minute: minute, AlertsFiring: st.Snap.Firing, UptimeSeconds: st.Snap.UptimeSeconds,
			DroppedEvents: st.Dropped - ks.dropped, Restarts: int(st.Restarts - ks.restarts),
		})
	}
	ks.dropped, ks.restarts = st.Dropped, st.Restarts

	var opRows []store.OpSample
	rctx, cancel := context.WithTimeout(ctx, p.Timeout)
	at := p.now()
	ops, err := scrape(rctx, n)
	cancel()
	switch {
	case err != nil && ctx.Err() != nil:
		return // the dashboard stops
	case err != nil:
		if !ks.failing { // one line when the reads start to fail, not one a minute
			ks.failing = true
			attrs := []any{"kernel", n.Name, "path", n.MetricsPath, "err", err.Error()}
			if h := hint(err); h != "" {
				attrs = append(attrs, "hint", h)
			}
			p.log.Warn("metrics: cannot read the metrics of the kernel; the dashboard tries again each minute", attrs...)
		}
	default:
		if ks.failing {
			ks.failing = false
			p.log.Info("metrics: the metrics of the kernel can be read again", "kernel", n.Name)
		}
		res := Delta(ks.prev, Scrape{Identity: identity(st.Hello), At: at, Ops: ops})
		ks.prev = &res.Keep
		for _, r := range res.Rows {
			opRows = append(opRows, store.OpSample{
				Kernel: n.Name, Feature: r.Feature, Op: r.Op, Minute: minute, SpanSeconds: res.Span,
				Calls: r.Calls, E4: r.E4, E5: r.E5, Codes: r.Codes, SumSeconds: r.Sum, Bounds: r.Bounds, Buckets: r.Buckets,
				Restarted: res.Restarted,
			})
		}
	}

	wctx, wcancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	defer wcancel()
	if err := p.sink.AddOpSamples(wctx, opRows); err != nil {
		p.log.Error("metrics: could not store the operation samples", "kernel", n.Name, "err", err, "rows", len(opRows))
	}
	if err := p.sink.AddKernelSamples(wctx, kernelRows); err != nil {
		p.log.Error("metrics: could not store the kernel sample", "kernel", n.Name, "err", err)
	}
}

func scrape(ctx context.Context, n *fleet.Node) (map[OpKey]Totals, error) {
	b, err := n.Fetch(ctx, n.MetricsPath)
	if err != nil {
		return nil, err
	}
	return FromText(bytes.NewReader(b))
}

// identity names one run of a kernel: a restart changes the start time.
func identity(h fleet.Hello) string {
	if h.Instance == "" && h.StartedAt.IsZero() {
		return ""
	}
	return h.Instance + "@" + h.StartedAt.UTC().Format(time.RFC3339Nano)
}

func hint(err error) string {
	var se *fleet.StatusError
	if errors.As(err, &se) {
		switch se.Status {
		case 401, 403:
			return "the token of the kernel needs the scope metrics"
		case 404:
			return "the kernel serves no metrics on this path: set metrics_path for the kernel, or switch the metrics on"
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "the kernel did not answer in time"
	}
	return ""
}
