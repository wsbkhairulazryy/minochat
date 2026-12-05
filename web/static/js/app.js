// MinoChat page behaviour. Loaded on every page after htmx; no inline
// scripts are allowed by the Content Security Policy.
(function () {
  "use strict";

  // ---- Live updates ---------------------------------------------------------
  // The page names its event stream in data-live-src. Each event becomes a
  // "live:<name>" event on <body>, and elements refresh themselves with
  // hx-trigger="live:message from:body".
  var EVENTS = ["inbox", "message", "conversation", "notification", "ticket"];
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
    } else if (t && !t.isConnected) {
      scrollToBottom(); // replaced outright (outerHTML): look at the new page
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
      var note = f.querySelector("#suggest-note");
      if (note) note.textContent = "";
      var box = f.querySelector("textarea#reply");
      if (box) box.rows = 2;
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

  // ---- Composer: Reply or Note, and saved replies ------------------------------
  function replyBox() { return document.getElementById("reply"); }

  // The box says who will read it.
  function syncMode(form) {
    var ta = form && form.querySelector("textarea#reply");
    if (!ta) return;
    var note = form.querySelector('input[name="mode"][value="note"]');
    if (!ta.dataset.replyPlaceholder) ta.dataset.replyPlaceholder = ta.placeholder;
    ta.placeholder = note && note.checked ? ta.dataset.notePlaceholder : ta.dataset.replyPlaceholder;
  }
  document.addEventListener("change", function (e) {
    if (e.target.matches && e.target.matches('input[name="mode"]')) {
      syncMode(e.target.form);
      var ta = replyBox();
      if (ta) ta.focus();
    }
  });
  document.addEventListener("reset", function (e) {
    setTimeout(function () { syncMode(e.target); }, 0);
  });

  function picker() { return document.querySelector("[data-replies-picker]"); }

  // Puts text in the message box, replacing a typed /shortcut.
  function insertReply(text) {
    var ta = replyBox();
    if (!ta) return;
    if (/^\/\S*$/.test(ta.value) || ta.value.trim() === "") {
      ta.value = text;
    } else {
      var start = ta.selectionStart, end = ta.selectionEnd;
      ta.value = ta.value.slice(0, start) + text + ta.value.slice(end);
    }
    var p = picker();
    if (p) p.open = false;
    ta.focus();
    ta.setSelectionRange(ta.value.length, ta.value.length);
  }
  document.addEventListener("click", function (e) {
    var b = e.target.closest && e.target.closest("[data-insert]");
    if (b) insertReply(b.getAttribute("data-insert"));
  });

  // Typing / at the start of an empty box opens the saved replies and
  // searches them as you type.
  document.addEventListener("input", function (e) {
    var ta = e.target;
    if (!ta.matches || !ta.matches("textarea#reply")) return;
    var m = /^\/(\S*)$/.exec(ta.value);
    var p = picker();
    if (!p) return;
    var search = p.querySelector('input[type="search"]');
    if (m) {
      if (!p.open) p.open = true;
      if (search && search.value !== m[1]) {
        search.value = m[1];
        if (window.htmx) htmx.trigger(search, "input");
      }
    } else if (p.open && ta.value.charAt(0) !== "/") {
      p.open = false;
    }
  });
  // While the list is open from a /shortcut, Enter picks the first match
  // and Escape closes it.
  document.addEventListener("keydown", function (e) {
    var ta = e.target;
    if (!ta.matches || !ta.matches("textarea#reply")) return;
    var p = picker();
    if (!p || !p.open || ta.value.charAt(0) !== "/") return;
    if (e.key === "Enter" && !e.shiftKey) {
      var first = p.querySelector("[data-insert]");
      e.preventDefault();
      e.stopImmediatePropagation();
      if (first) insertReply(first.getAttribute("data-insert"));
    } else if (e.key === "Escape") {
      p.open = false;
    }
  }, true);

  // A suggested draft replaces the box; put the cursor at its end.
  document.addEventListener("htmx:afterSwap", function (e) {
    if (e.detail.target && e.detail.target.id === "reply") {
      var ta = replyBox();
      if (ta) {
        // Grow to show the whole draft (up to 10 lines).
        while (ta.scrollHeight > ta.clientHeight && ta.rows < 10) ta.rows++;
        ta.focus();
        ta.setSelectionRange(ta.value.length, ta.value.length);
        syncMode(ta.form);
      }
    }
  });

  // ---- Scrolling tab rows: keep the current tab in view ----------------------
  function initTabs(root) {
    (root || document).querySelectorAll("[data-scroll-current]").forEach(function (nav) {
      var cur = nav.querySelector('[aria-current="page"]');
      if (cur && nav.scrollWidth > nav.clientWidth) {
        nav.scrollLeft = cur.offsetLeft - (nav.clientWidth - cur.offsetWidth) / 2;
      }
      var update = function () {
        nav.classList.toggle("at-end", nav.scrollLeft + nav.clientWidth >= nav.scrollWidth - 2);
        nav.classList.toggle("scrolled", nav.scrollLeft > 2);
      };
      update();
      nav.addEventListener("scroll", update, { passive: true });
    });
  }
  document.addEventListener("DOMContentLoaded", function () { initTabs(); });
  document.addEventListener("htmx:afterSettle", function (e) { initTabs(e.detail.target); });
})();
