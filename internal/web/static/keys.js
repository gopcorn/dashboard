// keys.js: keyboard shortcuts of the Features and Operations pages. With no script the pages work the same way:
// each row is a link and the drawer has a Close link.
//   J / K  move the focus to the main link of the next / previous row of the table. Enter opens it as a link.
//   Esc    closes the open drawer (it follows the Close link of the drawer).
// The keys do nothing while the person types in a field, while a modifier key is held, or while a dialog is open.
(function () {
  "use strict";

  var ROWS = "table.matrix .feature-link, table.ops .op-link";
  var last = ""; // the href of the row that had the focus: the live stream may draw the table again

  function typing(el) {
    if (!(el instanceof Element)) return false;
    var tag = el.tagName;
    return tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || el.isContentEditable;
  }

  function move(step) {
    var links = Array.prototype.slice.call(document.querySelectorAll(ROWS));
    if (!links.length) return false;
    var i = links.indexOf(document.activeElement);
    if (i < 0 && last) {
      for (var j = 0; j < links.length; j++) {
        if (links[j].getAttribute("href") === last) { i = j; break; }
      }
    }
    if (i < 0) {
      for (var k = 0; k < links.length; k++) {
        if (links[k].getAttribute("aria-current") === "true") { i = k; break; }
      }
    }
    var next = i < 0 ? (step > 0 ? 0 : links.length - 1) : Math.min(links.length - 1, Math.max(0, i + step));
    links[next].focus();
    last = links[next].getAttribute("href");
    return true;
  }

  document.addEventListener("keydown", function (e) {
    if (e.defaultPrevented || e.ctrlKey || e.metaKey || e.altKey || e.shiftKey || e.isComposing) return;
    if (typing(e.target) || document.querySelector("dialog[open]")) return;
    if (e.key === "Escape") {
      var close = document.querySelector("#panel .drawer-close[href]");
      if (close) { e.preventDefault(); location.href = close.getAttribute("href"); }
    } else if (e.key === "j" || e.key === "J") {
      if (move(1)) e.preventDefault();
    } else if (e.key === "k" || e.key === "K") {
      if (move(-1)) e.preventDefault();
    }
  });
})();
