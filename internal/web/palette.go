package web

import (
	"context"
	"net/url"
	"sort"
	"strings"
	"unicode"
)

// ---------- search: the command palette and the search page ----------

// The palette (static/palette.js) asks GET /palette.json once, when it opens first on a page. The list holds the
// pages that the role of the person may see, the kernels, the features, the operations of the first connected
// kernel (when its catalog is in the short cache) and the actions that the role may run. An action row only opens
// the form of the change: it never sends a change. The server builds the list from what it holds: it never waits
// for a kernel. GET /search?q= ranks the same list with the same rules, for people with no script.

// paletteItem is one row. Href is a path of the dashboard.
type paletteItem struct {
	Label string `json:"label"`
	Group string `json:"group"`
	Href  string `json:"href"`
	Hint  string `json:"hint,omitempty"`
}

// The groups, in the order of the list.
const (
	groupPages      = "Pages"
	groupKernels    = "Kernels"
	groupFeatures   = "Features"
	groupOperations = "Operations"
	groupActions    = "Actions"
)

var groupOrder = map[string]int{groupPages: 0, groupKernels: 1, groupFeatures: 2, groupOperations: 3, groupActions: 4}

// palettePages are the pages of the rail, with the same role rules as the layout.
var palettePages = []struct{ label, href, hint, role string }{
	{"Fleet", "/", "Monitor", RoleViewer},
	{"Features", "/features", "Monitor", RoleViewer},
	{"Failures", "/failures", "Monitor", RoleViewer},
	{"Alerts", "/alerts", "Monitor", RoleViewer},
	{"History", "/history", "Monitor", RoleViewer},
	{"Metrics", "/metrics", "Monitor", RoleViewer},
	{"Version and config", "/data/info", "Run", RoleViewer},
	{"Operations", "/operations", "Run", RoleViewer},
	{"Calls", "/data/calls", "Run", RoleViewer},
	{"Events", "/data/events", "Run", RoleViewer},
	{"Storage", "/data/storage", "Run", RoleViewer},
	{"Workflows", "/data/workflows", "Run", RoleViewer},
	{"Runners", "/data/runners", "Run", RoleViewer},
	{"Processes", "/data/processes", "Run", RoleViewer},
	{"Catalog", "/data/catalog", "Run", RoleViewer},
	{"Actions", "/actions", "Control", RoleOperator},
	{"Policy", "/data/policy", "Control", RoleViewer},
	{"Limits", "/data/limits", "Control", RoleViewer},
	{"Log level", "/data/log-level", "Control", RoleViewer},
	{"Tokens", "/data/tokens", "Control", RoleViewer},
	{"API keys", "/data/keys", "Control", RoleViewer},
	{"Security", "/data/security", "Control", RoleViewer},
	{"Audit", "/audit", "Record", RoleViewer},
	{"Kernel audit", "/data/audit", "Record", RoleViewer},
	{"Live kernel audit", "/kernel-audit", "Record", RoleViewer},
	{"Users", "/users", "Record", RoleAdmin},
	{"Account", "/account", "Your account", RoleViewer},
}

// paletteItems builds the list for a role. It reads the fleet state and the short cache, and never waits for a kernel.
func (s *Server) paletteItems(role string) []paletteItem {
	rank := roleRank(role)
	var out []paletteItem
	for _, p := range palettePages {
		if rank >= roleRank(p.role) {
			out = append(out, paletteItem{p.label, groupPages, p.href, p.hint})
		}
	}
	states := s.fleet.States()
	now := s.now()
	features := map[string]int{}
	var featureNames []string
	first := ""
	for _, st := range states {
		out = append(out, paletteItem{st.Name, groupKernels, "/kernels/" + url.PathEscape(st.Name), "Kernel, " + statusOf(st, now)})
		if first == "" && st.Connected {
			first = st.Name
		}
		for _, f := range st.Snap.Features {
			if features[f.Name] == 0 {
				featureNames = append(featureNames, f.Name)
			}
			features[f.Name]++
		}
	}
	sort.Strings(featureNames)
	for _, f := range featureNames {
		out = append(out, paletteItem{f, groupFeatures, "/features?feature=" + url.QueryEscape(f), "Feature on " + plural(features[f], "kernel", "kernels")})
	}
	var ops []paletteItem
	if first != "" {
		v, ok, fresh := s.kcache.peek(first, "/admin/catalog", ttlCatalog, now)
		if !fresh {
			// Fill the cache for the next time, in the background: the list does not wait for it.
			go func() {
				_, _ = cachedGet[[]catalogFeature](context.Background(), s, first, "/admin/catalog", ttlCatalog)
			}()
		}
		if cat, _ := v.([]catalogFeature); ok {
			for _, f := range cat {
				for _, o := range f.Ops {
					ops = append(ops, paletteItem{f.Name + "." + o.Name, groupOperations, "/operations/" + url.PathEscape(f.Name) + "/" + url.PathEscape(o.Name), "Operation on " + first})
				}
			}
		}
	}
	out = append(out, ops...)
	if rank < roleRank(RoleOperator) {
		return out
	}
	for _, a := range actionList {
		if rank >= roleRank(a.Role) {
			out = append(out, paletteItem{a.Title, groupActions, "/actions#" + a.ID, "Opens the form"})
		}
	}
	for _, f := range featureNames {
		out = append(out, paletteItem{"Turn " + f + " on or off", groupActions, "/features?feature=" + url.QueryEscape(f), "Opens the panel of the feature"})
	}
	for _, o := range ops {
		out = append(out, paletteItem{"Turn " + o.Label + " on or off", groupActions, o.Href, "Opens the page of the operation"})
	}
	return out
}

