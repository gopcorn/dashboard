package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gopcorn/dashboard/internal/auth"
	"github.com/gopcorn/dashboard/internal/fleet"
	"github.com/gopcorn/dashboard/internal/store"
)

func pct(n int) *int { return &n }

// The table takes the rollout and the tenant switches from GET /admin/features when the kernel told them;
// the panel lists only the kernels that have the feature, ticks the kernels that the person chose, and merges the tenants.
func TestBuildMatrixAndPanel(t *testing.T) {
	now := time.Now()
	on := fleet.FeatureTotals{Name: "orders", Enabled: true, Circuit: "closed"}
	a := up("a", now, 0, on, fleet.FeatureTotals{Name: "wallet"})
	b := up("b", now, 0, fleet.FeatureTotals{Name: "orders", Enabled: true, Circuit: "open"})
	c := up("c", now, 0, fleet.FeatureTotals{Name: "wallet", Enabled: true}) // no orders
	d := downState("d", "refused")
	d.Snap.Features = []fleet.FeatureTotals{on} // the last snapshot before it went down
	infos := featureInfos{
		"a": {"orders": {Name: "orders", Enabled: true, Percent: pct(10), Tenants: map[string]bool{"acme": false, "beta": true}}},
		"b": {"orders": {Name: "orders", Enabled: true, Percent: pct(10), Tenants: map[string]bool{"acme": false}}},
	}
	states := []fleet.State{a, b, c, d}

	m := buildMatrix(states, infos, matrixOpts{Selected: "orders"}, now)
	if len(m.Rows) != 2 || m.Rows[0].Name != "orders" || !m.Rows[0].Selected || m.Rows[1].Selected {
		t.Fatalf("rows %+v", m.Rows)
	}
	cells := m.Rows[0].Cells
	if !cells[0].Known || cells[0].Percent != 10 || cells[0].Tenants != 2 {
		t.Errorf("a: %+v", cells[0])
	}
	if cells[2].Present {
		t.Errorf("c has no orders: %+v", cells[2])
	}
	if !cells[3].Present || cells[3].Known {
		t.Errorf("d did not tell its rollout: %+v", cells[3])
	}
	// No percent means no rollout: all callers.
	if w := buildMatrix(states, featureInfos{"c": {"wallet": {Name: "wallet", Enabled: true}}}, matrixOpts{}, now).Rows[1].Cells[2]; !w.Known || w.Percent != 100 {
		t.Errorf("wallet on c: %+v", w)
	}

	p, ok := buildPanel(states, infos, nil, "orders", nil, now)
	if !ok {
		t.Fatal("no panel for orders")
	}
	var names []string
	for _, k := range p.Kernels {
		names = append(names, k.Name)
		if !k.Checked {
			t.Errorf("%s is not ticked by default", k.Name)
		}
	}
	if strings.Join(names, ",") != "a,b,d" {
		t.Errorf("panel kernels %v, want a,b,d", names)
	}
	if p.On != 3 || p.Percent != 10 || p.AllTold || !p.Circuits || p.LimitsSeen || p.Kernels[2].Status != "down" {
		t.Errorf("panel %+v", p)
	}
	if len(p.Tenants) != 2 || p.Tenants[0].Tenant != "acme" || strings.Join(p.Tenants[0].Off, ",") != "a,b" || strings.Join(p.Tenants[1].On, ",") != "a" {
		t.Errorf("tenants %+v", p.Tenants)
	}
	// The person ticked only b. The shares differ: the panel says so.
	infos["b"]["orders"] = featureInfo{Name: "orders", Percent: pct(50)}
	p, _ = buildPanel(states, infos, map[string]limitsView{}, "orders", map[string]bool{"b": true}, now)
	if p.Kernels[0].Checked || !p.Kernels[1].Checked || p.Percent != -1 || !p.LimitsSeen {
		t.Errorf("picked panel %+v", p)
	}
	if _, ok := buildPanel(states, infos, nil, "nope", nil, now); ok {
		t.Error("a feature that no kernel has has a panel")
	}
}

