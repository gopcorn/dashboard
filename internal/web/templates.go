package web

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html/template"
	"io/fs"
	"math"
	"path"
	"strconv"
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
	"asset": assetURL,
	"rate":  fmtRate,
	"nbsp":  func(s string) string { return strings.NewReplacer(" ms", "\u00a0ms", " s", "\u00a0s").Replace(s) }, // a number stays with its unit
	"num":   fmtInt,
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
	"ts":     func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05") },
	"clock":  func(t time.Time) string { return t.UTC().Format("15:04:05") }, // the time of day in UTC
	"msdur":  fmtMs,                                                          // a time in milliseconds, in words
	"hash":   func(s string) string { return s[:min(len(s), 12)] },           // the start of a hash
	"uptime": fmtUptime,
	"ms":     func(v float64) string { return fmt.Sprintf("%.0f ms", v) },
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
	"list":       func(s ...string) []string { return s },
	"minus":      func(a, b int) int { return a - b },
	"part":       func(pct, of int) float64 { return float64(min(max(pct, 0), 100)) * float64(of) / 100 }, // pct percent of a length
	"iso":        func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
	"trend":      trend,
	"themeColor": themeColor,
	"json":       renderJSON,
	"dur":        fmtDur,                                                                // a time in seconds, in words
	"upto":       upTo,                                                                  // a percentile, which is the upper bound of a latency bucket
	"share":      fmtShare,                                                              // a share of 0 to 1, in percent
	"bound":      fmtBound,                                                              // a bucket bound in seconds, in words
	"fnum":       func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }, // a number as it is: 20, 0.5
	// scale is a bar length of 0 to 100 on a bar that is of units long. A length that is not 0 stays at least 1 unit.
	"scale": func(v float64, of int) float64 {
		if v <= 0 {
			return 0
		}
		return math.Max(1, math.Round(math.Min(v, 100)*float64(of))/100)
	},
	"tone":    toneOf,
	"div1000": func(v float64) float64 { return v / 1000 }, // milliseconds to seconds
	"joined":  func(s []string) string { return strings.Join(s, ", ") },
	"plural":  plural,
	"shape": func(class string) template.HTML { // the shape of the newest point of a kernel line: "k3"
		k := 0
		fmt.Sscanf(class, "k%d", &k)
		return template.HTML(shapeOf(k))
	},
}

// fmtInt writes a whole number with a comma between each three digits: "6,000".
func fmtInt(v int64) string {
	s := fmt.Sprintf("%d", v)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// fmtUptime writes how long a kernel is up: "3d 4h", "2h 5m", "4m 10s".
func fmtUptime(sec float64) string {
	d := time.Duration(sec) * time.Second
	if d >= 24*time.Hour {
		return fmt.Sprintf("%dd %dh", int(d.Hours())/24, int(d.Hours())%24)
	}
	if d >= time.Hour {
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dm %ds", int(d.Minutes()), int(d.Seconds())%60)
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

// assetVersion is a short hash of every file under static/. The layout adds it to the address of each stylesheet and
// script (?v=...), so a new release is never drawn with the files of the old one that a browser keeps for an hour.
var assetVersion = func() string {
	h := sha256.New()
	_ = fs.WalkDir(staticFS, "static", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		b, _ := fs.ReadFile(staticFS, p)
		h.Write([]byte(p))
		h.Write(b)
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))[:10]
}()

// assetURL is the template function asset: "/static/name?v=hash".
func assetURL(name string) string { return "/static/" + name + "?v=" + assetVersion }
