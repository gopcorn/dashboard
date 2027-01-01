package web

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// The query of the logs page: a small version of the Logging query language of Google Cloud.
//
//	severity>=WARNING AND feature="orders"
//	message:"timeout" AND NOT kernel=eu-2
//	attrs.attempt>3 AND message=~"^ledger"
//
// A comparison is field, operator, value. The operators are = and != (the whole value, upper and lower case are
// the same), : (contains; field:* is "the field exists"), =~ and !~ (a regular expression), and > >= < <=. A word
// with no field is a search in the text of the entry. AND, OR and NOT are in capitals; a minus is NOT; two terms
// with nothing between them are AND. As in Google Cloud, NOT binds first, then OR, then AND. One field can take
// more values: severity=(ERROR OR WARNING).

const (
	maxQuery      = 2000 // characters
	maxQueryTerms = 100
	maxQueryDepth = 20
)

// logMatch is one part of a parsed query.
type logMatch func(*logEntry) bool

// parseLogQuery reads a query. An empty query gives nil, which keeps every entry.
func parseLogQuery(q string) (logMatch, error) {
	if strings.TrimSpace(q) == "" {
		return nil, nil
	}
	if len(q) > maxQuery {
		return nil, fmt.Errorf("the query is longer than %d characters", maxQuery)
	}
	toks, err := lexLogQuery(q)
	if err != nil {
		return nil, err
	}
	p := &logParser{toks: toks}
	m, err := p.and()
	if err != nil {
		return nil, err
	}
	if t := p.peek(); t.kind != tokEnd {
		return nil, fmt.Errorf("%q is not expected here", t.text)
	}
	return m, nil
}

// ---------- tokens ----------

type tokKind int

const (
	tokEnd tokKind = iota
	tokWord
	tokString // in quotes: never an operator word
	tokOp     // = != : =~ !~ > >= < <=
	tokOpen
	tokClose
	tokMinus
)

type logToken struct {
	kind tokKind
	text string
}

func lexLogQuery(q string) ([]logToken, error) {
	var out []logToken
	r := []rune(q)
	for i := 0; i < len(r); {
		c := r[i]
		switch {
		case unicode.IsSpace(c):
			i++
		case c == '(':
			out, i = append(out, logToken{tokOpen, "("}), i+1
		case c == ')':
			out, i = append(out, logToken{tokClose, ")"}), i+1
		case c == '"':
			var b strings.Builder
			for i++; i < len(r) && r[i] != '"'; i++ {
				// \" and \\ are a quote and a backslash. Any other backslash stays, for a regular expression.
				if r[i] == '\\' && i+1 < len(r) && (r[i+1] == '"' || r[i+1] == '\\') {
					i++
				}
				b.WriteRune(r[i])
			}
			if i >= len(r) {
				return nil, errors.New("a quote is not closed")
			}
			out, i = append(out, logToken{tokString, b.String()}), i+1
		case strings.ContainsRune("=!:<>", c):
			op := string(c)
			if i+1 < len(r) {
				switch two := op + string(r[i+1]); two {
				case "!=", ">=", "<=", "=~", "!~":
					op = two
				}
			}
			if op == "!" {
				return nil, errors.New("! needs = or ~ after it: use != or !~, or write NOT")
			}
			out, i = append(out, logToken{tokOp, op}), i+len(op)
		case c == '-' && i+1 < len(r) && !unicode.IsSpace(r[i+1]) && (len(out) == 0 || out[len(out)-1].kind != tokOp):
			out, i = append(out, logToken{tokMinus, "-"}), i+1
		default:
			j := i
			for j < len(r) && !unicode.IsSpace(r[j]) && !strings.ContainsRune(`()"=!:<>`, r[j]) {
				j++
			}
			out, i = append(out, logToken{tokWord, string(r[i:j])}), j
		}
	}
	return out, nil
}

// ---------- the parser ----------

type logParser struct {
	toks      []logToken
	at, terms int
	depth     int
	field, op string // set inside field=( ... ): a value there is a comparison with this field
}

func (p *logParser) peek() logToken {
	if p.at < len(p.toks) {
		return p.toks[p.at]
	}
	return logToken{}
}

func (p *logParser) word(w string) bool { return p.peek() == logToken{tokWord, w} }

