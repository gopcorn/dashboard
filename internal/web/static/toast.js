// Toasts: the message of the last change, drawn by the server from the flash cookie. With this script a toast
// goes away after 6 seconds, or when you close it. The time stops while the pointer is on it or the focus is in it.
// An error toast stays until you close it. With no script, the toast stays until the next page.
(function () {
  "use strict";
  var WAIT = 6000;

  function setUp(toast) {
    var close = toast.querySelector("[data-toast-close]");
    var timer = null, left = WAIT, started = 0, hover = false, focus = false;

    // A toast fades out before it goes (the class "leaving" has the animation). With reduced motion it goes at once.
    function remove() {
      clearTimeout(timer);
      if (toast.classList.contains("leaving")) return;
      if (window.matchMedia("(prefers-reduced-motion: reduce)").matches) { toast.remove(); return; }
      toast.classList.add("leaving");
      toast.addEventListener("animationend", function () { toast.remove(); }, { once: true });
      setTimeout(function () { toast.remove(); }, 400); // a safety net, if the animation never ends
    }
    function run() {
      if (toast.classList.contains("bad") || hover || focus || timer) return;
      started = Date.now();
      timer = setTimeout(remove, left);
    }
    function pause() {
      if (!timer) return;
      clearTimeout(timer);
      timer = null;
      left = Math.max(1500, left - (Date.now() - started));
    }

    if (close) {
      close.hidden = false;
      close.addEventListener("click", remove);
    }
    toast.addEventListener("mouseenter", function () { hover = true; pause(); });
    toast.addEventListener("mouseleave", function () { hover = false; run(); });
    toast.addEventListener("focusin", function () { focus = true; pause(); });
    toast.addEventListener("focusout", function () { focus = false; run(); });
    toast.addEventListener("keydown", function (e) { if (e.key === "Escape") remove(); });
    run();
  }

  var toasts = document.querySelectorAll("[data-toast]");
  for (var i = 0; i < toasts.length; i++) setUp(toasts[i]);
})();
