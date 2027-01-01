package web

import (
	"strings"
	"testing"
	"time"

	"github.com/gopcorn/dashboard/internal/fleet"
)

func queryEntries() []logEntry {
	at := func(s int) time.Time { return logT0.Add(time.Duration(s) * time.Second) }
	return append(logLineEntries([]fleet.LogFeed{
		{Kernel: "eu-1", Lines: []fleet.LogLine{
			{Time: at(0), Level: "ERROR", Msg: "ledger down", RequestID: "r1", TraceID: "t1", Attrs: map[string]string{"feature": "wallet", "op": "debit", "attempt": "12"}},
			{Time: at(-10), Level: "WARN", Msg: "slow call", Attrs: map[string]string{"feature": "orders", "attempt": "3", "path": `C:\tmp`}},
			{Time: at(-20), Level: "DEBUG", Msg: "tick"},
		}},
		{Kernel: "eu-2", Lines: []fleet.LogLine{{Time: at(-30), Level: "INFO", Msg: "started"}, {Time: at(-40), Msg: "plain"}}},
	}), logEntry{Time: at(-50), Level: levelError, Source: srcCall, Kernel: "eu-2", Feature: "orders", Op: "place", Subject: "orders.place", Status: 503, DurationMs: 1500, HasDuration: true},
		logEntry{Time: at(-60), Level: levelAudit, Source: srcDashboard, Kernels: []string{"eu-1", "eu-2"}, Subject: "act.feature-set", Actor: "olga"})
}

func TestLogQuery(t *testing.T) {
	all := "ledger down|slow call|tick|started|plain|orders.place|act.feature-set"
	for q, want := range map[string]string{
		``:                            all,
		`severity>=WARNING`:           "ledger down|slow call|orders.place",
		`severity<INFO`:               "tick",
		`severity=audit`:              "act.feature-set",
		`level=DEFAULT`:               "plain",
		`severity=(ERROR OR WARNING)`: "ledger down|slow call|orders.place",
		`NOT severity=(ERROR OR WARNING) source=log`: "tick|started|plain",
		`feature="orders"`:                           "slow call|orders.place",
		`feature=ORDERS source=log`:                  "slow call",
		`-feature:*`:                                 "tick|started|plain|act.feature-set",
		`kernel!=eu-1`:                               "started|plain|orders.place", // the audit entry went to eu-1 too
		`kernel:eu`:                                  all,
		`attrs.attempt>3`:                            "ledger down", // as numbers: "12" is more than 3
		`jsonPayload.attempt<=3`:                     "slow call",
		`attrs.attempt:*`:                            "ledger down|slow call",
		`attrs.path="C:\\tmp"`:                       "slow call",
		`status>=500 AND duration_ms>1000`:           "orders.place",
		`message=~"^(ledger|slow) "`:                 "ledger down|slow call",
		`message!~"^(ledger|slow) " source=log`:      "tick|started|plain",
		`message=~"\bcall\b"`:                        "slow call",
		`trace_id=t1`:                                "ledger down",
		`request=r1`:                                 "ledger down",
		`actor=olga`:                                 "act.feature-set",
		`"ledger down"`:                              "ledger down",
		`LEDGER`:                                     "ledger down",
		`down OR tick`:                               "ledger down|tick",
		`"OR"`:                                       "orders.place|slow call", // in quotes it is text
		// OR binds before AND, as in Google Cloud.
		`feature=orders AND slow OR down`:           "slow call",
		`(feature=orders AND slow) OR down`:         "ledger down|slow call",
		`timestamp>="2026-12-20T14:47:46Z"`:         "ledger down",
		`timestamp>=2026-12-21`:                     "",
		`message:("slow" OR "tick") NOT message:ow`: "tick",
	} {
		m, err := parseLogQuery(q)
		if err != nil {
			t.Errorf("%s: %v", q, err)
			continue
		}
		got := map[string]bool{}
		es := queryEntries()
		for i := range es {
			if m == nil || m(&es[i]) {
				got[es[i].Subject] = true
			}
		}
		n := 0
		for _, w := range strings.Split(want, "|") {
			if w != "" {
				n++
				if !got[w] {
					t.Errorf("%s: no %q in %v", q, w, got)
				}
			}
		}
		if len(got) != n {
			t.Errorf("%s: got %v, want %s", q, got, want)
		}
	}
}

func TestLogQueryErrors(t *testing.T) {
	for q, want := range map[string]string{
		`feature="a`:                     "a quote is not closed",
		`(a OR b`:                        "a ( is not closed",
		`a)`:                             `")" is not expected here`,
		`AND a`:                          `"AND" is not expected here`,
		`a AND`:                          "the query ends too early",
		`feature=`:                       "feature= needs a value",
		`color=red`:                      `there is no field "color"`,
		`severity=loud`:                  `there is no severity "loud"`,
		`severity>AUDIT`:                 "has no order",
		`status>many`:                    "needs a number",
		`message=~"("`:                   "is not a regular expression",
		`timestamp>yesterday`:            "is not a time",
		`a ! b`:                          "! needs = or ~",
		strings.Repeat("(", 30) + "a":    "too many levels",
		strings.Repeat("NOT ", 30) + "a": "too many levels",
		strings.Repeat("a ", 101):        "more than 100 terms",
		strings.Repeat("a", 2001):        "longer than 2000",
	} {
		if _, err := parseLogQuery(q); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%.40s: %v, want %q", q, err, want)
		}
	}
}

