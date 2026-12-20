package web

import (
	"fmt"
	"html/template"
	"io/fs"
	"math"
	"path"
	"strings"
	"time"
)

func parseTemplates() (map[string]*template.Template, error) {
	base := template.New("base").Funcs(funcs)
	entries, err := fs.ReadDir(templateFS, "templates")
	if err != nil {
		return nil, err
	}
	shared, err := base.ParseFS(templateFS, "templates/_*.html")
	if err != nil {
		return nil, err
	}
	pages := map[string]*template.Template{}
	for _, e := range entries {
		n := e.Name()
		if strings.HasPrefix(n, "_") {
			continue
		}
		t, err := shared.Clone()
		if err != nil {
			return nil, err
		}
		if _, err := t.ParseFS(templateFS, path.Join("templates", n)); err != nil {
			return nil, fmt.Errorf("%s: %w", n, err)
		}
		pages[strings.TrimSuffix(n, ".html")] = t
	}
	return pages, nil
}

var funcs = template.FuncMap{
	"rate": func(v float64) string {
		switch {
		case v == 0:
			return "0"
		case v < 10:
			return fmt.Sprintf("%.2f", v)
		case v < 1000:
			return fmt.Sprintf("%.1f", v)
		}
		return fmt.Sprintf("%.0f", v)
	},
	"num": func(v int64) string {
		s := fmt.Sprintf("%d", v)
		for i := len(s) - 3; i > 0; i -= 3 {
			s = s[:i] + "," + s[i:]
		}
		return s
	},
	"ago": func(t time.Time) string {
		if t.IsZero() {
			return "never"
		}
		d := time.Since(t)
		switch {
		case d < 2*time.Second:
			return "now"
		case d < time.Minute:
			return fmt.Sprintf("%ds ago", int(d.Seconds()))
		case d < time.Hour:
			return fmt.Sprintf("%dm ago", int(d.Minutes()))
		case d < 48*time.Hour:
			return fmt.Sprintf("%dh ago", int(d.Hours()))
		}
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	},
	"ts": func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05") },
	"uptime": func(sec float64) string {
		d := time.Duration(sec) * time.Second
		if d >= 24*time.Hour {
			return fmt.Sprintf("%dd %dh", int(d.Hours())/24, int(d.Hours())%24)
		}
		if d >= time.Hour {
			return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
		}
		return fmt.Sprintf("%dm %ds", int(d.Minutes()), int(d.Seconds())%60)
	},
	"ms": func(v float64) string { return fmt.Sprintf("%.0f ms", v) },
	"short": func(s string) string {
		if len(s) > 10 {
			return s[:10]
		}
		return s
	},
	"upper": strings.ToUpper,
	"deref": func(v any) any {
		switch t := v.(type) {
		case *float64:
			if t != nil {
				return *t
			}
		case *time.Time:
			if t != nil {
				return *t
			}
		}
		return nil
	},
	"list":  func(s ...string) []string { return s },
	"add":   func(a, b int) int { return a + b },
	"minus": func(a, b int) int { return a - b },
	"seq": func(n int) []int {
		out := make([]int, n)
		for i := range out {
			out[i] = i
		}
		return out
	},
	"contains": func(list []string, s string) bool {
		for _, x := range list {
			if x == s {
				return true
			}
		}
		return false
	},
	"iso":   func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
	"spark": spark,
	"trend": trend,
	"json":  renderJSON,
}

// trend draws the line of a tile: an SVG that fills the width of the tile, with a soft area under the line.
// class may add "bad" for a line in the colour of errors. The highest value is in the accessible name.
func trend(vals []float64, label, class string) template.HTML {
	const w, h = 200, 40
	cls := "trend"
	if class != "" {
		cls += " " + class
	}
	if len(vals) < 2 {
		return template.HTML(fmt.Sprintf(`<svg class="%s" viewBox="0 0 %d %d" preserveAspectRatio="none" role="img" aria-label="%s: no data yet"></svg>`,
			template.HTMLEscapeString(cls), w, h, template.HTMLEscapeString(label)))
	}
	hi := 0.0
	for _, v := range vals {
		hi = math.Max(hi, v)
	}
	top := hi
	if top == 0 {
		top = 1
	}
	var pts strings.Builder
	for i, v := range vals {
		x := float64(i) / float64(len(vals)-1) * w
		y := (h - 2) - v/top*(h-6)
		fmt.Fprintf(&pts, "%.1f,%.1f ", x, y)
	}
	line := strings.TrimSpace(pts.String())
	return template.HTML(fmt.Sprintf(`<svg class="%s" viewBox="0 0 %d %d" preserveAspectRatio="none" role="img" aria-label="%s, highest %.2f">`+
		`<polygon class="area" points="0,%d %s %d,%d"/><polyline fill="none" stroke="currentColor" stroke-width="2" vector-effect="non-scaling-stroke" stroke-linejoin="round" points="%s"/></svg>`,
		template.HTMLEscapeString(cls), w, h, template.HTMLEscapeString(label), hi, h, line, w, h, line))
}

// spark draws a small line chart of values as inline SVG. It is made here, so the page needs no script.
func spark(vals []float64, label string) template.HTML {
	const w, h = 220, 40
	if len(vals) < 2 {
		return template.HTML(`<svg class="spark" width="220" height="40" role="img" aria-label="no data"></svg>`)
	}
	hi := 0.0
	for _, v := range vals {
		hi = math.Max(hi, v)
	}
	if hi == 0 {
		hi = 1
	}
	var b strings.Builder
	fmt.Fprintf(&b, `<svg class="spark" width="%d" height="%d" viewBox="0 0 %d %d" role="img" aria-label="%s, highest %.1f"><polyline fill="none" stroke="currentColor" stroke-width="1.5" points="`, w, h, w, h, template.HTMLEscapeString(label), hi)
	for i, v := range vals {
		x := float64(i) / float64(len(vals)-1) * (w - 2)
		y := (h - 3) - v/hi*(h-6)
		fmt.Fprintf(&b, "%.1f,%.1f ", x+1, y)
	}
	b.WriteString(`"/></svg>`)
	return template.HTML(b.String())
}
