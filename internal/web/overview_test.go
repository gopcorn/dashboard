package web

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gopcorn/dashboard/internal/fleet"
)

// hello gives a state a version and a config, as the first event of its stream does.
func hello(st fleet.State, version, config string) fleet.State {
	st.Hello.Version, st.Hello.ConfigHash = version, config
	return st
}

// history gives a state one point a second with these call rates (5xx is a tenth of the calls), and the last one as its total.
func history(st fleet.State, calls ...float64) fleet.State {
	t0 := time.Unix(1_700_000_000, 0)
	for i, c := range calls {
		st.History = append(st.History, fleet.Point{T: t0.Add(time.Duration(i) * time.Second), Rate: fleet.Rate{Calls: c, C5: c / 10}})
	}
	if len(calls) > 0 {
		st.Total = st.History[len(st.History)-1].Rate
	}
	return st
}

func downState(name, lastError string) fleet.State {
	return fleet.State{Name: name, LastError: lastError}
}

func TestHealthOf(t *testing.T) {
	now := time.Now()
	a, b := hello(up("a", now, 0), "v1", "cfg1"), hello(up("b", now, 0), "v1", "cfg1")
	see := func(class, icon, title string) banner {
		return banner{Class: class, Icon: icon, Title: title, Href: "#attention", Link: "See what needs attention"}
	}
	for _, tc := range []struct {
		name   string
		states []fleet.State
		want   banner
	}{
		{"all up and nothing else", []fleet.State{a, b}, banner{Class: "ok", Icon: "check", Title: "All kernels are healthy"}},
		{"one down", []fleet.State{a, b, downState("c", "connection refused")}, see("bad", "alert", "1 of 3 kernels is down")},
		{"two down", []fleet.State{a, downState("b", ""), downState("c", "")}, see("bad", "alert", "2 of 3 kernels are down")},
		{"the only kernel down", []fleet.State{downState("c", "")}, see("bad", "alert", "1 of 1 kernel is down")},
		{"alerts only", []fleet.State{hello(up("a", now, 2), "v1", "cfg1"), b}, see("bad", "alert", "All kernels are up. 1 thing needs attention")},
		{"drift only", []fleet.State{a, b, hello(up("c", now, 0), "v1", "cfg2")}, see("warn", "warn", "All kernels are up. 1 thing needs attention")},
		{"stale only", []fleet.State{a, hello(up("s", now.Add(-9*time.Second), 0), "v1", "cfg1")}, see("warn", "warn", "1 of 2 kernels is not up")},
		{"down and stale", []fleet.State{a, downState("d", ""), hello(up("s", now.Add(-9*time.Second), 0), "v1", "cfg1")}, see("bad", "alert", "2 of 3 kernels are not up")},
		{"no kernels set up", nil, banner{Icon: "info", Title: "No kernels are set up", Href: docsKernels, Link: "Read how to set up kernels"}},
	} {
		if got := buildFleet(tc.states, now).Health; got != tc.want {
			t.Errorf("%s:\ngot  %+v\nwant %+v", tc.name, got, tc.want)
		}
	}
}

