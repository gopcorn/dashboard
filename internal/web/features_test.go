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

	m := buildMatrix(states, infos, "orders", now)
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
	if w := buildMatrix(states, featureInfos{"c": {"wallet": {Name: "wallet", Enabled: true}}}, "", now).Rows[1].Cells[2]; !w.Known || w.Percent != 100 {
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

// The live part draws the table only: the rollout bar has no style attribute, and the panel is not in it.
func TestFeaturesLiveFragment(t *testing.T) {
	pages, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	states := []fleet.State{up("a", now, 0, fleet.FeatureTotals{Name: "orders", Enabled: true, Circuit: "half-open"}), downState("z", "refused")}
	m := buildMatrix(states, featureInfos{"a": {"orders": {Name: "orders", Enabled: true, Percent: pct(25)}}}, "orders", now)
	var buf bytes.Buffer
	if err := pages["features"].ExecuteTemplate(&buf, "features_body", map[string]any{"M": m}); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	for _, want := range []string{
		`<tr class="selected">`, `<a class="feature-link mono" href="/features?feature=orders" aria-current="true">orders</a>`,
		`<span class="pill ok">on</span><span class="pill c" data-c="half-open">circuit half-open</span>`,
		`<rect class="bar-fill" width="20" height="6" rx="3"/>`, `25 % of callers`,
		`<th scope="col"><a href="/kernels/z">z</a> <span class="pill s" data-s="down">down</span></th>`, `<th scope="col"><a href="/kernels/a">a</a></th>`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("the live table has no %s:\n%s", want, html)
		}
	}
	for _, no := range []string{` style=`, `feature-panel`, `<form`} {
		if strings.Contains(html, no) {
			t.Errorf("the live table has %s", no)
		}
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

	// An operator: the panel of only-k1 lists k1 only; the panel of orders lists all three.
	_, page = get(op, ts.URL, "/features?feature=only-k1")
	if !strings.Contains(page, `value="k1" checked>`) || strings.Contains(page, `value="k2"`) || strings.Contains(page, `value="k3"`) {
		t.Error("the panel of only-k1 lists other kernels")
	}
	_, page = get(op, ts.URL, "/features?feature=orders")
	for _, want := range []string{
		`<aside class="card feature-panel" id="panel"`, `<h2 id="panel-title" class="mono">orders</h2>`,
		`<form method="post" action="/act/feature-set" class="panel-form">`, `name="csrf" value="` + csrf + `"`,
		`<input type="hidden" name="p_name" value="orders">`, `value="k1" checked>`, `value="k2" checked>`, `value="k3" checked>`,
		`href="/features?feature=orders&amp;pick=none">Tick none</a>`, `sse-connect="/live/features?feature=orders"`,
		`Now: 10 % on every kernel.`, `<span class="mono">acme</span><span class="pill off">off</span>`,
		`formaction="/act/tenant-set"`, `Timeout 30000 ms.`, `<tr class="selected">`, `<a href="/features" aria-current="page">`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the operator's panel has no %s", want)
		}
	}
	// Turn off needs the confirm step: the only button that sends {"enabled": false} without a tenant is in the details.
	details := strings.Index(page, `<details class="confirm">`)
	confirm := strings.Index(page, `>Confirm turn off</button>`)
	closeDetails := strings.Index(page, `</details>`)
	if details < 0 || !(details < confirm && confirm < closeDetails) {
		t.Error("Confirm turn off is not inside the details")
	}
	if n := strings.Count(page, `value='{"enabled": false}'`) + strings.Count(page, `value="{&#34;enabled&#34;: false}"`); n != 2 { // the global one and the tenant one
		t.Errorf("%d buttons send enabled false, want 2", n)
	}
	if i := strings.Index(page, `formaction="/act/tenant-set" name="body" value='{"enabled": false}'`); i < 0 || (i > details && i < closeDetails) {
		t.Error("the tenant button is missing or in the confirm box")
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

	// A viewer: the facts, no form, no buttons.
	_, page = get(viewer, ts.URL, "/features?feature=orders")
	if !strings.Contains(page, `id="panel"`) || !strings.Contains(page, `cannot change them`) || !strings.Contains(page, `Now: 10 % on every kernel.`) {
		t.Error("the viewer's panel has no facts")
	}
	for _, no := range []string{`action="/act/`, `Confirm turn off`, `name="kernels"`, `formaction`} {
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

	// The same change from the actions page keeps its own result page, in the same cards.
	delete(change, "from")
	change["kernels"] = []string{"k3"}
	res, page = postBody(op, ts.URL, "/act/feature-set", withCSRF(change, csrf))
	if res.StatusCode != 200 || !strings.Contains(page, `<h1>Result</h1>`) || !strings.Contains(page, `<b>1 of 1 kernel</b> accepted the change.`) ||
		!strings.Contains(page, `<a href="/kernels/k3">k3</a><span class="pill ok">done</span>`) || strings.Contains(page, `id="panel"`) {
		t.Errorf("the actions result page: %d", res.StatusCode)
	}
	// The actions page still lists the actions with a kernel picker.
	if _, page = get(op, ts.URL, "/actions"); !strings.Contains(page, `<section class="card action-card" id="feature-set"`) || !strings.Contains(page, `<input type="checkbox" name="kernels" value="k1">`) {
		t.Error("the actions page lost its cards or its kernel picker")
	}
}

func withCSRF(v url.Values, csrf string) url.Values {
	out := url.Values{"csrf": {csrf}}
	for k, x := range v {
		out[k] = x
	}
	return out
}
