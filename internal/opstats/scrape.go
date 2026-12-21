// Package opstats keeps the latency and the errors of each operation of each kernel over time.
// Once a minute it reads the Prometheus text of every connected kernel (GET /metrics, scope metrics),
// turns the running totals into what grew since the read before, and stores one row for each
// operation and minute (store.OpSample), plus one row for each kernel and minute from the live
// stream (store.KernelSample).
package opstats

import (
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"

	"github.com/gopcorn/dashboard/internal/prom"
)

// The metric names of the kernel (kernel/prom.go).
const (
	metricRequests = "kernel_requests_total"                  // {feature, op, status}
	metricErrors   = "kernel_request_errors_total"            // {feature, op, status, code}, status 400 and up
	metricBucket   = "kernel_request_duration_seconds_bucket" // {feature, op, le}, cumulative
	metricSum      = "kernel_request_duration_seconds_sum"    // {feature, op}
	metricCount    = "kernel_request_duration_seconds_count"  // {feature, op}
)

// OpKey names an operation. The kernel counts calls to names that do not exist under
// feature "_unmatched", op "_unmatched"; they are kept as one operation.
type OpKey struct{ Feature, Op string }

// Totals are the running totals of one operation since the kernel started.
type Totals struct {
	Statuses map[int]int64    // calls by status
	Codes    map[string]int64 // failed calls by "status code", for example "409 insufficient_funds"
	Sum      float64          // seconds, all calls
	Count    int64            // calls in the histogram
	Bounds   []float64        // the upper bounds of the buckets, ascending
	Buckets  []int64          // calls per bucket, not cumulative: one more than Bounds, the last is +Inf
}

// Calls is the number of calls, from the counts by status.
func (t Totals) Calls() int64 {
	var n int64
	for _, v := range t.Statuses {
		n += v
	}
	return n
}

// FromText reads the operation totals from the Prometheus text of a kernel.
func FromText(r io.Reader) (map[OpKey]Totals, error) {
	ss, err := prom.Parse(r)
	if err != nil {
		return nil, err
	}
	return FromSamples(ss)
}

type edge struct {
	le  float64
	cum int64
}

// FromSamples picks the operation totals out of the samples. Other metrics are skipped.
func FromSamples(ss []prom.Sample) (map[OpKey]Totals, error) {
	out := map[OpKey]Totals{}
	edges := map[OpKey][]edge{}
	get := func(k OpKey) Totals {
		t, ok := out[k]
		if !ok {
			t = Totals{Statuses: map[int]int64{}, Codes: map[string]int64{}}
		}
		return t
	}
	for _, s := range ss {
		switch s.Name {
		case metricRequests, metricErrors, metricBucket, metricSum, metricCount:
		default:
			continue
		}
		k := OpKey{s.Labels["feature"], s.Labels["op"]}
		if k.Feature == "" || k.Op == "" {
			continue
		}
		if math.IsNaN(s.Value) || s.Value < 0 || math.IsInf(s.Value, 0) {
			return nil, fmt.Errorf("%s{feature=%q,op=%q}: bad value %v", s.Name, k.Feature, k.Op, s.Value)
		}
		n := int64(math.Round(s.Value))
		t := get(k)
		switch s.Name {
		case metricRequests:
			st, err := strconv.Atoi(s.Labels["status"])
			if err != nil {
				return nil, fmt.Errorf("%s{feature=%q,op=%q}: bad status %q", s.Name, k.Feature, k.Op, s.Labels["status"])
			}
			t.Statuses[st] += n
		case metricErrors:
			t.Codes[s.Labels["status"]+" "+s.Labels["code"]] += n
		case metricSum:
			t.Sum = s.Value
		case metricCount:
			t.Count = n
		case metricBucket:
			le := s.Labels["le"]
			v, err := strconv.ParseFloat(le, 64)
			if le == "+Inf" {
				v, err = math.Inf(1), nil
			}
			if err != nil {
				return nil, fmt.Errorf("%s{feature=%q,op=%q}: bad le %q", s.Name, k.Feature, k.Op, le)
			}
			edges[k] = append(edges[k], edge{v, n})
		}
		out[k] = t
	}
	for k, t := range out {
		var err error
		if t.Bounds, t.Buckets, err = histogram(edges[k], t.Count); err != nil {
			return nil, fmt.Errorf("%s{feature=%q,op=%q}: %w", metricBucket, k.Feature, k.Op, err)
		}
		out[k] = t
	}
	return out, nil
}

// histogram turns cumulative bucket counts into bounds and counts per bucket. With no +Inf line the
// +Inf bucket is the count minus the last cumulative count.
func histogram(es []edge, count int64) ([]float64, []int64, error) {
	if len(es) == 0 {
		return nil, []int64{0}, nil // no histogram: no latency for this operation
	}
	sort.Slice(es, func(i, j int) bool { return es[i].le < es[j].le })
	var bounds []float64
	var buckets []int64
	var prev int64
	inf := false
	for i, e := range es {
		if i > 0 && e.le == es[i-1].le {
			return nil, nil, fmt.Errorf("le %v is there twice", e.le)
		}
		if e.cum < prev {
			return nil, nil, fmt.Errorf("the count at le %v is lower than the one before", e.le)
		}
		buckets = append(buckets, e.cum-prev)
		prev = e.cum
		if math.IsInf(e.le, 1) {
			inf = true
			break // +Inf sorts last
		}
		bounds = append(bounds, e.le)
	}
	if !inf {
		if count < prev {
			return nil, nil, fmt.Errorf("the count %d is lower than the last bucket %d", count, prev)
		}
		buckets = append(buckets, count-prev)
	}
	return bounds, buckets, nil
}
