package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/gopcorn/dashboard/internal/auth"
	"github.com/gopcorn/dashboard/internal/store"
)

func userKey(name string) string { return "user:" + strings.ToLower(strings.TrimSpace(name)) }

// locked returns how long a key is still locked.
func (s *Server) locked(ctx context.Context, keys ...string) time.Duration {
	var most time.Duration
	for _, k := range keys {
		if _, until, err := s.st.Failures(ctx, k); err == nil {
			if d := until.Sub(s.now()); d > most {
				most = d
			}
		}
	}
	return most
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	if ss, _ := s.session(r); ss != nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.render(w, r, nil, "login", map[string]any{"Title": "Sign in"}, http.StatusOK)
}

func (s *Server) loginSubmit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	name, pw := strings.TrimSpace(r.PostFormValue("username")), r.PostFormValue("password")
	ip := s.clientIP(r)
	fail := func(msg string) {
		s.render(w, r, nil, "login", map[string]any{"Title": "Sign in", "Error": msg, "Username": name}, http.StatusUnauthorized)
	}
	if d := s.locked(ctx, userKey(name), "ip:"+ip); d > 0 {
		s.auditAnon(r, name, "login.locked", name, nil)
		fail(fmt.Sprintf("Too many failed attempts. Try again in %s.", d.Round(time.Second)))
		return
	}
	u, err := s.st.UserByName(ctx, name)
	ok := false
	switch {
	case err == nil && !u.Disabled:
		ok = auth.VerifyPassword(u.Hash, pw)
	default:
		auth.DummyVerify(pw) // an unknown name takes as long as a known one
	}
	if !ok {
		n, _ := s.st.RecordFailure(ctx, userKey(name), auth.LockFor)
		_, _ = s.st.RecordFailure(ctx, "ip:"+ip, func(n int) time.Duration { return auth.LockFor(n / 3) })
		s.auditAnon(r, name, "login.fail", name, map[string]any{"failures": n})
		time.Sleep(auth.DelayFor(n))
		fail("Wrong user name or password.")
		return
	}
	_ = s.st.ClearFailures(ctx, userKey(name))
	if err := s.startSession(w, r, u, "password"); err != nil {
		s.log.Error("session", "err", err)
		fail("Could not start a session. Try again.")
		return
	}
	_ = s.st.TouchLogin(ctx, u.ID)
	s.auditAnon(r, u.Username, "login.ok", u.Username, map[string]string{"method": "password"})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) logout(c *Ctx) {
	_ = s.st.DeleteSession(c.R.Context(), c.SessID)
	s.clearCookie(c.W)
	c.audit("logout", c.User.Username, nil)
	http.Redirect(c.W, c.R, "/login", http.StatusSeeOther)
}

// ---------- changing the password ----------

func (s *Server) passwordPage(c *Ctx) {
	c.Render("password", map[string]any{"Title": "Change password", "Forced": c.User.MustChange})
}

func (s *Server) passwordSubmit(c *Ctx) {
	r := c.R
	cur, next, again := r.PostFormValue("current"), r.PostFormValue("new"), r.PostFormValue("again")
	show := func(msg string) {
		c.S.render(c.W, r, c.Sess, "password", map[string]any{"Title": "Change password", "Forced": c.User.MustChange, "Error": msg}, http.StatusBadRequest)
	}
	key := userKey(c.User.Username)
	if d := s.locked(r.Context(), key); d > 0 {
		show(fmt.Sprintf("Too many wrong passwords. Try again in %s.", d.Round(time.Second)))
		return
	}
	if !auth.VerifyPassword(c.User.Hash, cur) {
		n, _ := s.st.RecordFailure(r.Context(), key, auth.LockFor)
		c.audit("password.change.fail", c.User.Username, map[string]int{"failures": n})
		show("The current password is wrong.")
		return
	}
	switch {
	case next != again:
		show("The two new passwords are not the same.")
		return
	case next == cur:
		show("The new password must be different from the current one.")
		return
	}
	if err := s.policy.Check(c.User.Username, next); err != nil {
		show(err.Error())
		return
	}
	h, err := auth.HashPassword(next)
	if err != nil {
		show("Could not save the password.")
		return
	}
	if err := s.st.SetPassword(r.Context(), c.User.ID, h, false); err != nil {
		show("Could not save the password.")
		return
	}
	_ = s.st.DeleteUserSessions(r.Context(), c.User.ID, c.SessID) // other browsers must sign in again
	_ = s.st.ClearFailures(r.Context(), key)
	c.audit("password.change", c.User.Username, nil)
	c.done("You changed your password. Other browsers are now signed out.")
	http.Redirect(c.W, r, "/account", http.StatusSeeOther)
}

