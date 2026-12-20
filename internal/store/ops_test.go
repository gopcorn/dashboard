package store

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"
)

var kernelBounds = []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

func TestPercentile(t *testing.T) {
	bounds := []float64{0.1, 0.2, 0.5}
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-9 }
	for _, tc := range []struct {
		name     string
		buckets  []int64
		bounds   []float64
		q        float64
		want     float64
		over, ok bool
	}{
		{"half in the first bucket", []int64{10, 0, 0, 0}, bounds, 0.5, 0.05, false, true},
		{"all of the first bucket", []int64{10, 0, 0, 0}, bounds, 1, 0.1, false, true},
		{"interpolate in the second bucket", []int64{10, 10, 0, 0}, bounds, 0.75, 0.15, false, true},
		{"skip empty buckets", []int64{0, 0, 4, 0}, bounds, 0.5, 0.35, false, true},
		{"the rank on a bucket edge", []int64{5, 5, 0, 0}, bounds, 0.5, 0.1, false, true},
		{"q 0 is the low edge of the first bucket with calls", []int64{0, 3, 0, 0}, bounds, 0, 0.1, false, true},
		{"in the +Inf bucket", []int64{90, 0, 0, 10}, bounds, 0.95, 0.5, true, true},
		{"p90 just below the +Inf bucket", []int64{90, 0, 0, 10}, bounds, 0.9, 0.1, false, true},
		{"only a +Inf bucket", []int64{7}, nil, 0.5, 0, true, true},
		{"no calls", []int64{0, 0, 0, 0}, bounds, 0.5, 0, false, false},
		{"no buckets", nil, nil, 0.5, 0, false, false},
		{"sizes that do not match", []int64{1, 2}, bounds, 0.5, 0, false, false},
		{"q above 1 is 1", []int64{10, 0, 0, 0}, bounds, 2, 0.1, false, true},
	} {
		v, over, ok := Percentile(tc.buckets, tc.bounds, tc.q)
		if !near(v, tc.want) || over != tc.over || ok != tc.ok {
			t.Errorf("%s: got %v over=%v ok=%v, want %v over=%v ok=%v", tc.name, v, over, ok, tc.want, tc.over, tc.ok)
		}
	}

	// The kernel's p95 (the upper bound of the bucket that holds 95 %) and ours are in the same bucket.
	// shop.buy of testdata in internal/prom: p95 0.1 by the kernel.
	buy := []int64{0, 0, 0, 76, 311, 45, 0, 0, 0, 0, 0, 0, 0}
	v, over, ok := Percentile(buy, kernelBounds, 0.95)
	if !ok || over || v <= 0.05 || v > 0.1 {
		t.Errorf("shop.buy p95 = %v over=%v ok=%v, want in (0.05, 0.1]", v, over, ok)
	}
}

func TestAddBuckets(t *testing.T) {
	// The same bounds: bucket by bucket.
	b, n, coarse := AddBuckets([]float64{1, 2}, []int64{1, 2, 3}, []float64{1, 2}, []int64{10, 20, 30})
	if fmt.Sprint(b, n, coarse) != "[1 2] [11 22 33] false" {
		t.Errorf("same bounds: %v %v %v", b, n, coarse)
	}
	// Empty on either side.
	if b, n, coarse := AddBuckets(nil, nil, []float64{1}, []int64{4, 5}); fmt.Sprint(b, n, coarse) != "[1] [4 5] false" {
		t.Errorf("empty first: %v %v %v", b, n, coarse)
	}
	if b, n, _ := AddBuckets([]float64{1}, []int64{4, 5}, nil, nil); fmt.Sprint(b, n) != "[1] [4 5]" {
		t.Errorf("empty second: %v %v", b, n)
	}
	// Other bounds: added on the bounds that both have (1 and 5), so 0.5 and 2 are folded into the next shared bound.
	b, n, coarse = AddBuckets([]float64{0.5, 1, 5}, []int64{1, 2, 3, 4}, []float64{1, 2, 5}, []int64{10, 20, 30, 40})
	if fmt.Sprint(b, n, coarse) != "[1 5] [13 53 44] true" {
		t.Errorf("other bounds: %v %v %v", b, n, coarse)
	}
}

func TestBucketSums(t *testing.T) {
	if got := bucketSums(2); got != "ARRAY[coalesce(sum(buckets[1]), 0), coalesce(sum(buckets[2]), 0)]::bigint[]" {
		t.Errorf("bucketSums(2) = %s", got)
	}
	where, args := opWhere(OpFilter{Kernel: "a", Op: "buy"}, time.Unix(0, 0), time.Unix(60, 0), 300.0)
	if where != "minute >= $2 AND minute <= $3 AND kernel = $4 AND op = $5" || len(args) != 5 {
		t.Errorf("opWhere = %s %v", where, args)
	}
}

