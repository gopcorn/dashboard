// Passkeys (WebAuthn) for the sign-in page and the account page.
(function () {
  "use strict";
  if (!window.PublicKeyCredential || !navigator.credentials) return;

  function b64uToBuf(s) {
    s = s.replace(/-/g, "+").replace(/_/g, "/");
    while (s.length % 4) s += "=";
    var bin = atob(s), out = new Uint8Array(bin.length);
    for (var i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
    return out.buffer;
  }
  function bufToB64u(buf) {
    var bytes = new Uint8Array(buf), s = "";
    for (var i = 0; i < bytes.length; i++) s += String.fromCharCode(bytes[i]);
    return btoa(s).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  }
  function csrf() { return document.body.dataset.csrf || ""; }
  function say(msg) { var el = document.getElementById("passkey-msg"); if (el) el.textContent = msg || ""; }
  function post(url, body) {
    return fetch(url, {
      method: "POST", credentials: "same-origin",
      headers: { "Content-Type": "application/json", "X-CSRF": csrf() },
      body: body === undefined ? undefined : JSON.stringify(body)
    }).then(function (r) { return r.json().then(function (j) { if (!r.ok) throw new Error(j.error || "failed"); return j; }); });
  }

  function register() {
    var name = (document.getElementById("passkey-name") || {}).value || "";
    say("");
    post("/account/passkeys/begin").then(function (res) {
      var pk = res.options.publicKey;
      pk.challenge = b64uToBuf(pk.challenge);
      pk.user.id = b64uToBuf(pk.user.id);
      (pk.excludeCredentials || []).forEach(function (c) { c.id = b64uToBuf(c.id); });
      return navigator.credentials.create({ publicKey: pk }).then(function (cred) {
        var body = {
          id: cred.id, rawId: bufToB64u(cred.rawId), type: cred.type,
          response: { attestationObject: bufToB64u(cred.response.attestationObject), clientDataJSON: bufToB64u(cred.response.clientDataJSON) },
          clientExtensionResults: cred.getClientExtensionResults()
        };
        if (cred.response.getTransports) body.response.transports = cred.response.getTransports();
        return post("/account/passkeys/finish?c=" + encodeURIComponent(res.id) + "&name=" + encodeURIComponent(name), body);
      });
    }).then(function () { location.reload(); })
      .catch(function (e) { say(e.name === "NotAllowedError" ? "The passkey was cancelled." : e.message); });
  }

  function login() {
    say("");
    post("/login/passkey/begin").then(function (res) {
      var pk = res.options.publicKey;
      pk.challenge = b64uToBuf(pk.challenge);
      (pk.allowCredentials || []).forEach(function (c) { c.id = b64uToBuf(c.id); });
      return navigator.credentials.get({ publicKey: pk }).then(function (cred) {
        var r = cred.response;
        return post("/login/passkey/finish?c=" + encodeURIComponent(res.id), {
          id: cred.id, rawId: bufToB64u(cred.rawId), type: cred.type,
          response: {
            authenticatorData: bufToB64u(r.authenticatorData), clientDataJSON: bufToB64u(r.clientDataJSON),
            signature: bufToB64u(r.signature), userHandle: r.userHandle ? bufToB64u(r.userHandle) : null
          },
          clientExtensionResults: cred.getClientExtensionResults()
        });
      });
    }).then(function (j) { location.href = j.redirect || "/"; })
      .catch(function (e) { say(e.name === "NotAllowedError" ? "The passkey was cancelled." : e.message); });
  }

  document.addEventListener("DOMContentLoaded", function () {
    var l = document.getElementById("passkey-login");
    if (l) { l.hidden = false; l.addEventListener("click", login); }
    var f = document.getElementById("passkey-form"), a = document.getElementById("passkey-add");
    if (f && a) { f.hidden = false; a.addEventListener("click", register); }
  });
})();
