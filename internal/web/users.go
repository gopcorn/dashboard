package web

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gopcorn/dashboard/internal/auth"
	"github.com/gopcorn/dashboard/internal/store"
)

func validRole(r string) bool { return r == RoleViewer || r == RoleOperator || r == RoleAdmin }

func validUsername(u string) bool {
	if len(u) < 2 || len(u) > 64 {
		return false
	}
	for _, r := range u {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-@", r)) {
			return false
		}
	}
	return true
}

func (s *Server) usersPage(c *Ctx) {
	users, err := s.st.ListUsers(c.R.Context())
	if err != nil {
		c.Error(500, "Could not read the users.")
		return
	}
	c.Render("users", map[string]any{"Title": "Users", "Users": users})
}

// secretPage shows a one-time password once. It is not kept anywhere.
func (c *Ctx) secretPage(title, who, password string) {
	c.Render("secret", map[string]any{"Title": title, "Who": who, "Password": password})
}

func (s *Server) userCreate(c *Ctx) {
	r := c.R
	name, role, pw := strings.TrimSpace(r.PostFormValue("username")), r.PostFormValue("role"), r.PostFormValue("password")
	if !validUsername(name) || !validRole(role) {
		c.failed("Use 2 to 64 letters, digits or ._-@ for the name, and choose a role.")
		http.Redirect(c.W, r, "/users", http.StatusSeeOther)
		return
	}
	generated := false
	if pw == "" {
		pw, generated = auth.GeneratePassword(), true
	} else if err := s.policy.Check(name, pw); err != nil {
		c.failed(err.Error())
		http.Redirect(c.W, r, "/users", http.StatusSeeOther)
		return
	}
	h, err := auth.HashPassword(pw)
	if err != nil {
		c.Error(500, "Could not hash the password.")
		return
	}
	u, err := s.st.CreateUser(r.Context(), name, h, role, true) // the person must choose a password at the first sign in
	if err != nil {
		c.failed(err.Error())
		http.Redirect(c.W, r, "/users", http.StatusSeeOther)
		return
	}
	c.audit("user.create", u.Username, map[string]string{"role": role})
	if generated {
		c.secretPage("User created", u.Username, pw)
		return
	}
	c.done("Added the user " + u.Username + " with the role " + role + ".")
	http.Redirect(c.W, r, "/users", http.StatusSeeOther)
}

func (s *Server) userUpdate(c *Ctx) {
	r := c.R
	id, role, disabled := r.PathValue("id"), r.PostFormValue("role"), r.PostFormValue("disabled") == "on"
	if !validRole(role) {
		c.Error(400, "Choose a role.")
		return
	}
	u, err := s.st.UserByID(r.Context(), id)
	if err != nil {
		c.Error(404, "No such user.")
		return
	}
	if err := s.st.UpdateUser(r.Context(), id, role, disabled); err != nil {
		if errors.Is(err, store.ErrLastAdmin) {
			c.Error(400, "This is the last enabled admin. Make another user an admin first.")
			return
		}
		c.Error(500, "Could not save.")
		return
	}
	c.audit("user.update", u.Username, map[string]any{"role": role, "disabled": disabled})
	state := "active"
	if disabled {
		state = "disabled"
	}
	c.done("Saved " + u.Username + ": role " + role + ", " + state + ".")
	http.Redirect(c.W, r, "/users", http.StatusSeeOther)
}

func (s *Server) userReset(c *Ctx) {
	u, err := s.st.UserByID(c.R.Context(), c.R.PathValue("id"))
	if err != nil {
		c.Error(404, "No such user.")
		return
	}
	pw := auth.GeneratePassword()
	h, err := auth.HashPassword(pw)
	if err != nil || s.st.SetPassword(c.R.Context(), u.ID, h, true) != nil {
		c.Error(500, "Could not reset the password.")
		return
	}
	_ = s.st.DeleteUserSessions(c.R.Context(), u.ID, nil)
	_ = s.st.ClearFailures(c.R.Context(), userKey(u.Username))
	c.audit("user.reset_password", u.Username, nil)
	c.secretPage("Password reset", u.Username, pw)
}

func (s *Server) userDelete(c *Ctx) {
	u, err := s.st.UserByID(c.R.Context(), c.R.PathValue("id"))
	if err != nil {
		c.Error(404, "No such user.")
		return
	}
	if err := s.st.DeleteUser(c.R.Context(), u.ID); err != nil {
		if errors.Is(err, store.ErrLastAdmin) {
			c.Error(400, "This is the last enabled admin.")
			return
		}
		c.Error(500, "Could not delete the user.")
		return
	}
	c.audit("user.delete", u.Username, nil)
	c.done("Deleted the user " + u.Username + ".")
	http.Redirect(c.W, c.R, "/users", http.StatusSeeOther)
}

func (s *Server) userEndSessions(c *Ctx) {
	u, err := s.st.UserByID(c.R.Context(), c.R.PathValue("id"))
	if err != nil {
		c.Error(404, "No such user.")
		return
	}
	var keep []byte
	if u.ID == c.User.ID {
		keep = c.SessID
	}
	_ = s.st.DeleteUserSessions(c.R.Context(), u.ID, keep)
	c.audit("user.end_sessions", u.Username, nil)
	c.done("Ended the sessions of " + u.Username + ".")
	http.Redirect(c.W, c.R, "/users", http.StatusSeeOther)
}