func TestOpStep(t *testing.T) {
	for _, tc := range []struct {
		d, want time.Duration
	}{{15 * time.Minute, time.Minute}, {6 * time.Hour, time.Minute}, {7 * time.Hour, 5 * time.Minute}, {24 * time.Hour, 5 * time.Minute}, {7 * 24 * time.Hour, 15 * time.Minute}} {
		if got := OpStep(tc.d); got != tc.want {
			t.Errorf("OpStep(%v) = %v, want %v", tc.d, got, tc.want)
		}
	}
}

// buckets puts n calls in bucket i of the kernel bounds.
func buckets(pairs ...int64) []int64 {
	out := make([]int64, len(kernelBounds)+1)
	for i := 0; i+1 < len(pairs); i += 2 {
		out[pairs[i]] += pairs[i+1]
	}
	return out
}

func TestOpSamplesStoreAndQuery(t *testing.T) {
	s, ctx := testStore(t), context.Background()
	base := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour) // on a step edge for 1, 5 and 15 minutes
	var in []OpSample
	for i := 0; i < 10; i++ {
		m := base.Add(time.Duration(i) * time.Minute)
		in = append(in,
			OpSample{Kernel: "a", Feature: "shop", Op: "buy", Minute: m, SpanSeconds: 60, Calls: 10, E4: 2, E5: 1,
				Codes: map[string]int64{"409 insufficient_funds": 2, "503 ledger_unavailable": 1}, SumSeconds: 0.4,
				Bounds: kernelBounds, Buckets: buckets(3, 4, 4, 6)},
			OpSample{Kernel: "b", Feature: "shop", Op: "buy", Minute: m, SpanSeconds: 60, Calls: 5, E5: 1,
				Codes: map[string]int64{"503 ledger_unavailable": 1}, SumSeconds: 0.5,
				Bounds: kernelBounds, Buckets: buckets(5, 5)},
			OpSample{Kernel: "a", Feature: "shop", Op: "browse", Minute: m, SpanSeconds: 60, Calls: 100, SumSeconds: 0.1,
				Bounds: kernelBounds, Buckets: buckets(0, 100)},
		)
	}
	if err := s.AddOpSamples(ctx, in); err != nil {
		t.Fatal(err)
	}
	// Writing a row again replaces it, and the bounds are stored once: the id sequence does not move.
	seq := func() (n, last int) {
		if err := s.pool.QueryRow(ctx, `SELECT count(*), (SELECT last_value FROM op_bounds_id_seq) FROM op_bounds`).Scan(&n, &last); err != nil {
			t.Fatal(err)
		}
		return
	}
	_, before := seq()
	if err := s.AddOpSamples(ctx, in[:3]); err != nil {
		t.Fatal(err)
	}
	if n, after := seq(); n != 1 || after != before {
		t.Fatalf("bounds rows = %d, sequence %d then %d", n, before, after)
	}
	if err := s.AddOpSamples(ctx, []OpSample{{Kernel: "a", Feature: "x", Op: "y", Minute: base, Bounds: kernelBounds, Buckets: []int64{1}}}); err == nil {
		t.Error("buckets that do not match the bounds were stored")
	}

	from, to := base, base.Add(9*time.Minute)
	pts, err := s.OpSeries(ctx, OpFilter{Feature: "shop", Op: "buy"}, from, to, time.Minute)
	if err != nil || len(pts) != 10 {
		t.Fatalf("minute points = %d %v", len(pts), err)
	}
	p := pts[0]
	if !p.T.Equal(base) || p.Calls != 15 || p.E4 != 2 || p.E5 != 2 || math.Abs(p.SumSeconds-0.9) > 1e-9 || p.SpanSeconds != 60 || p.Coarse || p.Restarted {
		t.Errorf("first point = %+v", p)
	}
	if fmt.Sprint(p.Codes) != "map[409 insufficient_funds:2 503 ledger_unavailable:2]" || fmt.Sprint(p.Buckets) != fmt.Sprint(buckets(3, 4, 4, 6, 5, 5)) {
		t.Errorf("codes %v buckets %v", p.Codes, p.Buckets)
	}
	if p.Rate() != 0.25 || math.Abs(p.Mean()-0.06) > 1e-9 {
		t.Errorf("rate %v mean %v", p.Rate(), p.Mean())
	}

	// One kernel, five minute steps: two points of five minutes each.
	pts, err = s.OpSeries(ctx, OpFilter{Kernel: "a", Feature: "shop", Op: "buy"}, from, to, 5*time.Minute)
	if err != nil || len(pts) != 2 || pts[0].Calls != 50 || pts[0].SpanSeconds != 300 || fmt.Sprint(pts[0].Buckets) != fmt.Sprint(buckets(3, 20, 4, 30)) {
		t.Fatalf("5 minute points = %+v %v", pts, err)
	}
	// The whole range: sum the buckets, then take the percentile. Kernel a has 40 % of its calls in
	// (0.01, 0.025] and 60 % in (0.025, 0.05], so p50 interpolates to a sixth into the second bucket.
	total := SumPoints(pts)
	if total.Calls != 100 || total.SpanSeconds != 600 {
		t.Errorf("total = %+v", total)
	}
	if v, over, ok := Percentile(total.Buckets, total.Bounds, 0.5); !ok || over || math.Abs(v-(0.025+0.025/6)) > 1e-9 {
		t.Errorf("p50 = %v %v %v", v, over, ok)
	}
	// Step 0 takes the step of the range; every operation of every kernel.
	pts, _ = s.OpSeries(ctx, OpFilter{}, from, to, 0)
	if len(pts) != 10 || pts[0].Calls != 115 {
		t.Errorf("all operations: %d points, first %+v", len(pts), pts[0])
	}
	if pts, _ := s.OpSeries(ctx, OpFilter{Kernel: "c"}, from, to, 0); len(pts) != 0 {
		t.Errorf("a kernel with no samples has points: %v", pts)
	}

	// A read that failed: the next row covers two minutes, so its point covers 120 seconds and the rate stays right.
	// A kernel with other bounds is added on the shared bounds.
	late := base.Add(20 * time.Minute)
	if err := s.AddOpSamples(ctx, []OpSample{
		{Kernel: "a", Feature: "shop", Op: "buy", Minute: late, SpanSeconds: 120, Calls: 240, SumSeconds: 1, Bounds: kernelBounds, Buckets: buckets(1, 240), Restarted: true},
		{Kernel: "c", Feature: "shop", Op: "buy", Minute: late, SpanSeconds: 60, Calls: 6, SumSeconds: 1, Bounds: []float64{0.005, 1}, Buckets: []int64{3, 2, 1}},
	}); err != nil {
		t.Fatal(err)
	}
	pts, err = s.OpSeries(ctx, OpFilter{Op: "buy"}, late, late, time.Minute)
	if err != nil || len(pts) != 1 {
		t.Fatalf("late points = %+v %v", pts, err)
	}
	if p := pts[0]; p.Calls != 246 || p.SpanSeconds != 120 || !p.Restarted || !p.Coarse || fmt.Sprint(p.Bounds, p.Buckets) != "[0.005 1] [243 2 1]" {
		t.Errorf("late point = %+v", p)
	}
	if p := pts[0]; math.Abs(p.Rate()-246.0/120) > 1e-9 {
		t.Errorf("late rate = %v", p.Rate())
	}

	// One row for each operation over the whole range, summed over the kernels; the database adds the buckets.
	tots, err := s.OpTotals(ctx, OpFilter{}, from, late)
	if err != nil || len(tots) != 2 {
		t.Fatalf("totals = %+v %v", tots, err)
	}
	browse, buy := tots[0], tots[1]
	if browse.Name() != "shop.browse" || browse.Calls != 1000 || browse.Coarse || fmt.Sprint(browse.Buckets) != fmt.Sprint(buckets(0, 1000)) || !browse.First.Equal(base) || !browse.Last.Equal(to) {
		t.Errorf("browse = %+v", browse)
	}
	if buy.Name() != "shop.buy" || buy.Calls != 396 || buy.E4 != 20 || buy.E5 != 20 || !buy.Coarse || !buy.Restarted || !buy.Last.Equal(late) ||
		fmt.Sprint(buy.Codes) != "map[409 insufficient_funds:20 503 ledger_unavailable:20]" || fmt.Sprint(buy.Bounds) != "[0.005 1]" {
		t.Errorf("buy = %+v", buy)
	}
	{
		n := int64(0)
		for _, x := range buy.Buckets {
			n += x
		}
		if n != buy.Calls || len(buy.Buckets) != 3 {
			t.Errorf("buy buckets %v for %d calls", buy.Buckets, buy.Calls)
		}
	}
	// One kernel, one operation: the same bounds, so nothing is coarse; the array is cut to its bounds.
	tots, err = s.OpTotals(ctx, OpFilter{Kernel: "a", Op: "buy"}, from, late)
	if err != nil || len(tots) != 1 || tots[0].Calls != 340 || tots[0].Coarse || len(tots[0].Buckets) != len(kernelBounds)+1 || math.Abs(tots[0].SumSeconds-5) > 1e-9 {
		t.Errorf("kernel a buy = %+v %v", tots, err)
	}
	if tots, err := s.OpTotals(ctx, OpFilter{Kernel: "nobody"}, from, late); err != nil || len(tots) != 0 {
		t.Errorf("a kernel with no samples = %+v %v", tots, err)
	}
	for k, want := range map[string]time.Time{"": late, "b": to, "nobody": {}} {
		if got, err := s.LatestOpMinute(ctx, k); err != nil || !got.Equal(want) {
			t.Errorf("LatestOpMinute(%q) = %v %v, want %v", k, got, err, want)
		}
	}

	// One series for each kernel: sorted by kernel and time; the late minute adds a's failed read (60 s
	// extra) to a only, and c's other bounds stay c's own (not coarse).
	byK, err := s.OpSeriesByKernel(ctx, OpFilter{Op: "buy"}, from, late, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, p := range byK {
		keys = append(keys, fmt.Sprintf("%s@%d:%d/%.0f", p.Kernel, int(p.T.Sub(base)/time.Minute), p.Calls, p.SpanSeconds))
	}
	if got := fmt.Sprint(keys); got != "[a@0:10/60 a@1:10/60 a@2:10/60 a@3:10/60 a@4:10/60 a@5:10/60 a@6:10/60 a@7:10/60 a@8:10/60 a@9:10/60 a@20:240/120 "+
		"b@0:5/60 b@1:5/60 b@2:5/60 b@3:5/60 b@4:5/60 b@5:5/60 b@6:5/60 b@7:5/60 b@8:5/60 b@9:5/60 c@20:6/60]" {
		t.Errorf("series by kernel = %s", got)
	}
	if c := byK[len(byK)-1]; c.Coarse || fmt.Sprint(c.Bounds, c.Buckets) != "[0.005 1] [3 2 1]" || c.Feature != "" {
		t.Errorf("kernel c = %+v", c)
	}
	// One series for each operation, in five minute steps; codes stay with their operation.
	byOp, err := s.OpSeriesByOp(ctx, OpFilter{Kernel: "a"}, from, to, 5*time.Minute)
	if err != nil || len(byOp) != 4 {
		t.Fatalf("series by op = %+v %v", byOp, err)
	}
	if p := byOp[0]; p.Feature != "shop" || p.Op != "browse" || p.Calls != 500 || len(p.Codes) != 0 || p.Kernel != "" {
		t.Errorf("browse = %+v", p)
	}
	if p := byOp[2]; p.Op != "buy" || p.Calls != 50 || fmt.Sprint(p.Codes) != "map[409 insufficient_funds:10 503 ledger_unavailable:5]" {
		t.Errorf("buy = %+v", p)
	}

	// Retention: rows older than the days are deleted, newer rows stay.
	if err := s.Prune(ctx, base.Add(24*time.Hour+5*time.Minute), 1); err != nil {
		t.Fatal(err)
	}
	var left int
	_ = s.pool.QueryRow(ctx, `SELECT count(*) FROM op_samples`).Scan(&left)
	if left != 3*5+2 { // minutes 5 to 9 of the three operations, and the two late rows
		t.Errorf("rows after prune = %d", left)
	}
}

