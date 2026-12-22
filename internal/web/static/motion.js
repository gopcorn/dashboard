// Motion that needs a little script. The CSS (motion.css) does the rest.
//  1. A plain form (a POST that leaves the page) marks its button busy and ignores a second submit.
//  2. A value in the live stream that changed (a tile, a status word, a badge) gets the class "flash" for a moment.
// With reduced motion neither draws anything that moves; the form still ignores the second submit.
(function () {
  "use strict";
  var reduce = window.matchMedia("(prefers-reduced-motion: reduce)");

  // ---- 1. busy forms ----
  function clearBusy() {
    var forms = document.querySelectorAll("form[data-busy]");
    for (var i = 0; i < forms.length; i++) forms[i].removeAttribute("data-busy");
    var marked = document.querySelectorAll(".is-busy");
    for (var j = 0; j < marked.length; j++) {
      marked[j].classList.remove("is-busy");
      marked[j].removeAttribute("aria-busy");
    }
  }

  document.addEventListener("submit", function (e) {
    var form = e.target;
    if (!(form instanceof HTMLFormElement)) return;
    if (form.hasAttribute("data-busy")) { e.preventDefault(); return; } // the second click
    // Another handler (htmx, the passkey script) took the submit: it has its own signs, or it stays on the page.
    if (e.defaultPrevented || form.method !== "post" || form.target) return;
    form.setAttribute("data-busy", "");
    var button = e.submitter;
    if (button) {
      button.classList.add("is-busy");
      button.setAttribute("aria-busy", "true");
    }
    setTimeout(clearBusy, 15000); // a form that never leaves the page (a download) does not stay busy for ever
  });
  window.addEventListener("pageshow", clearBusy); // the back button shows a page from the cache

  // ---- 2. changed values ----
  var SELECTOR = ".tile, .fleet-line, .badge, .pill.s";
  var before = null;

  function key(el, i) {
    var label = el.querySelector(".label");
    return (label ? label.textContent.trim() : el.className) + "#" + i;
  }
  function read() {
    var out = {}, els = document.querySelectorAll(SELECTOR);
    for (var i = 0; i < els.length; i++) {
      var v = els[i].querySelector(".value");
      out[key(els[i], i)] = (v || els[i]).textContent.replace(/\s+/g, " ").trim();
    }
    return out;
  }

  document.addEventListener("htmx:beforeSwap", function () { if (!reduce.matches) before = read(); });
  document.addEventListener("htmx:afterSettle", function () {
    if (!before) return;
    var was = before, els = document.querySelectorAll(SELECTOR);
    before = null;
    for (var i = 0; i < els.length; i++) {
      var k = key(els[i], i), target = els[i].querySelector(".value") || els[i];
      var now = target.textContent.replace(/\s+/g, " ").trim();
      if (was[k] !== undefined && was[k] !== now) {
        target.classList.remove("flash");
        void target.offsetWidth; // start the animation again if it ran a moment ago
        target.classList.add("flash");
      }
    }
  });
})();
