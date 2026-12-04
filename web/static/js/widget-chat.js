// The chat window inside the website's iframe.
//
// Visitors have no account. The first time, the browser makes a random
// token and keeps it in localStorage; it's sent with every request and
// identifies the visitor's conversations. The server stores only its hash.
(function () {
  "use strict";

  var KEY = "minochat_visitor";

  function newToken() {
    var bytes = new Uint8Array(32);
    crypto.getRandomValues(bytes);
    var s = "";
    for (var i = 0; i < bytes.length; i++) s += String.fromCharCode(bytes[i]);
    return btoa(s).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  }

  var token = null;
  try { token = window.localStorage.getItem(KEY); } catch (e) { /* storage blocked */ }
  if (!token || !/^[A-Za-z0-9_-]{43}$/.test(token)) {
    token = newToken();
    try { window.localStorage.setItem(KEY, token); } catch (e) { /* lasts for this page only */ }
  }

  document.addEventListener("htmx:configRequest", function (e) {
    e.detail.headers["X-Visitor-Token"] = token;
  });

  function tell(type) {
    // The parent page only learns that something happened, never content.
    if (window.parent !== window) window.parent.postMessage({ type: type }, "*");
  }

  // ---- Replies arrive live ----------------------------------------------------
  var source = null;
  function base() {
    var el = document.querySelector("[data-widget-base]");
    return el ? el.getAttribute("data-widget-base") : null;
  }
  function connect() {
    if (source && source.readyState !== EventSource.CLOSED) return;
    var b = base();
    if (!b || !window.EventSource) return;
    var opened = false;
    source = new EventSource(b + "/live?token=" + encodeURIComponent(token));
    source.addEventListener("open", function () {
      if (opened) htmx.trigger(document.body, "live:message");
      opened = true;
    });
    ["message", "conversation"].forEach(function (name) {
      source.addEventListener(name, function () {
        htmx.trigger(document.body, "live:" + name);
        if (name === "message") tell("minochat:message");
      });
    });
    // A first-time visitor has nothing to listen to yet; the server answers
    // 204 and the stream closes. It reconnects after the first message.
  }
  document.addEventListener("DOMContentLoaded", connect);
  document.addEventListener("htmx:afterRequest", function (e) {
    if (e.detail.elt && e.detail.elt.matches && e.detail.elt.matches("form[data-reset-on-success]") && e.detail.successful) {
      connect();
    }
  });

  // ---- Close button -------------------------------------------------------------
  document.addEventListener("click", function (e) {
    if (e.target.closest && e.target.closest("[data-widget-close]")) tell("minochat:close");
  });
})();