// paletteScore is how well label matches the query q; -1 is no match. static/palette.js has the same rules in
// its function score: change both together.
//
//	the same text: 1000
//	the label starts with q: 900, less 1 for each extra character (at most 99)
//	a word of the label starts with q: 700, less the same
//	the label holds q: 500, less 1 for each character before it (at most 99)
//	the letters of q come in the label in that order: 100, plus 1 for each letter, plus 2, 4, 6... for letters
//	that follow the one before (at most 299 in all)
//
// Case does not count, and spaces at the two ends of q do not count. A word starts after a character that is not
// a letter or a digit.
func paletteScore(label, q string) int {
	l := []rune(strings.ToLower(label))
	k := []rune(strings.ToLower(strings.TrimSpace(q)))
	if len(k) == 0 {
		return 0
	}
	extra := min(len(l)-len(k), 99)
	at := indexRunes(l, k, 0)
	switch {
	case at < 0:
	case len(l) == len(k):
		return 1000
	case at == 0:
		return 900 - extra
	default:
		for i := at; i >= 0; i = indexRunes(l, k, i+1) {
			if !isWordRune(l[i-1]) {
				return 700 - extra
			}
		}
		return 500 - min(at, 99)
	}
	score, run, j, last := 0, 0, 0, -2
	for i := 0; i < len(l) && j < len(k); i++ {
		if l[i] != k[j] {
			continue
		}
		if last == i-1 {
			run++
			score += 2 * run
		} else {
			run = 0
		}
		score++
		last = i
		j++
	}
	if j < len(k) {
		return -1
	}
	return 100 + min(score, 299)
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }

// indexRunes is the first index at or after from where k starts in l, or -1.
func indexRunes(l, k []rune, from int) int {
	for i := from; i+len(k) <= len(l); i++ {
		ok := true
		for j := range k {
			if l[i+j] != k[j] {
				ok = false
				break
			}
		}
		if ok {
			return i
		}
	}
	return -1
}

// paletteRank keeps the items that match q, best first; equal scores keep the order of the groups and then the
// order of the list. An empty q keeps all items in the order of the list. limit > 0 cuts the list.
func paletteRank(items []paletteItem, q string, limit int) []paletteItem {
	type scored struct {
		it    paletteItem
		score int
		pos   int
	}
	var list []scored
	for i, it := range items {
		if sc := paletteScore(it.Label, q); sc >= 0 {
			list = append(list, scored{it, sc, i})
		}
	}
	if strings.TrimSpace(q) != "" {
		sort.SliceStable(list, func(i, j int) bool {
			a, b := list[i], list[j]
			if a.score != b.score {
				return a.score > b.score
			}
			if groupOrder[a.it.Group] != groupOrder[b.it.Group] {
				return groupOrder[a.it.Group] < groupOrder[b.it.Group]
			}
			return a.pos < b.pos
		})
	}
	if limit > 0 && len(list) > limit {
		list = list[:limit]
	}
	out := make([]paletteItem, len(list))
	for i, x := range list {
		out[i] = x.it
	}
	return out
}

const paletteLimit = 50

func (s *Server) paletteJSON(c *Ctx) {
	writeJSONBody(c.W, 200, map[string]any{"items": s.paletteItems(c.User.Role)})
}

// searchPage is the search for people with no script: a form, and the ranked list.
func (s *Server) searchPage(c *Ctx) {
	q := strings.TrimSpace(c.R.URL.Query().Get("q"))
	if len([]rune(q)) > 100 {
		q = string([]rune(q)[:100])
	}
	items := s.paletteItems(c.User.Role)
	data := map[string]any{"Title": "Search", "Q": q}
	if q == "" {
		var pages []paletteItem
		for _, it := range items {
			if it.Group == groupPages {
				pages = append(pages, it)
			}
		}
		data["Pages"] = pages
	} else {
		data["Results"] = paletteRank(items, q, paletteLimit)
	}
	c.Render("search", data)
}
