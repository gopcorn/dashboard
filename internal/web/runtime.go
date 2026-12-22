package web

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---------- Settings › Runtime: the log level, the policy and the rate limits of the kernels ----------

// The page /settings/runtime has a card for each setting that a kernel changes while it runs. Each card has a
// typed form: the server builds the JSON body from the fields, so nobody types JSON. The log level and the
// reload of the policy are one click each and go at once, with a toast. The rate limits go through a review step:
// the first post checks the fields and shows the old and the new values, and Confirm sends the change. The
// review carries the body in a signed field, so Confirm sends exactly what the person saw.

const docsAdminAPI = "https://gopcorn.github.io/operate/admin-api/"

// logLevels are the levels of the kernel, from the least output to the most.
var logLevels = []string{"error", "warn", "info", "debug"}

// kernelPick is the kernel picker of a form: a checkbox for each kernel when there are two or more, a hidden
// field when there is one.
type kernelPick struct {
	Kernels []pickKernel
}

type pickKernel struct {
	Name    string
	Checked bool
}

// Many is true when the form shows checkboxes.
func (p kernelPick) Many() bool { return len(p.Kernels) > 1 }

// Applies says in a few words which kernels a card changes.
func (p kernelPick) Applies() string {
	switch len(p.Kernels) {
	case 0:
		return "No kernels are set up"
	case 1:
		return "Applies to " + p.Kernels[0].Name
	}
	return "Applies to the kernels that you tick"
}

// newPick ticks the kernels in chosen; with none chosen, it ticks every kernel.
func newPick(names, chosen []string) kernelPick {
	want := map[string]bool{}
	for _, k := range chosen {
		want[k] = true
	}
	var p kernelPick
	for _, n := range names {
		p.Kernels = append(p.Kernels, pickKernel{Name: n, Checked: len(want) == 0 || want[n]})
	}
	return p
}

// ticked gives the names of the ticked kernels.
func (p kernelPick) ticked() []string {
	var out []string
	for _, k := range p.Kernels {
		if k.Checked {
			out = append(out, k.Name)
		}
	}
	return out
}

// ---------- what the kernels say now ----------

type rtLogLevel struct {
	Kernel, Level, Err string
}

type rtPolicy struct {
	Kernel string
	View   *policyView
	Err    string
}

// limitsNow are the limits of one kernel, as numbers. Known is false when the kernel did not tell them.
type limitsNow struct {
	Known       bool
	TimeoutMs   int64
	MaxInFlight int64
	PerSecond   float64
	Burst       int
	Ops         map[string]dRateRule
}

func limitsNowOf(v *dLimitsView) limitsNow {
	n := limitsNow{Known: true, TimeoutMs: v.TimeoutMs, MaxInFlight: v.MaxInFlight, Ops: map[string]dRateRule{}}
	if v.RateLimit != nil {
		n.PerSecond, n.Burst = v.RateLimit.PerSecond, v.RateLimit.Burst
		for op, r := range v.RateLimit.Ops {
			n.Ops[op] = r
		}
	}
	return n
}

func (n limitsNow) same(o limitsNow) bool {
	if n.TimeoutMs != o.TimeoutMs || n.MaxInFlight != o.MaxInFlight || n.PerSecond != o.PerSecond || n.Burst != o.Burst || len(n.Ops) != len(o.Ops) {
		return false
	}
	for op, r := range n.Ops {
		if o.Ops[op] != r {
			return false
		}
	}
	return true
}

// readLimits asks the kernels for their limits. A kernel that does not answer is not in the map.
func (s *Server) readLimits(ctx context.Context, kernels []string) (map[string]limitsNow, map[string]string) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, errs := map[string]limitsNow{}, map[string]string{}
	for _, r := range s.fleet.FanOut(ctx, kernels, "GET", "/admin/limits", nil, "") {
		if msg, _ := errOf(r, ""); msg != "" {
			errs[r.Kernel] = msg
			continue
		}
		if v, ok := parseView("limits", r.Body, s.now()).(*dLimitsView); ok {
			out[r.Kernel] = limitsNowOf(v)
		} else {
			errs[r.Kernel] = "The kernel sent limits that the dashboard cannot read."
		}
	}
	return out, errs
}

// ---------- the form of the limits ----------

