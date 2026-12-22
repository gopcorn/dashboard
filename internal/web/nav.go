package web

import (
	"net/http"
	"strings"
)

// ---------- the navigation: five sections, their tabs and links ----------

// navSections is the one source of the navigation. The rail, the tab strip, the breadcrumb, the palette and the
// search page all read it. A section has tabs; a tab has links. A tab with one link is a plain tab. A tab with more
// links (Settings) shows them as a second row under the tabs. The target of a tab is the first link that the role
// may see; the target of a section is its first tab. A link has the least role that sees it: the handlers still
// check the role themselves.
var navSections = []navSection{
	{Key: "overview", Label: "Overview", Href: "/", Icon: "fleet", Badge: "alerts", Prefixes: []string{"/kernels/"}, Tabs: []navTab{
		{Label: "Overview", Links: []navLink{{"Overview", "/", RoleViewer}}},
		{Label: "Metrics", Links: []navLink{{"Metrics", "/metrics", RoleViewer}}},
		{Label: "Alerts", Links: []navLink{{"Alerts", "/alerts", RoleViewer}}},
	}},
	{Key: "features", Label: "Features", Href: "/features", Icon: "features", Badge: "features", Tabs: []navTab{
		{Label: "Features", Links: []navLink{{"Features", "/features", RoleViewer}}},
	}},
	{Key: "operations", Label: "Operations", Href: "/operations", Icon: "operations", Prefixes: []string{"/operations/"}, Tabs: []navTab{
		{Label: "Operations", Links: []navLink{{"Operations", "/operations", RoleViewer}}},
		{Label: "Calls", Links: []navLink{{"Calls", "/data/calls", RoleViewer}}},
		{Label: "Catalog", Links: []navLink{{"Catalog", "/data/catalog", RoleViewer}}},
	}},
	{Key: "logs", Label: "Logs", Href: "/logs", Icon: "logs", Tabs: []navTab{
		{Label: "Logs", Links: []navLink{{"Logs", "/logs", RoleViewer}}},
	}},
	{Key: "settings", Label: "Settings", Href: "/settings", Icon: "settings", Tabs: []navTab{
		{Label: "Runtime", Links: []navLink{{"Runtime", "/settings/runtime", RoleViewer}}},
		{Label: "Appearance", Links: []navLink{{"Appearance", "/settings/appearance", RoleViewer}}},
		{Label: "Access", Links: []navLink{
			{"Tokens", "/data/tokens", RoleViewer},
			{"API keys", "/data/keys", RoleViewer},
			{"Security", "/data/security", RoleViewer},
		}},
		{Label: "Team", Links: []navLink{
			{"Users", "/users", RoleAdmin},
			{"Account", "/account", RoleViewer},
		}},
		{Label: "Kernel", Links: []navLink{
			{"Version and config", "/data/info", RoleViewer},
			{"Storage", "/data/storage", RoleViewer},
			{"Events", "/data/events", RoleViewer},
			{"Workflows", "/data/workflows", RoleViewer},
			{"Runners", "/data/runners", RoleViewer},
			{"Processes", "/data/processes", RoleViewer},
		}},
	}},
}

type navSection struct {
	Key, Label string
	Href       string   // the address of the section in the rail
	Icon       string   // a name of the icon template
	Badge      string   // the rail badge: "alerts", "features" or ""
	Prefixes   []string // more paths of the section: a path that starts with one of them is in the section
	Tabs       []navTab
}

type navTab struct {
	Label string
	Links []navLink
}

type navLink struct {
	Label, Href, Role string
}

// navView is the navigation of one page for one role.
type navView struct {
	Items    []navItemView // the five rail items
	Section  string        // the label of the current section; "" when the page is in no section
	Tabs     []navLinkView // the tab strip; empty when the section has one tab or none
	TabsName string        // the accessible name of the tab strip
	Sub      []navLinkView // the second row (Settings): the links of the current tab
	SubName  string
}

type navItemView struct {
	Label, Href, Icon, Badge string
	Current                  bool
}

type navLinkView struct {
	Label, Href string
	Current     bool
}

// allowed gives the links of a tab that the role may see.
func (t navTab) allowed(rank int) []navLink {
	var out []navLink
	for _, l := range t.Links {
		if rank >= roleRank(l.Role) {
			out = append(out, l)
		}
	}
	return out
}

// navFind gives the section, the tab and the link of a path; -1 for none. An exact link comes first, then the
// prefixes of a section (its first tab). The section address itself (/settings) also counts.
func navFind(path string) (sec, tab, link int) {
	for si, s := range navSections {
		for ti, t := range s.Tabs {
			for li, l := range t.Links {
				if l.Href == path {
					return si, ti, li
				}
			}
		}
	}
	for si, s := range navSections {
		if s.Href == path {
			return si, 0, -1
		}
		for _, p := range s.Prefixes {
			if strings.HasPrefix(path, p) {
				return si, 0, -1
			}
		}
	}
	return -1, -1, -1
}

// buildNav makes the navigation of the page at path for role.
func buildNav(path, role string) navView {
	rank := roleRank(role)
	si, ti, li := navFind(path)
	var v navView
	for i, s := range navSections {
		v.Items = append(v.Items, navItemView{Label: s.Label, Href: s.Href, Icon: s.Icon, Badge: s.Badge, Current: i == si})
	}
	if si < 0 {
		return v
	}
	s := navSections[si]
	v.Section = s.Label
	var tabs []navLinkView
	for i, t := range s.Tabs {
		links := t.allowed(rank)
		if len(links) == 0 {
			continue
		}
		tabs = append(tabs, navLinkView{Label: t.Label, Href: links[0].Href, Current: i == ti})
		if i == ti && len(t.Links) > 1 {
			v.SubName = t.Label
			for j, l := range t.Links {
				if rank >= roleRank(l.Role) {
					v.Sub = append(v.Sub, navLinkView{Label: l.Label, Href: l.Href, Current: j == li})
				}
			}
		}
	}
	if len(tabs) > 1 {
		v.Tabs, v.TabsName = tabs, s.Label
	}
	return v
}

// navTarget is the first page of a section that the role may see.
func navTarget(key, role string) string {
	rank := roleRank(role)
	for _, s := range navSections {
		if s.Key != key {
			continue
		}
		for _, t := range s.Tabs {
			if links := t.allowed(rank); len(links) > 0 {
				return links[0].Href
			}
		}
	}
	return "/"
}

// sectionRedirect sends /settings to the first page of the section.
func sectionRedirect(key string) func(*Ctx) {
	return func(c *Ctx) { http.Redirect(c.W, c.R, navTarget(key, c.User.Role), http.StatusFound) }
}
