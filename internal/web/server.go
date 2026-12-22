// Package web is the dashboard's HTTP side: sign-in, pages rendered on the server, and
// live updates by server-sent events that carry HTML.
package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/gopcorn/dashboard/internal/auth"
	"github.com/gopcorn/dashboard/internal/config"
	"github.com/gopcorn/dashboard/internal/fleet"
	"github.com/gopcorn/dashboard/internal/store"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// Roles, from least to most.
const (
	RoleViewer   = "viewer"
	RoleOperator = "operator"
	RoleAdmin    = "admin"
)

func roleRank(r string) int {
	switch r {
	case RoleAdmin:
		return 3
	case RoleOperator:
		return 2
	case RoleViewer:
		return 1
	}
	return 0
}

// Server is the dashboard's web server.
type Server struct {
	cfg      *config.Config
	st       *store.Store
	fleet    *fleet.Fleet
	policy   *auth.Policy
	wa       *webauthn.WebAuthn
	log      *slog.Logger
	pages    map[string]*template.Template
	now      func() time.Time
	mux      *http.ServeMux
	finfo    featureInfoCache // the rollouts and tenant switches of the features, as the kernels told them last
	kcache   kernelCache      // short-lived GET answers of the kernels, for the operations pages
	flashKey []byte           // signs the flash cookie (flash.go)
	stripC   stripCache       // the metrics strip of the fleet page, kept for 30 seconds
	daudit   dashAuditCache   // the newest entries of the dashboard's audit log, for the logs (logs.go)
}

// New builds the server.
func New(cfg *config.Config, st *store.Store, fl *fleet.Fleet, policy *auth.Policy, log *slog.Logger) (*Server, error) {
	wa, err := webauthn.New(&webauthn.Config{RPDisplayName: "Gopcorn Dashboard", RPID: cfg.RPID, RPOrigins: []string{cfg.Origin}})
	if err != nil {
		return nil, fmt.Errorf("passkeys: %w", err)
	}
	s := &Server{cfg: cfg, st: st, fleet: fl, policy: policy, wa: wa, log: log, now: time.Now, flashKey: flashKeyFrom(cfg.SecretKey)}
	if s.pages, err = parseTemplates(); err != nil {
		return nil, err
	}
	s.routes()
	return s, nil
}

// Handler is the whole site.
func (s *Server) Handler() http.Handler { return s.secure(s.mux) }

