(() => {
  const live = document.getElementById("jobs-live");
  const status = document.getElementById("jobs-live-status");
  if (!live || !window.EventSource || !window.htmx) return;

  let stream;
  const connect = () => {
    if (stream) return;
    const connection = new EventSource(live.dataset.stream);
    stream = connection;
    connection.addEventListener("open", () => { status.textContent = "Live updates connected"; });
    connection.addEventListener("jobs-update", () => { window.htmx.trigger(live, "jobs-update"); });
    connection.addEventListener("error", () => {
      status.textContent = connection.readyState === EventSource.CLOSED
        ? "Live updates stopped. Reload this page to reconnect."
        : "Reconnecting live updates…";
    });
  };
  window.addEventListener("pageshow", connect);
  window.addEventListener("pagehide", () => {
    if (stream) stream.close();
    stream = undefined;
  });
})();