func (p *logParser) and() (logMatch, error) {
	left, err := p.or()
	if err != nil {
		return nil, err
	}
	for {
		if p.word("AND") {
			p.at++
		} else if k := p.peek().kind; k == tokEnd || k == tokClose {
			return left, nil
		}
		right, err := p.or()
		if err != nil {
			return nil, err
		}
		l := left
		left = func(e *logEntry) bool { return l(e) && right(e) }
	}
}

func (p *logParser) or() (logMatch, error) {
	left, err := p.not()
	if err != nil {
		return nil, err
	}
	for p.word("OR") {
		p.at++
		right, err := p.not()
		if err != nil {
			return nil, err
		}
		l := left
		left = func(e *logEntry) bool { return l(e) || right(e) }
	}
	return left, nil
}

func (p *logParser) not() (logMatch, error) {
	if p.word("NOT") || p.peek().kind == tokMinus {
		p.at++
		if p.depth++; p.depth > maxQueryDepth {
			return nil, errors.New("the query has too many levels")
		}
		defer func() { p.depth-- }()
		m, err := p.not()
		if err != nil {
			return nil, err
		}
		return func(e *logEntry) bool { return !m(e) }, nil
	}
	return p.term()
}

func (p *logParser) group() (logMatch, error) {
	p.at++ // the (
	if p.depth++; p.depth > maxQueryDepth {
		return nil, errors.New("the query has too many levels")
	}
	defer func() { p.depth-- }()
	m, err := p.and()
	if err != nil {
		return nil, err
	}
	if p.peek().kind != tokClose {
		return nil, errors.New("a ( is not closed")
	}
	p.at++
	return m, nil
}

func (p *logParser) term() (logMatch, error) {
	if p.terms++; p.terms > maxQueryTerms {
		return nil, fmt.Errorf("the query has more than %d terms", maxQueryTerms)
	}
	t := p.peek()
	switch {
	case t.kind == tokOpen:
		return p.group()
	case t.kind == tokEnd:
		return nil, errors.New("the query ends too early")
	case t.kind != tokWord && t.kind != tokString, t.kind == tokWord && (t.text == "AND" || t.text == "OR"):
		return nil, fmt.Errorf("%q is not expected here", t.text)
	}
	p.at++
	if p.field != "" {
		return compareLog(p.field, p.op, t.text)
	}
	if p.peek().kind != tokOp {
		return textLog(t.text), nil
	}
	field, err := logFieldName(t.text)
	if err != nil {
		return nil, err
	}
	op := p.peek().text
	p.at++
	v := p.peek()
	switch v.kind {
	case tokOpen:
		p.field, p.op = field, op
		m, err := p.group()
		p.field, p.op = "", ""
		return m, err
	case tokWord, tokString:
		p.at++
		return compareLog(field, op, v.text)
	}
	return nil, fmt.Errorf("%s%s needs a value", t.text, op)
}

// ---------- the fields ----------

// logFieldNames are the fields of an entry. The attributes of a log line are attrs.NAME.
var logFieldNames = []string{"severity", "source", "kernel", "feature", "op", "message", "request_id", "trace_id", "actor", "status", "duration_ms", "timestamp"}

// logFieldAliases are other names: the short ones, and the ones of Google Cloud.
var logFieldAliases = map[string]string{"level": "severity", "operation": "op", "msg": "message", "textpayload": "message",
	"request": "request_id", "trace": "trace_id", "time": "timestamp"}

func logFieldName(s string) (string, error) {
	l := strings.ToLower(s)
	for _, prefix := range []string{"attrs.", "jsonpayload."} {
		if strings.HasPrefix(l, prefix) && len(s) > len(prefix) {
			return "attrs." + s[len(prefix):], nil
		}
	}
	if a, ok := logFieldAliases[l]; ok {
		return a, nil
	}
	for _, n := range logFieldNames {
		if l == n {
			return n, nil
		}
	}
	return "", fmt.Errorf("there is no field %q: use %s or attrs.NAME (put text with a : or = in quotes)", s, strings.Join(logFieldNames, ", "))
}

