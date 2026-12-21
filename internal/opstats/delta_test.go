package opstats

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 20, 10, 0, 55, 0, time.UTC)

var bounds = []float64{0.01, 0.1}

// tot makes the totals of an operation: ok calls with 200, bad calls with 503 (code "down"),
// and the buckets (not cumulative). The sum is 0.01 a call.
func tot(ok, bad int64, buckets ...int64) Totals {
	t := Totals{Statuses: map[int]int64{}, Codes: map[string]int64{}, Bounds: bounds, Buckets: buckets, Count: ok + bad, Sum: float64(ok+bad) * 0.01}
	if ok > 0 {
		t.Statuses[200] = ok
	}
	if bad > 0 {
		t.Statuses[503] = bad
		t.Codes["503 down"] = bad
	}
	return t
}

func mkScrape(id string, at time.Time, ops map[string]Totals) Scrape {
	s := Scrape{Identity: id, At: at, Ops: map[OpKey]Totals{}}
	for k, v := range ops {
		f, o, _ := strings.Cut(k, ".")
		s.Ops[OpKey{f, o}] = v
	}
	return s
}

// rows writes the rows short: "shop.buy calls=3 4xx=0 5xx=1 codes=map[503 down:1] buckets=[1 2 0]".
func rows(r Result) string {
	var out []string
	for _, x := range r.Rows {
		out = append(out, fmt.Sprintf("%s.%s calls=%d 4xx=%d 5xx=%d codes=%v buckets=%v", x.Feature, x.Op, x.Calls, x.E4, x.E5, x.Codes, x.Buckets))
	}
	return strings.Join(out, "; ")
}