// ---------- the account page ----------

func (s *Server) accountPage(c *Ctx) {
	keys, _ := s.st.ListPasskeys(c.R.Context(), c.User.ID)
	c.Render("account", map[string]any{"Title": "Account", "Passkeys": keys})
}

func (s *Server) endOtherSessions(c *Ctx) {
	_ = s.st.DeleteUserSessions(c.R.Context(), c.User.ID, c.SessID)
	c.audit("sessions.end_others", c.User.Username, nil)
	c.done("Signed out all other browsers and devices.")
	http.Redirect(c.W, c.R, "/account", http.StatusSeeOther)
}

// ---------- passkeys ----------

type waUser struct {
	id    string
	name  string
	creds []webauthn.Credential
}

func (u *waUser) WebAuthnID() []byte                         { return []byte(u.id) }
func (u *waUser) WebAuthnName() string                       { return u.name }
func (u *waUser) WebAuthnDisplayName() string                { return u.name }
func (u *waUser) WebAuthnCredentials() []webauthn.Credential { return u.creds }

func (s *Server) waUserFor(ctx context.Context, u *store.User) (*waUser, error) {
	keys, err := s.st.ListPasskeys(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	wu := &waUser{id: u.ID, name: u.Username}
	for _, k := range keys {
		var cred webauthn.Credential
		if json.Unmarshal(k.Credential, &cred) == nil {
			wu.creds = append(wu.creds, cred)
		}
	}
	return wu, nil
}

type ceremony struct {
	User    string               `json:"user,omitempty"`
	Session webauthn.SessionData `json:"session"`
}

func (s *Server) putCeremony(ctx context.Context, c ceremony) (string, error) {
	id := randomToken(24)
	b, _ := json.Marshal(c)
	return id, s.st.PutCeremony(ctx, id, b)
}

func (s *Server) takeCeremony(ctx context.Context, id string) (*ceremony, error) {
	b, err := s.st.TakeCeremony(ctx, id)
	if err != nil {
		return nil, err
	}
	var c ceremony
	return &c, json.Unmarshal(b, &c)
}

func writeJSONBody(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) passkeyRegisterBegin(c *Ctx) {
	wu, err := s.waUserFor(c.R.Context(), c.User)
	if err != nil {
		writeJSONBody(c.W, 500, map[string]string{"error": "could not read your passkeys"})
		return
	}
	opts, session, err := s.wa.BeginRegistration(wu,
		webauthn.WithExclusions(webauthn.Credentials(wu.creds).CredentialDescriptors()),
		webauthn.WithResidentKeyRequirement(protocol.ResidentKeyRequirementRequired),
		webauthn.WithAuthenticatorSelection(protocol.AuthenticatorSelection{
			ResidentKey: protocol.ResidentKeyRequirementRequired, UserVerification: protocol.VerificationRequired}))
	if err != nil {
		writeJSONBody(c.W, 500, map[string]string{"error": err.Error()})
		return
	}
	id, err := s.putCeremony(c.R.Context(), ceremony{User: c.User.ID, Session: *session})
	if err != nil {
		writeJSONBody(c.W, 500, map[string]string{"error": "could not start"})
		return
	}
	writeJSONBody(c.W, 200, map[string]any{"id": id, "options": opts})
}

func (s *Server) passkeyRegisterFinish(c *Ctx) {
	r := c.R
	cer, err := s.takeCeremony(r.Context(), r.URL.Query().Get("c"))
	if err != nil || cer.User != c.User.ID {
		writeJSONBody(c.W, 400, map[string]string{"error": "the request expired: try again"})
		return
	}
	wu, err := s.waUserFor(r.Context(), c.User)
	if err != nil {
		writeJSONBody(c.W, 500, map[string]string{"error": "could not read your passkeys"})
		return
	}
	cred, err := s.wa.FinishRegistration(wu, cer.Session, r)
	if err != nil {
		writeJSONBody(c.W, 400, map[string]string{"error": "the passkey was not accepted: " + err.Error()})
		return
	}
	b, _ := json.Marshal(cred)
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" {
		name = "Passkey " + s.now().Format("2006-01-02")
	}
	if err := s.st.AddPasskey(r.Context(), c.User.ID, cred.ID, b, name); err != nil {
		writeJSONBody(c.W, 500, map[string]string{"error": "could not save the passkey"})
		return
	}
	c.audit("passkey.add", c.User.Username, map[string]string{"name": name})
	writeJSONBody(c.W, 200, map[string]string{"ok": "added"})
}

