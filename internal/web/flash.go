package web

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// ---------- the flash: a short message after a change ----------

// A change that ends with a redirect (a silence, a user, the password) leaves a flash: a signed cookie that the
// next page reads, shows as a toast and clears. The cookie lives 30 seconds. The signature is an HMAC with a key
// that comes from the secret key of the server, so a person cannot put their own text on the page of the dashboard.
// The text is plain text: the template escapes it.

const (
	flashCookie = "flash"
	flashTTL    = 30 * time.Second
	flashMax    = 300 // characters of text, at most
)

// flash is one message. Kind is "ok" or "bad". Link, when set, is a path of the dashboard with LinkText.
type flash struct {
	Kind     string     `json:"k"`
	Text     string     `json:"t"`
	Link     string     `json:"h,omitempty"`
	LinkText string     `json:"l,omitempty"`
	Undo     *flashUndo `json:"u,omitempty"`
	Expires  int64      `json:"e"` // unix seconds
}

// flashUndo is the change that undoes a switch of a feature in the table, or of an operation in the operations list
// (Op set): the toast shows it as a small form that posts to /act/feature-set or /act/operation-set, like the switch
// itself. So the same checks apply: the CSRF token of the session (put in by render, never stored in the cookie)
// and the role of the person. render drops it for a viewer.
type flashUndo struct {
	Feature string   `json:"f"`
	Op      string   `json:"o,omitempty"` // the operation of the feature; "" for the switch of the feature
	Kernels []string `json:"k"`
	Enabled bool     `json:"on"` // the state that the undo sets
	Back    string   `json:"b"`  // the view to come back to
	CSRF    string   `json:"-"`
}

// Body is the JSON body of the undo.
func (u *flashUndo) Body() string {
	if u.Enabled {
		return `{"enabled": true}`
	}
	return `{"enabled": false}`
}

// okUndo keeps an undo only when it is whole: a feature (and maybe an operation), one to 16 kernels, and a view
// of the features page, or of the operations list for an operation.
func okUndo(u *flashUndo) *flashUndo {
	if u == nil || u.Feature == "" || len(u.Feature) > 200 || len(u.Op) > 200 || len(u.Kernels) == 0 || len(u.Kernels) > 16 {
		return nil
	}
	if u.Op != "" {
		u.Back = safeOpsBack(u.Back)
	} else {
		u.Back = safeBack(u.Back)
	}
	return u
}

// flashKeyFrom derives the key of the flash from the secret key of the server. With no secret key (tests), it
// makes a random key for the life of the process.
func flashKeyFrom(secret []byte) []byte {
	if len(secret) == 0 {
		k := make([]byte, 32)
		_, _ = rand.Read(k)
		return k
	}
	m := hmac.New(sha256.New, secret)
	m.Write([]byte("gopcorn-dashboard flash v1"))
	return m.Sum(nil)
}

func (s *Server) flashSign(payload []byte) []byte {
	m := hmac.New(sha256.New, s.flashKey)
	m.Write(payload)
	return m.Sum(nil)
}

// safeLink keeps only a path of the dashboard: it starts with one "/" and has no scheme or host.
func safeLink(p string) string {
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.ContainsAny(p, "\\\r\n") {
		return ""
	}
	return p
}

// encodeFlash makes the cookie value: base64 of the JSON, a dot, base64 of the signature.
func (s *Server) encodeFlash(f flash) string {
	if f.Kind != "bad" {
		f.Kind = "ok"
	}
	if r := []rune(f.Text); len(r) > flashMax {
		f.Text = string(r[:flashMax-1]) + "…"
	}
	if f.Link = safeLink(f.Link); f.Link == "" {
		f.LinkText = ""
	}
	f.Undo = okUndo(f.Undo)
	f.Expires = s.now().Add(flashTTL).Unix()
	b, _ := json.Marshal(f)
	return base64.RawURLEncoding.EncodeToString(b) + "." + base64.RawURLEncoding.EncodeToString(s.flashSign(b))
}

// decodeFlash checks the signature and the time. It returns nil for a value that is changed, old or broken.
func (s *Server) decodeFlash(v string) *flash {
	p, sig, ok := strings.Cut(v, ".")
	if !ok || len(s.flashKey) == 0 {
		return nil
	}
	b, err1 := base64.RawURLEncoding.DecodeString(p)
	got, err2 := base64.RawURLEncoding.DecodeString(sig)
	if err1 != nil || err2 != nil || !hmac.Equal(got, s.flashSign(b)) {
		return nil
	}
	var f flash
	if json.Unmarshal(b, &f) != nil || f.Text == "" || s.now().Unix() > f.Expires {
		return nil
	}
	if f.Kind != "bad" {
		f.Kind = "ok"
	}
	if f.Link = safeLink(f.Link); f.Link == "" {
		f.LinkText = ""
	}
	f.Undo = okUndo(f.Undo)
	return &f
}

func (s *Server) flashCookieOf(value string, maxAge int) *http.Cookie {
	return &http.Cookie{Name: flashCookie, Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true, Secure: !s.cfg.Dev, SameSite: http.SameSiteStrictMode}
}

// setFlash leaves a message for the next page.
func (s *Server) setFlash(w http.ResponseWriter, f flash) {
	http.SetCookie(w, s.flashCookieOf(s.encodeFlash(f), int(flashTTL/time.Second)))
}

// takeFlash reads the message of the last change and clears the cookie. It returns nil when there is none or
// when the cookie is not good.
func (s *Server) takeFlash(w http.ResponseWriter, r *http.Request) *flash {
	c, err := r.Cookie(flashCookie)
	if err != nil {
		return nil
	}
	http.SetCookie(w, s.flashCookieOf("", -1))
	return s.decodeFlash(c.Value)
}

// done leaves a message that a change worked; failed leaves a message that it did not.
func (c *Ctx) done(text string)   { c.S.setFlash(c.W, flash{Kind: "ok", Text: text}) }
func (c *Ctx) failed(text string) { c.S.setFlash(c.W, flash{Kind: "bad", Text: text}) }