func TestChangeTitle(t *testing.T) {
	fs, _ := findAction("feature-set")
	ts, _ := findAction("tenant-set")
	ll, _ := findAction("log-level")
	n := map[string]string{"name": "orders", "tenant": "acme"}
	for _, tc := range []struct {
		def  actionDef
		body string
		want string
	}{
		{fs, `{"enabled": false}`, "Turn off orders"},
		{fs, `{"enabled": true}`, "Turn on orders"},
		{fs, `{"percent": 10}`, "Set the share of orders to 10 %"},
		{fs, `{"enabled": true, "percent": 50}`, "Turn on orders for 50 % of callers"},
		{fs, `not json`, fs.Title},
		{ts, `{"enabled": false}`, "Turn off orders for tenant acme"},
		{ts, `{"enabled": true}`, "Turn on orders for tenant acme"},
		{ts, `{"enabled": null}`, "Let tenant acme follow the global switch of orders"},
		{ll, `{"level": "debug"}`, ll.Title},
	} {
		if got := changeTitle(tc.def, n, []byte(tc.body)); got != tc.want {
			t.Errorf("%s %s: got %q, want %q", tc.def.ID, tc.body, got, tc.want)
		}
	}
}

func TestLimitsOf(t *testing.T) {
	r := fleet.Result{Kernel: "a", Status: 200, Body: []byte(`{"timeout_ms": 30000, "max_in_flight": 0, "in_flight": 2,
		"rate_limit": {"per_second": 5, "burst": 10, "ops": {"orders.place": {"per_second": 1, "burst": 2}, "orders.list": {"per_second": 9, "burst": 9}, "wallet.debit": {"per_second": 3, "burst": 3}}}}`)}
	v := limitsOf(r, "orders")
	if !v.Known || v.TimeoutMs != 30000 || v.MaxInFlight != 0 || !v.HasRate || v.Rate.PerSecond != 5 || len(v.Ops) != 2 || v.Ops[0].Op != "list" || v.Ops[1].Op != "place" {
		t.Errorf("limits %+v", v)
	}
	if v := limitsOf(fleet.Result{Kernel: "a", Error: "connection refused"}, "orders"); v.Known || v.Err != "connection refused" {
		t.Errorf("failed kernel: %+v", v)
	}
}

// The live part draws the table only: the rollout bar has no style attribute, and the drawer is not in it. A viewer
// gets the state as a word; an operator gets a switch for each cell, with the CSRF token, that comes back to the
// same view. A circuit that is not closed shows as a pill with a word; the count of operations comes from the catalogs.
func TestFeaturesLiveFragment(t *testing.T) {
	pages, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	states := []fleet.State{up("a", now, 0, fleet.FeatureTotals{Name: "orders", Enabled: true, Circuit: "half-open"}, fleet.FeatureTotals{Name: "pay", Circuit: "open"}), downState("z", "refused")}
	m := buildMatrix(states, featureInfos{"a": {"orders": {Name: "orders", Enabled: true, Percent: pct(25)}}}, matrixOpts{Selected: "orders", Q: "", Tab: "operations", Ops: map[string]int{"orders": 3}}, now)
	draw := func(role string) string {
		var buf bytes.Buffer
		if err := pages["features"].ExecuteTemplate(&buf, "features_body", map[string]any{"M": m, "User": &store.User{Role: role}, "CSRF": "tok"}); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	html := draw(RoleViewer)
	for _, want := range []string{
		`<tr class="selected">`, `<a class="feature-link mono" href="/features?feature=orders&amp;tab=operations" aria-current="true">orders</a>`,
		`<td class="muted small nowrap">3 operations</td>`, `<span class="sr-only">not known</span>`, // pay: no catalog
		`<span class="pill ok">on</span><span class="pill c" data-c="half-open">circuit half-open</span>`,
		`<span class="pill off">off</span><span class="pill c" data-c="open">circuit open</span>`,
		`<rect class="bar-fill" width="12" height="6" rx="3"/>`, `25 %<span class="sr-only"> of callers</span>`,
		`<th scope="col"><a href="/kernels/z">z</a> <span class="pill s" data-s="down">down</span></th>`, `<th scope="col"><a href="/kernels/a">a</a></th>`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("the live table has no %s:\n%s", want, html)
		}
	}
	for _, no := range []string{` style=`, `feature-panel`, `<form`, `class="tgl"`} {
		if strings.Contains(html, no) {
			t.Errorf("the viewer's live table has %s", no)
		}
	}
	html = draw(RoleOperator)
	for _, want := range []string{
		`<input type="hidden" name="csrf" value="tok"><input type="hidden" name="p_name" value="orders"><input type="hidden" name="kernels" value="a"><input type="hidden" name="from" value="toggle"><input type="hidden" name="back" value="/features?feature=orders&amp;tab=operations">`,
		`id="tgl-orders-a" name="body" value='{"enabled": false}' aria-pressed="true" aria-label="Turn orders off on a"></button>`,
		`name="body" value='{"enabled": true}' aria-pressed="false" aria-label="Turn pay on on a"></button></form><span class="pill c" data-c="open">circuit open</span>`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("the operator's live table has no %s:\n%s", want, html)
		}
	}
	if strings.Contains(html, ` style=`) || strings.Contains(html, `feature-panel`) {
		t.Error("the operator's live table has a style or the drawer")
	}
}

