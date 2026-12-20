package web

import (
	"context"
	"fmt"
	"html/template"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gopcorn/dashboard/internal/store"
)

// ---------- the metrics strip of the fleet page: the last hour of the whole fleet ----------

// stripTTL is how long the server keeps a strip: the fragment asks every 60 seconds for each viewer, and
// all viewers share one read of the database in 30 seconds.
const stripTTL = 30 * time.Second

// stripOp is an operation that the strip names, with a link to its charts.
type stripOp struct {
	Label, Href, Value string
}

// stripView is what the strip shows.
type stripView struct {
	Enabled bool // history is on
	HasData bool
	Err     bool // the database did not answer; not cached
	Calls   int64
	Rate    float64
	ErrRate float64
	High    bool
	P95     pctView
	Slowest string
	SlowOp  *stripOp  // the slowest operation by p95, of those with at least highErrorMinCalls calls
	ErrOp   *stripOp  // the operation with the most server errors; nil when there are none
	Spark   []float64 // calls a second in each minute, from the first minute with data to the newest
	SparkOK []bool    // SparkOK[i]: minute i has a row; a minute with none is a gap, not a zero
	Covered string
}

// stripCache keeps the newest strip.
type stripCache struct {
	mu sync.Mutex
	at time.Time
	v  stripView
}

// metricsHref is the metrics page of all kernels in the last hour, for one operation ("" = all).
func metricsHref(op string) string {
	v := url.Values{"kernel": {allKernels}, "range": {"1h"}}
	if op != "" {
		v.Set("op", op)
	}
	return "/metrics?" + v.Encode()
}

// buildStrip makes the strip from the operations of the last hour and the points of each minute.
func buildStrip(totals []store.OpTotal, pts []store.OpPoint, from, now time.Time, enabled bool) stripView {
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
	v.Slowest, _ = slowestBucket(sum.Buckets, sum.Bounds)
	var rows []metricsRow
	for _, t := range totals {
		if t.Calls >= highErrorMinCalls {
			rows = append(rows, metricsRowOf(t, span))
		}
	}
	if len(rows) > 0 {
		sortOps(rows, "p95", "desc")
		if r := rows[0]; r.P95.OK {
			v.SlowOp = &stripOp{Label: r.Label, Href: metricsHref(r.Name), Value: "p95 " + r.P95.Text}
		}
	}
	var most *store.OpTotal
	for i := range totals {
		t := &totals[i]
		if t.E5 > 0 && (most == nil || t.E5 > most.E5 || t.E5 == most.E5 && t.Name() < most.Name()) {
			most = t
		}
	}
	if most != nil {
		v.ErrOp = &stripOp{Label: opLabel(most.Feature, most.Op), Href: metricsHref(most.Name()), Value: plural(int(most.E5), "server error", "server errors")}
	}
	// Calls a second in each minute, from the first minute with data to the newest. A minute with no
	// row (the dashboard did not read the kernels then) is a gap in the line, not 0 calls.
	if len(pts) > 0 {
		first, last := pts[0].T, pts[len(pts)-1].T
		n := int(last.Sub(first)/time.Minute) + 1
		v.Spark, v.SparkOK = make([]float64, n), make([]bool, n)
		for _, p := range pts {
			if i := int(p.T.Sub(first) / time.Minute); i >= 0 && i < n {
				v.Spark[i], v.SparkOK[i] = p.Rate(), true
			}
		}
	}
	return v
}

// stripSpark draws the calls of the strip like spark, but a minute with no row breaks the line.
func stripSpark(vals []float64, ok []bool, label string) template.HTML {
	const w, h = 220, 40
	esc := template.HTMLEscapeString
	if len(vals) < 2 {
		return template.HTML(`<svg class="spark" width="220" height="40" role="img" aria-label="` + esc(label) + `: not enough minutes yet"></svg>`)
	}
	hi := 0.0
	for i, v := range vals {
		if ok[i] {
			hi = math.Max(hi, v)
		}
	}
	if hi == 0 {
		hi = 1
	}
	var b, line strings.Builder
	fmt.Fprintf(&b, `<svg class="spark" width="%d" height="%d" viewBox="0 0 %d %d" role="img" aria-label="%s, highest %s">`, w, h, w, h, esc(label), fmtRate(hi))
	flush := func() {
		if pts := strings.TrimSpace(line.String()); strings.Contains(pts, " ") {
			fmt.Fprintf(&b, `<polyline fill="none" stroke="currentColor" stroke-width="1.5" points="%s"/>`, pts)
		}
		line.Reset()
	}
	for i, v := range vals {
		if !ok[i] {
			flush()
			continue
		}
		fmt.Fprintf(&line, "%.1f,%.1f ", float64(i)/float64(len(vals)-1)*(w-2)+1, (h-3)-v/hi*(h-6))
	}
	flush()
	b.WriteString(`</svg>`)
	return template.HTML(b.String())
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
	var pts []store.OpPoint
	if err == nil {
		pts, err = s.st.OpSeries(rctx, store.OpFilter{}, from, now, time.Minute)
	}
	if err != nil {
		s.log.Error("metrics strip", "err", err)
		return stripView{Enabled: s.cfg.HistoryOn, Err: true} // not cached: the next viewer tries again
	}
	s.stripC.v, s.stripC.at = buildStrip(totals, pts, from, now, s.cfg.HistoryOn), now
	return s.stripC.v
}

// stripFragment gives the inside of the metrics card of the fleet page. Like the changes fragment, it
// sends someone who must change the password to that page, and does not let htmx swap in a redirect.
func (s *Server) stripFragment(c *Ctx) {
	if c.User.MustChange {
		c.W.Header().Set("HX-Redirect", "/account/password")
		c.W.WriteHeader(http.StatusNoContent)
		return
	}
	c.Fragment("fleet", "metrics_strip", map[string]any{"S": s.strip(c.R.Context()), "OpenHref": metricsHref("")})
}
