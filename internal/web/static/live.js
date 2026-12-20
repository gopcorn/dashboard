// Live pages tell a screen reader what changed, and only that. The live stream draws a part of the page again
// every second, so that part is not a live region (it would speak all the time). An element with data-announce
// holds a short state ("All kernels are healthy", "eu-1 down"); when its text changes after a swap, this script
// writes the new text into #live-status (role="status"), once.
(function () {
  "use strict";
  var status = document.getElementById("live-status");
  if (!status) return;
  var last = {};

  function text(el) { return (el.textContent || "").replace(/\s+/g, " ").trim(); }

  function scan(speak) {
    var els = document.querySelectorAll("[data-announce]");
    var said = [];
    for (var i = 0; i < els.length; i++) {
      var key = els[i].getAttribute("data-announce"), t = text(els[i]);
      if (last[key] !== undefined && last[key] !== t && t) said.push(t);
      last[key] = t;
    }
    if (speak && said.length) status.textContent = said.join(". ");
  }

  scan(false); // the first state comes with the page: the person reads it there
  document.addEventListener("htmx:afterSettle", function () { scan(true); });
})();