func (s *Server) routes() {
	m := http.NewServeMux()
	s.mux = m
	static, _ := fs.Sub(staticFS, "static")
	m.Handle("GET /static/", http.StripPrefix("/static/", cacheFor(http.FileServerFS(static))))
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "ok") })
	m.HandleFunc("GET /readyz", s.readyz)

	m.HandleFunc("GET /login", s.loginPage)
	m.HandleFunc("POST /login", s.loginSubmit)
	m.HandleFunc("POST /login/passkey/begin", s.passkeyLoginBegin)
	m.HandleFunc("POST /login/passkey/finish", s.passkeyLoginFinish)

	// A signed-in person. Pages that need a changed password refuse until it is changed.
	m.HandleFunc("POST /logout", s.page(RoleViewer, true, s.logout))
	m.HandleFunc("GET /account/password", s.page(RoleViewer, false, s.passwordPage))
	m.HandleFunc("POST /account/password", s.page(RoleViewer, false, s.passwordSubmit))
	m.HandleFunc("GET /account", s.page(RoleViewer, true, s.accountPage))
	m.HandleFunc("POST /account/sessions/end", s.page(RoleViewer, true, s.endOtherSessions))
	m.HandleFunc("POST /account/passkeys/begin", s.page(RoleViewer, true, s.passkeyRegisterBegin))
	m.HandleFunc("POST /account/passkeys/finish", s.page(RoleViewer, true, s.passkeyRegisterFinish))
	m.HandleFunc("POST /account/passkeys/{id}/delete", s.page(RoleViewer, true, s.passkeyDelete))

	m.HandleFunc("GET /{$}", s.page(RoleViewer, true, s.overviewPage))
	m.HandleFunc("GET /live/fleet", s.page(RoleViewer, true, s.liveFleet))
	m.HandleFunc("GET /kernels/{name}", s.page(RoleViewer, true, s.kernelPage))
	m.HandleFunc("GET /live/kernels/{name}", s.page(RoleViewer, true, s.liveKernel))
	m.HandleFunc("GET /features", s.page(RoleViewer, true, s.featuresPage))
	m.HandleFunc("GET /live/features", s.page(RoleViewer, true, s.liveFeatures))
	m.HandleFunc("GET /operations", s.page(RoleViewer, true, s.operationsPage))
	m.HandleFunc("GET /operations/{feature}/{op}", s.page(RoleViewer, true, s.operationPage))
	m.HandleFunc("GET /fragments/operations", s.page(RoleViewer, false, s.operationsFragment))               // like the rail fragment: it refuses a one-time password itself
	m.HandleFunc("GET /fragments/operations/{feature}/{op}", s.page(RoleViewer, false, s.operationFragment)) // the same
	m.HandleFunc("GET /logs", s.page(RoleViewer, true, s.logsPage))
	m.HandleFunc("GET /live/logs", s.page(RoleViewer, true, s.liveLogs))
	// The old pages of the logs: the logs page with the same filter.
	m.HandleFunc("GET /failures", logsRedirect(levelError, "", map[string]string{"kernel": "kernel", "feature": "feature", "op": "op"}))
	m.HandleFunc("GET /kernel-audit", logsRedirect(levelAudit, "", map[string]string{"kernel": "kernel", "action": "q"}))
	m.HandleFunc("GET /data/audit", logsRedirect(levelAudit, "", map[string]string{"kernel": "kernel"}))
	m.HandleFunc("GET /audit", logsRedirect(levelAudit, srcDashboard, map[string]string{"actor": "q"}))
	m.HandleFunc("GET /alerts", s.page(RoleViewer, true, s.alertsPage))
	m.HandleFunc("GET /fragments/alerts", s.page(RoleViewer, true, s.alertsFragment))
	m.HandleFunc("GET /fragments/rail", s.page(RoleViewer, false, s.railFragment))       // it refuses a one-time password itself, without a redirect that htmx would swap in
	m.HandleFunc("GET /fragments/busiest", s.page(RoleViewer, false, s.busiestFragment)) // the same
	m.HandleFunc("POST /alerts/silence", s.page(RoleOperator, true, s.silenceAdd))
	m.HandleFunc("POST /alerts/silence/{id}/delete", s.page(RoleOperator, true, s.silenceDelete))
	m.HandleFunc("GET /history", historyRedirect) // the overview has the charts now
	m.HandleFunc("GET /metrics", s.page(RoleViewer, true, s.metricsPage))
	m.HandleFunc("GET /metrics.csv", s.page(RoleViewer, true, s.metricsCSV))
	m.HandleFunc("GET /data/{what}", s.page(RoleViewer, true, s.dataPage))
	m.HandleFunc("GET /fragments/data/{what}", s.page(RoleViewer, true, s.dataFragment))
	m.HandleFunc("GET /palette.json", s.page(RoleViewer, true, s.paletteJSON))
	m.HandleFunc("GET /search", s.page(RoleViewer, true, s.searchPage))
	m.HandleFunc("GET /settings", s.page(RoleViewer, true, sectionRedirect("settings"))) // the first page of the section
	m.HandleFunc("POST /act/{id}", s.page(RoleOperator, true, s.act))                    // the switches of the features and operations pages
	m.HandleFunc("GET /settings/runtime", s.page(RoleViewer, true, s.runtimePage))
	m.HandleFunc("GET /settings/appearance", s.page(RoleViewer, true, s.appearancePage))
	m.HandleFunc("POST /settings/runtime/log-level", s.page(RoleOperator, true, s.logLevelSet))
	m.HandleFunc("POST /settings/runtime/policy", s.page(RoleOperator, true, s.policyReload))
	m.HandleFunc("POST /settings/runtime/limits", s.page(RoleAdmin, true, s.limitsReview))
	m.HandleFunc("POST /settings/runtime/confirm", s.page(RoleAdmin, true, s.reviewConfirm))
	m.HandleFunc("POST /data/events/replay", s.page(RoleOperator, true, s.eventsReplay))
	m.HandleFunc("POST /data/workflows/signal", s.page(RoleOperator, true, s.workflowSignal))
	m.HandleFunc("POST /data/workflows/end", s.page(RoleOperator, true, s.workflowEnd))
	m.HandleFunc("GET /data/tokens/revoke", s.page(RoleAdmin, true, s.revokePage("tokens")))
	m.HandleFunc("POST /data/tokens/revoke", s.page(RoleAdmin, true, s.revoke("tokens")))
	m.HandleFunc("GET /data/keys/revoke", s.page(RoleAdmin, true, s.revokePage("keys")))
	m.HandleFunc("POST /data/keys/revoke", s.page(RoleAdmin, true, s.revoke("keys")))
	// The old pages: the generic actions page and the three runtime views are the runtime settings now.
	m.HandleFunc("GET /actions", runtimeRedirect(""))
	m.HandleFunc("GET /data/limits", runtimeRedirect("limits"))
	m.HandleFunc("GET /data/policy", runtimeRedirect("policy"))
	m.HandleFunc("GET /data/log-level", runtimeRedirect("log-level"))

	m.HandleFunc("GET /users", s.page(RoleAdmin, true, s.usersPage))
	m.HandleFunc("POST /users", s.page(RoleAdmin, true, s.userCreate))
	m.HandleFunc("POST /users/{id}/update", s.page(RoleAdmin, true, s.userUpdate))
	m.HandleFunc("POST /users/{id}/reset", s.page(RoleAdmin, true, s.userReset))
	m.HandleFunc("POST /users/{id}/delete", s.page(RoleAdmin, true, s.userDelete))
	m.HandleFunc("POST /users/{id}/sessions/end", s.page(RoleAdmin, true, s.userEndSessions))
}