// field gives the values of a field. Only an entry of a change that went to more kernels has more than one.
func (e *logEntry) field(name string) []string {
	one := func(s string) []string {
		if s == "" {
			return nil
		}
		return []string{s}
	}
	switch name {
	case "severity":
		return one(e.Level)
	case "source":
		return one(e.Source)
	case "kernel":
		if e.Kernel == "" {
			return e.Kernels
		}
		return one(e.Kernel)
	case "feature":
		return one(e.Feature)
	case "op":
		return one(e.Op)
	case "message":
		return one(strings.TrimSpace(e.Subject + " " + e.Message))
	case "request_id":
		return one(e.RequestID)
	case "trace_id":
		return one(e.TraceID)
	case "actor":
		return one(e.Actor)
	case "status":
		if e.Status != 0 {
			return one(strconv.Itoa(e.Status))
		}
	case "duration_ms":
		if e.HasDuration {
			return one(strconv.FormatFloat(e.DurationMs, 'f', -1, 64))
		}
	default:
		if k, ok := strings.CutPrefix(name, "attrs."); ok {
			if v, ok := e.Attrs[k]; ok {
				return []string{v}
			}
		}
	}
	return nil
}

// textLog is a word with no field: it is somewhere in the text of the entry.
func textLog(text string) logMatch {
	t := strings.ToLower(text)
	return func(e *logEntry) bool {
		for _, s := range []string{e.Subject, e.Message, e.RequestID, e.TraceID, e.Actor, e.Kernel, e.Feature} {
			if strings.Contains(strings.ToLower(s), t) {
				return true
			}
		}
		return false
	}
}

// severityRank orders the levels. An audit entry and a line with no level have no place in the order.
var severityRank = map[string]int{levelDebug: 1, levelInfo: 2, levelWarn: 3, levelError: 4}

var severityAliases = map[string]string{"warning": levelWarn, "default": levelLog, "critical": levelError, "notice": levelInfo}

func compareLog(field, op, val string) (logMatch, error) {
	if op == ":" && val == "*" {
		return func(e *logEntry) bool { return field == "timestamp" || len(e.field(field)) > 0 }, nil
	}
	anyOf := func(ok func(string) bool) logMatch {
		return func(e *logEntry) bool {
			for _, v := range e.field(field) {
				if ok(v) {
					return true
				}
			}
			return false
		}
	}
	not := func(m logMatch) logMatch { return func(e *logEntry) bool { return !m(e) } }
	order := strings.ContainsAny(op, "<>")
	inOrder := func(c int) bool {
		return op == ">" && c > 0 || op == ">=" && c >= 0 || op == "<" && c < 0 || op == "<=" && c <= 0
	}

	if op == "=~" || op == "!~" {
		if field == "timestamp" {
			return nil, errors.New("timestamp takes > >= < <= and =")
		}
		re, err := regexp.Compile(val) // RE2: the time to match grows with the text only
		if err != nil {
			return nil, fmt.Errorf("%q is not a regular expression", val)
		}
		m := anyOf(re.MatchString)
		if op == "!~" {
			m = not(m)
		}
		return m, nil
	}
	switch field {
	case "severity":
		lv := strings.ToLower(val)
		if a, ok := severityAliases[lv]; ok {
			lv = a
		}
		rank, ordered := severityRank[lv]
		if !ordered && lv != levelAudit && lv != levelLog {
			return nil, fmt.Errorf("there is no severity %q: use DEBUG, INFO, WARNING, ERROR, AUDIT or LOG", val)
		}
		if order {
			if !ordered {
				return nil, fmt.Errorf("severity %s has no order: use = or !=", strings.ToUpper(lv))
			}
			return anyOf(func(v string) bool { r, ok := severityRank[v]; return ok && inOrder(r-rank) }), nil
		}
		val = lv
	case "timestamp":
		t, err := time.Parse(time.RFC3339Nano, val)
		if err != nil {
			if t, err = time.Parse(time.DateOnly, val); err != nil {
				return nil, fmt.Errorf("%q is not a time: write it as \"2027-01-31T15:04:05Z\" or 2027-01-31", val)
			}
		}
		switch {
		case order:
			return func(e *logEntry) bool { return inOrder(e.Time.Compare(t)) }, nil
		case op == "=":
			return func(e *logEntry) bool { return e.Time.Equal(t) }, nil
		case op == "!=":
			return func(e *logEntry) bool { return !e.Time.Equal(t) }, nil
		}
		return nil, errors.New("timestamp takes > >= < <= and =")
	}
	switch {
	case order:
		n, err := strconv.ParseFloat(val, 64)
		if err != nil {
			return nil, fmt.Errorf("%s%s needs a number, not %q", field, op, val)
		}
		return anyOf(func(v string) bool {
			x, err := strconv.ParseFloat(v, 64)
			if err != nil || x != x {
				return false
			}
			switch {
			case x > n:
				return inOrder(1)
			case x < n:
				return inOrder(-1)
			}
			return inOrder(0)
		}), nil
	case op == ":":
		l := strings.ToLower(val)
		return anyOf(func(v string) bool { return strings.Contains(strings.ToLower(v), l) }), nil
	}
	m := anyOf(func(v string) bool { return strings.EqualFold(v, val) })
	if op == "!=" {
		m = not(m)
	}
	return m, nil
}

