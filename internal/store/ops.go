package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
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
	Kernel      string    // set by OpSeriesByKernel only
	Feature, Op string    // set by OpSeriesByOp only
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
	return s.opSeries(ctx, f, from, to, step, nil)
}

// OpSeriesByKernel is OpSeries with one series for each kernel: the points come sorted by kernel and
// time, and each has its Kernel set.
func (s *Store) OpSeriesByKernel(ctx context.Context, f OpFilter, from, to time.Time, step time.Duration) ([]OpPoint, error) {
	return s.opSeries(ctx, f, from, to, step, []string{"kernel"})
}

// OpSeriesByOp is OpSeries with one series for each operation: the points come sorted by feature, op
// and time, and each has its Feature and Op set.
func (s *Store) OpSeriesByOp(ctx context.Context, f OpFilter, from, to time.Time, step time.Duration) ([]OpPoint, error) {
	return s.opSeries(ctx, f, from, to, step, []string{"feature", "op"})
}

// opSeries is OpSeries with a series for each value of the columns group (nil, kernel, or feature and op).
func (s *Store) opSeries(ctx context.Context, f OpFilter, from, to time.Time, step time.Duration, group []string) ([]OpPoint, error) {
	if step <= 0 {
		step = OpStep(to.Sub(from))
	}
	// A row covers its minute and, after a read that failed, the minutes before it (span_seconds over 60).
	// That extra time goes on the point, per kernel, so that a rate stays right; the kernel with the most
	// extra time decides.
	n, err := s.maxBuckets(ctx)
	if err != nil || n == 0 {
		return nil, err
	}
	where, args := opWhere(f, from, to, step.Seconds())
	// g is the list of group columns with a comma after it; spg is the same for the extra time, which
	// is found per kernel first.
	g, spg := "", "kernel, "
	for _, c := range group {
		g += c + ", "
		if c != "kernel" {
			spg += c + ", "
		}
	}
	using := g + "t"
	// Each part reads op_samples itself: a CTE that two parts read is materialized, and then the
	// database cannot read it in parallel.
	t := "date_bin(make_interval(secs => $1), minute, TIMESTAMPTZ 'epoch')"
	// The rows are added by minute first: the database knows how many minutes there are, so it adds
	// them in memory; it cannot guess the number of steps and would sort the rows on disk.
	tx, err := s.readNoJIT(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // a read-only transaction
	rows, err := tx.Query(ctx, `WITH m AS (
			SELECT `+g+`minute, bounds_id, sum(calls)::bigint AS calls, sum(errors_4xx)::bigint AS e4, sum(errors_5xx)::bigint AS e5,
				sum(sum_seconds) AS ss, bool_or(restarted) AS restarted, `+bucketSums(n)+` AS buckets
			FROM op_samples WHERE `+where+` GROUP BY `+g+`minute, bounds_id
		), s AS (
			SELECT `+g+t+` AS t, bounds_id, sum(calls)::bigint AS calls, sum(e4)::bigint AS e4, sum(e5)::bigint AS e5,
				sum(ss) AS ss, bool_or(restarted) AS restarted, `+bucketSums(n)+` AS buckets
			FROM m GROUP BY `+g+`t, bounds_id
		), c AS (
			SELECT `+g+`t, bounds_id, jsonb_object_agg(k, n) AS codes
			FROM (SELECT `+g+t+` AS t, bounds_id, e.key AS k, sum(e.value::bigint) AS n
				FROM op_samples, jsonb_each_text(codes) AS e WHERE `+where+` AND codes <> '{}'::jsonb GROUP BY `+g+`t, bounds_id, k) z
			GROUP BY `+g+`t, bounds_id
		), sp AS (
			SELECT `+g+`t, max(extra) AS extra FROM (
				SELECT `+spg+`t, sum(greatest(span - 60, 0)) AS extra
				FROM (SELECT `+spg+t+` AS t, minute, max(span_seconds) AS span FROM op_samples
					WHERE `+where+` AND span_seconds > 60 GROUP BY `+spg+`t, minute) m
				GROUP BY `+spg+`t) k
			GROUP BY `+g+`t
		)
		SELECT `+prefixed("s.", group)+`s.t, ob.bounds, s.calls, s.e4, s.e5, s.ss, s.restarted, s.buckets, coalesce(c.codes, '{}'::jsonb), coalesce(sp.extra, 0)
		FROM s LEFT JOIN c USING (`+using+`, bounds_id) LEFT JOIN sp USING (`+using+`) JOIN op_bounds ob ON ob.id = s.bounds_id
		ORDER BY `+prefixed("s.", group)+`s.t, s.bounds_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OpPoint
	for rows.Next() {
		var p OpPoint
		var extra float64
		keys := make([]string, len(group))
		dest := make([]any, 0, len(group)+10)
		for i := range keys {
			dest = append(dest, &keys[i])
		}
		dest = append(dest, &p.T, &p.Bounds, &p.Calls, &p.E4, &p.E5, &p.SumSeconds, &p.Restarted, &p.Buckets, &p.Codes, &extra)
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		for i, c := range group {
			switch c {
			case "kernel":
				p.Kernel = keys[i]
			case "feature":
				p.Feature = keys[i]
			case "op":
				p.Op = keys[i]
			}
		}
		p.Buckets = p.Buckets[:min(len(p.Buckets), len(p.Bounds)+1)]
		p.SpanSeconds = step.Seconds() + extra
		if n := len(out); n > 0 && out[n-1].T.Equal(p.T) && out[n-1].Kernel == p.Kernel && out[n-1].Feature == p.Feature && out[n-1].Op == p.Op { // the same step with other bounds
			out[n-1].add(p)
			continue
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// prefixed writes the columns with a table prefix and a comma after each: "s.kernel, ".
func prefixed(prefix string, cols []string) string {
	var b strings.Builder
	for _, c := range cols {
		b.WriteString(prefix + c + ", ")
	}
	return b.String()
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

// ---------- the operations of a range, one row each ----------

// OpTotal is the sum of the samples of one operation over a range, over the kernels of the filter.
type OpTotal struct {
	Feature, Op string
	Calls       int64
	E4, E5      int64
	Codes       map[string]int64 // "409 insufficient_funds" -> count
	SumSeconds  float64
	Bounds      []float64
	Buckets     []int64 // not cumulative, one more than Bounds
	Coarse      bool    // samples with different bounds were added on the bounds they share
	First, Last time.Time
	Restarted   bool // a kernel restarted between two reads in the range
}

// Name is "feature.op".
func (t OpTotal) Name() string { return t.Feature + "." + t.Op }

// OpTotals returns one row for each operation that has samples from from to to (both included), summed
// over the kernels of the filter (its Feature and Op fields count too), sorted by feature and op. The
// database adds the bucket arrays; take percentiles from the sums.
func (s *Store) OpTotals(ctx context.Context, f OpFilter, from, to time.Time) ([]OpTotal, error) {
	n, err := s.maxBuckets(ctx)
	if err != nil || n == 0 {
		return nil, err
	}
	where, args := opWhere(f, from, to)
	tx, err := s.readNoJIT(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // a read-only transaction
	rows, err := tx.Query(ctx, `WITH s AS (
			SELECT feature, op, bounds_id, sum(calls)::bigint AS calls, sum(errors_4xx)::bigint AS e4, sum(errors_5xx)::bigint AS e5,
				sum(sum_seconds) AS ss, bool_or(restarted) AS restarted, min(minute) AS first, max(minute) AS last, `+bucketSums(n)+` AS buckets
			FROM op_samples WHERE `+where+` GROUP BY feature, op, bounds_id
		), c AS (
			SELECT feature, op, bounds_id, jsonb_object_agg(k, n) AS codes
			FROM (SELECT feature, op, bounds_id, e.key AS k, sum(e.value::bigint) AS n
				FROM op_samples, jsonb_each_text(codes) AS e WHERE `+where+` AND codes <> '{}'::jsonb GROUP BY feature, op, bounds_id, e.key) z
			GROUP BY feature, op, bounds_id
		)
		SELECT s.feature, s.op, ob.bounds, s.calls, s.e4, s.e5, s.ss, s.restarted, s.first, s.last, s.buckets, coalesce(c.codes, '{}'::jsonb)
		FROM s LEFT JOIN c USING (feature, op, bounds_id) JOIN op_bounds ob ON ob.id = s.bounds_id
		ORDER BY s.feature, s.op, s.bounds_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OpTotal
	for rows.Next() {
		var t OpTotal
		if err := rows.Scan(&t.Feature, &t.Op, &t.Bounds, &t.Calls, &t.E4, &t.E5, &t.SumSeconds, &t.Restarted, &t.First, &t.Last, &t.Buckets, &t.Codes); err != nil {
			return nil, err
		}
		t.Buckets = t.Buckets[:min(len(t.Buckets), len(t.Bounds)+1)]
		if n := len(out); n > 0 && out[n-1].Feature == t.Feature && out[n-1].Op == t.Op { // the same operation with other bounds
			out[n-1].add(t)
			continue
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// add adds q, an other part of the same operation, to t.
func (t *OpTotal) add(q OpTotal) {
	t.Calls += q.Calls
	t.E4 += q.E4
	t.E5 += q.E5
	t.SumSeconds += q.SumSeconds
	t.Restarted = t.Restarted || q.Restarted
	if q.First.Before(t.First) {
		t.First = q.First
	}
	if q.Last.After(t.Last) {
		t.Last = q.Last
	}
	if len(q.Codes) > 0 && t.Codes == nil {
		t.Codes = map[string]int64{}
	}
	for k, v := range q.Codes {
		t.Codes[k] += v
	}
	var coarse bool
	t.Bounds, t.Buckets, coarse = AddBuckets(t.Bounds, t.Buckets, q.Bounds, q.Buckets)
	t.Coarse = t.Coarse || q.Coarse || coarse
}

// opWhere is the WHERE clause of a filter and a range, and its arguments after the arguments first.
// Only the fields that are set make a condition, so that the planner sees plain conditions and can use
// the indexes.
func opWhere(f OpFilter, from, to time.Time, first ...any) (string, []any) {
	args := append(first, from, to)
	where := fmt.Sprintf("minute >= $%d AND minute <= $%d", len(args)-1, len(args))
	for _, c := range []struct{ col, v string }{{"kernel", f.Kernel}, {"feature", f.Feature}, {"op", f.Op}} {
		if c.v != "" {
			args = append(args, c.v)
			where += fmt.Sprintf(" AND %s = $%d", c.col, len(args))
		}
	}
	return where, args
}

// readNoJIT begins a read-only transaction with no JIT compilation. The database cannot guess how
// many codes jsonb_each_text gives, so it guesses many rows, and then it compiles the query for 0.2 to
// 0.5 s, which is longer than the query takes. The caller rolls the transaction back.
func (s *Store) readNoJIT(ctx context.Context) (pgx.Tx, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `SET LOCAL jit = off`); err != nil {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		return nil, err
	}
	return tx, nil
}

// maxBuckets is the most buckets that a row can have: one more than the longest set of bounds.
func (s *Store) maxBuckets(ctx context.Context) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT coalesce(max(cardinality(bounds)) + 1, 0) FROM op_bounds`).Scan(&n)
	return n, err
}

// bucketSums is the SQL that adds the bucket arrays of a group, slot by slot, for rows of at most n
// buckets. It reads each slot by its index, which is much faster than unnest and GROUP BY. A row with
// fewer buckets adds nothing to the slots it does not have; the caller cuts the array to its bounds.
func bucketSums(n int) string {
	var b strings.Builder
	b.WriteString("ARRAY[")
	for i := 1; i <= n; i++ {
		if i > 1 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "coalesce(sum(buckets[%d]), 0)", i)
	}
	b.WriteString("]::bigint[]")
	return b.String()
}

// LatestOpMinute is the newest minute with an operation sample of a kernel ("" = all), or the zero time.
func (s *Store) LatestOpMinute(ctx context.Context, kernel string) (time.Time, error) {
	var t *time.Time
	var err error
	if kernel == "" {
		err = s.pool.QueryRow(ctx, `SELECT max(minute) FROM op_samples`).Scan(&t)
	} else {
		err = s.pool.QueryRow(ctx, `SELECT max(minute) FROM op_samples WHERE kernel = $1`, kernel).Scan(&t)
	}
	if err != nil || t == nil {
		return time.Time{}, err
	}
	return *t, nil
}
