package web

import (
	"context"
	"encoding/csv"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gopcorn/dashboard/internal/store"
)

var update = flag.Bool("update", false, "write the golden files again")

func TestCSVCellAndFileName(t *testing.T) {
	for in, want := range map[string]string{"=1+2": "'=1+2", "+cmd": "'+cmd", "-2": "'-2", "@SUM(A1)": "'@SUM(A1)", "\tx": "'\tx", "\rx": "'\rx",
		"eu-1": "eu-1", "shop.buy": "shop.buy", "": "", "a=b": "a=b", "_unmatched": "_unmatched"} {
		if got := csvCell(in); got != want {
			t.Errorf("csvCell(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"eu-1": "eu-1", "all": "all", "=evil": "_evil", `a"b/c\d e`: "a_b_c_d_e", "..": "_", "ünï": "_n_", "k.1": "k.1"} {
		if got := fileSafe(in); got != want {
			t.Errorf("fileSafe(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCSVRow(t *testing.T) {
	m := time.Date(2030, 1, 15, 11, 50, 0, 0, time.UTC)
	got := csvRow(store.OpPoint{T: m, SpanSeconds: 60, Calls: 40, E4: 2, E5: 4, SumSeconds: 1.2345, Bounds: testBounds, Buckets: tb(3, 20, 4, 20)}, time.Minute, "eu-1", "shop.buy")
	want := "2030-01-15T11:50:00Z 60 eu-1 shop.buy 40 2 4 0.1 25 47.5 49.5 estimate 30.862"
	if strings.Join(got, " ") != want {
		t.Errorf("row\n got %q\nwant %q", strings.Join(got, " "), want)
	}
	// p99 above the last bound: the cell holds the bound, and the kind says so.
	got = csvRow(store.OpPoint{T: m, Calls: 100, SumSeconds: 20, Bounds: testBounds, Buckets: tb(4, 98, 12, 2)}, 5*time.Minute, "all", "all")
	if got[11] != "over_range" || got[10] != "10000" || got[9] != "49.235" || got[1] != "300" {
		t.Errorf("over range = %q", got)
	}
	// No calls: empty cells, not zeros. No buckets: no percentiles.
	got = csvRow(store.OpPoint{T: m}, time.Minute, "all", "all")
	if strings.Join(got[7:], "|") != "|||||" {
		t.Errorf("no calls = %q", got)
	}
	got = csvRow(store.OpPoint{T: m, Calls: 3, SumSeconds: 0.3, Buckets: []int64{3}}, time.Minute, "all", "all")
	if got[7] != "0" || got[8] != "" || got[11] != "" || got[12] != "100" {
		t.Errorf("no buckets = %q", got)
	}
}

// The CSV export from samples in the database, against a golden file; the filters, the bad parameters,
// the size cap, the role rule and the spreadsheet formula injection.
func TestMetricsCSV(t *testing.T) {
	now := time.Date(2030, 1, 15, 12, 0, 30, 0, time.UTC) // in the future, so that the sessions stay valid
	fl := metricsFleet(t, "mk1", "=evil")
	ts, st := testServerAt(t, fl, func() time.Time { return now })
	cleanOps(t, st)
	ctx := context.Background()

	if res, _ := get(client(t), ts.URL, "/metrics.csv"); res.StatusCode != 303 || !strings.HasSuffix(res.Header.Get("Location"), "/login") {
		t.Fatalf("not signed in: %d", res.StatusCode)
	}
	c, _ := signIn(t, ts, st, "vic", RoleViewer)

	base := now.Truncate(time.Minute)
	var in []store.OpSample
	for i := 0; i < 20; i++ {
		m := base.Add(-time.Duration(i) * time.Minute)
		if i == 3 || i == 4 {
			continue // two minutes with no row: no rows in the export, not zeros
		}
		calls, e5, b := int64(40+i), int64(0), tb(3, 20, 4, int64(20+i))
		if i == 7 {
			e5, b = 5, tb(3, 20, 4, 25, 12, 2) // two calls above 10 s
		}
		in = append(in,
			store.OpSample{Kernel: "mk1", Feature: "shop", Op: "buy", Minute: m, SpanSeconds: 60, Calls: calls, E4: 1, E5: e5, SumSeconds: float64(calls) * 0.03, Bounds: testBounds, Buckets: b},
			store.OpSample{Kernel: "mk1", Feature: "shop", Op: "browse", Minute: m, SpanSeconds: 60, Calls: 10, SumSeconds: 0.01, Bounds: testBounds, Buckets: tb(0, 10)},
		)
	}
	// Names from a kernel that would be formulas in a spreadsheet, and a name with a comma and a quote.
	in = append(in,
		store.OpSample{Kernel: "=evil", Feature: "+cmd", Op: "@x", Minute: base, SpanSeconds: 60, Calls: 1, SumSeconds: 0.001, Bounds: testBounds, Buckets: tb(0, 1)},
		store.OpSample{Kernel: "=evil", Feature: `a"b,c`, Op: "op", Minute: base, SpanSeconds: 60, Calls: 2, SumSeconds: 0.002, Bounds: testBounds, Buckets: tb(0, 2)},
	)
	if err := st.AddOpSamples(ctx, in); err != nil {
		t.Fatal(err)
	}

	res, body := get(c, ts.URL, "/metrics.csv?kernel=mk1&range=15m&op=shop.buy&sort=p95&compare=yesterday")
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/csv; charset=utf-8" ||
		res.Header.Get("Content-Disposition") != `attachment; filename="metrics-mk1-15m-2030-01-15.csv"` {
		t.Fatalf("%d %q %q", res.StatusCode, res.Header.Get("Content-Type"), res.Header.Get("Content-Disposition"))
	}
	golden := filepath.Join("testdata", "metrics-mk1-15m-shop.buy.csv")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if body != string(want) {
		t.Errorf("the export differs from %s\n got:\n%s\nwant:\n%s", golden, body, want)
	}
	recs, err := csv.NewReader(strings.NewReader(body)).ReadAll()
	if err != nil || len(recs) != 1+13 || strings.Join(recs[0], ",") != strings.Join(csvHeader, ",") || !strings.Contains(body, "\r\n") {
		t.Errorf("records %d %v", len(recs), err) // 15 minutes 11:46 to 12:00, less the two with no row
	}

	// All operations of the kernel: one row a minute, operation "all".
	_, body = get(c, ts.URL, "/metrics.csv?kernel=mk1&range=1h")
	recs, _ = csv.NewReader(strings.NewReader(body)).ReadAll()
	if len(recs) != 1+18 || recs[1][3] != "all" || recs[1][2] != "mk1" {
		t.Errorf("all operations: %d rows, %q", len(recs), recs[1])
	}
	// The filters of the table: one series for each operation that they keep, by time and then name.
	_, body = get(c, ts.URL, "/metrics.csv?kernel=mk1&range=15m&q=b")
	recs, _ = csv.NewReader(strings.NewReader(body)).ReadAll()
	if len(recs) != 1+26 || recs[1][3] != "shop.browse" || recs[2][3] != "shop.buy" || recs[1][0] != recs[2][0] {
		t.Errorf("filtered: %d rows, %q %q", len(recs), recs[1], recs[2])
	}
	if _, body = get(c, ts.URL, "/metrics.csv?kernel=mk1&range=15m&feature=nope"); body != strings.Join(csvHeader, ",")+"\r\n" {
		t.Errorf("no operation: %q", body)
	}
	// Injection: the kernel and operation names get an apostrophe; quotes and commas are quoted (RFC 4180).
	res, body = get(c, ts.URL, "/metrics.csv?kernel=%3Devil&range=15m&q=%2B")
	if res.Header.Get("Content-Disposition") != `attachment; filename="metrics-_evil-15m-2030-01-15.csv"` ||
		!strings.Contains(body, "\r\n2030-01-15T12:00:00Z,60,'=evil,'+cmd.@x,1,0,0,0,") {
		t.Errorf("injection:\n%s", body)
	}
	_, body = get(c, ts.URL, "/metrics.csv?kernel=%3Devil&range=15m&feature=a%22b%2Cc")
	if !strings.Contains(body, `,'=evil,"a""b,c.op",2,`) {
		t.Errorf("quoting:\n%s", body)
	}
	_, body = get(c, ts.URL, "/metrics.csv?kernel=all&range=15m")
	if !strings.Contains(body, ",60,all,all,") {
		t.Errorf("all kernels:\n%s", body)
	}

	for q, want := range map[string]int{"range=2d": 400, "range=1h&op=nodot": 400, "op=.buy": 400, "kernel=nope": 404, "kernel=mk1&range=24h": 200} {
		if res, body := get(c, ts.URL, "/metrics.csv?"+q); res.StatusCode != want {
			t.Errorf("%s: %d %s, want %d", q, res.StatusCode, body, want)
		}
	}
	// The size cap: 413 with a plain message.
	old := maxCSVRows
	maxCSVRows = 5
	t.Cleanup(func() { maxCSVRows = old })
	res, body = get(c, ts.URL, "/metrics.csv?kernel=mk1&range=15m")
	if res.StatusCode != 413 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/plain") || !strings.Contains(body, "The export has 13 rows. The limit is 5.") {
		t.Errorf("cap: %d %q %s", res.StatusCode, res.Header.Get("Content-Type"), body)
	}
	maxCSVRows = old

	// Every role may export; the page links to the export with the same query.
	for _, role := range []string{RoleOperator, RoleAdmin} {
		cc, _ := signIn(t, ts, st, "u-"+role, role)
		if res, _ := get(cc, ts.URL, "/metrics.csv?kernel=mk1&range=15m"); res.StatusCode != 200 {
			t.Errorf("%s: %d", role, res.StatusCode)
		}
	}
	_, page := get(c, ts.URL, "/metrics?kernel=mk1&range=15m&op=shop.buy&q=b&code=409+x&sort=name&compare=yesterday")
	if !strings.Contains(page, `href="/metrics.csv?code=409&#43;x&amp;kernel=mk1&amp;op=shop.buy&amp;q=b&amp;range=15m" download>`) {
		t.Error("the page has no CSV link with the same query")
	}
}
