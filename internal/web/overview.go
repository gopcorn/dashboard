package web

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gopcorn/dashboard/internal/fleet"
	"github.com/gopcorn/dashboard/internal/store"
)

// ---------- the overview: the home page ----------

// The overview answers four questions on one screen: is the fleet healthy, is it slower, what needs a person,
// and what changed. The live stream (/live/fleet) draws the health line, the key numbers, the "Needs attention"
// list, the "Latest errors and changes" list and the kernels table every second. It reads only memory: the fleet,
// and the newest answers of the short caches. The traffic card reads the database once, with the page. The
// busiest operations card asks for /fragments/busiest every 30 seconds; that read fills the caches that the live
// stream uses. The latest entries take the last read of the audit log; an old read starts a new one in the
// background, at most once every 10 seconds (logs.go).

// errPoints is the window of the error rate: 5 minutes, one point a second.
const errPoints = 300

// busyRows is the number of operations in the busiest operations card.
const busyRows = 5

// kpiView is one card of the key numbers.
type kpiView struct {
	Label string
	Value string // "" when there is no value: the card shows a dash
	Sub   string // one line: what the number reads from
	Class string // ok, warn, bad or ""
	Icon  string // a name for the "icon" template
	Area  string // the colour of the part of the dashboard that the number belongs to (.part in components.css)
}

// overviewExtra is what the overview reads besides the fleet: the stored last hour, and, while it has no
// rows, the numbers of each kernel since its start (GET /admin/metrics, through the short cache).
type overviewExtra struct {
	Strip   stripView
	Metrics map[string]map[string]opMetrics // by kernel; a kernel that did not answer is not in it
}

// overviewView is the part of the overview that the live stream draws.
type overviewView struct {
	V    fleetView // its Attention list also has the operations that fail often
	KPIs []kpiView
}

// buildOverview makes the live part of the overview.
func buildOverview(states []fleet.State, now time.Time, x overviewExtra) overviewView {
	v := buildFleet(states, now)
	v.Attention = withErrorOps(v.Attention, x.Strip)
	v.Health = healthOf(v)
	kpis := []kpiView{healthKPI(v), rateKPI(v, x.Strip), errorKPI(v), latencyKPI(v, x)}
	// The icon and its colour say where a number comes from: the kernels, Operations, Logs (failed calls), Metrics.
	for i, a := range [][2]string{{"fleet", "blue"}, {"operations", "teal"}, {"logs", "amber"}, {"metrics", "green"}} {
		kpis[i].Icon, kpis[i].Area = a[0], a[1]
	}
	return overviewView{V: v, KPIs: kpis}
}

// lastSpan is "last hour" or "last 14 minutes", for a sentence.
func lastSpan(covered string) string {
	if covered == "1 hour" || covered == "" {
		return "last hour"
	}
	return "last " + covered
}

// leText says a percentile of the kernel, which is the upper bound of a bucket: "≤ 50 ms", or "over 5 s".
func leText(sec float64) string {
	if sec >= lastBound {
		return "over 5 s"
	}
	return "≤ " + fmtBound(sec)
}

// withErrorOps adds the operations with a high error rate in the stored last hour (the rule of the metrics
// page) to the list. They come after the kernels that are down, the alerts and the circuits.
func withErrorOps(list []attention, st stripView) []attention {
	var ops []attention
	for _, r := range st.Ops {
		if !r.High {
			continue
		}
		ops = append(ops, attention{Kind: "errors", Class: "bad", Text: r.Label + " fails often.",
			Detail: fmtShare(r.Err) + " of its calls in the " + lastSpan(st.Covered) + " ended with a server error.",
			Href:   metricsHref(r.Name), Link: "Open the metrics"})
	}
	if len(ops) == 0 {
		return list
	}
	i := 0
	for i < len(list) && (list[i].Kind == "down" || list[i].Kind == "alerts" || list[i].Kind == "circuit") {
		i++
	}
	out := append(append([]attention{}, list[:i]...), ops...)
	return append(out, list[i:]...)
}

func healthKPI(v fleetView) kpiView {
	k := kpiView{Label: "Health"}
	if v.Total == 0 {
		k.Sub = "No kernels are set up."
		return k
	}
	longest := -1.0
	for _, r := range v.Rows {
		if r.Status == "up" {
			longest = math.Max(longest, r.S.Snap.UptimeSeconds)
		}
	}
	switch {
	case v.Up == v.Total:
		k.Value, k.Class = "All up", "ok"
	case v.Up == 0:
		k.Value, k.Class = fmt.Sprintf("0 of %d up", v.Total), "bad"
	default:
		k.Value, k.Class = fmt.Sprintf("%d of %d up", v.Up, v.Total), "warn"
	}
	kernels := plural(v.Total, "kernel", "kernels")
	switch {
	case longest < 0:
		k.Sub = kernels + " · no kernel is up"
	case v.Up == 1:
		k.Sub = kernels + " · up for " + fmtUptime(longest)
	default:
		k.Sub = kernels + " · the oldest is up for " + fmtUptime(longest)
	}
	return k
}

