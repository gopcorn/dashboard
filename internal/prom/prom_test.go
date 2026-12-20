package prom

import (
	"math"
	"os"
	"strings"
	"testing"
)

// testdata/kernel.txt is a real /metrics answer of a kernel (v1.7.0) after 75 seconds of mixed traffic.
func TestParseKernelText(t *testing.T) {
	f, err := os.Open("testdata/kernel.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, err := Parse(f)
	if err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	for _, s := range got {
		count[s.Name]++
	}
	for name, want := range map[string]int{
		"kernel_requests_total":                  26,
		"kernel_request_errors_total":            16,
		"kernel_request_duration_seconds_bucket": 11 * 13, // 11 keys (10 ops and _unmatched), 12 bounds and +Inf
		"kernel_request_duration_seconds_sum":    11,
		"kernel_request_duration_seconds_count":  11,
		"kernel_in_flight":                       1,
		"kernel_build_info":                      1,
	} {
		if count[name] != want {
			t.Errorf("%s: %d lines, want %d", name, count[name], want)
		}
	}
	find := func(name string, labels map[string]string) (float64, bool) {
		for _, s := range got {
			if s.Name != name || len(s.Labels) != len(labels) {
				continue
			}
			match := true
			for k, v := range labels {
				if s.Labels[k] != v {
					match = false
				}
			}
			if match {
				return s.Value, true
			}
		}
		return 0, false
	}
	for _, tc := range []struct {
		name   string
		labels map[string]string
		want   float64
	}{
		{"kernel_requests_total", map[string]string{"feature": "shop", "op": "buy", "status": "201"}, 332},
		{"kernel_request_errors_total", map[string]string{"feature": "shop", "op": "buy", "status": "409", "code": "insufficient_funds"}, 60},
		{"kernel_request_duration_seconds_bucket", map[string]string{"feature": "shop", "op": "buy", "le": "0.05"}, 387},
		{"kernel_request_duration_seconds_bucket", map[string]string{"feature": "shop", "op": "report", "le": "+Inf"}, 78},
		{"kernel_request_duration_seconds_sum", map[string]string{"feature": "shop", "op": "report"}, 50.43611},
		{"kernel_request_duration_seconds_count", map[string]string{"feature": "_unmatched", "op": "_unmatched"}, 14},
		{"kernel_build_info", map[string]string{"version": "v1.7.0", "config_hash": "cfg-ops", "go_version": "go1.27.5", "instance": "ops-1"}, 1},
		{"kernel_in_flight", map[string]string{}, 0},
	} {
		v, ok := find(tc.name, tc.labels)
		if !ok || v != tc.want {
			t.Errorf("%s%v = %v (found %v), want %v", tc.name, tc.labels, v, ok, tc.want)
		}
	}
}

func TestParseLines(t *testing.T) {
	text := `# HELP x A help line with "quotes" and {braces}.
# TYPE x counter

x 1
x_total{a="b"} 2.5 1700000000000
esc{path="C:\\dir",msg="say \"hi\"\nbye",raw="a\tb"} 3
spaced{ a = "1" , b="2", } 4
inf{le="+Inf"} +Inf
neg -Inf
nan NaN
exp 1.5e+06
`
	got, err := Parse(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 8 {
		t.Fatalf("%d samples: %+v", len(got), got)
	}
	if got[0].Name != "x" || got[0].Value != 1 || len(got[0].Labels) != 0 {
		t.Errorf("plain: %+v", got[0])
	}
	if got[1].Labels["a"] != "b" || got[1].Value != 2.5 {
		t.Errorf("with a time stamp: %+v", got[1])
	}
	if l := got[2].Labels; l["path"] != `C:\dir` || l["msg"] != "say \"hi\"\nbye" || l["raw"] != `a\tb` {
		t.Errorf("escapes: %q", l)
	}
	if l := got[3].Labels; l["a"] != "1" || l["b"] != "2" || got[3].Value != 4 {
		t.Errorf("spaces and a trailing comma: %+v", got[3])
	}
	if got[4].Labels["le"] != "+Inf" || !math.IsInf(got[4].Value, 1) || !math.IsInf(got[5].Value, -1) || !math.IsNaN(got[6].Value) {
		t.Errorf("special values: %+v %+v %+v", got[4], got[5], got[6])
	}
	if got[7].Value != 1.5e6 {
		t.Errorf("exponent: %v", got[7].Value)
	}
}

func TestParseErrors(t *testing.T) {
	for _, bad := range []string{
		`{a="b"} 1`,           // no name
		`x{a="b" 1`,           // no closing brace
		`x{a="b} 1`,           // no closing quote
		`x{a=b} 1`,            // no quotes
		`x{a="1",a="2"} 1`,    // a label twice
		`x{1a="b"} 1`,         // bad label name
		`x`,                   // no value
		`x abc`,               // bad value
		`x 1 2 3`,             // too many fields
		"ok 1\nx{a=\"b\"}} 1", // the error names line 2
	} {
		_, err := Parse(strings.NewReader(bad))
		if err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
	_, err := Parse(strings.NewReader("ok 1\nbad line here x"))
	if err == nil || !strings.HasPrefix(err.Error(), "line 2:") {
		t.Errorf("the error does not name the line: %v", err)
	}
}
