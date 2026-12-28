// Connects the terminal on the page to a shell in the chosen service.
const box = document.getElementById("terminal");
const note = document.getElementById("note");
if (box) {
  const term = new Terminal({ fontFamily: "ui-monospace, SFMono-Regular, Menlo, monospace", fontSize: 14, cursorBlink: true, theme: { background: "#0f1523" } });
  const fit = new FitAddon.FitAddon();
  term.loadAddon(fit);
  term.open(box);
  fit.fit();
  const query = new URLSearchParams({ b: box.dataset.branch, service: box.dataset.service, cols: term.cols, rows: term.rows });
  const socket = new WebSocket(`${location.origin.replace("http", "ws")}/repos/${box.dataset.repo}/terminal/connect?${query}`);
  socket.binaryType = "arraybuffer";
  const encoder = new TextEncoder();
  const send = (data) => socket.readyState === WebSocket.OPEN && socket.send(data);
  let opened = false;
  socket.onmessage = ({ data }) => {
    if (typeof data === "string") {
      note.textContent = data;
      return;
    }
    if (!opened) {
      opened = true;
      note.textContent = "Connected. Leaving this page ends the shell.";
      term.focus();
    }
    term.write(new Uint8Array(data));
  };
  socket.onclose = () => {
    term.options.disableStdin = true;
    term.options.cursorBlink = false;
    if (opened) note.textContent = "The shell has ended.";
    else if (note.dataset.wait === note.textContent) note.textContent = "BranchBox could not be reached. Load the page again.";
  };
  term.onData((text) => {
    // A long paste goes in parts, because one message has a limit.
    const bytes = encoder.encode(text);
    for (let i = 0; i < bytes.length; i += 16384) send(bytes.subarray(i, i + 16384));
  });
  term.onBinary((text) => send(Uint8Array.from(text, (c) => c.charCodeAt(0))));
  term.onResize(({ cols, rows }) => send(JSON.stringify({ cols, rows })));
  new ResizeObserver(() => fit.fit()).observe(box);
}