// limitsForm is the form of the rate limits: the values as the person typed them, and a message for each field
// that is not good. The names of the fields are the keys of Errs.
type limitsForm struct {
	From        string // the kernel whose values fill the form
	Differ      bool   // the kernels have different limits
	TimeoutMs   string
	MaxInFlight string
	PerSecond   string
	Burst       string
	Rules       []ruleRow
	NewOp       string
	NewRate     string
	NewBurst    string
	Ops         []string // the operations of the catalog that have no rule yet, for the select
	Errs        map[string]string
	Err         string // one sentence above the form
}

type ruleRow struct {
	Op, Rate, Burst string
	Remove          bool
}

// E gives the message of a field, or "".
func (f *limitsForm) E(name string) string { return f.Errs[name] }

func fnum(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// formOf fills the form from the limits of one kernel.
func formOf(kernel string, n limitsNow) *limitsForm {
	f := &limitsForm{From: kernel, TimeoutMs: strconv.FormatInt(n.TimeoutMs, 10), MaxInFlight: strconv.FormatInt(n.MaxInFlight, 10),
		PerSecond: fnum(n.PerSecond), Burst: strconv.Itoa(n.Burst), Errs: map[string]string{}}
	for _, op := range sortedOps(n.Ops) {
		r := n.Ops[op]
		f.Rules = append(f.Rules, ruleRow{Op: op, Rate: fnum(r.PerSecond), Burst: strconv.Itoa(r.Burst)})
	}
	return f
}

func sortedOps(m map[string]dRateRule) []string {
	out := make([]string, 0, len(m))
	for op := range m {
		out = append(out, op)
	}
	sort.Strings(out)
	return out
}

// opNameRE is the name of an operation in a rule: feature.op.
var opNameRE = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)+$`)

const maxLimit = 1_000_000

// limitsWant is a checked form, as numbers.
type limitsWant struct {
	TimeoutMs   int64
	MaxInFlight int64
	PerSecond   float64
	Burst       int
	Ops         map[string]dRateRule
}

// parseLimitsForm reads the posted form. It returns the form as typed, with a message for each bad field, and
// the values when every field is good.
func parseLimitsForm(r *http.Request) (*limitsForm, *limitsWant) {
	v := func(k string) string { return strings.TrimSpace(r.PostFormValue(k)) }
	f := &limitsForm{From: v("from_kernel"), TimeoutMs: v("timeout_ms"), MaxInFlight: v("max_in_flight"), PerSecond: v("per_second"), Burst: v("burst"),
		NewOp: v("new_op"), NewRate: v("new_rate"), NewBurst: v("new_burst"), Errs: map[string]string{}}
	w := &limitsWant{Ops: map[string]dRateRule{}}
	var ok bool
	if w.TimeoutMs, ok = intField(f, "timeout_ms", f.TimeoutMs, 100, 300000, "The call timeout is a whole number of milliseconds from 100 to 300000."); !ok {
		w = nil
	}
	n, good := intField(f, "max_in_flight", f.MaxInFlight, 0, maxLimit, "Concurrent calls is a whole number from 0 to 1000000. 0 means no limit.")
	if w != nil && good {
		w.MaxInFlight = n
	} else {
		w = nil
	}
	rate, good := numField(f, "per_second", f.PerSecond, 0, "The rate is a number of calls a second, 0 or more. 0 switches the rate limit off.")
	burst, good2 := intField(f, "burst", f.Burst, 0, maxLimit, "The burst is a whole number from 0 to 1000000.")
	if good && good2 && rate > 0 && burst < 1 {
		f.Errs["burst"], good2 = "With a rate, the burst is 1 or more.", false
	}
	if w != nil && good && good2 {
		w.PerSecond, w.Burst = rate, int(burst)
	} else {
		w = nil
	}
	count, _ := strconv.Atoi(r.PostFormValue("rules"))
	for i := 0; i < count && i < 500; i++ {
		p := "rule" + strconv.Itoa(i) + "_"
		row := ruleRow{Op: v(p + "op"), Rate: v(p + "rate"), Burst: v(p + "burst"), Remove: r.PostFormValue(p+"remove") != ""}
		f.Rules = append(f.Rules, row)
		if !opNameRE.MatchString(row.Op) || len(row.Op) > 200 {
			f.Errs[p+"rate"], w = "This rule has no good operation name.", nil
			continue
		}
		if row.Remove {
			continue
		}
		pr, ok1 := numField(f, p+"rate", row.Rate, math.SmallestNonzeroFloat64, "Calls a second is a number above 0.")
		pb, ok2 := intField(f, p+"burst", row.Burst, 1, maxLimit, "The burst is a whole number from 1 to 1000000.")
		if ok1 && ok2 && w != nil {
			w.Ops[row.Op] = dRateRule{PerSecond: pr, Burst: int(pb)}
		} else {
			w = nil
		}
	}
	if f.NewOp != "" || f.NewRate != "" || f.NewBurst != "" {
		switch {
		case !opNameRE.MatchString(f.NewOp) || len(f.NewOp) > 200:
			f.Errs["new_op"], w = "Choose an operation for the new rule.", nil
		default:
			for _, row := range f.Rules {
				if row.Op == f.NewOp && !row.Remove {
					f.Errs["new_op"], w = "This operation has a rule already. Change it in its row.", nil
				}
			}
		}
		pr, ok1 := numField(f, "new_rate", f.NewRate, math.SmallestNonzeroFloat64, "Calls a second is a number above 0.")
		pb, ok2 := intField(f, "new_burst", f.NewBurst, 1, maxLimit, "The burst is a whole number from 1 to 1000000.")
		if ok1 && ok2 && w != nil {
			w.Ops[f.NewOp] = dRateRule{PerSecond: pr, Burst: int(pb)}
		} else {
			w = nil
		}
	}
	if w == nil {
		f.Err = "Some fields are not good. Nothing was sent."
	}
	return f, w
}

// intField checks a whole number from lo to hi. A bad value puts msg on the field.
func intField(f *limitsForm, name, val string, lo, hi int64, msg string) (int64, bool) {
	n, err := strconv.ParseInt(val, 10, 64)
	if err != nil || n < lo || n > hi {
		f.Errs[name] = msg
		return 0, false
	}
	return n, true
}

// numField checks a number of lo or more, at most maxLimit, with at most 3 decimals.
func numField(f *limitsForm, name, val string, lo float64, msg string) (float64, bool) {
	x, err := strconv.ParseFloat(val, 64)
	if err != nil || math.IsNaN(x) || math.IsInf(x, 0) || x < lo || x > maxLimit || math.Abs(x*1000-math.Round(x*1000)) > 1e-6 {
		f.Errs[name] = msg
		return 0, false
	}
	return x, true
}

// ---------- the review ----------

type reviewRow struct {
	Setting, Old, New string
}

// limitsBody is the body of PUT /admin/limits. A field that is nil stays as it is on the kernel.
type limitsBody struct {
	TimeoutMs   *int64    `json:"timeout_ms,omitempty"`
	MaxInFlight *int64    `json:"max_in_flight,omitempty"`
	RateLimit   *rateBody `json:"rate_limit,omitempty"`
}

type rateBody struct {
	PerSecond float64              `json:"per_second"`
	Burst     int                  `json:"burst"`
	Ops       map[string]dRateRule `json:"ops,omitempty"`
}

func msText(ms int64) string { return strconv.FormatInt(ms, 10) + " ms" }

func inFlightText(n int64) string {
	if n == 0 {
		return "no limit"
	}
	return strconv.FormatInt(n, 10) + " at most"
}

func rateText(r float64) string {
	if r == 0 {
		return "off"
	}
	return fnum(r) + " calls/s"
}

func ruleText(r dRateRule, ok bool) string {
	if !ok {
		return "no rule"
	}
	return fnum(r.PerSecond) + " calls/s, burst " + strconv.Itoa(r.Burst)
}

// limitsChanges compares the wanted limits with the limits of each kernel. It gives a row for each value that
// changes on at least one kernel, and the body that makes the change: only the parts that change. A kernel whose
// limits are not known counts as different in every value.
func limitsChanges(want *limitsWant, kernels []string, now map[string]limitsNow) ([]reviewRow, limitsBody) {
	var rows []reviewRow
	var body limitsBody
	// add makes one row: old gives the text of the old value on a kernel and whether it differs.
	add := func(setting, newText string, old func(limitsNow) (string, bool)) bool {
		var olds []string
		byKernel := map[string]string{}
		for _, k := range kernels {
			n, known := now[k]
			text, differs := "not known", true
			if known && n.Known {
				text, differs = old(n)
			}
			if differs {
				olds = append(olds, k)
				byKernel[k] = text
			}
		}
		if len(olds) == 0 {
			return false
		}
		same := true
		for _, k := range olds {
			same = same && byKernel[k] == byKernel[olds[0]]
		}
		oldText := byKernel[olds[0]]
		if !same {
			var parts []string
			for _, k := range olds {
				parts = append(parts, k+": "+byKernel[k])
			}
			oldText = strings.Join(parts, " · ")
		} else if len(olds) < len(kernels) {
			oldText += " on " + strings.Join(olds, ", ")
		}
		rows = append(rows, reviewRow{setting, oldText, newText})
		return true
	}
	if add("Call timeout", msText(want.TimeoutMs), func(n limitsNow) (string, bool) { return msText(n.TimeoutMs), n.TimeoutMs != want.TimeoutMs }) {
		body.TimeoutMs = &want.TimeoutMs
	}
	if add("Concurrent calls", inFlightText(want.MaxInFlight), func(n limitsNow) (string, bool) {
		return inFlightText(n.MaxInFlight), n.MaxInFlight != want.MaxInFlight
	}) {
		body.MaxInFlight = &want.MaxInFlight
	}
	rate := add("Rate", rateText(want.PerSecond), func(n limitsNow) (string, bool) { return rateText(n.PerSecond), n.PerSecond != want.PerSecond })
	rate = add("Burst", strconv.Itoa(want.Burst), func(n limitsNow) (string, bool) { return strconv.Itoa(n.Burst), n.Burst != want.Burst }) || rate
	all := map[string]bool{}
	for op := range want.Ops {
		all[op] = true
	}
	for _, k := range kernels {
		for op := range now[k].Ops {
			all[op] = true
		}
	}
	ops := make([]string, 0, len(all))
	for op := range all {
		ops = append(ops, op)
	}
	sort.Strings(ops)
	for _, op := range ops {
		w, has := want.Ops[op]
		newText := ruleText(w, has)
		if !has {
			newText = "removed"
		}
		rate = add("Rule of "+op, newText, func(n limitsNow) (string, bool) {
			o, had := n.Ops[op]
			return ruleText(o, had), had != has || o != w
		}) || rate
	}
	if rate {
		body.RateLimit = &rateBody{PerSecond: want.PerSecond, Burst: want.Burst}
		if len(want.Ops) > 0 {
			body.RateLimit.Ops = want.Ops
		}
	}
	return rows, body
}

// reviewKey signs the review of a change: the person, the change, the kernels, the body and the end time. It is
// derived from the key of the flash, so it needs no setting of its own.
func (s *Server) reviewSig(user, action string, kernels []string, body string, exp int64) string {
	k := hmac.New(sha256.New, s.flashKey)
	k.Write([]byte("gopcorn-dashboard review v1"))
	m := hmac.New(sha256.New, k.Sum(nil))
	m.Write([]byte(user + "\x00" + action + "\x00" + strings.Join(kernels, "\x01") + "\x00" + body + "\x00" + strconv.FormatInt(exp, 10)))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// reviewTTL is how long a review stays good.
const reviewTTL = 10 * time.Minute

// ---------- the page ----------

type dangerItem struct {
	Title, Warn, Href, Button string
}

// dangerItems are the changes that cannot be undone, for the danger zone of the page: links to the pages of
// their forms. A role sees the ones that it may make.
func dangerItems(role string) []dangerItem {
	var out []dangerItem
	if roleRank(role) >= roleRank(RoleOperator) {
		out = append(out, dangerItem{"Send events again", "This sends the dead letters of a topic again. A subscriber can get an event twice.", "/data/events#replay", "Send again…"})
	}
	if roleRank(role) >= roleRank(RoleAdmin) {
		out = append(out,
			dangerItem{"Revoke an admin token", "A revoked token stops at once. You cannot revoke the token that this dashboard uses.", "/data/tokens", "Revoke…"},
			dangerItem{"Revoke an API key", "A revoked key stops at once. Its callers get errors.", "/data/keys", "Revoke…"})
	}
	return out
}

// runtimeData is what the page needs. chosen are the kernels to tick (none: all). form, when not nil, is a form of
// the limits that came back with errors.
func (s *Server) runtimeData(c *Ctx, chosen []string, form *limitsForm) map[string]any {
	ctx, cancel := context.WithTimeout(c.R.Context(), 5*time.Second)
	defer cancel()
	names := s.kernelNames()
	pick := newPick(names, s.knownKernels(chosen))
	var logs []rtLogLevel
	var policies []rtPolicy
	var limits map[string]limitsNow
	var limitErrs map[string]string
	var cats map[string][]catalogFeature
	done := make(chan struct{}, 4)
	go func() {
		for _, r := range s.fleet.FanOut(ctx, names, "GET", "/admin/log-level", nil, "") {
			l := rtLogLevel{Kernel: r.Kernel}
			l.Err, _ = errOf(r, "")
			if v, ok := parseView("log-level", r.Body, s.now()).(*logLevelView); ok && l.Err == "" {
				l.Level = strings.ToLower(v.Level)
			} else if l.Err == "" {
				l.Err = "The kernel sent a log level that the dashboard cannot read."
			}
			logs = append(logs, l)
		}
		done <- struct{}{}
	}()
	go func() {
		for _, r := range s.fleet.FanOut(ctx, names, "GET", "/admin/policy", nil, "") {
			p := rtPolicy{Kernel: r.Kernel}
			p.Err, _ = errOf(r, "")
			if v, ok := parseView("policy", r.Body, s.now()).(*policyView); ok && p.Err == "" {
				p.View = v
			} else if p.Err == "" {
				p.Err = "The kernel sent a policy that the dashboard cannot read."
			}
			policies = append(policies, p)
		}
		done <- struct{}{}
	}()
	go func() { limits, limitErrs = s.readLimits(ctx, names); done <- struct{}{} }()
	go func() { cats = s.catalogs(ctx, true); done <- struct{}{} }()
	for range 4 {
		<-done
	}
	sort.Slice(logs, func(i, j int) bool { return logs[i].Kernel < logs[j].Kernel })
	sort.Slice(policies, func(i, j int) bool { return policies[i].Kernel < policies[j].Kernel })

	// The log level that every ticked kernel has, or "" when they differ or are not known.
	level := ""
	for i, l := range logs {
		if i == 0 {
			level = l.Level
		} else if l.Level != level {
			level = ""
		}
	}
	// The form of the limits: the values of the first ticked kernel that answered.
	if form == nil {
		for _, k := range append(pick.ticked(), names...) {
			if n, ok := limits[k]; ok {
				form = formOf(k, n)
				break
			}
		}
	}
	if form != nil {
		first, ok := limits[form.From]
		for _, k := range names {
			if n, has := limits[k]; has && ok && !n.same(first) {
				form.Differ = true
			}
		}
		has := map[string]bool{}
		for _, r := range form.Rules {
			has[r.Op] = true
		}
		seen := map[string]bool{}
		for _, list := range cats {
			for _, f := range list {
				for _, o := range f.Ops {
					if op := f.Name + "." + o.Name; !has[op] && !seen[op] {
						seen[op] = true
						form.Ops = append(form.Ops, op)
					}
				}
			}
		}
		sort.Strings(form.Ops)
	}
	var limitErrList []rtLogLevel
	for _, k := range names {
		if e, ok := limitErrs[k]; ok {
			limitErrList = append(limitErrList, rtLogLevel{Kernel: k, Err: e})
		}
	}
	return map[string]any{
		"Title": "Runtime", "Path": "/settings/runtime", "Pick": pick, "Levels": logLevels, "Level": level, "Logs": logs,
		"Policies": policies, "Limits": form, "LimitErrs": limitErrList,
		"CanOperate": roleRank(c.User.Role) >= roleRank(RoleOperator), "CanAdmin": roleRank(c.User.Role) >= roleRank(RoleAdmin),
		"Danger": dangerItems(c.User.Role), "Docs": docsAdminAPI,
	}
}

// runtimePage is GET /settings/runtime. ?kernel= ticks only that kernel (more than one may be given).
func (s *Server) runtimePage(c *Ctx) {
	c.Render("runtime", s.runtimeData(c, c.R.URL.Query()["kernel"], nil))
}

// runtimeRedirect sends an old page of the runtime settings to its card on the new page, with its query.
func runtimeRedirect(anchor string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		to := "/settings/runtime"
		if q := r.URL.Query(); len(q["kernel"]) > 0 {
			to += dataQuery(q["kernel"])
		}
		if anchor != "" {
			to += "#" + anchor
		}
		http.Redirect(w, r, to, http.StatusMovedPermanently)
	}
}

// pickedKernels reads the kernels of a form. It answers the person and returns nil when there is none.
func (s *Server) pickedKernels(c *Ctx) []string {
	names := s.knownKernels(c.R.PostForm["kernels"])
	if len(names) == 0 {
		c.Error(400, "Choose at least one kernel.")
	}
	return names
}

// failText says why the kernels that failed did not take a change.
func failText(v *actView) string {
	var why []string
	for _, r := range v.Rows {
		if !r.Result.OK() {
			msg := r.Result.Error
			if msg == "" {
				msg = "status " + strconv.Itoa(r.Result.Status)
			}
			why = append(why, r.Result.Kernel+": "+msg)
		}
	}
	return strings.Join(why, "; ")
}

// logLevelSet is POST /settings/runtime/log-level: one click on a level sends it at once.
func (s *Server) logLevelSet(c *Ctx) {
	level := c.R.PostFormValue("level")
	known := false
	for _, l := range logLevels {
		known = known || l == level
	}
	if !known {
		c.Error(400, "The log level is error, warn, info or debug.")
		return
	}
	names := s.pickedKernels(c)
	if names == nil {
		return
	}
	body, _ := json.Marshal(map[string]string{"level": level})
	v := s.sendChange(c, mustAction("log-level"), nil, body, names)
	if v.OK == v.Total {
		c.done("The log level is " + level + " on " + strings.Join(names, ", ") + ".")
	} else {
		c.failed("The log level did not change on " + failText(v) + ".")
	}
	http.Redirect(c.W, c.R, "/settings/runtime#log-level", http.StatusSeeOther)
}

// policyReload is POST /settings/runtime/policy: the kernels read their policy file again.
func (s *Server) policyReload(c *Ctx) {
	names := s.pickedKernels(c)
	if names == nil {
		return
	}
	v := s.sendChange(c, mustAction("policy-reload"), nil, nil, names)
	if v.OK == v.Total {
		c.done("The policy is reloaded on " + strings.Join(names, ", ") + ".")
	} else {
		c.failed("The policy did not reload on " + failText(v) + ".")
	}
	http.Redirect(c.W, c.R, "/settings/runtime#policy", http.StatusSeeOther)
}

// limitsReview is POST /settings/runtime/limits: it checks the form and shows the review. A form with errors
// comes back with the values as typed.
func (s *Server) limitsReview(c *Ctx) {
	form, want := parseLimitsForm(c.R)
	chosen := c.R.PostForm["kernels"]
	names := s.knownKernels(chosen)
	if want != nil && len(names) == 0 {
		form.Err, want = "Choose at least one kernel.", nil
	}
	if want == nil {
		s.render(c.W, c.R, c.Sess, "runtime", s.runtimeData(c, chosen, form), http.StatusBadRequest)
		return
	}
	now, _ := s.readLimits(c.R.Context(), names)
	rows, body := limitsChanges(want, names, now)
	if len(rows) == 0 {
		form.Err = "Nothing changed. The kernels have these limits already."
		s.render(c.W, c.R, c.Sess, "runtime", s.runtimeData(c, chosen, form), http.StatusOK)
		return
	}
	b, _ := json.Marshal(body)
	exp := s.now().Add(reviewTTL).Unix()
	c.Render("review", map[string]any{
		"Title": "Review changes", "Path": "/settings/runtime", "Change": "Rate limits", "Rows": rows, "Kernels": names,
		"Action": "limits", "Body": string(b), "Exp": exp, "Sig": s.reviewSig(c.User.Username, "limits", names, string(b), exp),
	})
}

// reviewConfirm is POST /settings/runtime/confirm: it sends the change of a review, when the signature is good,
// the review is not too old and the person is the same.
func (s *Server) reviewConfirm(c *Ctx) {
	r := c.R
	action, body := r.PostFormValue("action"), r.PostFormValue("body")
	def, ok := findAction(action)
	if !ok || action != "limits" {
		c.Error(400, "There is no such change to confirm.")
		return
	}
	if roleRank(c.User.Role) < roleRank(def.Role) {
		c.Error(403, "This change needs the role "+def.Role+".")
		return
	}
	kernels := r.PostForm["kernels"]
	exp, _ := strconv.ParseInt(r.PostFormValue("exp"), 10, 64)
	want := s.reviewSig(c.User.Username, action, kernels, body, exp)
	if !hmac.Equal([]byte(want), []byte(r.PostFormValue("sig"))) || !json.Valid([]byte(body)) {
		c.Error(400, "This review is not valid. Make the change again.")
		return
	}
	if s.now().Unix() > exp {
		c.Error(400, "This review is too old. Make the change again.")
		return
	}
	names := s.knownKernels(kernels)
	if len(names) != len(kernels) {
		c.Error(400, "A kernel of this review is not set up any more. Make the change again.")
		return
	}
	v := s.sendChange(c, def, nil, []byte(body), names)
	s.actResultPage(c, v, "/settings/runtime", "Runtime")
}
