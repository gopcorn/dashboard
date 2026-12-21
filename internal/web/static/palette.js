// The command palette. Ctrl K (Cmd K on a Mac), "/" when you do not type in a field, or a click on the search
// box opens it. It asks the server for GET /palette.json when it opens first on a page, and keeps the answer
// until the page goes away. With no script, the search box is a plain form that opens /search.
(function () {
  "use strict";
  var dialog = document.getElementById("palette");
  if (!dialog || typeof dialog.showModal !== "function") return; // no <dialog>: the form opens /search
  var input = document.getElementById("palette-input");
  var list = document.getElementById("palette-list");
  var empty = document.getElementById("palette-empty");
  var count = document.getElementById("palette-count");
  var all = document.getElementById("palette-all");
  var form = document.querySelector("[data-palette-form]");
  var box = document.querySelector("[data-palette-opener]");
  var LIMIT = 50;
  var groupOrder = { Pages: 0, Kernels: 1, Features: 2, Operations: 3, Actions: 4 };
  var items = null, loading = null, shown = [], active = -1, opener = null;

  // score has the same rules as paletteScore in palette.go: change both together. -1 is no match.
  function score(label, q) {
    var l = label.toLowerCase(), k = q.trim().toLowerCase();
    if (!k) return 0;
    var extra = Math.min(l.length - k.length, 99), at = l.indexOf(k);
    if (at >= 0) {
      if (l.length === k.length) return 1000;
      if (at === 0) return 900 - extra;
      for (var i = at; i >= 0; i = l.indexOf(k, i + 1)) {
        if (!/[\p{L}\p{N}]/u.test(l.charAt(i - 1))) return 700 - extra;
      }
      return 500 - Math.min(at, 99);
    }
    var sc = 0, run = 0, j = 0, last = -2;
    for (var n = 0; n < l.length && j < k.length; n++) {
      if (l.charAt(n) !== k.charAt(j)) continue;
      if (last === n - 1) { run++; sc += 2 * run; } else { run = 0; }
      sc++; last = n; j++;
    }
    return j < k.length ? -1 : 100 + Math.min(sc, 299);
  }

  // rank is paletteRank of palette.go: best first, then the order of the groups, then the order of the list.
  function rank(q) {
    var out = [];
    for (var i = 0; i < items.length; i++) {
      var s = score(items[i].label, q);
      if (s >= 0) out.push({ it: items[i], s: s, pos: i });
    }
    if (q.trim()) {
      out.sort(function (a, b) {
        return b.s - a.s || (groupOrder[a.it.group] - groupOrder[b.it.group]) || a.pos - b.pos;
      });
    }
    return out.slice(0, LIMIT).map(function (x) { return x.it; });
  }

  function load() {
    if (!loading) {
      loading = fetch("/palette.json", { credentials: "same-origin", headers: { Accept: "application/json" } })
        .then(function (r) {
          if (!r.ok || (r.headers.get("Content-Type") || "").indexOf("application/json") < 0) throw new Error("bad answer");
          return r.json();
        })
        .then(function (d) { items = Array.isArray(d.items) ? d.items : []; })
        .catch(function () { loading = null; throw new Error("no list"); });
    }
    return loading;
  }

  function setText(el, text) { el.textContent = text; }

  function message(text) {
    list.replaceChildren();
    shown = []; active = -1;
    input.removeAttribute("aria-activedescendant");
    setText(empty, text);
    empty.hidden = false;
    setText(count, text);
  }

  // group puts the ranked rows under their group headings. The group of the best row comes first, then the
  // others by their best row; in a group the rows keep their rank. With no query the groups keep their order.
  function group(rows) {
    var by = {}, order = [];
    for (var i = 0; i < rows.length; i++) {
      var g = rows[i].group;
      if (!by[g]) { by[g] = []; order.push(g); }
      by[g].push(rows[i]);
    }
    return order.map(function (g) { return { name: g, rows: by[g] }; });
  }

  function draw() {
    var q = input.value;
    all.href = "/search" + (q.trim() ? "?q=" + encodeURIComponent(q.trim()) : "");
    if (!items) return;
    var groups = group(rank(q));
    list.replaceChildren();
    shown = [];
    if (!groups.length) {
      message("Nothing matches “" + q.trim() + "”. Type fewer letters, or open the search page.");
      return;
    }
    empty.hidden = true;
    // A group (role="group") with a heading inside the listbox. The rows are numbered in the order on the screen,
    // so the arrow keys go from one group to the next.
    for (var g = 0; g < groups.length; g++) {
      var box = document.createElement("div");
      box.setAttribute("role", "group");
      box.className = "palette-sec";
      box.setAttribute("aria-labelledby", "palette-g-" + g);
      var head = document.createElement("div");
      head.id = "palette-g-" + g;
      head.className = "palette-heading";
      head.setAttribute("role", "presentation");
      setText(head, groups[g].name);
      box.appendChild(head);
      for (var r = 0; r < groups[g].rows.length; r++) {
        var row = groups[g].rows[r], i = shown.length;
        shown.push(row);
        var li = document.createElement("div");
        li.id = "palette-opt-" + i;
        li.setAttribute("role", "option");
        li.setAttribute("aria-selected", "false");
        li.dataset.index = String(i);
        var main = document.createElement("span");
        main.className = "palette-label";
        setText(main, row.label);
        li.appendChild(main);
        if (row.hint) {
          var hint = document.createElement("span");
          hint.className = "palette-hint";
          setText(hint, row.hint);
          li.appendChild(hint);
        }
        box.appendChild(li);
      }
      list.appendChild(box);
    }
    setText(count, shown.length === 1 ? "1 result" : (shown.length === LIMIT ? "The first " + LIMIT + " results" : shown.length + " results"));
    select(0);
  }

  function select(i) {
    if (!shown.length) return;
    i = (i + shown.length) % shown.length;
    var old = document.getElementById("palette-opt-" + active);
    if (old) old.setAttribute("aria-selected", "false");
    active = i;
    var li = document.getElementById("palette-opt-" + i);
    li.setAttribute("aria-selected", "true");
    input.setAttribute("aria-activedescendant", li.id);
    li.scrollIntoView({ block: "nearest" });
  }

  function go(i) {
    if (i >= 0 && i < shown.length) {
      dialog.close();
      location.href = shown[i].href;
    }
  }

  function open(text) {
    if (dialog.open) return;
    opener = document.activeElement;
    input.value = text || "";
    dialog.showModal();
    input.focus();
    if (items) { draw(); return; }
    message("Loading the list…");
    load().then(draw, function () {
      message("Could not load the list. Open the search page to search.");
    });
  }

  dialog.addEventListener("close", function () {
    var back = opener && document.contains(opener) ? opener : box;
    if (back && typeof back.focus === "function") back.focus();
    opener = null;
  });

  input.addEventListener("input", draw);
  input.addEventListener("keydown", function (e) {
    if (e.key === "ArrowDown") { e.preventDefault(); select(active + 1); }
    else if (e.key === "ArrowUp") { e.preventDefault(); select(active - 1); }
    else if (e.key === "Home" && e.ctrlKey) { e.preventDefault(); select(0); }
    else if (e.key === "End" && e.ctrlKey) { e.preventDefault(); select(shown.length - 1); }
    else if (e.key === "Enter") {
      e.preventDefault();
      if (shown.length) go(active); else location.href = all.href;
    }
  });

  // Keep the focus in the dialog: the input and the two controls in it take turns.
  dialog.addEventListener("keydown", function (e) {
    if (e.key !== "Tab") return;
    var f = dialog.querySelectorAll("input, button, a[href]");
    var first = f[0], last = f[f.length - 1];
    if (e.shiftKey && document.activeElement === first) { e.preventDefault(); last.focus(); }
    else if (!e.shiftKey && document.activeElement === last) { e.preventDefault(); first.focus(); }
  });

  list.addEventListener("click", function (e) {
    var li = e.target instanceof Element ? e.target.closest("[role=option]") : null;
    if (li) go(Number(li.dataset.index));
  });
  list.addEventListener("mousemove", function (e) {
    var li = e.target instanceof Element ? e.target.closest("[role=option]") : null;
    if (li && Number(li.dataset.index) !== active) select(Number(li.dataset.index));
  });

  // A click on the dark area around the dialog closes it.
  dialog.addEventListener("click", function (e) { if (e.target === dialog) dialog.close(); });
  dialog.querySelector("[data-palette-close]").addEventListener("click", function () { dialog.close(); });

  if (form && box) {
    form.addEventListener("submit", function (e) { e.preventDefault(); open(box.value); box.value = ""; });
    box.addEventListener("click", function () { open(box.value); box.value = ""; });
    box.addEventListener("input", function () { var v = box.value; box.value = ""; open(v); });
  }

  function typing(el) {
    if (!(el instanceof Element)) return false;
    var tag = el.tagName;
    return tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || el.isContentEditable;
  }

  document.addEventListener("keydown", function (e) {
    if (dialog.open || e.altKey || e.isComposing) return;
    if ((e.ctrlKey || e.metaKey) && !e.shiftKey && (e.key === "k" || e.key === "K")) {
      e.preventDefault();
      open("");
    } else if (e.key === "/" && !e.ctrlKey && !e.metaKey && !typing(e.target)) {
      e.preventDefault();
      open("");
    }
  });
})();
