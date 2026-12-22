package web

// appearancePage is GET /settings/appearance: the choice of the theme. The page only shows the three choices. The
// buttons are handled by prefs.js, which saves the choice in a cookie of this browser (nothing goes to the server, and
// nothing is saved with the account). The server reads the cookie on each page, so the next page has the theme
// before it is drawn.
func (s *Server) appearancePage(c *Ctx) {
	c.Render("appearance", map[string]any{
		"Title": "Appearance", "Path": "/settings/appearance", "Themes": themeChoices, "Default": defaultTheme,
	})
}