func TestAttentionList(t *testing.T) {
	now := time.Now()
	ready := func(st fleet.State) fleet.State { return hello(st, "v1", "cfg-aaaa-bbbb-cccc") }
	draining := ready(up("d", now, 0))
	draining.Snap.Draining = true
	notReady := ready(up("f", now, 0))
	notReady.Snap.Ready = false
	circuits := ready(up("g", now, 0, fleet.FeatureTotals{Name: "pay", Circuit: "open"}, fleet.FeatureTotals{Name: "ship", Circuit: "half-open"}, fleet.FeatureTotals{Name: "ok", Circuit: "closed"}))
	v := buildFleet([]fleet.State{
		ready(up("a", now, 1)),
		downState("b", "dial tcp: connection refused"),
		ready(up("c", now.Add(-10*time.Second), 3)), // stale: its alerts do not count
		draining,
		hello(up("e", now, 0), "v2", "cfg-other"),
		notReady,
		circuits,
	}, now)
	want := []attention{
		{Kind: "down", Class: "bad", Kernel: "b", Text: "b is down.", Detail: "dial tcp: connection refused", Href: "/kernels/b", Link: "Open b"},
		{Kind: "alerts", Class: "bad", Kernel: "a", Text: "1 alert fires on a.", Detail: "The alerts page shows which rule fires.", Href: "/alerts", Link: "Open the alerts"},
		{Kind: "circuit", Class: "bad", Kernel: "g", Text: "The circuit of pay is open on g.", Detail: "The kernel refuses the calls to this feature for a short time.", Href: "/features?feature=pay", Link: "Open pay"},
		{Kind: "circuit", Class: "warn", Kernel: "g", Text: "The circuit of ship is half-open on g.", Detail: "The kernel lets a few calls through to test the feature.", Href: "/features?feature=ship", Link: "Open ship"},
		{Kind: "stale", Class: "warn", Kernel: "c", Text: "c sends no numbers.", Detail: "No numbers came for 10 seconds.", Href: "/kernels/c", Link: "Open c"},
		{Kind: "not ready", Class: "bad", Kernel: "f", Text: "f is not ready.", Detail: "The kernel is not ready to take calls.", Href: "/kernels/f", Link: "Open f"},
		{Kind: "draining", Class: "warn", Kernel: "d", Text: "d is draining.", Detail: "The kernel is draining: it takes no new calls.", Href: "/kernels/d", Link: "Open d"},
		{Kind: "differs", Class: "warn", Kernel: "e", Text: "e runs another version and config than most kernels.", Detail: "Most kernels run v1 with config cfg-aaaa-b.", Href: "/kernels/e", Link: "Open e"},
	}
	if len(v.Attention) != len(want) {
		t.Fatalf("got %d items, want %d: %+v", len(v.Attention), len(want), v.Attention)
	}
	for i := range want {
		if v.Attention[i] != want[i] {
			t.Errorf("item %d:\ngot  %+v\nwant %+v", i, v.Attention[i], want[i])
		}
	}
	if v.Health.Title != "4 of 7 kernels are not up" {
		t.Errorf("banner title %q", v.Health.Title)
	}
	// A down kernel with no error text still says why.
	if r := buildFleet([]fleet.State{downState("x", "")}, now).Rows[0]; r.Reason != "The dashboard cannot reach this kernel." {
		t.Errorf("reason %q", r.Reason)
	}
	if got := buildFleet([]fleet.State{ready(up("a", now, 0))}, now).Attention; len(got) != 0 {
		t.Errorf("a healthy fleet has items: %+v", got)
	}

	// The operations that fail often in the stored hour come after the kernels that are down, the alerts and the circuits.
	st := stripView{HasData: true, Covered: "1 hour", Ops: []metricsRow{
		{Name: "shop.buy", Label: "shop.buy", Err: 0.08, High: true},
		{Name: "shop.list", Label: "shop.list", Err: 0.5}, // not high: too few calls
	}}
	got := withErrorOps(v.Attention, st)
	if len(got) != len(want)+1 || got[4] != (attention{Kind: "errors", Class: "bad", Text: "shop.buy fails often.",
		Detail: "8 % of its calls in the last hour ended with a server error.", Href: "/metrics?kernel=all&op=shop.buy&range=1h", Link: "Open the metrics"}) || got[3] != want[3] || got[5] != want[4] {
		t.Errorf("with the operations: %+v", got)
	}
	if got := withErrorOps(nil, st); len(got) != 1 {
		t.Errorf("only an operation: %+v", got)
	}
}

func TestFleetNumbers(t *testing.T) {
	now := time.Now()
	a := history(hello(up("a", now, 2), "v1", "cfg1"), 1, 2, 3)
	b := history(hello(up("b", now, 0), "v1", "cfg2"), 10, 20)
	c := history(hello(up("c", now, 1), "v1", "cfg1"), 4, 5, 6, 7)
	down := history(downState("d", "refused"), 100, 100, 100) // its old numbers do not count
	v := buildFleet([]fleet.State{a, b, c, down}, now)
	if v.Up != 3 || v.Total != 4 || v.Firing != 3 || v.Drift != 1 {
		t.Errorf("up %d total %d firing %d drift %d", v.Up, v.Total, v.Firing, v.Drift)
	}
	if v.Calls != 30 || v.C5 < 2.99 || v.C5 > 3.01 {
		t.Errorf("calls %v 5xx %v", v.Calls, v.C5)
	}
	// sumTrend aligns the series at the newest point: c 4 5 6 7, a 1 2 3, b 10 20.
	calls := func(p fleet.Point) float64 { return p.Rate.Calls }
	if tr := sumTrend([][]fleet.Point{a.History, b.History, c.History}, trendPoints, calls); fmt.Sprint(tr) != "[4 6 18 30]" {
		t.Errorf("calls trend %v", tr)
	}
	long := make([]float64, 200)
	for i := range long {
		long[i] = float64(i)
	}
	if tr := sumTrend([][]fleet.Point{history(up("l", now, 0), long...).History}, trendPoints, calls); len(tr) != trendPoints || tr[0] != 80 || tr[trendPoints-1] != 199 {
		t.Errorf("long trend: %d points, from %v to %v", len(tr), tr[0], tr[len(tr)-1])
	}
	if tr := sumTrend(nil, trendPoints, calls); len(tr) != 0 {
		t.Errorf("trend with no kernel: %v", tr)
	}
}

