/*! MinoChat website chat. Add to any page:
 *  <script src="https://YOUR-MINOCHAT/widget.js" data-company="your-company" async></script>
 */
(function () {
  "use strict";
  if (window.__minochatWidget) return;
  window.__minochatWidget = true;

  var script = document.currentScript;
  if (!script) return;
  var origin = new URL(script.src).origin;
  var company = script.getAttribute("data-company") || "";
  var WINE = "#421d24";
  var Z = 2147483000;

  function css(el, styles) {
    for (var k in styles) el.style[k] = styles[k];
  }

  var chatIcon = '<svg width="26" height="26" viewBox="0 0 24 24" fill="none" aria-hidden="true"><path d="M4 5h16v11H9l-5 4V5z" stroke="#fff" stroke-width="1.8" stroke-linejoin="round"/></svg>';
  var closeIcon = '<svg width="22" height="22" viewBox="0 0 24 24" fill="none" aria-hidden="true"><path d="M6 6l12 12M18 6L6 18" stroke="#fff" stroke-width="1.8" stroke-linecap="round"/></svg>';

  var button = document.createElement("button");
  button.type = "button";
  button.setAttribute("aria-label", "Open chat");
  button.setAttribute("aria-expanded", "false");
  button.innerHTML = chatIcon;
  css(button, {
    position: "fixed", right: "20px", bottom: "20px", width: "56px", height: "56px",
    borderRadius: "50%", border: "0", background: WINE, cursor: "pointer", zIndex: String(Z),
    display: "flex", alignItems: "center", justifyContent: "center", padding: "0",
    boxShadow: "0 2px 10px rgba(41,40,39,.25)"
  });

  var dot = document.createElement("span");
  css(dot, {
    position: "absolute", top: "4px", right: "4px", width: "12px", height: "12px",
    borderRadius: "50%", background: "#d4c7ff", border: "2px solid " + WINE, display: "none"
  });
  button.appendChild(dot);

  var frame = document.createElement("iframe");
  frame.title = "Chat";
  frame.setAttribute("aria-hidden", "true");
  css(frame, {
    position: "fixed", right: "20px", bottom: "88px", width: "380px", height: "600px",
    maxWidth: "calc(100vw - 40px)", maxHeight: "calc(100vh - 110px)",
    border: "1px solid #e3e3e2", borderRadius: "16px", background: "#f2f0eb",
    zIndex: String(Z), display: "none", boxShadow: "0 8px 30px rgba(41,40,39,.18)"
  });

  function fitSmallScreens() {
    if (window.innerWidth < 480) {
      css(frame, { right: "0", bottom: "0", width: "100vw", height: "100dvh", maxWidth: "none", maxHeight: "none", borderRadius: "0", border: "0" });
    }
  }

  var open = false;
  function load() {
    if (!frame.src) frame.src = origin + "/widget/" + encodeURIComponent(company) + "/chat";
  }
  function setOpen(next) {
    open = next;
    load();
    fitSmallScreens();
    frame.style.display = open ? "block" : "none";
    frame.setAttribute("aria-hidden", open ? "false" : "true");
    button.setAttribute("aria-expanded", open ? "true" : "false");
    button.setAttribute("aria-label", open ? "Close chat" : "Open chat");
    button.innerHTML = open ? closeIcon : chatIcon;
    button.appendChild(dot);
    if (open) dot.style.display = "none";
    // On small screens the window covers the button; its own close button is used.
    button.style.display = open && window.innerWidth < 480 ? "none" : "flex";
  }
  button.addEventListener("click", function () { setOpen(!open); });

  window.addEventListener("message", function (e) {
    if (e.origin !== origin || !e.data || typeof e.data.type !== "string") return;
    if (e.data.type === "minochat:close") setOpen(false);
    if (e.data.type === "minochat:message" && !open) dot.style.display = "block";
  });

  function mount() {
    document.body.appendChild(frame);
    document.body.appendChild(button);
    // Load the chat in the background so replies to returning visitors
    // light up the button even before it's opened.
    setTimeout(load, 1500);
  }
  if (document.body) mount();
  else document.addEventListener("DOMContentLoaded", mount);
})();
