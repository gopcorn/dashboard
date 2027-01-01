// Theme and density. A button (the theme cards of Settings > Appearance, the density chips in the rail) sets a cookie and changes the page at once.
// The server reads the same cookies, so the next page has the choice before it is drawn.
// Also the menu button of small screens (at the end).
(function () {
  "use strict";
  var allowed = { theme: ["gopcorn", "ocean", "forest", "night"], density: ["", "compact"] };
  var root = document.documentElement;

  function save(name, value) {
    var tail = "; Path=/; SameSite=Lax" + (location.protocol === "https:" ? "; Secure" : "");
    // No value means the default (comfortable density): remove the cookie. A theme is always saved by name.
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
    var meta = document.querySelector('meta[name="theme-color"]');
    if (name === "theme" && meta) meta.setAttribute("content", b.getAttribute("data-color"));
    // A theme change cross-fades (the View Transition API). With no support, or with reduced motion, it is instant.
    if (name === "theme" && document.startViewTransition && !window.matchMedia("(prefers-reduced-motion: reduce)").matches) {
      document.startViewTransition(function () { show(name, value); });
    } else {
      show(name, value);
    }
  });

  // The menu on small screens. With no script it is a checkbox with the label "Menu" (CSS opens the drawer).
  // Here the label becomes a button that says if the menu is open (aria-expanded); the checkbox still drives the CSS.
  var toggle = document.getElementById("nav-toggle");
  var button = document.querySelector('label[for="nav-toggle"]');
  if (toggle && button) {
    var sync = function () { button.setAttribute("aria-expanded", toggle.checked ? "true" : "false"); };
    button.setAttribute("role", "button");
    button.setAttribute("tabindex", "0");
    button.setAttribute("aria-controls", "rail-body");
    toggle.setAttribute("tabindex", "-1");
    toggle.setAttribute("aria-hidden", "true");
    button.classList.add("is-button");
    sync();
    toggle.addEventListener("change", sync);
    button.addEventListener("keydown", function (e) {
      if (e.key === "Enter" || e.key === " ") {
        e.preventDefault();
        toggle.click();
      }
    });
    // Escape closes the open menu and puts the focus back on its button.
    document.addEventListener("keydown", function (e) {
      if (e.key === "Escape" && toggle.checked && getComputedStyle(button).display !== "none") {
        toggle.click();
        button.focus();
      }
    });
  }
})();