// featureKernel is a fake kernel for the features page: a stream with two features, GET and PUT /admin/features,
// GET /admin/limits. With fail set, it refuses every change.
type featureKernel struct {
	*httptest.Server
	mu   sync.Mutex
	puts []string // "actor path body"
}

func newFeatureKernel(t *testing.T, name string, fail bool) *featureKernel {
	t.Helper()
	k := &featureKernel{}
	k.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/admin/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			f := w.(http.Flusher)
			fmt.Fprintf(w, "event: hello\ndata: {\"instance_id\":%q,\"version\":\"v1.7.0\",\"config_hash\":\"abc\"}\n\n", name)
			tick := time.NewTicker(100 * time.Millisecond)
			defer tick.Stop()
			for {
				fmt.Fprintf(w, "event: snapshot\ndata: {\"time\":%q,\"ready\":true,\"features\":[{\"name\":\"orders\",\"enabled\":true},{\"name\":\"only-%s\",\"enabled\":false}]}\n\n", time.Now().Format(time.RFC3339Nano), name)
				f.Flush()
				select {
				case <-r.Context().Done():
					return
				case <-tick.C:
				}
			}
		case r.Method == "GET" && r.URL.Path == "/admin/features":
			fmt.Fprintf(w, `[{"name":"orders","enabled":true,"percent":10,"tenants":{"acme":false}},{"name":"only-%s","enabled":false}]`, name)
		case r.Method == "GET" && r.URL.Path == "/admin/limits":
			fmt.Fprint(w, `{"timeout_ms":30000,"max_in_flight":0}`)
		case r.Method == "PUT" && strings.HasPrefix(r.URL.Path, "/admin/features/"):
			b, _ := io.ReadAll(r.Body)
			k.mu.Lock()
			k.puts = append(k.puts, r.Header.Get("X-Admin-Actor")+" "+r.URL.Path+" "+string(b))
			k.mu.Unlock()
			if fail {
				w.WriteHeader(500)
				fmt.Fprint(w, `{"error":"could not save"}`)
				return
			}
			fmt.Fprint(w, `{"name":"orders","enabled":false}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(k.Close)
	return k
}

func (k *featureKernel) changes() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string(nil), k.puts...)
}

func signIn(t *testing.T, ts *httptest.Server, st *store.Store, name, role string) (*http.Client, string) {
	t.Helper()
	h, _ := auth.HashPassword(name + "-password-long-enough")
	if _, err := st.CreateUser(context.Background(), name, h, role, false); err != nil {
		t.Fatal(err)
	}
	c := client(t)
	if res := post(c, ts.URL, "/login", url.Values{"username": {name}, "password": {name + "-password-long-enough"}}); res.StatusCode != 303 {
		t.Fatalf("sign-in of %s: %d", name, res.StatusCode)
	}
	_, page := get(c, ts.URL, "/account")
	m := csrfRE.FindStringSubmatch(page)
	if m == nil {
		t.Fatal("no csrf token")
	}
	return c, m[1]
}

func postBody(c *http.Client, base, path string, form url.Values) (*http.Response, string) {
	req, _ := http.NewRequest("POST", base+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://localhost:1")
	res, err := c.Do(req)
	if err != nil {
		panic(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

// The panel: an operator gets the controls, a viewer only the facts. A change needs the CSRF token, goes to the
// ticked kernels with the name of the person, and the page shows the answer of each kernel.
func TestFeaturePanelAndChange(t *testing.T) {
	k1, k2, k3 := newFeatureKernel(t, "k1", false), newFeatureKernel(t, "k2", true), newFeatureKernel(t, "k3", false)
	fl := fleet.NewFleet(nil)
	var nodes []*fleet.Node
	for _, o := range []fleet.Options{{Name: "k1", URL: k1.URL}, {Name: "k2", URL: k2.URL}, {Name: "k3", URL: k3.URL}} {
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
	for time.Now().Before(deadline) && !(len(nodes[0].State().Snap.Features) == 2 && len(nodes[1].State().Snap.Features) == 2 && len(nodes[2].State().Snap.Features) == 2) {
		time.Sleep(20 * time.Millisecond)
	}

	op, csrf := signIn(t, ts, st, "olga", RoleOperator)
	viewer, vcsrf := signIn(t, ts, st, "vera", RoleViewer)

	// The table only.
	res, page := get(op, ts.URL, "/features")
	if res.StatusCode != 200 || strings.Contains(page, `id="panel"`) || !strings.Contains(page, `sse-connect="/live/features"`) {
		t.Fatalf("features page: %d, panel or stream wrong", res.StatusCode)
	}

	// An operator: the drawer of only-k1 is for k1 only, so it has no kernel picker: the change goes to k1.
	_, page = get(op, ts.URL, "/features?feature=only-k1")
	if d := drawerOf(page); !strings.Contains(d, `<input type="hidden" name="kernels" value="k1">`) || strings.Contains(d, `type="checkbox"`) ||
		strings.Contains(d, `value="k2"`) || strings.Contains(d, `Tick none`) || !strings.Contains(d, `applies to k1`) {
		t.Errorf("the drawer of only-k1 lists other kernels or has a picker:\n%s", d)
	}
	// The drawer of orders has the picker of the three kernels.
	_, page = get(op, ts.URL, "/features?feature=orders")
	for _, want := range []string{
		`<aside class="card feature-panel" id="panel"`, `<h2 id="panel-title" class="mono">orders</h2><span class="pill ok">on</span>`,
		`applies to k1, k2, k3`, `<a class="drawer-close" href="/features">`,
		`<nav class="drawer-tabs" aria-label="Parts of orders"><a href="/features?feature=orders" aria-current="true">Controls</a><a href="/features?feature=orders&amp;tab=operations">Operations</a><a href="/features?feature=orders&amp;tab=activity">Activity</a></nav>`,
		`<form method="post" action="/act/feature-set" class="panel-form">`, `name="csrf" value="` + csrf + `"`,
		`<input type="hidden" name="p_name" value="orders">`, `<input type="hidden" name="back" value="/features?feature=orders">`,
		`type="checkbox" name="kernels" value="k1" checked>`, `value="k2" checked>`, `value="k3" checked>`,
		`href="/features?feature=orders&amp;pick=none">Tick none</a>`, `sse-connect="/live/features?feature=orders"`,
		`Now: 10 % on every kernel.`, `<span class="mono">acme</span><span class="pill off">off</span>`,
		`formaction="/act/tenant-set"`, `>Force on</button>`, `>Use global</button>`, `Timeout 30000 ms.`, `<a href="/settings/runtime#limits">Settings › Runtime</a>`,
		`<tr class="selected">`, `<a href="/features" aria-current="page">`, `<div class="drawer-foot">`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the operator's drawer has no %s", want)
		}
	}
	// The Enabled switch of the drawer sends off to the ticked kernels; the tenant Force off is the only other button with off.
	d := drawerOf(page)
	if !strings.Contains(d, `<button type="submit" class="tgl" name="body" value='{"enabled": false}' formnovalidate aria-pressed="true" aria-label="Turn orders off on the ticked kernels"></button>`) {
		t.Errorf("the drawer has no Enabled switch:\n%s", d)
	}
	if n := strings.Count(d, `value='{"enabled": false}'`); n != 2 {
		t.Errorf("%d buttons of the drawer send enabled false, want 2", n)
	}
	if strings.Contains(page, ` style=`) {
		t.Error("the page has a style attribute")
	}
	_, page = get(op, ts.URL, "/features?feature=orders&pick=none")
	if strings.Contains(page, `checked>`) {
		t.Error("pick=none ticks a kernel")
	}
	_, page = get(op, ts.URL, "/features?feature=nope")
	if !strings.Contains(page, `No kernel has a feature with this name.`) || strings.Contains(page, `id="panel"`) {
		t.Error("an unknown feature has a panel")
	}

	// A viewer: the facts, no form, no buttons, no switch in the table.
	_, page = get(viewer, ts.URL, "/features?feature=orders")
	if !strings.Contains(page, `id="panel"`) || !strings.Contains(page, `cannot change them`) || !strings.Contains(page, `Now: 10 % on every kernel.`) ||
		!strings.Contains(page, `<span class="pill ok">on</span>`) {
		t.Error("the viewer's drawer has no facts")
	}
	for _, no := range []string{`action="/act/`, `class="tgl`, `name="kernels"`, `formaction`, `aria-label="Turn orders`} {
		if strings.Contains(page, no) {
			t.Errorf("the viewer's panel has %s", no)
		}
	}
	change := url.Values{"p_name": {"orders"}, "from": {"features"}, "kernels": {"k1", "k2"}, "body": {`{"enabled": false}`}}
	if res := post(viewer, ts.URL, "/act/feature-set", withCSRF(change, vcsrf)); res.StatusCode != 403 {
		t.Errorf("a viewer changed a feature: %d", res.StatusCode)
	}

	// No CSRF token, or a wrong one: refused, and no kernel hears of it.
	if res := post(op, ts.URL, "/act/feature-set", change); res.StatusCode != 403 {
		t.Errorf("without csrf: %d", res.StatusCode)
	}
	if res := post(op, ts.URL, "/act/feature-set", withCSRF(change, "wrong")); res.StatusCode != 403 {
		t.Errorf("wrong csrf: %d", res.StatusCode)
	}
	if len(k1.changes())+len(k2.changes()) != 0 {
		t.Fatal("a kernel got a change without the csrf token")
	}

	// Turn off on k1 and k2 (k2 refuses), not k3.
	res, page = postBody(op, ts.URL, "/act/feature-set", withCSRF(change, csrf))
	if res.StatusCode != 200 {
		t.Fatalf("change: %d", res.StatusCode)
	}
	if got := k1.changes(); len(got) != 1 || got[0] != `olga /admin/features/orders {"enabled": false}` {
		t.Errorf("k1 got %q", got)
	}
	if len(k2.changes()) != 1 || len(k3.changes()) != 0 {
		t.Errorf("k2 got %d changes, k3 %d", len(k2.changes()), len(k3.changes()))
	}
	for _, want := range []string{
		`<h2 id="result-title">Turn off orders</h2>`, `<b>1 of 2 kernels</b> accepted the change.`,
		`<li class="result-card ok">`, `<a href="/kernels/k1">k1</a><span class="pill ok">done</span>`, `Status 200 ·`,
		`<li class="result-card bad">`, `<a href="/kernels/k2">k2</a><span class="pill bad">failed</span>`, `Status 500 ·`,
		`<p class="result-err">the kernel answered 500: could not save</p>`,
		`id="panel"`, `value="k1" checked>`, `value="k2" checked>`, `value="k3">`, `<a href="/features" aria-current="page">`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the result page has no %s", want)
		}
	}
	rows, err := st.ListAudit(ctx, "olga", "act.feature-set", 5)
	if err != nil || len(rows) != 1 || rows[0].Target != "/admin/features/orders" {
		t.Fatalf("audit: %v %+v", err, rows)
	}
	var detail struct{ Kernels map[string]string }
	_ = json.Unmarshal(rows[0].Detail, &detail)
	if detail.Kernels["k1"] != "ok" || !strings.Contains(detail.Kernels["k2"], "could not save") {
		t.Errorf("audit detail %s", rows[0].Detail)
	}

	// The same change with no "from" keeps its own result page, in the same cards.
	delete(change, "from")
	change["kernels"] = []string{"k3"}
	res, page = postBody(op, ts.URL, "/act/feature-set", withCSRF(change, csrf))
	if res.StatusCode != 200 || !strings.Contains(page, `<h1>Result</h1>`) || !strings.Contains(page, `<b>1 of 1 kernel</b> accepted the change.`) ||
		!strings.Contains(page, `<a href="/kernels/k3">k3</a><span class="pill ok">done</span>`) || strings.Contains(page, `id="panel"`) {
		t.Errorf("the result page: %d", res.StatusCode)
	}
	// The generic actions page is gone: it redirects to the runtime settings.
	if res, _ := get(op, ts.URL, "/actions"); res.StatusCode != 301 || res.Header.Get("Location") != "/settings/runtime" {
		t.Errorf("/actions: %d %q", res.StatusCode, res.Header.Get("Location"))
	}
}