// rateKPI is the live rate of calls, with its change against the mean of the stored last hour.
func rateKPI(v fleetView, st stripView) kpiView {
	k := kpiView{Label: "Requests per second"}
	if v.Up == 0 {
		k.Sub = "No kernel is up."
		return k
	}
	k.Value = fmtRate(v.Calls)
	if !st.HasData || st.Rate <= 0 {
		k.Sub = "Live, from the kernels that are up."
		return k
	}
	d := (v.Calls - st.Rate) / st.Rate * 100
	span := lastSpan(st.Covered)
	switch {
	case math.Abs(d) < 1:
		k.Sub = "The same as the mean of the " + span + "."
	case d > 0:
		k.Sub = trimNum(d, 0) + " % more than the mean of the " + span + "."
	default:
		k.Sub = trimNum(-d, 0) + " % less than the mean of the " + span + "."
	}
	return k
}

// errorKPI is the share of server errors in the last 5 minutes of the kernels that are up, from memory.
func errorKPI(v fleetView) kpiView {
	k := kpiView{Label: "Error rate"}
	if v.Up == 0 {
		k.Sub = "No kernel is up."
		return k
	}
	var hist [][]fleet.Point
	for _, r := range v.Rows {
		if r.Status == "up" {
			hist = append(hist, r.S.History)
		}
	}
	calls, c5 := 0.0, 0.0
	for _, x := range sumTrend(hist, errPoints, func(p fleet.Point) float64 { return p.Rate.Calls }) {
		calls += x
	}
	for _, x := range sumTrend(hist, errPoints, func(p fleet.Point) float64 { return p.Rate.C5 }) {
		c5 += x
	}
	if calls < 0.5 { // a share of no calls is not 0 %
		k.Sub = "No calls in the last 5 minutes."
		return k
	}
	k.Value, k.Sub = fmtShare(c5/calls), "Server errors (5xx), last 5 minutes."
	if highErrorRate(int64(math.Round(calls)), int64(math.Round(c5))) {
		k.Class = "bad"
	}
	return k
}

// latencyKPI is the p95 of the stored last hour. Before the first stored minute, it is the highest p95 of
// the operations since the start of each kernel, as the operations page shows them.
func latencyKPI(v fleetView, x overviewExtra) kpiView {
	k := kpiView{Label: "p95 latency"}
	if st := x.Strip; st.HasData {
		if st.P95.OK {
			k.Value, k.Sub = st.P95.Text, "From the stored minutes of the "+lastSpan(st.Covered)+"."
		} else {
			k.Sub = st.P95.Note
		}
		return k
	}
	best, known, kernels := -1.0, false, 0
	for _, r := range v.Rows {
		m, ok := x.Metrics[r.S.Name]
		if r.Status != "up" || !ok {
			continue
		}
		known = true
		kernels++
		for name, om := range m {
			if name != unmatchedKey && om.Calls > 0 {
				best = math.Max(best, om.P95)
			}
		}
	}
	switch {
	case best >= 0 && kernels > 1:
		k.Value, k.Sub = leText(best), "The slowest operation since the kernels started."
	case best >= 0:
		k.Value, k.Sub = leText(best), "The slowest operation since the kernel started."
	case known:
		k.Sub = "No calls since the kernel started."
	case v.Up == 0:
		k.Sub = "No kernel is up."
	default:
		k.Sub = "No numbers yet."
	}
	return k
}

// ---------- the busiest operations ----------

type busyRow struct {
	Label, Href  string
	Calls        string
	Err          string
	High         bool
	P95, P95Note string
}

type busyView struct {
	Rows      []busyRow
	CallsHead string // "Calls/s" for the stored hour, "Calls" for the totals since the start
	Foot      string // where the numbers come from
	Empty     string // instead of the table, when there are no rows
}

// opHref is the page of one operation; kernel may be "".
func opHref(feature, op, kernel string) string {
	h := "/operations/" + url.PathEscape(feature) + "/" + url.PathEscape(op)
	if kernel != "" {
		h += "?kernel=" + url.QueryEscape(kernel)
	}
	return h
}

