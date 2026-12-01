// MuniBot glue for the provider login terminal (not part of xterm.js).
// Protocol: binary frames carry terminal bytes both ways; text frames from the
// browser carry JSON control messages ({"type":"resize","cols":N,"rows":N}).
// The CSRF token is offered as a "csrf.<token>" subprotocol because browsers
// cannot set headers on websockets.
(function () {
  "use strict";
  var el = document.getElementById("terminal");
  if (!el || typeof Terminal === "undefined") return;
  var status = document.getElementById("terminal-status");
  var meta = document.querySelector('meta[name="csrf-token"]');
  var token = meta ? meta.content : "";
  var term = new Terminal({ cursorBlink: true, scrollback: 2000 });
  var fit = new FitAddon.FitAddon();
  term.loadAddon(fit);
  term.open(el);
  fit.fit();

  var scheme = location.protocol === "https:" ? "wss:" : "ws:";
  var ws = new WebSocket(scheme + "//" + location.host + el.dataset.wsPath, ["munibot-terminal.v1", "csrf." + token]);
  ws.binaryType = "arraybuffer";
  var enc = new TextEncoder();

  function sendSize() {
    if (ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify({ type: "resize", cols: term.cols, rows: term.rows }));
  }
  ws.onopen = function () { status.textContent = "Connected"; sendSize(); term.focus(); };
  ws.onmessage = function (e) { term.write(new Uint8Array(e.data)); };
  ws.onclose = function (e) { status.textContent = "Session ended" + (e.reason ? ": " + e.reason : ""); };
  term.onData(function (d) { if (ws.readyState === WebSocket.OPEN) ws.send(enc.encode(d)); });
  term.onResize(sendSize);
  window.addEventListener("resize", function () { fit.fit(); });
  var end = document.getElementById("terminal-end");
  if (end) end.addEventListener("click", function () { ws.close(1000, "ended by user"); });
})();