// The key numbers: what each reads, and a dash with a reason when there is nothing to show.
func TestOverviewKPIs(t *testing.T) {
	now := time.Now()
	kpis := func(states []fleet.State, x overviewExtra) map[string]kpiView {
		out := map[string]kpiView{}
		for _, k := range buildOverview(states, now, x).KPIs {
			out[k.Label] = k
		}
		return out
	}
	check := func(name string, got kpiView, value, sub, class string) {
		t.Helper()
		if got.Value != value || got.Sub != sub || got.Class != class {
			t.Errorf("%s: %+v, want %q %q %q", name, got, value, sub, class)
		}
	}
	// An idle kernel: no calls, no stored minutes, no numbers of the kernel yet.
	idle := up("a", now, 0)
	idle.Snap.UptimeSeconds = 125
	idle.History = []fleet.Point{{T: now}, {T: now}}
	k := kpis([]fleet.State{idle}, overviewExtra{Strip: stripView{Enabled: true}})
	check("health", k["Health"], "All up", "1 kernel · up for 2m 5s", "ok")
	check("rate", k["Requests per second"], "0", "Live, from the kernels that are up.", "")
	check("errors", k["Error rate"], "", "No calls in the last 5 minutes.", "")
	check("p95", k["p95 latency"], "", "No numbers yet.", "")
	// The kernel answered, with no calls.
	k = kpis([]fleet.State{idle}, overviewExtra{Metrics: map[string]map[string]opMetrics{"a": {"shop.buy": {}}}})
	check("p95, kernel with no calls", k["p95 latency"], "", "No calls since the kernel started.", "")

	// Calls: 10 a second, a tenth of them server errors; the kernel numbers since the start give the p95.
	busy := history(hello(up("a", now, 0), "v1", "c"), 10, 10, 10, 10)
	busy.Snap.UptimeSeconds = 3700
	old := history(hello(up("b", now, 0), "v1", "c"), 1)
	old.Snap.UptimeSeconds = 90000
	x := overviewExtra{Metrics: map[string]map[string]opMetrics{
		"a": {"shop.buy": {Calls: 5, P95: 0.05}, "shop.list": {Calls: 2, P95: 0.25}, unmatchedKey: {Calls: 9, P95: 10}},
		"b": {"shop.buy": {Calls: 1, P95: 0.01}},
	}}
	k = kpis([]fleet.State{busy, old}, x)
	check("health, two", k["Health"], "All up", "2 kernels · the oldest is up for 1d 1h", "ok")
	check("rate, two", k["Requests per second"], "11.0", "Live, from the kernels that are up.", "")
	check("errors, high", k["Error rate"], "10 %", "Server errors (5xx), last 5 minutes.", "bad")
	check("p95, since start", k["p95 latency"], "≤ 250 ms", "The slowest operation since the kernels started.", "")

	// The stored hour: the p95 and the trend of the rate come from it.
	x.Strip = stripView{Enabled: true, HasData: true, Rate: 10, Covered: "14 minutes", P95: pctView{Text: "≈ 37 ms", OK: true}}
	k = kpis([]fleet.State{busy, old}, x)
	check("rate, trend", k["Requests per second"], "11.0", "10 % more than the mean of the last 14 minutes.", "")
	check("p95, stored", k["p95 latency"], "≈ 37 ms", "From the stored minutes of the last 14 minutes.", "")
	x.Strip.Rate, x.Strip.Covered = 22, "1 hour"
	check("rate, less", kpis([]fleet.State{busy, old}, x)["Requests per second"], "11.0", "50 % less than the mean of the last hour.", "")
	x.Strip.Rate = 11.05
	check("rate, same", kpis([]fleet.State{busy, old}, x)["Requests per second"], "11.0", "The same as the mean of the last hour.", "")

	// Kernels that are not up.
	k = kpis([]fleet.State{busy, downState("d", "")}, overviewExtra{})
	check("health, one down", k["Health"], "1 of 2 up", "2 kernels · up for 1h 1m", "warn")
	k = kpis([]fleet.State{downState("d", "")}, overviewExtra{})
	check("health, none up", k["Health"], "0 of 1 up", "1 kernel · no kernel is up", "bad")
	check("rate, none up", k["Requests per second"], "", "No kernel is up.", "")
	check("errors, none up", k["Error rate"], "", "No kernel is up.", "")
	check("p95, none up", k["p95 latency"], "", "No kernel is up.", "")
	check("health, none", kpis(nil, overviewExtra{})["Health"], "", "No kernels are set up.", "")
}

