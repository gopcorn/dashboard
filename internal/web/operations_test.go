package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gopcorn/dashboard/internal/config"
	"github.com/gopcorn/dashboard/internal/fleet"
)

// The files in testdata/ops are real answers of a scratch kernel (3 features, 10 operations) under mixed traffic.
func readOps(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/ops/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func opsFixtures(t *testing.T) ([]catalogFeature, map[string]opMetrics) {
	t.Helper()
	var cat []catalogFeature
	var met map[string]opMetrics
	if err := json.Unmarshal(readOps(t, "catalog.json"), &cat); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(readOps(t, "metrics.json"), &met); err != nil {
		t.Fatal(err)
	}
	return cat, met
}

func rowNames(l opsList) string {
	var out []string
	for _, r := range l.Rows {
		out = append(out, r.Name)
	}
	return strings.Join(out, ",")
}

// The list starts from the catalog, adds the numbers, leaves out _unmatched, and sorts, filters and searches.
func TestBuildOpsList(t *testing.T) {
	cat, met := opsFixtures(t)
	delete(met, "wallet.credit") // an operation with no calls yet is not in the metrics of the kernel

	l := buildOpsList(cat, met, "", "", "", "")
	if l.Total != 10 || len(l.Rows) != 10 || l.Unmatched != 14 || l.Sort != "name" || l.Dir != "asc" {
		t.Fatalf("list: total %d, rows %d, unmatched %d, sort %s %s", l.Total, len(l.Rows), l.Unmatched, l.Sort, l.Dir)
	}
	if got := rowNames(l); got != "orders.hook,orders.list,orders.place,shop.browse,shop.buy,shop.refund,shop.report,wallet.balance,wallet.credit,wallet.debit" {
		t.Errorf("by name: %s", got)
	}
	if strings.Contains(rowNames(l), unmatchedKey) {
		t.Error("the list shows _unmatched")
	}
	byName := map[string]opRow{}
	for _, r := range l.Rows {
		byName[r.Name] = r
	}
	// shop.buy: 432 calls, 60 + 16 + 24 errors, 15.361923 s in all.
	buy := byName["shop.buy"].N
	if buy.Calls != 432 || buy.Errors != 100 || buy.C4 != 60 || buy.C5 != 40 || fmt.Sprintf("%.4f", buy.ErrRate) != "0.2315" ||
		fmt.Sprintf("%.6f", buy.Mean) != "0.035560" || buy.Slowest != 0.059997 || buy.P50 != 0.05 || buy.P95 != 0.1 || buy.ErrBar != 23.1 {
		t.Errorf("shop.buy numbers %+v", buy)
	}
	if n := byName["wallet.credit"].N; n != (opNumbers{}) {
		t.Errorf("an operation with no calls has numbers: %+v", n)
	}
	if r := byName["orders.list"]; r.Access != "user" || !r.ByPolicy {
		t.Errorf("orders.list: the policy raises the access to user: %+v", r)
	}
	if r := byName["wallet.debit"]; r.Access != "internal" || r.ByPolicy || !r.Enabled || !r.FeatureOn {
		t.Errorf("wallet.debit %+v", r)
	}

	for _, tc := range []struct{ sort, dir, first, last string }{
		{"errors", "", "shop.refund", "wallet.credit"},          // 144 of 216; no calls is last
		{"calls", "desc", "shop.browse", "wallet.credit"},       // 1008
		{"calls", "asc", "wallet.credit", "shop.browse"},        // a second click turns the direction
		{"p95", "", "shop.report", "wallet.credit"},             // up to 2.5 s
		{"slowest", "", "shop.report", "wallet.credit"},         // 2.001317 s
		{"name", "desc", "wallet.debit", "orders.hook"},         // names backwards
		{"nonsense", "sideways", "orders.hook", "wallet.debit"}, // an unknown sort falls back to the names
	} {
		l := buildOpsList(cat, met, "", "", tc.sort, tc.dir)
		if l.Rows[0].Name != tc.first || l.Rows[len(l.Rows)-1].Name != tc.last {
			t.Errorf("sort %s %s: %s", tc.sort, tc.dir, rowNames(l))
		}
	}
	// Ties keep the order of the names: four operations have an error rate of exactly 50 %.
	if got := rowNames(buildOpsList(cat, met, "", "", "errors", "desc")); !strings.HasPrefix(got, "shop.refund,orders.hook,orders.list,wallet.balance,") {
		t.Errorf("ties: %s", got)
	}

	if got := rowNames(buildOpsList(cat, met, "shop", "", "", "")); got != "shop.browse,shop.buy,shop.refund,shop.report" {
		t.Errorf("feature shop: %s", got)
	}
	for q, want := range map[string]string{
		"PAYMENTS":   "shop.refund",                  // a scope, in any case
		"static_key": "orders.hook",                  // a guard
		"wallet:":    "wallet.balance,wallet.credit", // the scope of the policy and the scope of the operation
		" internal ": "wallet.debit",                 // the access; spaces around do not count
		"nothing":    "",
	} {
		l := buildOpsList(cat, met, "", q, "", "")
		if got := rowNames(l); got != want {
			t.Errorf("search %q: %q, want %q", q, got, want)
		}
		if l.Total != 10 {
			t.Errorf("search %q: total %d", q, l.Total)
		}
	}
	if l := buildOpsList(cat, met, "shop", "re", "", ""); rowNames(l) != "shop.refund,shop.report" {
		t.Errorf("feature and search: %s", rowNames(l))
	}
	// Without numbers the table still lists the operations.
	if l := buildOpsList(cat, nil, "", "", "calls", ""); len(l.Rows) != 10 || l.Unmatched != 0 {
		t.Errorf("no metrics: %d rows", len(l.Rows))
	}
}

// The column heads link to the same list, sorted; the second click turns the direction. The filter stays.
func TestOpsSortLinks(t *testing.T) {
	l := opsList{Kernel: "eu 1", Feature: "shop", Q: "re", Sort: "calls", Dir: "desc"}
	if got := l.SortURL("calls"); got != "/operations?dir=asc&feature=shop&kernel=eu+1&q=re&sort=calls" {
		t.Errorf("same column: %s", got)
	}
	if got := l.SortURL("name"); got != "/operations?dir=asc&feature=shop&kernel=eu+1&q=re&sort=name" {
		t.Errorf("name: %s", got)
	}
	if got := l.SortURL("errors"); got != "/operations?dir=desc&feature=shop&kernel=eu+1&q=re&sort=errors" {
		t.Errorf("errors: %s", got)
	}
	if l.AriaSort("calls") != "descending" || l.AriaSort("name") != "none" || l.Mark("calls") != "▼" || l.Mark("p95") != "" {
		t.Error("aria-sort or mark")
	}
	if got := l.FragmentURL(); got != "/fragments/operations?dir=desc&feature=shop&kernel=eu+1&q=re&sort=calls" {
		t.Errorf("fragment: %s", got)
	}
	if got := l.ClearURL(); got != "/operations?dir=desc&kernel=eu+1&sort=calls" {
		t.Errorf("clear: %s", got)
	}
}

// The percentiles are the upper bounds of the latency buckets, and the words say so.
func TestOpsWords(t *testing.T) {
	for in, want := range map[float64]string{0.001: "up to 1 ms", 0.025: "up to 25 ms", 0.5: "up to 500 ms", 2.5: "up to 2.5 s", 1: "up to 1 s", 10: "over 5 s", 12: "over 5 s"} {
		if got := upTo(in); got != want {
			t.Errorf("upTo(%v) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[float64]string{0: "0 %", 0.23148: "23.1 %", 0.0004: "< 0.1 %", 1: "100 %", 0.5: "50 %", 2.0 / 3: "66.7 %"} {
		if got := fmtShare(in); got != want {
			t.Errorf("fmtShare(%v) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[float64]string{0: "0 ms", 0.000019: "0.02 ms", 0.0053: "5.3 ms", 0.03556: "36 ms", 2.001317: "2.00 s", 12.5: "12.5 s"} {
		if got := fmtDur(in); got != want {
			t.Errorf("fmtDur(%v) = %q, want %q", in, got, want)
		}
	}
	if barLen(1, 10000) != 1 || barLen(0, 5) != 0 || barLen(5, 0) != 0 || barLen(1, 3) != 33.3 {
		t.Error("barLen")
	}
}

// The status lines, the error codes and the refusals of the kernel come from by_status and by_code.
func TestOpPageNumbers(t *testing.T) {
	_, met := opsFixtures(t)
	var p opPage
	p.fillNumbers(met["shop.refund"])
	if len(p.Statuses) != 3 || p.Statuses[0].Status != 200 || p.Statuses[1].Class != "client error" || p.Statuses[2].Count != 72 || p.Statuses[2].Bar != 33.3 {
		t.Errorf("statuses %+v", p.Statuses)
	}
	if p.RefusedSum != 144 || len(p.Refused) != 2 || p.Refused[0].Code != "unauthorized" || p.Refused[0].Check != "sign-in" || p.Refused[1].Code != "missing_scope" {
		t.Errorf("refused %d %+v", p.RefusedSum, p.Refused)
	}
	var buy opPage
	buy.fillNumbers(met["shop.buy"])
	if buy.RefusedSum != 0 || len(buy.Codes) != 3 || buy.Codes[0].Code != "insufficient_funds" || buy.Codes[0].Status != 409 || buy.Statuses[3].Class != "server error" {
		t.Errorf("shop.buy: refused %d, codes %+v", buy.RefusedSum, buy.Codes)
	}
	var debit opPage
	debit.fillNumbers(met["wallet.debit"])
	if debit.RefusedSum != 72 || debit.Refused[0].Check != "internal only" {
		t.Errorf("wallet.debit refused %+v", debit.Refused)
	}
	var browse opPage
	browse.fillNumbers(met["shop.browse"])
	if browse.RefusedSum != 277 || browse.Refused[0].Code != "rate_limited" {
		t.Errorf("shop.browse refused %+v", browse.Refused)
	}
	var none opPage
	none.fillNumbers(opMetrics{})
	if none.Statuses != nil || none.Codes != nil || none.N.Calls != 0 {
		t.Errorf("no calls: %+v", none)
	}
}

// The table of the list: percentiles with "up to" for a screen reader, no _unmatched row, a footnote with its count,
// and no style attribute. It asks for its fragment with the same sort and filter.
func TestOpsTableTemplate(t *testing.T) {
	pages, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	cat, met := opsFixtures(t)
	delete(met, "wallet.credit")
	l := buildOpsList(cat, met, "", "", "errors", "desc")
	l.Kernel, l.Status = "eu-1", "up"
	var buf bytes.Buffer
	if err := pages["operations"].ExecuteTemplate(&buf, "ops_table", map[string]any{"L": l}); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	for _, want := range []string{
		`hx-get="/fragments/operations?dir=desc&amp;kernel=eu-1&amp;sort=errors" hx-trigger="every 10s" hx-swap="outerHTML"`,
		`<th scope="col" class="num" aria-sort="descending"><a class="sort" href="/operations?dir=asc&amp;kernel=eu-1&amp;sort=errors">Error rate<span aria-hidden="true"> ▼</span></a></th>`,
		`<a class="op-link mono" href="/operations/shop/buy?kernel=eu-1"><span class="op-feature">shop.</span>buy</a>`,
		`<span class="pill">user</span> <span class="small muted">by policy</span>`,
		`<span aria-hidden="true">≤ </span><span class="sr-only">up to </span>2.5 s`,
		`<rect class="bar-fill bad" width="14.78" height="6" rx="3"/></svg><span>23.1 %</span>`,
		`<td class="num">0</td><td class="num"><span class="muted" aria-hidden="true">–</span><span class="sr-only">no calls yet</span>`,
		`14 calls named no operation of this kernel`, `p50 and p95 are upper bounds.`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("the table has no %s", want)
		}
	}
	for _, no := range []string{` style=`, unmatchedKey, `<form`} {
		if strings.Contains(html, no) {
			t.Errorf("the table has %s", no)
		}
	}
}

// opsKernel is a fake kernel that serves the captured answers. It filters the failures by feature and op as the
// kernel does, counts the requests for each path, and records the switches of operations. With fail set, every
// admin GET but the stream answers 500. Without wallet.credit in its metrics, that operation has no calls yet.
type opsKernel struct {
	*httptest.Server
	mu    sync.Mutex
	hits  map[string]int
	puts  []string
	delay time.Duration
}

func newOpsKernel(t *testing.T, name string, fail bool) *opsKernel {
	t.Helper()
	k := &opsKernel{hits: map[string]int{}}
	files := map[string][]byte{}
	for _, f := range []string{"catalog", "limits", "policy", "features", "calls"} {
		files["/admin/"+f] = readOps(t, f+".json")
	}
	var met map[string]json.RawMessage
	_ = json.Unmarshal(readOps(t, "metrics.json"), &met)
	delete(met, "wallet.credit")
	files["/admin/metrics"], _ = json.Marshal(met)
	var fails struct {
		Keep     int              `json:"keep"`
		Failures []map[string]any `json:"failures"`
	}
	_ = json.Unmarshal(readOps(t, "failures.json"), &fails)

	k.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/admin/stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			fl := w.(http.Flusher)
			fmt.Fprintf(w, "event: hello\ndata: {\"instance_id\":%q,\"version\":\"v1.7.0\",\"config_hash\":\"abc\",\"started_at\":\"2026-12-20T11:22:20Z\"}\n\n", name)
			tick := time.NewTicker(100 * time.Millisecond)
			defer tick.Stop()
			for {
				fmt.Fprintf(w, "event: snapshot\ndata: {\"time\":%q,\"ready\":true,\"features\":[{\"name\":\"shop\",\"enabled\":true}]}\n\n", time.Now().Format(time.RFC3339Nano))
				fl.Flush()
				select {
				case <-r.Context().Done():
					return
				case <-tick.C:
				}
			}
		}
		k.mu.Lock()
		k.hits[r.URL.Path+"?"+r.URL.RawQuery]++
		delay := k.delay
		k.mu.Unlock()
		time.Sleep(delay)
		if r.Method == "PUT" && strings.HasPrefix(r.URL.Path, "/admin/operations/") {
			b, _ := io.ReadAll(r.Body)
			k.mu.Lock()
			k.puts = append(k.puts, r.Header.Get("X-Admin-Actor")+" "+r.URL.Path+" "+string(b))
			k.mu.Unlock()
			fmt.Fprint(w, `{"feature":"shop","op":"buy","enabled":false}`)
			return
		}
		if fail {
			w.WriteHeader(500)
			fmt.Fprint(w, `{"error":"storage is down"}`)
			return
		}
		if r.URL.Path == "/admin/failures" {
			q := r.URL.Query()
			out := fails
			out.Failures = nil
			for _, f := range fails.Failures {
				if f["feature"] == q.Get("feature") && f["op"] == q.Get("op") {
					out.Failures = append(out.Failures, f)
				}
			}
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		if b, ok := files[r.URL.Path]; ok {
			_, _ = w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(k.Close)
	return k
}

func (k *opsKernel) count(prefix string) int {
	k.mu.Lock()
	defer k.mu.Unlock()
	n := 0
	for p, c := range k.hits {
		if strings.HasPrefix(p, prefix) {
			n += c
		}
	}
	return n
}

func (k *opsKernel) changes() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string(nil), k.puts...)
}

// Ten people who ask at once cost one request to the kernel; the answer then stays for its TTL. forget makes the next
// ask go to the kernel again. An error stays at most errorTTL.
func TestKernelCacheSingleFlight(t *testing.T) {
	k := newOpsKernel(t, "k1", false)
	bad := newOpsKernel(t, "k2", true)
	k.delay = 150 * time.Millisecond
	fl := fleet.NewFleet(nil)
	for _, o := range []fleet.Options{{Name: "k1", URL: k.URL}, {Name: "k2", URL: bad.URL}} {
		o.Token, o.Insecure = "tok", true
		n, err := fleet.New(o)
		if err != nil {
			t.Fatal(err)
		}
		fl.Add(n)
	}
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	s := &Server{cfg: &config.Config{Dev: true}, fleet: fl, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return time.Unix(0, clock.Load()) }}
	ctx := context.Background()

	var wg sync.WaitGroup
	var bad1 atomic.Int32
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lim, err := cachedGet[limitsInfo](ctx, s, "k1", "/admin/limits", ttlLimits)
			if err != nil || lim.TimeoutMillis == nil || *lim.TimeoutMillis != 2000 {
				bad1.Add(1)
			}
		}()
	}
	wg.Wait()
	if bad1.Load() != 0 {
		t.Errorf("%d people got no limits", bad1.Load())
	}
	if n := k.count("/admin/limits"); n != 1 {
		t.Fatalf("ten people at once cost %d requests, want 1", n)
	}
	clock.Add(int64(29 * time.Second))
	_, _ = cachedGet[limitsInfo](ctx, s, "k1", "/admin/limits", ttlLimits)
	if n := k.count("/admin/limits"); n != 1 {
		t.Errorf("a fresh answer asked the kernel again: %d", n)
	}
	clock.Add(int64(2 * time.Second))
	_, _ = cachedGet[limitsInfo](ctx, s, "k1", "/admin/limits", ttlLimits)
	if n := k.count("/admin/limits"); n != 2 {
		t.Errorf("an old answer did not ask the kernel: %d", n)
	}
	s.kcache.forget("k1", "/admin/lim*")
	_, _ = cachedGet[limitsInfo](ctx, s, "k1", "/admin/limits", ttlLimits)
	if n := k.count("/admin/limits"); n != 3 {
		t.Errorf("forget did not make the next ask go to the kernel: %d", n)
	}

	// An error: the same words for everyone, kept for errorTTL only, even with a long TTL.
	if _, err := cachedGet[[]catalogFeature](ctx, s, "k2", "/admin/catalog", ttlCatalog); err == nil || err.Error() != "the kernel answered 500: storage is down" {
		t.Errorf("error: %v", err)
	}
	_, _ = cachedGet[[]catalogFeature](ctx, s, "k2", "/admin/catalog", ttlCatalog)
	clock.Add(int64(errorTTL))
	_, _ = cachedGet[[]catalogFeature](ctx, s, "k2", "/admin/catalog", ttlCatalog)
	if n := bad.count("/admin/catalog"); n != 2 {
		t.Errorf("the error was asked %d times, want 2", n)
	}
	// A kernel that is down: its good answers go, its errors stay for errorTTL.
	s.kcache.dropAnswers("k1")
	s.kcache.dropAnswers("k2")
	_, _ = cachedGet[limitsInfo](ctx, s, "k1", "/admin/limits", ttlLimits)
	_, _ = cachedGet[[]catalogFeature](ctx, s, "k2", "/admin/catalog", ttlCatalog)
	if a, b := k.count("/admin/limits"), bad.count("/admin/catalog"); a != 4 || b != 2 {
		t.Errorf("after dropAnswers: %d asks for the good answer (want 4), %d for the error (want 2)", a, b)
	}
	if _, err := cachedGet[[]catalogFeature](ctx, s, "nope", "/admin/catalog", ttlCatalog); err == nil {
		t.Error("an unknown kernel gave no error")
	}
}

