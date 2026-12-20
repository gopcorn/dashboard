package opstats

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/gopcorn/dashboard/internal/store"
)

// slotQuantile is the kernel's rule for p50/p95/p99 in /admin/metrics: the upper bound of the bucket where
// the cumulative count reaches q of the calls (the last bound when that is the +Inf bucket).
func slotQuantile(bounds []float64, buckets []int64, q float64) float64 {
	var total, cum int64
	for _, n := range buckets {
		total += n
	}
	for i, n := range buckets {
		cum += n
		if float64(cum) >= q*float64(total) {
			return bounds[min(i, len(bounds)-1)]
		}
	}
	return bounds[len(bounds)-1]
}

// The real /metrics text (internal/prom/testdata/kernel.txt) and the /admin/metrics answer of the same
// moment (testdata/admin-metrics.json) must agree on every operation: calls, statuses, codes, and the
// bucket that holds p50, p95 and p99.
func TestFromTextAgreesWithAdminMetrics(t *testing.T) {
	f, err := os.Open("../prom/testdata/kernel.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ops, err := FromText(f)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("testdata/admin-metrics.json")
	if err != nil {
		t.Fatal(err)
	}
	var admin map[string]struct {
		Calls       int64            `json:"calls"`
		ByStatus    map[string]int64 `json:"by_status"`
		TotalMicros int64            `json:"total_micros"`
		ByCode      map[string]int64 `json:"by_code"`
		P50         float64          `json:"p50_seconds"`
		P95         float64          `json:"p95_seconds"`
		P99         float64          `json:"p99_seconds"`
	}
	if err := json.Unmarshal(b, &admin); err != nil {
		t.Fatal(err)
	}
	if len(ops) != len(admin) {
		t.Errorf("%d operations in the text, %d in /admin/metrics", len(ops), len(admin))
	}
	for key, a := range admin {
		k := OpKey{"_unmatched", "_unmatched"}
		if key != "_unmatched" {
			feature, op, _ := strings.Cut(key, ".")
			k = OpKey{feature, op}
		}
		o, ok := ops[k]
		if !ok {
			t.Errorf("%s: not in the text", key)
			continue
		}
		if o.Calls() != a.Calls || o.Count != a.Calls {
			t.Errorf("%s: calls %d count %d, want %d", key, o.Calls(), o.Count, a.Calls)
		}
		statuses := map[string]int64{}
		for s, n := range o.Statuses {
			statuses[strconv.Itoa(s)] = n
		}
		if fmt.Sprint(statuses) != fmt.Sprint(a.ByStatus) {
			t.Errorf("%s: statuses %v, want %v", key, statuses, a.ByStatus)
		}
		if a.ByCode == nil {
			a.ByCode = map[string]int64{}
		}
		if fmt.Sprint(o.Codes) != fmt.Sprint(a.ByCode) {
			t.Errorf("%s: codes %v, want %v", key, o.Codes, a.ByCode)
		}
		if want := float64(a.TotalMicros) / 1e6; o.Sum != want {
			t.Errorf("%s: sum %v, want %v", key, o.Sum, want)
		}
		if len(o.Bounds) != 12 || len(o.Buckets) != 13 {
			t.Fatalf("%s: %d bounds and %d buckets", key, len(o.Bounds), len(o.Buckets))
		}
		var n int64
		for _, x := range o.Buckets {
			n += x
		}
		if n != a.Calls {
			t.Errorf("%s: the buckets hold %d calls, want %d", key, n, a.Calls)
		}
		for _, q := range []struct {
			q    float64
			want float64
		}{{0.5, a.P50}, {0.95, a.P95}, {0.99, a.P99}} {
			if got := slotQuantile(o.Bounds, o.Buckets, q.q); got != q.want {
				t.Errorf("%s: p%v bucket %v, the kernel says %v", key, q.q*100, got, q.want)
			}
			// Our percentile interpolates inside the same bucket: above the bound before, at most the kernel's value.
			v, over, ok := store.Percentile(o.Buckets, o.Bounds, q.q)
			lower := 0.0
			for _, bd := range o.Bounds {
				if bd < q.want {
					lower = bd
				}
			}
			if !ok || over || v < lower || v > q.want {
				t.Errorf("%s: p%v = %v (over %v ok %v), want in [%v, %v]", key, q.q*100, v, over, ok, lower, q.want)
			}
		}
	}
	buy := ops[OpKey{"shop", "buy"}]
	if fmt.Sprint(buy.Buckets) != "[0 0 0 76 311 45 0 0 0 0 0 0 0]" || buy.Bounds[0] != 0.001 || buy.Bounds[11] != 10 {
		t.Errorf("shop.buy histogram = %v %v", buy.Bounds, buy.Buckets)
	}
}

func TestFromTextHistogramEdges(t *testing.T) {
	for _, tc := range []struct {
		name, text, want string
	}{
		{"no +Inf line: the count fills the +Inf bucket",
			`kernel_request_duration_seconds_bucket{feature="f",op="o",le="0.1"} 3
kernel_request_duration_seconds_count{feature="f",op="o"} 5`, "[0.1] [3 2]"},
		{"lines out of order",
			`kernel_request_duration_seconds_bucket{feature="f",op="o",le="+Inf"} 6
kernel_request_duration_seconds_bucket{feature="f",op="o",le="1"} 4
kernel_request_duration_seconds_bucket{feature="f",op="o",le="0.5"} 1`, "[0.5 1] [1 3 2]"},
		{"no histogram", `kernel_requests_total{feature="f",op="o",status="200"} 2`, "[] [0]"},
	} {
		ops, err := FromText(strings.NewReader(tc.text))
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		o := ops[OpKey{"f", "o"}]
		if got := fmt.Sprint(o.Bounds, o.Buckets); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
	for _, bad := range []string{
		`kernel_request_duration_seconds_bucket{feature="f",op="o",le="0.1"} 5
kernel_request_duration_seconds_bucket{feature="f",op="o",le="1"} 3`, // not cumulative
		`kernel_request_duration_seconds_bucket{feature="f",op="o",le="x"} 5`,
		`kernel_requests_total{feature="f",op="o",status="ok"} 5`,
		`kernel_requests_total{feature="f",op="o",status="200"} -1`,
		`kernel_requests_total{feature="f",op="o",status="200"} NaN`,
		`kernel_requests_total{feature="f" 1`,
	} {
		if _, err := FromText(strings.NewReader(bad)); err == nil {
			t.Errorf("no error for %q", bad)
		}
	}
	// Lines with no feature or op, and other metrics, are skipped.
	ops, err := FromText(strings.NewReader("kernel_in_flight 3\nkernel_requests_total{status=\"200\"} 1\nkernel_feature_calls_total{from=\"a\",feature=\"b\",op=\"c\",class=\"2xx\"} 4\n"))
	if err != nil || len(ops) != 0 {
		t.Errorf("skipped lines: %v %v", ops, err)
	}
}