// busyOf gives the operations with the most calls: in the stored last hour, or, before the first stored
// minute, since the start of the kernels that are up.
func busyOf(v fleetView, x overviewExtra) busyView {
	if st := x.Strip; st.HasData {
		b := busyView{CallsHead: "Calls/s", Foot: "From the stored minutes of the " + lastSpan(st.Covered) + ", all kernels."}
		for _, r := range st.Ops {
			if r.Label == unmatchedKey || r.Calls <= 0 {
				continue
			}
			b.Rows = append(b.Rows, busyRow{Label: r.Label, Href: opHref(r.Feature, r.Op, ""), Calls: fmtRate(r.Rate), Err: fmtShare(r.Err),
				High: r.High, P95: r.P95.Text, P95Note: r.P95.Note})
			if len(b.Rows) == busyRows {
				break
			}
		}
		if len(b.Rows) == 0 {
			b.Empty = "No calls to an operation in the " + lastSpan(st.Covered) + "."
		}
		return b
	}
	b := busyView{CallsHead: "Calls", Foot: "Totals since the kernel started. The dashboard stores one row a minute, so the last hour shows soon."}
	if !x.Strip.Enabled {
		b.Foot = "Totals since the kernel started. History is switched off, so there is no stored hour."
	}
	type agg struct {
		feature, op, name string
		calls, e5         int64
		p95               float64
		kernels           []string
	}
	by := map[string]*agg{}
	known := false
	for _, r := range v.Rows {
		m, ok := x.Metrics[r.S.Name]
		if r.Status != "up" || !ok {
			continue
		}
		known = true
		for name, om := range m {
			f, o, ok := strings.Cut(name, ".")
			if name == unmatchedKey || om.Calls <= 0 || !ok {
				continue
			}
			a := by[name]
			if a == nil {
				a = &agg{feature: f, op: o, name: name}
				by[name] = a
			}
			a.calls += om.Calls
			a.e5 += numbersOf(om).C5
			a.p95 = math.Max(a.p95, om.P95)
			a.kernels = append(a.kernels, r.S.Name)
		}
	}
	list := make([]*agg, 0, len(by))
	for _, a := range by {
		list = append(list, a)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].calls != list[j].calls {
			return list[i].calls > list[j].calls
		}
		return list[i].name < list[j].name
	})
	for _, a := range head(list, busyRows) {
		k := ""
		if len(a.kernels) == 1 {
			k = a.kernels[0]
		}
		b.Rows = append(b.Rows, busyRow{Label: opLabel(a.feature, a.op), Href: opHref(a.feature, a.op, k), Calls: fmtInt(a.calls),
			Err: fmtShare(share(a.e5, a.calls)), High: highErrorRate(a.calls, a.e5), P95: leText(a.p95),
			P95Note: "The upper bound of the time bucket. With more kernels, the highest of them."})
	}
	switch {
	case len(b.Rows) > 0:
	case known:
		b.Empty = "No calls since the kernel started."
	case v.Total == 0:
		b.Empty = "No kernels are set up."
	default:
		b.Empty = "No calls yet."
	}
	return b
}

// ---------- reading ----------

// overviewExtra reads the stored last hour (through its cache) and, while it has no rows, the numbers of each
// kernel that is up (through the short cache). The live stream then finds both in memory.
func (s *Server) overviewExtra(ctx context.Context) overviewExtra {
	x := overviewExtra{Strip: s.strip(ctx)}
	if x.Strip.HasData {
		return x
	}
	x.Metrics = map[string]map[string]opMetrics{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	now := s.now()
	for _, st := range s.fleet.States() {
		if statusOf(st, now) != "up" {
			continue
		}
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			if m, err := cachedGet[map[string]opMetrics](ctx, s, name, "/admin/metrics", ttlMetrics); err == nil {
				mu.Lock()
				x.Metrics[name] = m
				mu.Unlock()
			}
		}(st.Name)
	}
	wg.Wait()
	return x
}

// lastExtra is overviewExtra from memory only: the newest strip and the newest answers of the kernels. It never
// waits for the database or a kernel.
func (s *Server) lastExtra() overviewExtra {
	x := overviewExtra{Strip: s.lastStrip()}
	if x.Strip.HasData {
		return x
	}
	x.Metrics = map[string]map[string]opMetrics{}
	now := s.now()
	for _, st := range s.fleet.States() {
		if v, ok, _ := s.kcache.peek(st.Name, "/admin/metrics", ttlMetrics, now); ok {
			if m, ok := v.(map[string]opMetrics); ok {
				x.Metrics[st.Name] = m
			}
		}
	}
	return x
}