func FuzzLogQuery(f *testing.F) {
	for _, s := range []string{`severity>=WARNING`, `a=(b OR -c)`, `"x\"y" AND NOT z:*`, `!`, `-`, `=~`, "é:ü"} {
		f.Add(s)
	}
	es := queryEntries()
	f.Fuzz(func(t *testing.T, q string) {
		if m, err := parseLogQuery(q); err == nil && m != nil {
			for i := range es {
				m(&es[i])
			}
		}
	})
}

// Every example on the page is a good query.
func TestLogExamples(t *testing.T) {
	for _, e := range logExamples {
		if _, err := parseLogQuery(e.Query); err != nil {
			t.Errorf("%s: %v", e.Query, err)
		}
	}
}

func TestLogFacets(t *testing.T) {
	text := func(f logFilter, key string) string {
		m, err := parseLogQuery(f.Query)
		if err != nil {
			t.Fatal(err)
		}
		for _, fc := range facetsOf(queryEntries(), f, m, logT0) {
			if fc.Key == key {
				var out []string
				for _, v := range fc.Values {
					s := v.Value + "=" + string(rune('0'+v.N))
					if v.On {
						s += "*"
					}
					out = append(out, s)
				}
				return strings.Join(out, " ")
			}
		}
		return ""
	}
	for _, tc := range []struct {
		f         logFilter
		key, want string
	}{
		{logFilter{}, "level", "error=2 audit=1 debug=1 info=1 log=1 warn=1"},
		{logFilter{}, "kernel", "eu-1=4 eu-2=4"}, // the audit entry counts for both
		// A field does not narrow its own numbers, the others do.
		{logFilter{Level: "error"}, "level", "error=2* audit=1 debug=1 info=1 log=1 warn=1"},
		{logFilter{Level: "error"}, "feature", "orders=1 wallet=1"},
		{logFilter{Level: "error,warn"}, "feature", "orders=2 wallet=1"},
		{logFilter{Query: "source=log"}, "feature", "orders=1 wallet=1"},
		{logFilter{Feature: "gone"}, "feature", "gone=0* orders=2 wallet=1"}, // a chosen value stays
	} {
		if got := text(tc.f, tc.key); got != tc.want {
			t.Errorf("%+v %s: %q, want %q", tc.f, tc.key, got, tc.want)
		}
	}
	for _, tc := range [][3]string{{"", "a", "a"}, {"a", "b", "a,b"}, {"a,b", "a", "b"}, {"a", "A", ""}} {
		if got := toggled(tc[0], tc[1]); got != tc[2] {
			t.Errorf("toggled(%q, %q) = %q", tc[0], tc[1], got)
		}
	}
	f := logFilterOf(map[string][]string{"level": {"error,loud,warn,error"}, "live": {"off"}, "query": {" a "}})
	if f.Level != "error,warn" || !f.Paused || f.Query != "a" {
		t.Errorf("filter %+v", f)
	}
}

// The list: the query narrows it, an error shows as text, and a paused page has no stream.
func TestLogsQueryPage(t *testing.T) {
	fl := fleet.NewFleet(nil)
	ts, st := testServerWith(t, fl)
	op, _ := signIn(t, ts, st, "olga", RoleOperator)
	_, page := get(op, ts.URL, `/logs?query=actor%3Dolga+AND+message%3A"login"`)
	wantAll(t, "query", page, `<b>login.ok</b>`, `value="actor=olga AND message:&#34;login&#34;"`, `id="lf-level-audit"`, `src="/static/logs.js`,
		`sse-connect="/live/logs?query=actor%3Dolga&#43;AND&#43;message%3A%22login%22"`, `data-fields="[[&#34;timestamp&#34;`)
	if _, page = get(op, ts.URL, `/logs?query=NOT+actor%3Dolga`); strings.Contains(page, "login.ok") {
		t.Error("the query does not narrow the list")
	}
	_, page = get(op, ts.URL, `/logs?query="<b>"%3D1`)
	wantAll(t, "error", page, `role="alert">There is no field &#34;&lt;b`, "The query has an error.")
	_, page = get(op, ts.URL, `/logs?live=off&level=audit`)
	wantAll(t, "paused", page, `The live stream is off.`, `href="/logs?level=audit">Stream logs</a>`, `<input type="hidden" name="live" value="off">`)
	if strings.Contains(page, "sse-connect") {
		t.Error("a paused page has a live stream")
	}
}

func TestLogNoteMissingFeatureLines(t *testing.T) {
	got := logNote([]fleet.LogFeed{{Kernel: "k", Missing: []string{"http://f:9191"}}}, true)
	if got != "Log lines shown from k. k: no feature log lines from http://f:9191." {
		t.Error(got)
	}
}
