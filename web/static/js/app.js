// MinoChat page behaviour. Loaded on every page after htmx; no inline
// scripts are allowed by the Content Security Policy.
(function () {
  "use strict";

  // ---- Live updates ---------------------------------------------------------
  // The page names its event stream in data-live-src. Each event becomes a
  // "live:<name>" event on <body>, and elements refresh themselves with
  // hx-trigger="live:message from:body".
  var EVENTS = ["inbox", "message", "conversation"];
  var source = null;
  var sourceURL = null;
  var retryTimer = null;

  function fire(name) {
    if (window.htmx) htmx.trigger(document.body, "live:" + name);
  }

  function connect(force) {
    var el = document.querySelector("[data-live-src]");
    var url = el ? el.getAttribute("data-live-src") : null;
    if (url === sourceURL && !force) return;
    if (source) source.close();
    source = null;
    sourceURL = url;
    if (!url || !window.EventSource) return;

    var opened = false;
    source = new EventSource(url);
    source.addEventListener("open", function () {
      // After a dropped connection, refresh everything we may have missed.
      if (opened) EVENTS.forEach(fire);
      opened = true;
    });
    EVENTS.forEach(function (name) {
      source.addEventListener(name, function () { fire(name); });
    });
    source.addEventListener("error", function () {
      // CLOSED means the server refused (for example after logging out
      // elsewhere). Reload so the page shows the right thing.
      if (source && source.readyState === EventSource.CLOSED && !retryTimer) {
        retryTimer = setTimeout(function () { window.location.reload(); }, 3000);
      }
    });
  }
  window.MinoChatLive = { connect: connect };

  document.addEventListener("DOMContentLoaded", function () { connect(false); });
  document.addEventListener("htmx:afterSettle", function () { connect(false); });

  // ---- Chat threads stay scrolled to the newest message ----------------------
  function nearBottom(el) {
    return el.scrollHeight - el.scrollTop - el.clientHeight < 80;
  }
  function scrollToBottom(root) {
    (root || document).querySelectorAll("[data-scroll-bottom]").forEach(function (el) {
      el.scrollTop = el.scrollHeight;
    });
  }
  document.addEventListener("DOMContentLoaded", function () { scrollToBottom(); });
  document.addEventListener("htmx:beforeSwap", function (e) {
    var t = e.detail.target;
    if (t && t.matches && t.matches("[data-scroll-bottom]")) {
      t.dataset.wasAtBottom = nearBottom(t) ? "1" : "0";
    }
  });
  document.addEventListener("htmx:afterSettle", function (e) {
    var t = e.detail.target;
    if (t && t.matches && t.matches("[data-scroll-bottom]")) {
      if (t.dataset.wasAtBottom !== "0") t.scrollTop = t.scrollHeight;
    } else if (t && t.querySelectorAll) {
      scrollToBottom(t);
    }
  });

  // ---- Message composer ------------------------------------------------------
  // Enter sends; Shift+Enter adds a new line.
  document.addEventListener("keydown", function (e) {
    var ta = e.target;
    if (ta && ta.matches && ta.matches("textarea[data-enter-submits]") &&
        e.key === "Enter" && !e.shiftKey && !e.isComposing) {
      e.preventDefault();
      if (ta.value.trim() !== "" && ta.form) ta.form.requestSubmit();
    }
  });
  // Clear the composer once the message is sent.
  document.addEventListener("htmx:afterRequest", function (e) {
    var f = e.detail.elt;
    if (f && f.matches && f.matches("form[data-reset-on-success]") && e.detail.successful) {
      f.reset();
      var err = f.querySelector("[data-form-error]");
      if (err) err.textContent = "";
      var ta = f.querySelector("textarea");
      if (ta) ta.focus();
    }
  });

  // ---- Copy buttons ------------------------------------------------------------
  document.addEventListener("click", function (e) {
    var b = e.target.closest && e.target.closest("[data-copy]");
    if (!b || !navigator.clipboard) return;
    var src = document.getElementById(b.getAttribute("data-copy"));
    if (!src) return;
    navigator.clipboard.writeText(src.textContent.trim()).then(function () {
      var label = b.textContent;
      b.textContent = "Copied";
      setTimeout(function () { b.textContent = label; }, 1500);
    });
  });

  // ---- Header menus (<details>) ----------------------------------------------
  // Close an open menu on a click outside it or on Escape, and keep only one
  // open at a time.
  function closeMenus(except) {
    document.querySelectorAll("header details[open]").forEach(function (d) {
      if (d !== except) d.removeAttribute("open");
    });
  }
  document.addEventListener("click", function (e) {
    closeMenus(e.target.closest && e.target.closest("header details"));
  });
  document.addEventListener("keydown", function (e) {
    if (e.key !== "Escape") return;
    var open = document.querySelector("header details[open]");
    if (!open) return;
    open.removeAttribute("open");
    var s = open.querySelector("summary");
    if (s) s.focus();
  });
})();