// drawerOf is the drawer of a features page: from the aside to its end. "" when there is none.
func drawerOf(page string) string {
	i := strings.Index(page, `<aside class="card feature-panel"`)
	if i < 0 {
		return ""
	}
	j := strings.Index(page[i:], `</aside>`)
	if j < 0 {
		return page[i:]
	}
	return page[i : i+j]
}

// featureServer is a dashboard with the fake kernels k1 (works), k2 (refuses changes) and k3 (works), once their
// streams sent the features.
func featureServer(t *testing.T) (*httptest.Server, *store.Store, []*featureKernel) {
	t.Helper()
	ks := []*featureKernel{newFeatureKernel(t, "k1", false), newFeatureKernel(t, "k2", true), newFeatureKernel(t, "k3", false)}
	fl := fleet.NewFleet(nil)
	var nodes []*fleet.Node
	for i, k := range ks {
		n, err := fleet.New(fleet.Options{Name: fmt.Sprintf("k%d", i+1), URL: k.URL, Token: "tok", Insecure: true})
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
	for time.Now().Before(deadline) {
		ready := true
		for _, n := range nodes {
			ready = ready && len(n.State().Snap.Features) == 2
		}
		if ready {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	return ts, st, ks
}

// The switch in the table: an operator gets a small form for each cell, a viewer the state. A switch goes to its
// own kernel, comes back to the same view (drawer, tab, filter) and leaves a toast with an Undo. A kernel that
// refuses gives an error toast with no Undo. The drawer keeps its tabs and the filter in each link, and the
// Activity tab lists the changes of this feature only.
func TestFeatureToggleAndDrawerTabs(t *testing.T) {
	ts, st, ks := featureServer(t)
	op, csrf := signIn(t, ts, st, "otto", RoleOperator)
	viewer, vcsrf := signIn(t, ts, st, "vic", RoleViewer)

	view := "/features?feature=orders&q=ord&tab=activity"
	_, page := get(op, ts.URL, view)
	for _, want := range []string{
		`<form method="post" action="/act/feature-set" class="tgl-form"><input type="hidden" name="csrf" value="` + csrf + `"><input type="hidden" name="p_name" value="orders"><input type="hidden" name="kernels" value="k1"><input type="hidden" name="from" value="toggle"><input type="hidden" name="back" value="/features?feature=orders&amp;q=ord&amp;tab=activity">`,
		`name="body" value='{"enabled": false}' aria-pressed="true" aria-label="Turn orders off on k1"></button>`,
		`aria-label="Turn orders off on k3"`,
		// The filter keeps the drawer and its tab; the links keep the filter.
		`<input type="hidden" name="feature" value="orders"><input type="hidden" name="tab" value="activity">`, `name="q" value="ord"`,
		`sse-connect="/live/features?feature=orders&amp;q=ord&amp;tab=activity"`, `<a class="drawer-close" href="/features?q=ord">`,
		`<a href="/features?feature=orders&amp;q=ord&amp;tab=activity" aria-current="true">Activity</a>`,
		`<a class="feature-link mono" href="/features?feature=orders&amp;q=ord&amp;tab=activity" aria-current="true">orders</a>`,
		`1 of 4 features on 3 kernels`, `No changes yet.`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the page %s has no %s", view, want)
		}
	}
	if strings.Contains(page, `only-k1`) {
		t.Error("the filter ord kept only-k1")
	}
	// A viewer sees the state, not the switch, and cannot post it.
	_, vpage := get(viewer, ts.URL, "/features")
	if strings.Contains(vpage, `tgl-form`) || strings.Contains(vpage, `class="tgl"`) || !strings.Contains(vpage, `<span class="pill ok">on</span>`) {
		t.Error("a viewer has a switch in the table")
	}
	toggle := url.Values{"p_name": {"orders"}, "kernels": {"k1"}, "from": {"toggle"}, "back": {view}, "body": {`{"enabled": false}`}}
	if res := post(viewer, ts.URL, "/act/feature-set", withCSRF(toggle, vcsrf)); res.StatusCode != 403 {
		t.Errorf("a viewer used a switch: %d", res.StatusCode)
	}
	if res := post(op, ts.URL, "/act/feature-set", toggle); res.StatusCode != 403 {
		t.Errorf("a switch without csrf: %d", res.StatusCode)
	}

	// The operator turns orders off on k1: only k1 hears of it, and the page comes back to the same view.
	res := post(op, ts.URL, "/act/feature-set", withCSRF(toggle, csrf))
	if res.StatusCode != 303 || res.Header.Get("Location") != view {
		t.Fatalf("switch: %d to %q, want 303 to %s", res.StatusCode, res.Header.Get("Location"), view)
	}
	if got := ks[0].changes(); len(got) != 1 || got[0] != `otto /admin/features/orders {"enabled": false}` {
		t.Errorf("k1 got %q", got)
	}
	if len(ks[1].changes())+len(ks[2].changes()) != 0 {
		t.Error("a switch on k1 went to other kernels")
	}
	_, page = get(op, ts.URL, view)
	for _, want := range []string{
		`Done:</span> orders is off on k1.</p><form method="post" action="/act/feature-set" class="toast-undo"><input type="hidden" name="csrf" value="` + csrf + `"><input type="hidden" name="p_name" value="orders"><input type="hidden" name="kernels" value="k1"><input type="hidden" name="from" value="toggle"><input type="hidden" name="back" value="/features?feature=orders&amp;q=ord&amp;tab=activity"><button type="submit" class="toast-undo-btn" name="body" value="{&#34;enabled&#34;: true}">Undo</button></form>`,
		// The Activity tab has the change, with who and where.
		`<b>Turn off orders</b></span><span class="small muted">otto · done on k1</span>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("after the switch the page has no %s", want)
		}
	}
	// The toast shows once.
	if _, page = get(op, ts.URL, view); strings.Contains(page, `toast-undo`) {
		t.Error("the toast came again")
	}

	// The Undo posts the same way and turns it on again.
	undo := url.Values{"p_name": {"orders"}, "kernels": {"k1"}, "from": {"toggle"}, "back": {view}, "body": {`{"enabled": true}`}}
	if res := post(op, ts.URL, "/act/feature-set", withCSRF(undo, csrf)); res.StatusCode != 303 {
		t.Errorf("undo: %d", res.StatusCode)
	}
	if got := ks[0].changes(); len(got) != 2 || got[1] != `otto /admin/features/orders {"enabled": true}` {
		t.Errorf("k1 got %q", got)
	}

	// k2 refuses: an error toast, no Undo.
	toggle["kernels"] = []string{"k2"}
	if res := post(op, ts.URL, "/act/feature-set", withCSRF(toggle, csrf)); res.StatusCode != 303 {
		t.Errorf("switch on k2: %d", res.StatusCode)
	}
	_, page = get(op, ts.URL, view)
	if !strings.Contains(page, `Not done:</span> orders did not change on k2: the kernel answered 500: could not save.`) || strings.Contains(page, `toast-undo`) {
		t.Error("the refused switch has no error toast, or has an Undo")
	}

	// A back that is not a view of the features page goes to /features. A switch sends on or off only.
	toggle["kernels"], toggle["back"] = []string{"k3"}, []string{"https://evil.example/features"}
	if res := post(op, ts.URL, "/act/feature-set", withCSRF(toggle, csrf)); res.StatusCode != 303 || res.Header.Get("Location") != "/features" {
		t.Errorf("a foreign back: %d to %q", res.StatusCode, res.Header.Get("Location"))
	}
	toggle["body"] = []string{`{"percent": 0}`}
	if res := post(op, ts.URL, "/act/feature-set", withCSRF(toggle, csrf)); res.StatusCode != 400 {
		t.Errorf("a switch with a share: %d", res.StatusCode)
	}
	// The share is a whole number from 0 to 100, also from the drawer.
	for _, bad := range []url.Values{{"body": {`{"percent": 150}`}}, {"body": {`{"percent": 2.5}`}}, {"b_percent": {"-1"}}} {
		form := url.Values{"p_name": {"orders"}, "kernels": {"k3"}, "from": {"features"}}
		for k, v := range bad {
			form[k] = v
		}
		if res := post(op, ts.URL, "/act/feature-set", withCSRF(form, csrf)); res.StatusCode != 400 {
			t.Errorf("share %v: %d, want 400", bad, res.StatusCode)
		}
	}
	if n := len(ks[2].changes()); n != 1 {
		t.Errorf("k3 got %d changes, want 1 (the switch with the foreign back)", n)
	}

	// The Activity tab of only-k1 does not list the changes of orders; a change of only-k1 is there.
	only := url.Values{"p_name": {"only-k1"}, "kernels": {"k1"}, "from": {"toggle"}, "back": {"/features"}, "body": {`{"enabled": true}`}}
	post(op, ts.URL, "/act/feature-set", withCSRF(only, csrf))
	_, page = get(op, ts.URL, "/features?feature=only-k1&tab=activity")
	if d := drawerOf(page); strings.Contains(d, "orders") || !strings.Contains(d, `<b>Turn on only-k1</b>`) {
		t.Errorf("the activity of only-k1:\n%s", d)
	}
	_, page = get(op, ts.URL, "/features?feature=orders&tab=activity")
	if d := drawerOf(page); strings.Contains(d, "only-k1") || strings.Count(d, `<li>`) != 4 {
		t.Errorf("the activity of orders has %d lines, want 4:\n%s", strings.Count(d, `<li>`), d)
	}

	// The Operations tab: these fake kernels send no catalog, so the tab says so.
	_, page = get(op, ts.URL, "/features?feature=orders&tab=operations")
	if d := drawerOf(page); !strings.Contains(d, `aria-current="true">Operations</a>`) || !strings.Contains(d, `did not send their catalog`) || strings.Contains(d, `class="panel-form"`) {
		t.Errorf("the operations tab:\n%s", d)
	}
	// A filter that keeps nothing says so.
	if _, page = get(op, ts.URL, "/features?q=zzz"); !strings.Contains(page, `No feature has “zzz” in its name.`) {
		t.Error("an empty filter has no empty state")
	}
}

// The operations of a feature over the kernels: one line for each operation, its switch over the kernels and
// the sum of its calls. The count of the table counts an operation once.
func TestPanelOpsAndCounts(t *testing.T) {
	cats := map[string][]catalogFeature{
		"a": {{Name: "shop", Ops: []catalogOp{{Name: "buy", Enabled: true, Access: "public"}, {Name: "list", Enabled: true, Access: "public", PolicyAccess: "user"}}}, {Name: "wallet", Ops: []catalogOp{{Name: "debit"}}}},
		"b": {{Name: "shop", Ops: []catalogOp{{Name: "buy", Enabled: false, Access: "public"}, {Name: "refund", Enabled: true, Access: "user"}}}},
	}
	if c := opCounts(cats); c["shop"] != 3 || c["wallet"] != 1 {
		t.Errorf("counts %v", c)
	}
	ops := panelOps(cats, map[string]map[string]opMetrics{"a": {"shop.buy": {Calls: 5}}, "b": {"shop.buy": {Calls: 2}}}, "shop", []string{"a", "b"})
	if len(ops) != 3 || ops[0].Op != "buy" || ops[0].On != 1 || ops[0].Of != 2 || ops[0].Calls != 7 || !ops[0].CallsKnown ||
		ops[1].Op != "list" || ops[1].Access != "user" || !ops[1].ByPolicy || ops[2].Op != "refund" {
		t.Errorf("ops %+v", ops)
	}
	if ops := panelOps(cats, nil, "shop", []string{"a"}); len(ops) != 2 || ops[0].CallsKnown {
		t.Errorf("ops with no numbers %+v", ops)
	}
}

func TestSafeBack(t *testing.T) {
	for in, want := range map[string]string{
		"/features?feature=a&tab=operations&q=x": "/features?feature=a&q=x&tab=operations",
		"/features?feature=a&tab=nope":           "/features?feature=a",
		"/features?tab=activity":                 "/features",
		"/features?pick=none&evil=1":             "/features",
		"https://evil.example/features":          "/features",
		"//evil.example/features":                "/features",
		"/users":                                 "/features",
	} {
		if got := safeBack(in); got != want {
			t.Errorf("safeBack(%q) = %q, want %q", in, got, want)
		}
	}
}

func withCSRF(v url.Values, csrf string) url.Values {
	out := url.Values{"csrf": {csrf}}
	for k, x := range v {
		out[k] = x
	}
	return out
}

// With kernels that send their catalog, the table counts the operations of each feature, and the Operations tab of
// the drawer lists them with their access, state and calls, each a link to its page.
func TestFeatureDrawerOperations(t *testing.T) {
	k := newOpsKernel(t, "k1", false)
	fl := fleet.NewFleet(nil)
	n, err := fleet.New(fleet.Options{Name: "k1", URL: k.URL, Token: "tok", Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	fl.Add(n)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go fl.Run(ctx)
	ts, st := testServerWith(t, fl)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(n.State().Snap.Features) == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	op, _ := signIn(t, ts, st, "opal", RoleOperator)
	_, page := get(op, ts.URL, "/features?feature=shop&tab=operations")
	d := drawerOf(page)
	for _, want := range []string{
		`4 operations · applies to k1`, `<td class="muted small nowrap">4 operations</td>`,
		`<td><a class="mono" href="/operations/shop/buy">buy</a></td><td><span class="pill">public</span></td><td><span class="pill ok">on</span></td>`,
		`<a class="mono" href="/operations/shop/refund">refund</a></td><td><span class="pill">user</span></td>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the operations tab has no %s:\n%s", want, d)
		}
	}
	if strings.Contains(d, `class="panel-form"`) || strings.Contains(d, `type="checkbox"`) {
		t.Error("the operations tab has the controls")
	}
}