// trafficView is the history card of the overview. With no range in the URL and no stored samples yet (the
// first minutes after the start, or history that is off), it shows the live numbers from memory.
func (s *Server) trafficView(ctx context.Context, q url.Values) (historyView, error) {
	h, err := s.historyView(ctx, q, "/", "")
	if err != nil {
		return h, err
	}
	if !h.HasData && q.Get("range") == "" {
		lq := url.Values{}
		for k, v := range q {
			lq[k] = v
		}
		lq.Set("range", "live")
		if lh, err := s.historyView(ctx, lq, "/", ""); err == nil && lh.HasData {
			h = lh
			h.Notice = "No stored samples yet. These are the live numbers of the last 2 minutes."
		}
	}
	if h.Kernel == "" && h.Feature == "" {
		h.Scope = "Traffic"
	} else {
		h.Scope = "Traffic: " + h.Scope
	}
	mq := url.Values{"kernel": {allKernels}, "range": {h.Range.Key}}
	if h.Range.Res == 0 {
		mq.Set("range", "15m") // the metrics page has no live range
	}
	if h.Kernel != "" {
		mq.Set("kernel", h.Kernel)
	}
	if h.Feature != "" {
		mq.Set("feature", h.Feature)
	}
	h.MoreHref, h.MoreLink, h.NoChangeList = "/metrics?"+mq.Encode(), "All metrics", true
	if err := s.addLatency(ctx, &h); err != nil {
		s.log.Error("overview: latency", "err", err)
	}
	return h, nil
}

// addLatency adds the p95 of each stored minute to the charts, with the helpers of the metrics page. The live
// range has no stored minutes, and a range may have none yet: then there is no latency chart (the p95 card
// says where its number comes from).
func (s *Server) addLatency(ctx context.Context, h *historyView) error {
	if !h.HasData || h.Range.Res == 0 {
		return nil
	}
	c := historyChart{Title: "Latency p95", Wide: true}
	from, now := h.from, h.to
	step := store.OpStep(h.Range.D)
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	pts, err := s.st.OpSeries(rctx, store.OpFilter{Kernel: h.Kernel, Feature: h.Feature}, from, now, step)
	if err != nil {
		return err
	}
	n := len(pts)
	ser := lineSeries{Class: "p95", Name: "p95", V: make([]float64, n), Has: make([]bool, n)}
	xs, breaks := make([]float64, n), make([]bool, n)
	span := now.Sub(from)
	hi, last := 0.0, -1
	for i, p := range pts {
		v, _, ok := store.Percentile(p.Buckets, p.Bounds, 0.95)
		ser.V[i], ser.Has[i] = v, ok && len(p.Bounds) > 0
		if ser.Has[i] {
			hi, last = math.Max(hi, v), i
		}
		xs[i] = math.Min(1, math.Max(0, float64(p.T.Add(step/2).Sub(from))/float64(span)))
		breaks[i] = i > 0 && p.T.Sub(pts[i-1].T) > step*3/2
	}
	if last < 0 {
		return nil
	}
	where := "all kernels"
	if h.Kernel != "" || h.Feature != "" {
		where = historyScope(h.Kernel, h.Feature)
	}
	top := niceSeconds(hi)
	c.Now, c.High = fmtDur(ser.V[last]), fmtDur(hi)
	c.SVG = drawLines(linesInput{
		Label: fmt.Sprintf("Latency p95, %s, %s: now %s, highest %s.", h.Range.Long, where, c.Now, c.High),
		X:     xs, Break: breaks, Series: []lineSeries{ser}, Top: top, YLabel: [3]string{"0", fmtBound(top / 2), fmtBound(top)},
		XLabel: timeLabels(from, now, false), Last: pts[last].T.UTC().Format("15:04"), Fmt: fmtDur, Marks: h.marks,
	})
	h.Charts = append(h.Charts, c)
	return nil
}

// ---------- the handlers ----------

// The overview. The live part comes with the page, then the stream draws it again.
func (s *Server) overviewPage(c *Ctx) {
	ctx := c.R.Context()
	x := s.overviewExtra(ctx)
	h, err := s.trafficView(ctx, c.R.URL.Query())
	if err != nil {
		s.log.Error("overview: traffic", "err", err)
	}
	o := buildOverview(s.fleet.States(), s.now(), x)
	data := map[string]any{"Title": "Overview", "O": o, "H": h, "HistoryErr": err != nil, "B": busyOf(o.V, x),
		"Logs": s.latestLogs(ctx, true)}
	c.Render("overview", data)
}

func (s *Server) liveFleet(c *Ctx) {
	c.live(func() string {
		return c.fragmentHTML("overview", "overview_live", map[string]any{"O": buildOverview(s.fleet.States(), s.now(), s.lastExtra()),
			"Logs": s.latestLogs(c.R.Context(), false), "OOB": true})
	})
}

// busiestFragment gives the busiest operations card again. Like the rail fragment, it sends someone who must
// change the password to that page, and does not let htmx swap in a redirect.
func (s *Server) busiestFragment(c *Ctx) {
	if c.User.MustChange {
		c.W.Header().Set("HX-Redirect", "/account/password")
		c.W.WriteHeader(http.StatusNoContent)
		return
	}
	x := s.overviewExtra(c.R.Context())
	c.Fragment("overview", "busiest_card", map[string]any{"B": busyOf(buildFleet(s.fleet.States(), s.now()), x)})
}