func TestBusiestOperations(t *testing.T) {
	now := time.Now()
	a, b := up("a", now, 0), up("b", now, 0)
	// Before the first stored minute: the totals since the start, added over the kernels that are up.
	x := overviewExtra{Strip: stripView{Enabled: true}, Metrics: map[string]map[string]opMetrics{
		"a": {"shop.buy": {Calls: 100, ByStatus: map[int]int64{200: 90, 500: 10}, P95: 0.05}, "shop.list": {Calls: 7, P95: 0.01}, unmatchedKey: {Calls: 900}, "shop.idle": {}},
		"b": {"shop.buy": {Calls: 50, ByStatus: map[int]int64{200: 50}, P95: 0.1}, "pay.in": {Calls: 7, P95: 20}},
	}}
	bv := busyOf(buildFleet([]fleet.State{a, b}, now), x)
	want := []busyRow{
		{Label: "shop.buy", Href: "/operations/shop/buy", Calls: "150", Err: "6.7 %", High: true, P95: "≤ 100 ms"},
		{Label: "pay.in", Href: "/operations/pay/in?kernel=b", Calls: "7", Err: "0 %", P95: "over 5 s"},
		{Label: "shop.list", Href: "/operations/shop/list?kernel=a", Calls: "7", Err: "0 %", P95: "≤ 10 ms"},
	}
	if bv.CallsHead != "Calls" || len(bv.Rows) != len(want) || !strings.HasPrefix(bv.Foot, "Totals since the kernel started.") {
		t.Fatalf("since the start: %+v", bv)
	}
	for i := range want {
		got := bv.Rows[i]
		got.P95Note = ""
		if got != want[i] {
			t.Errorf("row %d: %+v, want %+v", i, got, want[i])
		}
	}
	// The stored hour: the first 5 operations by calls, the calls to no operation left out.
	var ops []metricsRow
	for i, name := range []string{"a", "b", "c", "d", "e", "f"} {
		ops = append(ops, metricsRow{Name: "s." + name, Feature: "s", Op: name, Label: "s." + name, Calls: int64(60 - i), Rate: float64(6-i) / 10, P95: pctView{Text: "≈ 5 ms", OK: true}})
	}
	ops = append([]metricsRow{{Name: unmatchedKey + "." + unmatchedKey, Label: unmatchedKey, Calls: 900}}, ops...)
	bv = busyOf(buildFleet([]fleet.State{a}, now), overviewExtra{Strip: stripView{HasData: true, Covered: "1 hour", Ops: ops}})
	if bv.CallsHead != "Calls/s" || len(bv.Rows) != busyRows || bv.Rows[0] != (busyRow{Label: "s.a", Href: "/operations/s/a", Calls: "0.60", Err: "0 %", P95: "≈ 5 ms"}) ||
		bv.Rows[4].Label != "s.e" || bv.Foot != "From the stored minutes of the last hour, all kernels." {
		t.Errorf("stored: %+v", bv)
	}
	// Empty: say why.
	for _, tc := range []struct {
		name   string
		states []fleet.State
		x      overviewExtra
		want   string
	}{
		{"no kernels", nil, overviewExtra{}, "No kernels are set up."},
		{"no answer yet", []fleet.State{a}, overviewExtra{}, "No calls yet."},
		{"no calls", []fleet.State{a}, overviewExtra{Metrics: map[string]map[string]opMetrics{"a": {"shop.buy": {}}}}, "No calls since the kernel started."},
		{"only calls to no operation", []fleet.State{a}, overviewExtra{Strip: stripView{HasData: true, Ops: ops[:1]}}, "No calls to an operation in the last hour."},
	} {
		if bv := busyOf(buildFleet(tc.states, now), tc.x); len(bv.Rows) != 0 || bv.Empty != tc.want {
			t.Errorf("%s: %+v", tc.name, bv)
		}
	}
}

