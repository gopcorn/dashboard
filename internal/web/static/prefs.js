// Theme and density. A button in the rail sets a cookie and changes the page at once.
// The server reads the same cookies, so the next page has the choice before it is drawn.
(function () {
  "use strict";
  var allowed = { theme: ["", "light", "dark"], density: ["", "compact"] };
  var root = document.documentElement;

  function save(name, value) {
    var tail = "; Path=/; SameSite=Lax" + (location.protocol === "https:" ? "; Secure" : "");
    // No value means the default (follow the system, comfortable): remove the cookie.
    document.cookie = value ? name + "=" + value + "; Max-Age=31536000" + tail : name + "=; Max-Age=0" + tail;
  }

  function show(name, value) {
    if (value) root.setAttribute("data-" + name, value);
    else root.removeAttribute("data-" + name);
    var buttons = document.querySelectorAll('button[data-pref="' + name + '"]');
    for (var i = 0; i < buttons.length; i++) {
      buttons[i].setAttribute("aria-pressed", buttons[i].getAttribute("data-value") === value ? "true" : "false");
    }
  }

  document.addEventListener("click", function (e) {
    var b = e.target instanceof Element ? e.target.closest("button[data-pref]") : null;
    if (!b) return;
    var name = b.getAttribute("data-pref"), value = b.getAttribute("data-value") || "";
    if (!Object.prototype.hasOwnProperty.call(allowed, name) || allowed[name].indexOf(value) < 0) return;
    save(name, value);
    show(name, value);
  });
})();
