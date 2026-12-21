package web

import (
	"net/http"
	"time"

	"github.com/gopcorn/dashboard/internal/fleet"
)

// ---------- theme and density, from two cookies ----------

// prefs reads the theme and density cookies. Only the exact allowed values count; anything else
// gives "", which means: follow the system (theme), comfortable (density).
func prefs(r *http.Request) (theme, density string) {
	if c, err := r.Cookie("theme"); err == nil && (c.Value == "light" || c.Value == "dark") {
		theme = c.Value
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