func cacheFor(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=3600")
		h.ServeHTTP(w, r)
	})
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.st.Ping(ctx); err != nil {
		http.Error(w, "database: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	fmt.Fprint(w, "ok")
}

// secure adds the headers that every answer carries, and refuses a POST from another site.
func (s *Server) secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		// Not "no-referrer": with that policy a browser sends "Origin: null" on a form post,
		// and the check below refuses the dashboard's own forms.
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		if !s.cfg.Dev {
			h.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
		}
		if !strings.HasPrefix(r.URL.Path, "/static/") {
			h.Set("Cache-Control", "no-store")
		}
		if r.Method == http.MethodPost {
			if o := r.Header.Get("Origin"); o != "" && o != s.cfg.Origin {
				s.log.Warn("cross-site request refused", "origin", o, "expected", s.cfg.Origin, "path", r.URL.Path)
				http.Error(w, "cross-site request refused: this page was opened at "+o+", but the dashboard expects "+s.cfg.Origin+". Open the dashboard at that address, or set DASHBOARD_ORIGIN to the address you use.", http.StatusForbidden)
				return
			}
		}
		defer func() {
			if v := recover(); v != nil {
				s.log.Error("panic", "path", r.URL.Path, "value", v)
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// ---------- the signed-in person ----------

// Ctx is what a page handler receives.
type Ctx struct {
	S      *Server
	W      http.ResponseWriter
	R      *http.Request
	User   *store.User
	Sess   *store.Session
	SessID []byte // hash of the session id
}

func (s *Server) sessionCookie() string {
	if s.cfg.Dev {
		return "sid"
	}
	return "__Host-sid"
}

func hashID(id string) []byte { h := sha256.Sum256([]byte(id)); return h[:] }

func randomToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// startSession makes a session and sets the cookie.
func (s *Server) startSession(w http.ResponseWriter, r *http.Request, u *store.User, method string) error {
	id := randomToken(32)
	if err := s.st.CreateSession(r.Context(), hashID(id), u.ID, randomToken(24), s.clientIP(r), r.UserAgent(), method, s.now().Add(s.cfg.MaxSession)); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: s.sessionCookie(), Value: id, Path: "/", HttpOnly: true, Secure: !s.cfg.Dev, SameSite: http.SameSiteStrictMode})
	return nil
}

func (s *Server) clearCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: s.sessionCookie(), Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: !s.cfg.Dev, SameSite: http.SameSiteStrictMode})
}

