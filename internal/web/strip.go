package web

import (
	"context"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gopcorn/dashboard/internal/store"
)

// ---------- the stored last hour of the whole fleet, for the overview ----------

// stripTTL is how long the server keeps a strip: the busiest operations card asks every 30 seconds for each
// viewer, and all viewers share one read of the database in 30 seconds.
const stripTTL = 30 * time.Second

// stripView is the last hour of the whole fleet, from the stored minutes.
type stripView struct {
	Enabled bool // history is on
	HasData bool
	Err     bool // the database did not answer; not cached
	Calls   int64
	Rate    float64
	ErrRate float64
	High    bool
	P95     pctView
	Covered string
	Ops     []metricsRow // every operation of the hour, the most calls first (ties by name)
}

// stripCache keeps the newest strip.
type stripCache struct {
	mu    sync.Mutex
	at    time.Time
	v     stripView
	shown atomic.Pointer[shownStrip] // the newest result for the live stream, which must not wait for a read of the database
}

// shownStrip is the newest result of a read, with its time.
type shownStrip struct {
	v  stripView
	at time.Time
}

// shownMaxAge is the oldest strip that the live stream uses. The busiest operations card makes a new read at
// least once a minute while a person looks at the overview.
const shownMaxAge = 2 * time.Minute

// metricsHref is the metrics page of all kernels in the last hour, for one operation ("" = all).
func metricsHref(op string) string {
	v := url.Values{"kernel": {allKernels}, "range": {"1h"}}
	if op != "" {
		v.Set("op", op)
	}
	return "/metrics?" + v.Encode()
}

// buildStrip makes the strip from the operations of the last hour.
func buildStrip(totals []store.OpTotal, from, now time.Time, enabled bool) stripView {
	v := stripView{Enabled: enabled}
	sum := sumTotals(totals)
	if sum.Calls <= 0 {
		return v
	}
	v.HasData = true
	span := covered(from, now, sum.First, sum.Last)
	v.Covered = fmtSpan(span)
	v.Calls, v.Rate = sum.Calls, perSecond(sum.Calls, span)
	v.ErrRate, v.High = share(sum.E5, sum.Calls), highErrorRate(sum.Calls, sum.E5)
	v.P95 = pctOf(sum.Buckets, sum.Bounds, 0.95)
	for _, t := range totals {
		v.Ops = append(v.Ops, metricsRowOf(t, span))
	}
	sortOps(v.Ops, "calls", "desc")
	return v
}

// strip returns the strip, from the cache when it is younger than stripTTL. Viewers that ask at the same
// time wait for one read.
func (s *Server) strip(ctx context.Context) stripView {
	s.stripC.mu.Lock()
	defer s.stripC.mu.Unlock()
	now := s.now()
	if !s.stripC.at.IsZero() && now.Sub(s.stripC.at) < stripTTL {
		return s.stripC.v
	}
	from := now.Add(-time.Hour)
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	totals, err := s.st.OpTotals(rctx, store.OpFilter{}, from, now)
	if err != nil {
		s.log.Error("metrics strip", "err", err)
		v := stripView{Enabled: s.cfg.HistoryOn, Err: true} // not cached: the next viewer tries again
		s.stripC.shown.Store(&shownStrip{v, now})
		return v
	}
	s.stripC.v, s.stripC.at = buildStrip(totals, from, now, s.cfg.HistoryOn), now
	s.stripC.shown.Store(&shownStrip{s.stripC.v, now})
	return s.stripC.v
}

// lastStrip is the newest strip that a read gave, if it is younger than shownMaxAge; else a strip with no data.
// It never reads the database and never waits for a read: the live stream calls it every second.
func (s *Server) lastStrip() stripView {
	if x := s.stripC.shown.Load(); x != nil && s.now().Sub(x.at) < shownMaxAge {
		return x.v
	}
	return stripView{Enabled: s.cfg.HistoryOn}
}
