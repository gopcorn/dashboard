package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// ---------- latency and errors of each operation, one row a minute ----------

// OpSample is what one operation of one kernel did in one minute: the growth of the kernel's running
// totals between two reads of /metrics.
type OpSample struct {
	Kernel, Feature, Op string
	Minute              time.Time
	SpanSeconds         float64 // the time between the two reads: 60 normally, more after a read that failed
	Calls, E4, E5       int64
	Codes               map[string]int64 // "409 insufficient_funds" -> count
	SumSeconds          float64
	Bounds              []float64 // the upper bounds of the buckets, in seconds, ascending
	Buckets             []int64   // calls per bucket, not cumulative: one more than Bounds, the last is +Inf
	Restarted           bool      // the kernel restarted between the two reads
}

// AddOpSamples stores samples; one that exists already is replaced.
func (s *Store) AddOpSamples(ctx context.Context, in []OpSample) error {
	if len(in) == 0 {
		return nil
	}
	ids := map[string]int16{}
	b := &pgx.Batch{}
	for _, x := range in {
		if len(x.Buckets) != len(x.Bounds)+1 {
			return fmt.Errorf("%s %s.%s: %d buckets for %d bounds", x.Kernel, x.Feature, x.Op, len(x.Buckets), len(x.Bounds))
		}
		key := fmt.Sprint(x.Bounds)
		id, ok := ids[key]
		if !ok {
			var err error
			if id, err = s.boundsID(ctx, x.Bounds); err != nil {
				return err
			}
			ids[key] = id
		}
		codes := x.Codes
		if codes == nil {
			codes = map[string]int64{}
		}
		b.Queue(`INSERT INTO op_samples (kernel, feature, op, minute, span_seconds, calls, errors_4xx, errors_5xx, codes, sum_seconds, bounds_id, buckets, restarted)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
			ON CONFLICT (kernel, feature, op, minute) DO UPDATE SET span_seconds=$5, calls=$6, errors_4xx=$7, errors_5xx=$8, codes=$9,
			sum_seconds=$10, bounds_id=$11, buckets=$12, restarted=$13`,
			x.Kernel, x.Feature, x.Op, x.Minute, x.SpanSeconds, x.Calls, x.E4, x.E5, codes, x.SumSeconds, id, x.Buckets, x.Restarted)
	}
	br := s.pool.SendBatch(ctx, b)
	defer br.Close()
	for range in {
		if _, err := br.Exec(); err != nil {
			return err
		}
	}
	return nil
}

// boundsID returns the id of a set of bounds, and stores the set the first time. It looks before it
// inserts, so the id sequence does not grow at each call.
func (s *Store) boundsID(ctx context.Context, bounds []float64) (int16, error) {
	if bounds == nil {
		bounds = []float64{}
	}
	var id int16
	err := s.pool.QueryRow(ctx, `SELECT id FROM op_bounds WHERE bounds = $1`, bounds).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = s.pool.QueryRow(ctx, `INSERT INTO op_bounds (bounds) VALUES ($1) ON CONFLICT (bounds) DO NOTHING RETURNING id`, bounds).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) { // another dashboard stored it at the same moment
			err = s.pool.QueryRow(ctx, `SELECT id FROM op_bounds WHERE bounds = $1`, bounds).Scan(&id)
		}
	}
	return id, err
}

// OpFilter selects operation samples. An empty field matches all.
type OpFilter struct{ Kernel, Feature, Op string }

// OpPoint is the sum of the operation samples in one step, over the kernels and operations of the filter.
type OpPoint struct {
	T           time.Time // the start of the step
	SpanSeconds float64   // the time that the point covers: the step, plus the extra time of reads that failed
	Calls       int64
	E4, E5      int64
	Codes       map[string]int64
	SumSeconds  float64
	Bounds      []float64
	Buckets     []int64 // not cumulative, one more than Bounds
	Coarse      bool    // samples with different bounds were added on the bounds they share
	Restarted   bool    // a kernel restarted in the step
}

// Rate is the calls a second of the point.
func (p OpPoint) Rate() float64 {
	if p.SpanSeconds <= 0 {
		return 0
	}
	return float64(p.Calls) / p.SpanSeconds
}

// Mean is the mean time of a call, in seconds.
func (p OpPoint) Mean() float64 {
	if p.Calls == 0 {
		return 0
	}
	return p.SumSeconds / float64(p.Calls)
}

// OpStep is the step for a range: 1 minute up to 6 hours, 5 minutes up to 24 hours, then 15 minutes.
func OpStep(d time.Duration) time.Duration {
	switch {
	case d <= 6*time.Hour:
		return time.Minute
	case d <= 24*time.Hour:
		return 5 * time.Minute
	}
	return 15 * time.Minute
}