func (s *Server) passkeyDelete(c *Ctx) {
	id, err := strconv.ParseInt(c.R.PathValue("id"), 10, 64)
	if err != nil {
		c.Error(400, "bad passkey")
		return
	}
	_ = s.st.DeletePasskey(c.R.Context(), c.User.ID, id)
	c.audit("passkey.delete", c.User.Username, map[string]int64{"id": id})
	c.done("Removed the passkey.")
	http.Redirect(c.W, c.R, "/account", http.StatusSeeOther)
}

func (s *Server) passkeyLoginBegin(w http.ResponseWriter, r *http.Request) {
	if d := s.locked(r.Context(), "ip:"+s.clientIP(r)); d > 0 {
		writeJSONBody(w, 429, map[string]string{"error": fmt.Sprintf("Too many failed attempts. Try again in %s.", d.Round(time.Second))})
		return
	}
	opts, session, err := s.wa.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		writeJSONBody(w, 500, map[string]string{"error": err.Error()})
		return
	}
	id, err := s.putCeremony(r.Context(), ceremony{Session: *session})
	if err != nil {
		writeJSONBody(w, 500, map[string]string{"error": "could not start"})
		return
	}
	writeJSONBody(w, 200, map[string]any{"id": id, "options": opts})
}

func (s *Server) passkeyLoginFinish(w http.ResponseWriter, r *http.Request) {
	ctx, ip := r.Context(), s.clientIP(r)
	deny := func(why string, err error) {
		n, _ := s.st.RecordFailure(ctx, "ip:"+ip, func(n int) time.Duration { return auth.LockFor(n / 3) })
		s.auditAnon(r, "", "login.fail", "passkey", map[string]any{"why": why, "failures": n})
		time.Sleep(auth.DelayFor(n))
		if err != nil {
			s.log.Info("passkey sign-in refused", "why", why, "err", err)
		}
		writeJSONBody(w, 401, map[string]string{"error": "That passkey was not accepted."})
	}
	cer, err := s.takeCeremony(ctx, r.URL.Query().Get("c"))
	if err != nil {
		deny("expired", err)
		return
	}
	var owner *store.User
	handler := func(rawID, userHandle []byte) (webauthn.User, error) {
		k, err := s.st.PasskeyByCred(ctx, rawID)
		if err != nil {
			return nil, err
		}
		u, err := s.st.UserByID(ctx, k.UserID)
		if err != nil {
			return nil, err
		}
		if u.Disabled || string(userHandle) != u.ID {
			return nil, errors.New("this passkey does not belong to an enabled user")
		}
		owner = u
		return s.waUserFor(ctx, u)
	}
	cred, err := s.wa.FinishDiscoverableLogin(handler, cer.Session, r)
	if err != nil || owner == nil {
		deny("invalid", err)
		return
	}
	b, _ := json.Marshal(cred) // the counter moved
	_ = s.st.UpdatePasskey(ctx, cred.ID, b)
	if err := s.startSession(w, r, owner, "passkey"); err != nil {
		writeJSONBody(w, 500, map[string]string{"error": "could not start a session"})
		return
	}
	_ = s.st.TouchLogin(ctx, owner.ID)
	s.auditAnon(r, owner.Username, "login.ok", owner.Username, map[string]string{"method": "passkey"})
	writeJSONBody(w, 200, map[string]string{"redirect": "/"})
}
