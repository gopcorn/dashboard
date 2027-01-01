package web

import (
	"net/http"
	"time"

	"github.com/gopcorn/dashboard/internal/fleet"
)

// ---------- theme and density, from two cookies ----------

// The themes of the dashboard. The first is the default. The key is the value of the "theme" cookie and of the
// data-theme attribute on the html element; base.css has one block of tokens for each.
const defaultTheme = "gopcorn"

type themeChoice struct {
	Key, Label, Desc string
	Side             string // the colour of the rail (--side): a browser on a phone paints its own bar with it
}

var themeChoices = []themeChoice{
	{"gopcorn", "Gopcorn", "The colors of the logo: brown, amber and teal on cream.", "#3A2412"},
	{"ocean", "Ocean", "Blue on a cool, light ground.", "#0C2038"},
	{"forest", "Forest", "Green on a soft, light ground.", "#0B2213"},
	{"night", "Night", "The dark theme: amber on dark brown.", "#100A05"},
}

// themeColor is the rail colour of a theme, for the theme-color meta element.
func themeColor(key string) string {
	for _, t := range themeChoices {
		if t.Key == key {
			return t.Side
		}
	}
	return themeChoices[0].Side
}

// prefs reads the theme and density cookies. Only the exact allowed values count. A theme that is not allowed gives
// the default theme; the density gives "" (comfortable). Older versions of the dashboard had
// other themes. The dark ones ("dark", "graphite") move to night, so a person who chose a dark page keeps a dark page;
// the light ones give the default.
func prefs(r *http.Request) (theme, density string) {
	theme = defaultTheme
	if c, err := r.Cookie("theme"); err == nil {
		switch c.Value {
		case "gopcorn", "ocean", "forest", "night":
			theme = c.Value
		case "dark", "graphite":
			theme = "night"
		}
	}
	if c, err := r.Cookie("density"); err == nil && c.Value == "compact" {
		density = c.Value
	}
	return theme, density
}

// ---------- the live numbers in the rail and the top bar ----------

// railView is the fleet line, the count badges and the live marker.
type railView struct {
	Total, Up, Down int
	Health          string // ok, warn, bad; "" when no kernel is set up
	Firing          int    // alerts firing, on the kernels that are up (the same number as the fleet page)
	FeaturesOff     int    // features that are off, on the kernels that stream now
	Live            string // Live, Stale, Offline
	LiveClass       string // ok, warn, bad
	OOB             bool   // set for the fragment: the badges and the marker are swapped out of band
}

func buildRail(states []fleet.State, now time.Time) railView {
	fv := buildFleet(states, now)
	v := railView{Total: fv.Total, Up: fv.Up, Down: fv.Total - fv.Up, Firing: fv.Firing}
	fresh, connected := 0, 0
	for _, r := range fv.Rows {
		if r.S.Connected {
			connected++
		}
		if r.Status == "down" || r.Status == "stale" {
			continue
		}
		fresh++
		v.FeaturesOff += r.FeaturesTotal - r.FeaturesOn
	}
	switch {
	case v.Total == 0:
		v.Health = ""
	case v.Up == v.Total:
		v.Health = "ok"
	case v.Up == 0:
		v.Health = "bad"
	default:
		v.Health = "warn"
	}
	switch {
	case fresh > 0:
		v.Live, v.LiveClass = "Live", "ok"
	case connected > 0:
		v.Live, v.LiveClass = "Stale", "warn"
	default:
		v.Live, v.LiveClass = "Offline", "bad"
	}
	return v
}

func (s *Server) rail() railView { return buildRail(s.fleet.States(), s.now()) }

// railFragment gives the fleet line, with the badges and the live marker out of band. The rail asks
// for it every 2 seconds. A person who must change the password gets no numbers: htmx goes to the
// password page instead.
func (s *Server) railFragment(c *Ctx) {
	if c.User.MustChange {
		c.W.Header().Set("HX-Redirect", "/account/password")
		c.W.WriteHeader(http.StatusNoContent)
		return
	}
	v := s.rail()
	v.OOB = true
	// The rail templates are in _layout.html, which every page has; "error" is the plainest page.
	c.Fragment("error", "rail_fragment", map[string]any{"Rail": v})
}