// OpSeries returns the operation samples from from to to (both included), summed in steps of step
// (0 = OpStep of the range) over the kernels, features and operations of the filter. Steps with no calls
// have no point. The database adds the bucket arrays; take percentiles from the sums, never average them.
func (s *Store) OpSeries(ctx context.Context, f OpFilter, from, to time.Time, step time.Duration) ([]OpPoint, error) {
	if step <= 0 {
		step = OpStep(to.Sub(from))
	}
	// A row covers its minute and, after a read that failed, the minutes before it (span_seconds over 60).
	// That extra time goes on the point, per kernel, so that a rate stays right; the kernel with the most
	// extra time decides.
	rows, err := s.pool.Query(ctx, `WITH r AS (
			SELECT date_bin(make_interval(secs => $1), minute, TIMESTAMPTZ 'epoch') AS t, kernel, minute, span_seconds,
				calls, errors_4xx, errors_5xx, codes, sum_seconds, bounds_id, buckets, restarted
			FROM op_samples
			WHERE minute >= $2 AND minute <= $3 AND ($4 = '' OR kernel = $4) AND ($5 = '' OR feature = $5) AND ($6 = '' OR op = $6)
		), s AS (
			SELECT t, bounds_id, sum(calls)::bigint AS calls, sum(errors_4xx)::bigint AS e4, sum(errors_5xx)::bigint AS e5,
				sum(sum_seconds) AS ss, bool_or(restarted) AS restarted
			FROM r GROUP BY t, bounds_id
		), b AS (
			SELECT t, bounds_id, array_agg(n ORDER BY i) AS buckets
			FROM (SELECT t, bounds_id, u.i, sum(u.x)::bigint AS n FROM r, unnest(r.buckets) WITH ORDINALITY AS u(x, i) GROUP BY t, bounds_id, u.i) z
			GROUP BY t, bounds_id
		), c AS (
			SELECT t, bounds_id, jsonb_object_agg(k, n) AS codes
			FROM (SELECT t, bounds_id, e.key AS k, sum(e.value::bigint) AS n FROM r, jsonb_each_text(r.codes) AS e GROUP BY t, bounds_id, e.key) z
			GROUP BY t, bounds_id
		), sp AS (
			SELECT t, max(extra) AS extra FROM (
				SELECT t, kernel, sum(greatest(span - 60, 0)) AS extra
				FROM (SELECT t, kernel, minute, max(span_seconds) AS span FROM r GROUP BY t, kernel, minute) m
				GROUP BY t, kernel) k
			GROUP BY t
		)
		SELECT s.t, ob.bounds, s.calls, s.e4, s.e5, s.ss, s.restarted, b.buckets, coalesce(c.codes, '{}'::jsonb), sp.extra
		FROM s JOIN b USING (t, bounds_id) LEFT JOIN c USING (t, bounds_id) JOIN sp USING (t) JOIN op_bounds ob ON ob.id = s.bounds_id
		ORDER BY s.t, s.bounds_id`,
		step.Seconds(), from, to, f.Kernel, f.Feature, f.Op)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OpPoint
	for rows.Next() {
		var p OpPoint
		var extra float64
		if err := rows.Scan(&p.T, &p.Bounds, &p.Calls, &p.E4, &p.E5, &p.SumSeconds, &p.Restarted, &p.Buckets, &p.Codes, &extra); err != nil {
			return nil, err
		}
		p.SpanSeconds = step.Seconds() + extra
		if n := len(out); n > 0 && out[n-1].T.Equal(p.T) { // the same step with other bounds
			out[n-1].add(p)
			continue
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SumPoints adds points into one, for a total over a range. The span is the sum of the spans.
func SumPoints(ps []OpPoint) OpPoint {
	var t OpPoint
	for i, p := range ps {
		if i == 0 {
			t.T = p.T
		}
		span := t.SpanSeconds + p.SpanSeconds
		t.add(p)
		t.SpanSeconds = span
	}
	return t
}

// add adds q to p. Both cover the same time, so the span is the larger one.
func (p *OpPoint) add(q OpPoint) {
	p.Calls += q.Calls
	p.E4 += q.E4
	p.E5 += q.E5
	p.SumSeconds += q.SumSeconds
	p.Restarted = p.Restarted || q.Restarted
	p.SpanSeconds = max(p.SpanSeconds, q.SpanSeconds)
	if len(q.Codes) > 0 && p.Codes == nil {
		p.Codes = map[string]int64{}
	}
	for k, v := range q.Codes {
		p.Codes[k] += v
	}
	var coarse bool
	p.Bounds, p.Buckets, coarse = AddBuckets(p.Bounds, p.Buckets, q.Bounds, q.Buckets)
	p.Coarse = p.Coarse || q.Coarse || coarse
}

// AddBuckets adds two histograms (not cumulative buckets, one more than the bounds). With the same bounds
// it adds bucket by bucket. With other bounds it adds them on the bounds that both have, which is exact
// there but coarser, and reports coarse. An empty histogram (no buckets) adds nothing.
func AddBuckets(aBounds []float64, a []int64, bBounds []float64, b []int64) ([]float64, []int64, bool) {
	switch {
	case len(b) == 0:
		return aBounds, a, false
	case len(a) == 0:
		return slices.Clone(bBounds), slices.Clone(b), false
	case slices.Equal(aBounds, bBounds) && len(a) == len(b):
		out := slices.Clone(a)
		for i := range b {
			out[i] += b[i]
		}
		return slices.Clone(aBounds), out, false
	}
	var shared []float64
	for _, x := range aBounds {
		if slices.Contains(bBounds, x) {
			shared = append(shared, x)
		}
	}
	ra, rb := rebucket(aBounds, a, shared), rebucket(bBounds, b, shared)
	for i := range rb {
		ra[i] += rb[i]
	}
	return shared, ra, true
}

// rebucket moves a histogram onto bounds that are a subset of its own.
func rebucket(bounds []float64, buckets []int64, onto []float64) []int64 {
	out := make([]int64, len(onto)+1)
	j := 0
	for i, n := range buckets {
		// the calls of bucket i are all at most bounds[i] (or above every bound for the last bucket)
		for j < len(onto) && (i >= len(bounds) || bounds[i] > onto[j]) {
			j++
		}
		out[j] += n
	}
	return out
}

// Percentile returns the q quantile (0 to 1) of a histogram, in seconds: buckets are not cumulative,
// one more than bounds, and the last bucket is +Inf. Inside a bucket the value is found by linear
// interpolation between its lower and its upper bound (the first bucket starts at 0). When the quantile
// falls in the +Inf bucket there is no upper bound to interpolate to: the result is the last finite
// bound and over is true, which means "more than this". ok is false when there are no calls or the
// sizes do not match.
func Percentile(buckets []int64, bounds []float64, q float64) (v float64, over, ok bool) {
	if len(buckets) != len(bounds)+1 {
		return 0, false, false
	}
	var total int64
	for _, n := range buckets {
		total += n
	}
	if total <= 0 {
		return 0, false, false
	}
	q = min(max(q, 0), 1)
	rank := q * float64(total)
	var cum int64
	for i, n := range buckets {
		if n <= 0 {
			continue
		}
		if float64(cum+n) >= rank {
			if i == len(bounds) {
				if len(bounds) == 0 {
					return 0, true, true
				}
				return bounds[len(bounds)-1], true, true
			}
			lower := 0.0
			if i > 0 {
				lower = bounds[i-1]
			}
			return lower + (bounds[i]-lower)*(rank-float64(cum))/float64(n), false, true
		}
		cum += n
	}
	return 0, false, false // not reached: the last bucket with calls always holds the rank
}

// ---------- the state of each kernel, one row a minute ----------

// KernelSample is one minute of one kernel, from the live stream.
type KernelSample struct {
	Kernel        string
	Minute        time.Time
	AlertsFiring  int
	DroppedEvents int64 // stream events that the kernel dropped for this dashboard in the minute
	UptimeSeconds float64
	Restarts      int // restarts that the dashboard saw in the minute
}

// AddKernelSamples stores samples; one that exists already is replaced.
func (s *Store) AddKernelSamples(ctx context.Context, in []KernelSample) error {
	if len(in) == 0 {
		return nil
	}
	b := &pgx.Batch{}
	for _, x := range in {
		b.Queue(`INSERT INTO kernel_samples (kernel, minute, alerts_firing, dropped_events, uptime_seconds, restarts) VALUES ($1,$2,$3,$4,$5,$6)
			ON CONFLICT (kernel, minute) DO UPDATE SET alerts_firing=$3, dropped_events=$4, uptime_seconds=$5, restarts=$6`,
			x.Kernel, x.Minute, x.AlertsFiring, x.DroppedEvents, x.UptimeSeconds, x.Restarts)
	}
	br := s.pool.SendBatch(ctx, b)
	defer br.Close()
	for range in {
		if _, err := br.Exec(); err != nil {
			return err
		}
	}
	return nil
}

// KernelSamples returns the samples of a kernel ("" = all) from from to to, both included, by kernel and minute.
func (s *Store) KernelSamples(ctx context.Context, kernel string, from, to time.Time) ([]KernelSample, error) {
	rows, err := s.pool.Query(ctx, `SELECT kernel, minute, alerts_firing, dropped_events, uptime_seconds, restarts FROM kernel_samples
		WHERE minute >= $1 AND minute <= $2 AND ($3 = '' OR kernel = $3) ORDER BY kernel, minute`, from, to, kernel)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []KernelSample
	for rows.Next() {
		var x KernelSample
		if err := rows.Scan(&x.Kernel, &x.Minute, &x.AlertsFiring, &x.DroppedEvents, &x.UptimeSeconds, &x.Restarts); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}