// ---------- the fields panel ----------

// A value of the filter (level, source, kernel, feature, op) can be a list with commas: level=error,warn.
// An entry passes when it has one of them.

func inList(list, v string) bool {
	for _, x := range strings.Split(list, ",") {
		if strings.EqualFold(x, v) {
			return true
		}
	}
	return false
}

// toggled is the list with v added, or removed when it is there.
func toggled(list, v string) string {
	var out []string
	found := false
	for _, x := range strings.Split(list, ",") {
		if x == "" {
			continue
		}
		if strings.EqualFold(x, v) {
			found = true
			continue
		}
		out = append(out, x)
	}
	if !found {
		out = append(out, v)
	}
	return strings.Join(out, ",")
}

// logFacet is one field of the panel, with the number of entries of each value.
type logFacet struct {
	Key, Label string
	Values     []logFacetValue
}

type logFacetValue struct {
	Value, Label, Href string
	N                  int
	On                 bool
}

const maxFacetValues = 12

var facetLabels = map[string]map[string]string{
	"level":  {levelError: "Error", levelWarn: "Warning", levelInfo: "Info", levelDebug: "Debug", levelAudit: "Audit", levelLog: "No level"},
	"source": {srcLog: "Log lines", srcCall: "Failed calls", srcKernel: "Kernel audit", srcDashboard: "Dashboard audit"},
}

// facetsOf counts the values of each field. The numbers of a field come from the entries that pass the rest of the
// filter, so a person sees what one more value would add.
func facetsOf(entries []logEntry, f logFilter, match logMatch, now time.Time) []logFacet {
	rest := make([]*logEntry, 0, len(entries)) // what the query, the search and the time keep
	base := logFilter{Q: f.Q, Range: f.Range}
	for i := range entries {
		if e := &entries[i]; base.keep(*e, now) && (match == nil || match(e)) {
			rest = append(rest, e)
		}
	}
	var out []logFacet
	for _, d := range []struct{ key, label, field string }{{"level", "Severity", "severity"}, {"source", "Source", "source"},
		{"kernel", "Kernel", "kernel"}, {"feature", "Feature", "feature"}, {"op", "Operation", "op"}} {
		others := f
		others.Q, others.Range = "", "" // already done
		*others.part(d.key) = ""
		n := map[string]int{}
		for _, e := range rest {
			if others.keep(*e, now) {
				for _, v := range e.field(d.field) {
					n[v]++
				}
			}
		}
		cur := *f.part(d.key)
		for _, v := range strings.Split(cur, ",") { // a chosen value stays in the panel, also with no entry
			if _, ok := n[v]; v != "" && !ok {
				n[v] = 0
			}
		}
		fc := logFacet{Key: d.key, Label: d.label}
		for v, c := range n {
			if strings.Contains(v, ",") {
				continue // it cannot be in a list
			}
			label := facetLabels[d.key][v]
			if label == "" {
				label = v
			}
			fc.Values = append(fc.Values, logFacetValue{Value: v, Label: label, N: c, On: inList(cur, v), Href: f.with(d.key, toggled(cur, v))})
		}
		sort.Slice(fc.Values, func(i, j int) bool {
			a, b := fc.Values[i], fc.Values[j]
			if a.On != b.On {
				return a.On
			}
			if a.N != b.N {
				return a.N > b.N
			}
			return a.Value < b.Value
		})
		if len(fc.Values) > maxFacetValues {
			fc.Values = fc.Values[:maxFacetValues]
		}
		if len(fc.Values) > 0 {
			out = append(out, fc)
		}
	}
	return out
}