// session returns the current session, or nil.
func (s *Server) session(r *http.Request) (*store.Session, []byte) {
	c, err := r.Cookie(s.sessionCookie())
	if err != nil || c.Value == "" {
		return nil, nil
	}
	h := hashID(c.Value)
	ss, err := s.st.GetSession(r.Context(), h, s.cfg.IdleTimeout)
	if err != nil {
		return nil, nil
	}
	return ss, h
}

// page wraps a handler: it needs a session, at least role, and (needsPassword) a password that is not a one-time one.
// A POST also needs the CSRF token of the session.
func (s *Server) page(role string, needsPassword bool, h func(*Ctx)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ss, id := s.session(r)
		if ss == nil {
			if r.Header.Get("HX-Request") == "true" || strings.HasPrefix(r.URL.Path, "/live/") {
				w.Header().Set("HX-Redirect", "/login")
				http.Error(w, "sign in again", http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		if needsPassword && ss.User.MustChange {
			http.Redirect(w, r, "/account/password", http.StatusSeeOther)
			return
		}
		if roleRank(ss.User.Role) < roleRank(role) {
			s.render(w, r, ss, "error", map[string]any{"Title": "Not allowed", "Message": "Your role (" + ss.User.Role + ") cannot do this. It needs " + role + "."}, http.StatusForbidden)
			return
		}
		if r.Method == http.MethodPost {
			got := r.Header.Get("X-CSRF")
			if got == "" {
				_ = r.ParseForm()
				got = r.PostFormValue("csrf")
			}
			if subtle.ConstantTimeCompare([]byte(got), []byte(ss.CSRF)) != 1 {
				http.Error(w, "the form has expired: reload the page and try again", http.StatusForbidden)
				return
			}
		}
		if s.now().Sub(ss.LastSeen) > 20*time.Second && !strings.HasPrefix(r.URL.Path, "/live/") && !strings.HasPrefix(r.URL.Path, "/fragments/") {
			_ = s.st.TouchSession(r.Context(), id)
		}
		h(&Ctx{S: s, W: w, R: r, User: &ss.User, Sess: ss, SessID: id})
	}
}

// audit writes to the dashboard's audit log.
func (c *Ctx) audit(action, target string, detail any) {
	s := c.S
	b, _ := json.Marshal(detail)
	if err := s.st.AddAudit(context.WithoutCancel(c.R.Context()), c.User.Username, action, target, s.clientIP(c.R), b); err != nil {
		s.log.Error("audit", "err", err)
	}
	s.staleDashAudit()
}

func (s *Server) auditAnon(r *http.Request, actor, action, target string, detail any) {
	b, _ := json.Marshal(detail)
	if err := s.st.AddAudit(context.WithoutCancel(r.Context()), actor, action, target, s.clientIP(r), b); err != nil {
		s.log.Error("audit", "err", err)
	}
	s.staleDashAudit()
}

// clientIP is the address of the browser. X-Forwarded-For counts only from a trusted proxy, read from the right.
func (s *Server) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	trusted := func(a string) bool {
		ip, err := netip.ParseAddr(a)
		if err != nil {
			return false
		}
		for _, p := range s.cfg.Trusted {
			if p.Contains(ip.Unmap()) {
				return true
			}
		}
		return false
	}
	if !trusted(host) {
		return host
	}
	parts := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(parts) - 1; i >= 0; i-- {
		a := strings.TrimSpace(parts[i])
		if a == "" {
			continue
		}
		if !trusted(a) {
			return a
		}
	}
	return host
}

// ---------- rendering ----------

func (s *Server) render(w http.ResponseWriter, r *http.Request, ss *store.Session, name string, data map[string]any, status int) {
	t := s.pages[name]
	if t == nil {
		http.Error(w, "no such page", http.StatusInternalServerError)
		return
	}
	if data == nil {
		data = map[string]any{}
	}
	if ss != nil {
		data["User"], data["CSRF"] = &ss.User, ss.CSRF
		if !ss.User.MustChange && s.fleet != nil {
			data["Rail"] = s.rail()
		}
	}
	data["Theme"], data["Density"] = prefs(r)
	if f := s.takeFlash(w, r); f != nil {
		// The undo of a toast is a form: it needs the CSRF token of this session and a role that may change features.
		if f.Undo != nil && ss != nil && !ss.User.MustChange && roleRank(ss.User.Role) >= roleRank(RoleOperator) {
			f.Undo.CSRF = ss.CSRF
		} else {
			f.Undo = nil
		}
		data["Flash"] = f
	}
	if _, ok := data["Path"]; !ok { // a page may name its path: the result of a change shows the features page
		data["Path"] = r.URL.Path
	}
	if u, ok := data["User"].(*store.User); ok && u != nil && !u.MustChange {
		p, _ := data["Path"].(string)
		data["Nav"] = buildNav(p, u.Role)
	}
	data["Dev"] = s.cfg.Dev
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout", data); err != nil {
		s.log.Error("render", "page", name, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// Render shows a full page.
func (c *Ctx) Render(name string, data map[string]any) {
	c.S.render(c.W, c.R, c.Sess, name, data, http.StatusOK)
}

// Fragment renders a named template without the layout.
func (c *Ctx) fragmentHTML(page, name string, data map[string]any) string {
	var buf bytes.Buffer
	if data == nil {
		data = map[string]any{}
	}
	data["User"], data["CSRF"] = c.User, c.Sess.CSRF
	if err := c.S.pages[page].ExecuteTemplate(&buf, name, data); err != nil {
		c.S.log.Error("fragment", "name", name, "err", err)
		return "<p class=err>could not draw this part of the page</p>"
	}
	return buf.String()
}

func (c *Ctx) Fragment(page, name string, data map[string]any) {
	c.W.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = c.W.Write([]byte(c.fragmentHTML(page, name, data)))
}

func (c *Ctx) Error(status int, msg string) {
	c.S.render(c.W, c.R, c.Sess, "error", map[string]any{"Title": "Something went wrong", "Message": msg}, status)
}

// live keeps a server-sent events stream open. draw returns the HTML for the current state; it is sent
// when the fleet changes (at most once a second) and then every 10 seconds. The stream ends when the
// session ends or the person goes away.
func (c *Ctx) live(draw func() string) {
	w, r, s := c.W, c.R, c.S
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Time{}); err != nil {
		http.Error(w, "this connection cannot stream", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	send := func(html string) bool {
		var b strings.Builder
		b.WriteString("event: update\n")
		for _, line := range strings.Split(html, "\n") {
			b.WriteString("data: " + line + "\n")
		}
		b.WriteString("\n")
		if _, err := fmt.Fprint(w, b.String()); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	changed, cancel := s.fleet.Subscribe()
	defer cancel()
	var last string
	push := func() bool {
		html := draw()
		if html == last {
			return true
		}
		last = html
		return send(html)
	}
	if !push() { // the page itself has the first copy, this one makes the stream start
		return
	}
	throttle := time.NewTicker(time.Second)
	defer throttle.Stop()
	check := time.NewTicker(30 * time.Second)
	defer check.Stop()
	dirty := false
	for {
		select {
		case <-r.Context().Done():
			return
		case <-changed:
			dirty = true
		case <-throttle.C:
			if dirty {
				dirty = false
				if !push() {
					return
				}
			}
		case <-check.C:
			if ss, _ := s.session(r); ss == nil {
				send(`<p class="err">Your session has ended. <a href="/login">Sign in again</a>.</p>`)
				return
			}
		}
	}
}