// The list and the page against two fake kernels: k1 answers with the captured data, k2 answers 500 to every read.
func TestOperationsPages(t *testing.T) {
	k1, k2 := newOpsKernel(t, "k1", false), newOpsKernel(t, "k2", true)
	fl := fleet.NewFleet(nil)
	var nodes []*fleet.Node
	for _, o := range []fleet.Options{{Name: "k1", URL: k1.URL}, {Name: "k2", URL: k2.URL}} {
		o.Token, o.Insecure = "tok", true
		n, err := fleet.New(o)
		if err != nil {
			t.Fatal(err)
		}
		fl.Add(n)
		nodes = append(nodes, n)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go fl.Run(ctx)
	ts, st := testServerWith(t, fl)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !(nodes[0].State().Connected && nodes[1].State().Connected) {
		time.Sleep(20 * time.Millisecond)
	}
	viewer, vcsrf := signIn(t, ts, st, "vera", RoleViewer)
	op, csrf := signIn(t, ts, st, "olga", RoleOperator)

	page := func(c *http.Client, path string, code int, wants ...string) string {
		t.Helper()
		res, body := get(c, ts.URL, path)
		if res.StatusCode != code {
			t.Errorf("%s: %d, want %d", path, res.StatusCode, code)
		}
		for _, w := range wants {
			if !strings.Contains(body, w) {
				t.Errorf("%s has no %s", path, w)
			}
		}
		if strings.Contains(body, ` style=`) {
			t.Errorf("%s has a style attribute", path)
		}
		return body
	}

	// The list: the first connected kernel, every operation, no _unmatched, the rail marks Operations.
	body := page(viewer, "/operations", 200, `<a href="/operations" aria-current="page">`, `<option value="k1" selected>k1</option>`,
		`Operations of <a href="/kernels/k1">k1</a>`, `10 operations`, `href="/operations/shop/buy?kernel=k1"`,
		`hx-get="/fragments/operations?dir=asc&amp;kernel=k1&amp;sort=name"`, `14 calls named no operation`, `<span>Run</span><span aria-hidden="true">›</span>`)
	if strings.Contains(body, unmatchedKey) {
		t.Error("the list shows _unmatched")
	}
	// Sorted by errors, then filtered and searched: all on the server.
	body = page(viewer, "/operations?kernel=k1&sort=errors&dir=desc", 200, `aria-sort="descending"`)
	if i, j := strings.Index(body, `href="/operations/shop/refund?`), strings.Index(body, `href="/operations/shop/buy?`); i < 0 || j < 0 || i > j {
		t.Error("sorted by errors: shop.refund does not come before shop.buy")
	}
	body = page(viewer, "/operations?kernel=k1&feature=shop&q=re", 200, `2 of 10 operations`, `<option value="shop" selected>shop</option>`, `Clear the filter`)
	if strings.Contains(body, `href="/operations/shop/buy?`) || !strings.Contains(body, `href="/operations/shop/report?`) {
		t.Error("the filter shows the wrong rows")
	}
	page(viewer, "/fragments/operations?kernel=k1&sort=calls", 200, `<section class="card ops-table" id="ops-table"`, `aria-sort="descending"`)
	if _, frag := get(viewer, ts.URL, "/fragments/operations?kernel=k1"); strings.Contains(frag, "<html") {
		t.Error("the fragment has the layout")
	}
	// A kernel that answers an error: a plain message, not a 500 page. An unknown kernel: 404.
	page(viewer, "/operations?kernel=k2", 200, `The dashboard cannot read the operations of <b>k2</b>: the kernel answered 500: storage is down.`)
	page(viewer, "/operations?kernel=nope", 404, `There is no kernel with the name nope.`)

	// The slow operation: percentiles as upper bounds, the slowest call, the failures with status 504, the timeout.
	page(viewer, "/operations/shop/report?kernel=k1", 200, `<h1 id="op-title" class="mono">shop.report</h1>`,
		`<span class="value-pre">up to</span> 500 ms`, `<span class="value-pre">up to</span> 2.5 s`, `2.00 s`, `647 ms`,
		`<td class="mono">504</td><td class="mono">timeout</td>`, `2000 ms. The timeout is the same for every operation of the kernel.`,
		`hx-get="/fragments/operations/shop/report?kernel=k1" hx-trigger="every 10s"`, `The kernel keeps the last 200 failures`,
		`<a href="/operations/shop/report?kernel=k1" aria-current="page"><b>k1</b></a>`, `The kernel did not answer: the kernel answered 500: storage is down`,
		`Feature</dt><dd><a href="/features?feature=shop" class="mono">shop</a> <span class="mono">1.2.0</span>`)
	// The errors: status lines and codes; nothing refused by the kernel; the failures of this op only.
	body = page(viewer, "/operations/shop/buy?kernel=k1", 200, `23.1 %`, `60 with status 4xx, 40 with 5xx`, `<td class="mono">insufficient_funds</td>`,
		`No call has a code that the checks of the kernel give.`, `<span class="mono">ea3d00f9dc745e5f</span>`,
		`<span class="mono">item</span> <span class="muted">string</span>, <span class="mono">amount</span> <span class="muted">int</span>`,
		`No other feature called this operation since the kernel started.`)
	if strings.Contains(body, "orders_down</td><td class=\"num\">") && strings.Contains(body, ">place<") {
		t.Error("the failures of shop.buy show another operation")
	}
	// Refusals: counts by code, with the honest note.
	page(viewer, "/operations/shop/refund?kernel=k1", 200, `Refused by the kernel`, `144 of 216 calls`, `<span class="mono">401 unauthorized</span>`,
		`<td>sign-in</td>`, `The caller needs <span class="mono">payments:refund</span>.`, `the kernel cannot tell the two apart`, `503 overloaded`)
	page(viewer, "/operations/shop/browse?kernel=k1", 200, `20 calls a second, burst 10. This rule is for this operation only.`, `<span class="mono">429 rate_limited</span>`)
	page(viewer, "/operations/orders/place?kernel=k1", 200, `<td class="mono">shop</td><td class="num">348</td><td class="num">0</td><td class="num">16</td><td class="num">11 ms</td>`,
		`The kernel records the calling feature, not the calling operation.`)
	page(viewer, "/operations/wallet/balance?kernel=k1", 200, `Adds the scopes <span class="mono">wallet:read</span>.`, `sha256 <span class="mono">c3f9e0bcfb77</span>`)
	page(viewer, "/operations/orders/list?kernel=k1", 200, `Raises the access to user.`, `The policy file raised it from public.`)
	// An operation with no calls yet.
	page(viewer, "/operations/wallet/credit?kernel=k1", 200, `No calls yet. The kernel counts each call by its status.`, `<span class="sr-only">no calls yet</span>`, `X-Reason`)
	page(viewer, "/fragments/operations/shop/buy?kernel=k1", 200, `<div class="op-body" id="op-body"`)

	// A kernel that answers 500: plain messages and the compare strip, never a 500 page.
	page(viewer, "/operations/shop/buy?kernel=k2", 200, `The dashboard cannot read the catalog of k2: the kernel answered 500: storage is down.`, `Compare kernels`)
	// An operation that the kernel does not have: 404, and the kernel never hears the made-up name.
	page(viewer, "/operations/shop/nope?kernel=k1", 404, `k1 has no operation shop.nope.`, `k1 does not have this operation.`)
	if n := k1.count("/admin/failures?feature=shop&limit=20&op=nope"); n != 0 {
		t.Errorf("the kernel got %d asks for the failures of a made-up operation", n)
	}

	// The switch: a viewer sees the state and no form; an operator gets the form, with a confirm step to turn off.
	body = page(viewer, "/operations/shop/buy?kernel=k1", 200, `Your role cannot switch it.`)
	if strings.Contains(body, `action="/act/operation-set"`) || strings.Contains(body, `Confirm turn off`) {
		t.Error("a viewer sees the switch")
	}
	body = page(op, "/operations/shop/buy?kernel=k1", 200, `<form method="post" action="/act/operation-set" class="op-switch-form">`,
		`<input type="hidden" name="p_feature" value="shop">`, `<input type="hidden" name="p_op" value="buy">`, `<input type="hidden" name="kernels" value="k1">`,
		`<input type="hidden" name="from" value="operation">`, `name="csrf" value="`+csrf+`"`, `The change goes to k1 only, with your name.`)
	details, confirm, closeDetails := strings.Index(body, `<details class="confirm">`), strings.Index(body, `>Confirm turn off</button>`), strings.Index(body, `</details>`)
	if details < 0 || !(details < confirm && confirm < closeDetails) {
		t.Error("Confirm turn off is not inside the details")
	}
	change := url.Values{"p_feature": {"shop"}, "p_op": {"buy"}, "kernels": {"k1"}, "from": {"operation"}, "body": {`{"enabled": false}`}}
	if res := post(op, ts.URL, "/act/operation-set", change); res.StatusCode != 403 {
		t.Errorf("without csrf: %d", res.StatusCode)
	}
	if res := post(viewer, ts.URL, "/act/operation-set", withCSRF(change, vcsrf)); res.StatusCode != 403 {
		t.Errorf("a viewer switched an operation: %d", res.StatusCode)
	}
	if len(k1.changes()) != 0 {
		t.Fatal("the kernel got a change that the dashboard refused")
	}
	catalogAsks := k1.count("/admin/catalog")
	res, body := postBody(op, ts.URL, "/act/operation-set", withCSRF(change, csrf))
	if res.StatusCode != 200 {
		t.Fatalf("switch: %d", res.StatusCode)
	}
	if got := k1.changes(); len(got) != 1 || got[0] != `olga /admin/operations/shop/buy {"enabled": false}` {
		t.Errorf("k1 got %q", got)
	}
	for _, want := range []string{`<h2 id="result-title">Turn off shop.buy</h2>`, `<b>1 of 1 kernel</b> accepted the change.`, `<h1 id="op-title" class="mono">shop.buy</h1>`, `<a href="/operations" aria-current="page">`} {
		if !strings.Contains(body, want) {
			t.Errorf("the result page has no %s", want)
		}
	}
	if k1.count("/admin/catalog") == catalogAsks {
		t.Error("the page did not read the catalog again after the switch")
	}
	if rows, err := st.ListAudit(ctx, "olga", "act.operation-set", 5); err != nil || len(rows) != 1 || rows[0].Target != "/admin/operations/shop/buy" {
		t.Errorf("audit: %v %+v", err, rows)
	}
}