func TestKernelSamples(t *testing.T) {
	s, ctx := testStore(t), context.Background()
	m := time.Now().UTC().Truncate(time.Minute)
	in := []KernelSample{
		{Kernel: "a", Minute: m.Add(-2 * time.Minute), AlertsFiring: 1, DroppedEvents: 0, UptimeSeconds: 100, Restarts: 0},
		{Kernel: "a", Minute: m.Add(-time.Minute), AlertsFiring: 0, DroppedEvents: 3, UptimeSeconds: 20, Restarts: 1},
		{Kernel: "b", Minute: m.Add(-time.Minute), AlertsFiring: 2, UptimeSeconds: 5000},
	}
	if err := s.AddKernelSamples(ctx, in); err != nil {
		t.Fatal(err)
	}
	in[1].DroppedEvents = 4 // written again: replaced
	if err := s.AddKernelSamples(ctx, in[1:2]); err != nil {
		t.Fatal(err)
	}
	got, err := s.KernelSamples(ctx, "a", m.Add(-time.Hour), m)
	if err != nil || len(got) != 2 || got[1].DroppedEvents != 4 || got[1].Restarts != 1 || got[0].AlertsFiring != 1 || got[0].UptimeSeconds != 100 {
		t.Fatalf("kernel a = %+v %v", got, err)
	}
	if all, _ := s.KernelSamples(ctx, "", m.Add(-time.Hour), m); len(all) != 3 {
		t.Errorf("all kernels = %+v", all)
	}
	if err := s.Prune(ctx, m.Add(24*time.Hour-90*time.Second), 1); err != nil {
		t.Fatal(err)
	}
	if left, _ := s.KernelSamples(ctx, "", m.Add(-time.Hour), m); len(left) != 2 {
		t.Errorf("after prune = %+v", left)
	}
}