// The live part as the stream draws it: the health line, the key numbers, and out of band the list and the table.
func TestOverviewLiveDrawing(t *testing.T) {
	now := time.Now()
	pages, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	draw := func(o overviewView) string {
		var buf bytes.Buffer
		if err := pages["overview"].ExecuteTemplate(&buf, "overview_live", map[string]any{"O": o, "OOB": true}); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	a := history(hello(up("a", now, 2), "v1", "cfg1"), 1, 2, 3)
	b := history(hello(up("b", now, 0), "v1", "cfg2"), 10, 20)
	c := history(hello(up("c", now, 1), "v1", "cfg1"), 4, 5, 6, 7)
	down := history(downState("d", "refused"), 100, 100, 100)
	html := draw(buildOverview([]fleet.State{a, b, c, down}, now, overviewExtra{}))
	for _, want := range []string{
		`<div class="banner bad health">`, `<b class="banner-title" data-announce="fleet">1 of 4 kernels is down</b> <a href="#attention">See what needs attention</a>`,
		`<section class="tiles kpis" aria-label="Key numbers">`, `<div class="tile warn">`, `<span class="label">Health</span>`, `<span class="value">3 of 4 up</span>`,
		`<span class="label">Requests per second</span>`, `<span class="value">30.0</span>`,
		`<span class="value">10 %</span>`, // 5xx: a tenth of the calls
		`<span class="label">p95 latency</span>`, `<span class="value"><span class="muted" aria-hidden="true">–</span><span class="sr-only">no value</span></span>`, `<span class="sub">No numbers yet.</span>`,
		`<section class="card attention" id="attention" aria-labelledby="attention-title" hx-swap-oob="true">`,
		`<section class="card fleet-table" id="fleet-table" aria-labelledby="fleet-table-title" hx-swap-oob="true">`,
		`<span class="pill s" data-s="down">down</span><div class="reason small">refused</div>`, `<a href="/kernels/b"><b>b</b></a>`,
		`<span class="pill bad">down</span><div class="list-main"><span>d is down.</span><span class="muted small">refused</span></div><a class="list-link" href="/kernels/d">Open d</a>`,
		`<span>2 alerts fire on a.</span>`, `<span>1 alert fires on c.</span>`, `<span>b runs another config than most kernels.</span>`,
		`<span class="muted small">4 items</span>`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("the live part has no %s", want)
		}
	}
	for _, no := range []string{`style=`, `recent-changes`, `busiest`, `Nothing needs attention.`, `>0 %<`} {
		if strings.Contains(html, no) {
			t.Errorf("the live part has %s", no)
		}
	}
	// An idle kernel: a dash, not 0 %, for the error rate.
	idle := hello(up("a", now, 0), "v1", "c")
	idle.History = []fleet.Point{{T: now}, {T: now}}
	calm := draw(buildOverview([]fleet.State{idle}, now, overviewExtra{}))
	for _, want := range []string{`<div class="banner ok health">`, `All kernels are healthy</b></p>`, `<div class="tile ok">`, `<span class="value">All up</span>`,
		`<span class="label">Error rate</span>
    <span class="value"><span class="muted" aria-hidden="true">–</span><span class="sr-only">no value</span></span>
    <span class="sub">No calls in the last 5 minutes.</span>`, `<p class="empty">Nothing needs attention.</p>`} {
		if !strings.Contains(calm, want) {
			t.Errorf("the idle fleet has no %s", want)
		}
	}
	if strings.Contains(calm, "%") {
		t.Error("the idle fleet shows a share")
	}
	empty := draw(buildOverview(nil, now, overviewExtra{}))
	for _, want := range []string{`<div class="banner health">`, `No kernels are set up`, `<a href="` + docsKernels + `">Read how to set up kernels</a>`, `<p class="empty">Add kernels to the file that <code>DASHBOARD_KERNELS_FILE</code> names`, `Nothing needs attention.`} {
		if !strings.Contains(empty, want) {
			t.Errorf("the empty fleet has no %s", want)
		}
	}
}
