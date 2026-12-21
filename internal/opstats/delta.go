package opstats

import (
	"slices"
	"sort"
	"time"
)

// Scrape is one read of the totals of a kernel.
type Scrape struct {
	Identity string    // the instance id and the start time from the stream hello; "" when not known
	At       time.Time // when the read was made
	Ops      map[OpKey]Totals
}

// Row is what one operation did between two reads.
type Row struct {
	Feature, Op   string
	Calls, E4, E5 int64
	Codes         map[string]int64
	Sum           float64
	Bounds        []float64
	Buckets       []int64 // not cumulative, one more than Bounds
}

// Result is the difference between two reads of a kernel.
type Result struct {
	Rows      []Row   // the operations with calls, by feature and op
	Span      float64 // the seconds between the two reads; 0 for the first read
	First     bool    // there was no read before: nothing to store yet
	Restarted bool    // the kernel restarted between the two reads
	Keep      Scrape  // keep it, and give it as prev to the next call
}

// Delta turns two reads of the running totals of a kernel into what grew between them. It is pure.
//
//   - The first read (prev is nil) gives no rows: it only gives the totals to keep.
//   - A restart gives the new totals as the growth (they started again from zero). It is a restart when
//     the identity from the stream hello changed, or when any total fell: a count, a status, a code, a
//     bucket or the sum went down, an operation that was there is gone (the kernel never forgets one),
//     or the bucket bounds changed (they are fixed when the kernel starts).
//   - An operation that is new since the read before (the kernel adds one at its first call) gives all
//     of its totals: they all came after the read before.
//   - A missed read (a failed poll, a kernel that was away) gives one difference over the whole time.
//     The caller stores it on the minute of the later read, with Span, so that rates stay right.
//
// A restart that only the totals show (the stream did not say hello again yet) keeps the identity as
// "not known". The new identity that comes later is then not counted as a second restart.
// One case stays wrong: a kernel that restarted and, before the stream reconnected, got more calls on
// every operation than it had before shows no fall; its first difference is too low.
func Delta(prev *Scrape, cur Scrape) Result {
	res := Result{Keep: cur}
	if prev == nil {
		res.First = true
		return res
	}
	res.Span = cur.At.Sub(prev.At).Seconds()
	base := prev.Ops
	byIdentity := prev.Identity != "" && cur.Identity != "" && prev.Identity != cur.Identity
	if byIdentity || fell(prev.Ops, cur.Ops) {
		res.Restarted = true
		base = nil
		if !byIdentity && prev.Identity == cur.Identity {
			res.Keep.Identity = ""
		}
	}
	for k, c := range cur.Ops {
		if r := diff(k, base[k], c); r.Calls > 0 {
			res.Rows = append(res.Rows, r)
		}
	}
	sort.Slice(res.Rows, func(i, j int) bool {
		a, b := res.Rows[i], res.Rows[j]
		return a.Feature < b.Feature || a.Feature == b.Feature && a.Op < b.Op
	})
	return res
}

// fell reports whether any total of prev is lower in cur, or gone.
func fell(prev, cur map[OpKey]Totals) bool {
	for k, p := range prev {
		c, ok := cur[k]
		if !ok || c.Count < p.Count || c.Sum < p.Sum || !slices.Equal(c.Bounds, p.Bounds) || len(c.Buckets) != len(p.Buckets) {
			return true
		}
		for s, n := range p.Statuses {
			if c.Statuses[s] < n {
				return true
			}
		}
		for code, n := range p.Codes {
			if c.Codes[code] < n {
				return true
			}
		}
		for i, n := range p.Buckets {
			if c.Buckets[i] < n {
				return true
			}
		}
	}
	return false
}

// diff is c minus p for one operation. p is zero for a new operation or after a restart.
func diff(k OpKey, p, c Totals) Row {
	r := Row{Feature: k.Feature, Op: k.Op, Sum: c.Sum - p.Sum, Bounds: c.Bounds, Codes: map[string]int64{}}
	for s, n := range c.Statuses {
		d := n - p.Statuses[s]
		r.Calls += d
		switch {
		case s >= 500:
			r.E5 += d
		case s >= 400:
			r.E4 += d
		}
	}
	for code, n := range c.Codes {
		if d := n - p.Codes[code]; d > 0 {
			r.Codes[code] = d
		}
	}
	r.Buckets = make([]int64, len(c.Buckets))
	for i, n := range c.Buckets {
		r.Buckets[i] = n
		if i < len(p.Buckets) {
			r.Buckets[i] -= p.Buckets[i]
		}
	}
	if r.Sum < 0 {
		r.Sum = 0
	}
	return r
}
