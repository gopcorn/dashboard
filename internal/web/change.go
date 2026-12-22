package web

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
)

// ---------- the typed forms of the kernel data pages ----------

// The events page sends events again, the workflows page sends a signal to a workflow or ends one, and the
// tokens and keys pages revoke a token or a key. Each form is typed: the server builds the body. A form with an
// error comes back with the values as typed. Ending a workflow and revoking need the name typed again.

// dataForm is a posted form of a data page that came back with an error: which form, the values and the message.
type dataForm struct {
	Name string
	V    map[string]string
	Err  string
}

// Val gives a value of the form.
func (f *dataForm) Val(k string) string {
	if f == nil {
		return ""
	}
	return f.V[k]
}

// Of gives a value of the form when it is the one named, else "".
func (f *dataForm) Of(name, k string) string {
	if !f.For(name) {
		return ""
	}
	return f.V[k]
}

// For is true when the form is the one named.
func (f *dataForm) For(name string) bool { return f != nil && f.Name == name }

// plainField is a short single-line value: not empty, at most 200 characters, no control characters.
func plainField(v string) bool {
	if v == "" || len(v) > 200 {
		return false
	}
	for _, r := range v {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// renderDataForm shows a data page again with the form that has an error.
func (s *Server) renderDataForm(c *Ctx, what string, f *dataForm) {
	data := s.dataPageData(c, what, nil)
	data["Form"] = f
	s.render(c.W, c.R, c.Sess, "data", data, http.StatusBadRequest)
}

// formValues reads the named fields of the posted form, trimmed.
func formValues(r *http.Request, keys ...string) map[string]string {
	out := map[string]string{}
	for _, k := range keys {
		out[k] = strings.TrimSpace(r.PostFormValue(k))
	}
	return out
}

// eventsReplay is POST /data/events/replay: {"topic": ...}.
func (s *Server) eventsReplay(c *Ctx) {
	v := formValues(c.R, "topic")
	if !plainField(v["topic"]) {
		s.renderDataForm(c, "events", &dataForm{"replay", v, "Type the name of a topic."})
		return
	}
	names := s.knownKernels(c.R.PostForm["kernels"])
	if len(names) == 0 {
		s.renderDataForm(c, "events", &dataForm{"replay", v, "Choose at least one kernel."})
		return
	}
	body, _ := json.Marshal(map[string]string{"topic": v["topic"]})
	s.actResultPage(c, s.sendChange(c, mustAction("events-replay"), nil, body, names), "/data/events", "Events")
}

// workflowSignal is POST /data/workflows/signal: the payload is JSON as typed, or no body.
func (s *Server) workflowSignal(c *Ctx) {
	v := formValues(c.R, "id", "signal", "payload")
	fail := func(msg string) { s.renderDataForm(c, "workflows", &dataForm{"signal", v, msg}) }
	switch {
	case !plainField(v["id"]):
		fail("Type the id of the workflow.")
		return
	case !plainField(v["signal"]):
		fail("Type the name of the signal.")
		return
	case len(v["payload"]) > 64<<10:
		fail("The payload is too large. 64 KiB at most.")
		return
	case v["payload"] != "" && !json.Valid([]byte(v["payload"])):
		fail("The payload is not valid JSON.")
		return
	}
	names := s.knownKernels(c.R.PostForm["kernels"])
	if len(names) == 0 {
		fail("Choose at least one kernel.")
		return
	}
	var body []byte
	if v["payload"] != "" {
		body = []byte(v["payload"])
	}
	def := mustAction("workflow-signal")
	s.actResultPage(c, s.sendChange(c, def, map[string]string{"id": v["id"], "name": v["signal"]}, body, names), "/data/workflows", "Workflows")
}

// workflowEnd is POST /data/workflows/end: the id typed twice, and an optional reason.
func (s *Server) workflowEnd(c *Ctx) {
	v := formValues(c.R, "id", "confirm", "reason")
	fail := func(msg string) { s.renderDataForm(c, "workflows", &dataForm{"end", v, msg}) }
	switch {
	case !plainField(v["id"]):
		fail("Type the id of the workflow.")
		return
	case v["confirm"] != v["id"]:
		fail("Type the id of the workflow again to confirm.")
		return
	case len(v["reason"]) > 500:
		fail("The reason is too long. 500 characters at most.")
		return
	}
	names := s.knownKernels(c.R.PostForm["kernels"])
	if len(names) == 0 {
		fail("Choose at least one kernel.")
		return
	}
	var body []byte
	if v["reason"] != "" {
		body, _ = json.Marshal(map[string]string{"reason": v["reason"]})
	}
	s.actResultPage(c, s.sendChange(c, mustAction("workflow-terminate"), map[string]string{"id": v["id"]}, body, names), "/data/workflows", "Workflows")
}

// ---------- revoking a token or a key ----------

// revokeKind is a token or a key.
type revokeKind struct {
	What   string // tokens or keys
	Action string
	Noun   string // admin token, API key
	Warn   string
}

var revokeKinds = map[string]revokeKind{
	"tokens": {"tokens", "token-revoke", "admin token", "A revoked token stops at once. Do not revoke the token that this dashboard uses."},
	"keys":   {"keys", "key-revoke", "API key", "A revoked key stops at once. Its callers get errors."},
}

// ownTokens gives the name of the token that the dashboard uses on each kernel, as GET /admin/whoami tells it.
// A kernel that does not answer is not in the map.
func (s *Server) ownTokens(c *Ctx, kernels []string) map[string]string {
	out := map[string]string{}
	for _, k := range kernels {
		who, err := cachedGet[struct {
			Name string `json:"name"`
		}](c.R.Context(), s, k, "/admin/whoami", time.Minute)
		if err == nil && who.Name != "" {
			out[k] = who.Name
		}
	}
	return out
}

// revokePage is GET /data/{tokens|keys}/revoke?name=&kernel=: the form that asks to type the name again.
func (s *Server) revokePage(kind string) func(*Ctx) {
	return func(c *Ctx) {
		q := c.R.URL.Query()
		s.renderRevoke(c, revokeKinds[kind], strings.TrimSpace(q.Get("name")), q["kernel"], "", "", http.StatusOK)
	}
}

func (s *Server) renderRevoke(c *Ctx, k revokeKind, name string, kernels []string, typed, msg string, status int) {
	if !plainField(name) {
		c.Error(400, "Choose a "+k.Noun+" in the list first.")
		return
	}
	s.render(c.W, c.R, c.Sess, "revoke", map[string]any{
		"Title": "Revoke the " + k.Noun + " " + name, "Path": "/data/" + k.What, "K": k, "Name": name, "Typed": typed, "Err": msg,
		"Pick": newPick(s.kernelNames(), s.knownKernels(kernels)), "Back": "/data/" + k.What + dataQuery(s.knownKernels(kernels)),
	}, status)
}

// revoke is POST /data/{tokens|keys}/revoke: the name, the name typed again, and the kernels.
func (s *Server) revoke(kind string) func(*Ctx) {
	return func(c *Ctx) {
		k := revokeKinds[kind]
		name, typed := strings.TrimSpace(c.R.PostFormValue("name")), strings.TrimSpace(c.R.PostFormValue("confirm"))
		chosen := c.R.PostForm["kernels"]
		if !plainField(name) {
			c.Error(400, "Choose a "+k.Noun+" in the list first.")
			return
		}
		if typed != name {
			s.renderRevoke(c, k, name, chosen, typed, "Type the name "+name+" to confirm.", http.StatusBadRequest)
			return
		}
		names := s.knownKernels(chosen)
		if len(names) == 0 {
			s.renderRevoke(c, k, name, chosen, typed, "Choose at least one kernel.", http.StatusBadRequest)
			return
		}
		if kind == "tokens" {
			for _, kn := range names {
				if s.ownTokens(c, []string{kn})[kn] == name {
					s.renderRevoke(c, k, name, chosen, typed, "This dashboard uses the token "+name+" on "+kn+". Revoke it from another place, after the dashboard has a new token.", http.StatusBadRequest)
					return
				}
			}
		}
		back := "/data/" + k.What + dataQuery(names)
		label := "Tokens"
		if kind == "keys" {
			label = "API keys"
		}
		s.actResultPage(c, s.sendChange(c, mustAction(k.Action), map[string]string{"name": name}, nil, names), back, label)
	}
}

// revokeHref is the address of the revoke form of one row.
func revokeHref(what, name, kernel string) string {
	return "/data/" + what + "/revoke?" + url.Values{"name": {name}, "kernel": {kernel}}.Encode()
}