func TestDelta(t *testing.T) {
	id1, id2 := "k1@2026-12-20T09:00:00Z", "k1@2026-12-20T10:00:30Z"
	before := mkScrape(id1, t0, map[string]Totals{"shop.buy": tot(10, 2, 5, 6, 1)})
	for _, tc := range []struct {
		name      string
		prev      *Scrape
		cur       Scrape
		want      string
		span      float64
		first     bool
		restarted bool
		keepID    string
	}{
		{name: "the first read stores nothing", prev: nil, cur: before, first: true, keepID: id1},
		{name: "no change gives no rows", prev: &before, cur: mkScrape(id1, t0.Add(time.Minute), map[string]Totals{"shop.buy": tot(10, 2, 5, 6, 1)}),
			span: 60, keepID: id1},
		{name: "growth", prev: &before, cur: mkScrape(id1, t0.Add(time.Minute), map[string]Totals{"shop.buy": tot(13, 3, 7, 7, 2)}),
			want: "shop.buy calls=4 4xx=0 5xx=1 codes=map[503 down:1] buckets=[2 1 1]", span: 60, keepID: id1},
		{name: "a new operation gives all of its totals", prev: &before,
			cur:  mkScrape(id1, t0.Add(time.Minute), map[string]Totals{"shop.buy": tot(11, 2, 6, 6, 1), "shop.browse": tot(7, 0, 7, 0, 0)}),
			want: "shop.browse calls=7 4xx=0 5xx=0 codes=map[] buckets=[7 0 0]; shop.buy calls=1 4xx=0 5xx=0 codes=map[] buckets=[1 0 0]", span: 60, keepID: id1},
		{name: "a missed read spans two minutes", prev: &before, cur: mkScrape(id1, t0.Add(2*time.Minute), map[string]Totals{"shop.buy": tot(30, 2, 20, 10, 2)}),
			want: "shop.buy calls=20 4xx=0 5xx=0 codes=map[] buckets=[15 4 1]", span: 120, keepID: id1},
		{name: "a total that falls is a restart: the new totals are the growth", prev: &before,
			cur:  mkScrape(id1, t0.Add(time.Minute), map[string]Totals{"shop.buy": tot(3, 1, 2, 2, 0)}),
			want: "shop.buy calls=4 4xx=0 5xx=1 codes=map[503 down:1] buckets=[2 2 0]", span: 60, restarted: true, keepID: ""},
		{name: "a new start time is a restart, even when no total fell", prev: &before,
			cur:  mkScrape(id2, t0.Add(time.Minute), map[string]Totals{"shop.buy": tot(40, 2, 30, 11, 1)}),
			want: "shop.buy calls=42 4xx=0 5xx=2 codes=map[503 down:2] buckets=[30 11 1]", span: 60, restarted: true, keepID: id2},
		{name: "after a restart seen in the totals, the new start time is not a second restart",
			prev: &Scrape{Identity: "", At: t0, Ops: map[OpKey]Totals{{"shop", "buy"}: tot(3, 1, 2, 2, 0)}},
			cur:  mkScrape(id2, t0.Add(time.Minute), map[string]Totals{"shop.buy": tot(5, 1, 3, 3, 0)}),
			want: "shop.buy calls=2 4xx=0 5xx=0 codes=map[] buckets=[1 1 0]", span: 60, keepID: id2},
		{name: "an operation that is gone is a restart", prev: &before,
			cur:  mkScrape(id1, t0.Add(time.Minute), map[string]Totals{"shop.browse": tot(50, 0, 50, 0, 0)}),
			want: "shop.browse calls=50 4xx=0 5xx=0 codes=map[] buckets=[50 0 0]", span: 60, restarted: true, keepID: ""},
		{name: "other bounds are a restart", prev: &before,
			cur: func() Scrape {
				x := tot(20, 2, 10, 10, 1, 1)
				x.Bounds = []float64{0.01, 0.1, 1}
				return mkScrape(id1, t0.Add(time.Minute), map[string]Totals{"shop.buy": x})
			}(),
			want: "shop.buy calls=22 4xx=0 5xx=2 codes=map[503 down:2] buckets=[10 10 1 1]", span: 60, restarted: true, keepID: ""},
		{name: "a 4xx status is counted apart", prev: &before,
			cur: func() Scrape {
				x := tot(10, 2, 5, 7, 1)
				x.Statuses[409] = 1
				x.Codes["409 insufficient_funds"] = 1
				x.Count++
				return mkScrape(id1, t0.Add(time.Minute), map[string]Totals{"shop.buy": x})
			}(),
			want: "shop.buy calls=1 4xx=1 5xx=0 codes=map[409 insufficient_funds:1] buckets=[0 1 0]", span: 60, keepID: id1},
	} {
		got := Delta(tc.prev, tc.cur)
		if rows(got) != tc.want || got.Span != tc.span || got.First != tc.first || got.Restarted != tc.restarted || got.Keep.Identity != tc.keepID {
			t.Errorf("%s:\n got %q span=%v first=%v restarted=%v keep=%q\nwant %q span=%v first=%v restarted=%v keep=%q",
				tc.name, rows(got), got.Span, got.First, got.Restarted, got.Keep.Identity, tc.want, tc.span, tc.first, tc.restarted, tc.keepID)
		}
		if !got.Keep.At.Equal(tc.cur.At) || len(got.Keep.Ops) != len(tc.cur.Ops) {
			t.Errorf("%s: keeps %+v", tc.name, got.Keep)
		}
		for _, r := range got.Rows {
			if r.Calls < 0 || r.E4 < 0 || r.E5 < 0 || r.Sum < 0 {
				t.Errorf("%s: a negative number in %+v", tc.name, r)
			}
			var n int64
			for _, b := range r.Buckets {
				if b < 0 {
					t.Errorf("%s: a negative bucket in %+v", tc.name, r)
				}
				n += b
			}
			if n != r.Calls {
				t.Errorf("%s: the buckets hold %d calls, the row %d", tc.name, n, r.Calls)
			}
		}
	}
}

// The time of a row: the sum grows by the time of the new calls.
func TestDeltaSum(t *testing.T) {
	prev := mkScrape("", t0, map[string]Totals{"a.b": tot(10, 0, 10, 0, 0)})
	cur := mkScrape("", t0.Add(time.Minute), map[string]Totals{"a.b": tot(15, 0, 15, 0, 0)})
	r := Delta(&prev, cur)
	if len(r.Rows) != 1 || r.Rows[0].Sum < 0.0499 || r.Rows[0].Sum > 0.0501 {
		t.Errorf("rows = %+v", r.Rows)
	}
}

func TestNextTick(t *testing.T) {
	for _, tc := range []struct{ now, want string }{
		{"10:00:00", "10:00:55"},
		{"10:00:54.9", "10:00:55"},
		{"10:00:55", "10:01:55"},
		{"10:00:58", "10:01:55"},
	} {
		now, _ := time.Parse("2006-01-02 15:04:05", "2026-12-20 "+tc.now)
		got := nextTick(now, time.Minute, DefaultOffset).Format("15:04:05")
		if got != tc.want {
			t.Errorf("after %s: %s, want %s", tc.now, got, tc.want)
		}
	}
}
