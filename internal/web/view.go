package web

import (
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"math"
	"sort"
	"strings"
)

// lineChart draws a series as an SVG line with a filled area.
func lineChart(title, unit string, vals []float64) chart {
	c := chart{Title: title, Unit: unit}
	if len(vals) == 0 {
		return c
	}
	const w, h = 760, 150
	for _, v := range vals {
		c.Max = math.Max(c.Max, v)
	}
	c.Last = vals[len(vals)-1]
	top := c.Max
	if top == 0 {
		top = 1
	}
	var line strings.Builder
	for i, v := range vals {
		x := 1.0
		if len(vals) > 1 {
			x = float64(i)/float64(len(vals)-1)*(w-2) + 1
		}
		fmt.Fprintf(&line, "%.1f,%.1f ", x, (h-4)-v/top*(h-10))
	}
	pts := strings.TrimSpace(line.String())
	c.SVG = fmt.Sprintf(`<svg class="chart" viewBox="0 0 %d %d" role="img" aria-label="%s"><polygon class="area" points="1,%d %s %d,%d"/><polyline fill="none" stroke="currentColor" stroke-width="1.5" points="%s"/></svg>`,
		w, h, html.EscapeString(title), h-4, pts, w-1, h-4, pts)
	return c
}

// SafeHTML marks the chart svg as html. The svg is made here from numbers and an escaped title.
func (c chart) SafeSVG() template.HTML { return template.HTML(c.SVG) }

// renderJSON shows any JSON value as nested tables and lists. Every string is escaped.
func renderJSON(v any) template.HTML {
	var x any
	switch t := v.(type) {
	case json.RawMessage:
		if len(t) == 0 {
			return ""
		}
		if err := json.Unmarshal(t, &x); err != nil {
			return template.HTML(html.EscapeString(string(t)))
		}
	case []byte:
		if err := json.Unmarshal(t, &x); err != nil {
			return template.HTML(html.EscapeString(string(t)))
		}
	default:
		x = v
	}
	var b strings.Builder
	writeVal(&b, x, 0)
	return template.HTML(b.String())
}

func writeVal(b *strings.Builder, v any, depth int) {
	if depth > 8 {
		b.WriteString("<code>…</code>")
		return
	}
	switch t := v.(type) {
	case nil:
		b.WriteString(`<span class="muted">null</span>`)
	case bool:
		if t {
			b.WriteString(`<span class="pill ok">true</span>`)
		} else {
			b.WriteString(`<span class="pill off">false</span>`)
		}
	case float64:
		if t == math.Trunc(t) && math.Abs(t) < 1e15 {
			fmt.Fprintf(b, "%d", int64(t))
		} else {
			fmt.Fprintf(b, "%g", t)
		}
	case string:
		b.WriteString(html.EscapeString(t))
	case []any:
		if len(t) == 0 {
			b.WriteString(`<span class="muted">none</span>`)
			return
		}
		if rows, cols, ok := tableOf(t); ok {
			b.WriteString(`<table class="grid"><thead><tr>`)
			for _, c := range cols {
				b.WriteString("<th>" + html.EscapeString(c) + "</th>")
			}
			b.WriteString("</tr></thead><tbody>")
			for _, r := range rows {
				b.WriteString("<tr>")
				for _, c := range cols {
					b.WriteString("<td>")
					writeVal(b, r[c], depth+1)
					b.WriteString("</td>")
				}
				b.WriteString("</tr>")
			}
			b.WriteString("</tbody></table>")
			return
		}
		b.WriteString("<ul>")
		for _, e := range t {
			b.WriteString("<li>")
			writeVal(b, e, depth+1)
			b.WriteString("</li>")
		}
		b.WriteString("</ul>")
	case map[string]any:
		if len(t) == 0 {
			b.WriteString(`<span class="muted">empty</span>`)
			return
		}
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteString(`<dl class="kv">`)
		for _, k := range keys {
			b.WriteString("<dt>" + html.EscapeString(k) + "</dt><dd>")
			writeVal(b, t[k], depth+1)
			b.WriteString("</dd>")
		}
		b.WriteString("</dl>")
	default:
		b.WriteString(html.EscapeString(fmt.Sprint(t)))
	}
}

// tableOf says whether a list is a list of flat objects, and gives the rows and the columns.
func tableOf(list []any) ([]map[string]any, []string, bool) {
	var rows []map[string]any
	seen := map[string]bool{}
	var cols []string
	for _, e := range list {
		m, ok := e.(map[string]any)
		if !ok {
			return nil, nil, false
		}
		rows = append(rows, m)
		for k := range m {
			if !seen[k] {
				seen[k] = true
				cols = append(cols, k)
			}
		}
	}
	if len(cols) == 0 || len(cols) > 12 {
		return nil, nil, false
	}
	sort.Strings(cols)
	return rows, cols, true
}
