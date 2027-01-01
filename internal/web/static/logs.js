// logs.js: opens the fields of an entry on the logs page. Each field has two links that add a term to the query:
// "Show matching" and "Hide matching". The live stream draws the list again, so this script keeps the open entries
// open and the list at the place where the person reads. With no script the button does not show.
(function () {
  "use strict";
  var live = document.getElementById("live");
  if (!live) return;
  document.documentElement.classList.add("has-logs-js");
  var open = {}; // the keys of the open entries
  var top = 0;

  // A new term goes behind the query with AND. OR binds before AND, so the terms before it keep their meaning.
  function href(term) {
    var p = new URLSearchParams(location.search), q = (p.get("query") || "").trim();
    p.set("query", q ? q + " AND " + term : term);
    return "/logs?" + p.toString();
  }
  function quote(v) { return '"' + v.replace(/\\/g, "\\\\").replace(/"/g, '\\"') + '"'; }
  function el(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text !== undefined) e.textContent = text;
    return e;
  }
  function link(text, name, term) {
    var a = el("a", "", text);
    a.href = href(term);
    a.setAttribute("aria-label", text + ": " + name);
    return a;
  }

  function show(button) {
    var row = button.closest("tr"), fields;
    try { fields = JSON.parse(button.getAttribute("data-fields")); } catch (e) { return; }
    var tr = el("tr", "log-detail"), td = el("td"), table = el("div", "log-fields");
    td.colSpan = row.cells.length;
    fields.forEach(function (f) {
      var name = f[0], value = f[1], line = el("div");
      line.appendChild(el("span", "mono log-field", name));
      line.appendChild(el("span", "mono log-value", value));
      // A message of an audit entry can hold more than the field shows, so a message is "contains". The query
      // language has no name with a space or an operator in it, and it takes at most 2000 characters.
      var op = name === "message" ? ":" : "=", links = el("span", "log-links");
      if (!/[\s()"=!:<>,]/.test(name) && value.length < 500) {
        links.appendChild(link("Show matching", name, (name === "timestamp" ? "timestamp>=" : name + op) + quote(value)));
        if (name !== "timestamp") links.appendChild(link("Hide matching", name, "NOT " + name + op + quote(value)));
      }
      line.appendChild(links);
      table.appendChild(line);
    });
    td.appendChild(table);
    tr.appendChild(td);
    row.after(tr);
    button.setAttribute("aria-expanded", "true");
  }

  live.addEventListener("click", function (e) {
    var b = e.target instanceof Element ? e.target.closest(".log-open") : null;
    if (!b) return;
    var key = b.getAttribute("data-key");
    if (b.getAttribute("aria-expanded") === "true") {
      delete open[key];
      b.setAttribute("aria-expanded", "false");
      b.closest("tr").nextElementSibling.remove();
    } else {
      open[key] = true;
      show(b);
    }
  });

  live.addEventListener("scroll", function (e) {
    if (e.target instanceof Element && e.target.matches(".scroll.tall")) top = e.target.scrollTop;
  }, true);

  document.addEventListener("htmx:afterSettle", function () {
    live.querySelectorAll('.log-open[aria-expanded="false"]').forEach(function (b) {
      if (open[b.getAttribute("data-key")]) show(b);
    });
    var box = live.querySelector(".scroll.tall");
    if (box && top) box.scrollTop = top;
  });
})();
