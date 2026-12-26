// Adds what a running job prints to the page, and loads the page again when the
// job has ended, to show the outcome.
const out = document.querySelector("pre[data-job]");
if (out) {
  out.scrollTop = out.scrollHeight;
  let next = out.dataset.next;
  const poll = async () => {
    try {
      const res = await fetch(`/jobs/${out.dataset.job}/output?from=${next}`, { redirect: "error" });
      if (!res.ok) return location.reload(); // a deleted branch has no output
      const text = await res.text();
      const atEnd = out.scrollHeight - out.scrollTop - out.clientHeight < 40;
      if (text) out.append(text);
      if (atEnd) out.scrollTop = out.scrollHeight;
      next = res.headers.get("X-Next");
      if (res.headers.get("X-Done") === "true") return location.reload();
    } catch {
      // BranchBox may be restarting; try again.
    }
    setTimeout(poll, 1000);
  };
  if (out.dataset.running) poll();
}

// When nothing is running, notices a deployment that a push started. It leaves
// the page alone while a form is open.
const { latest, job } = document.currentScript.dataset;
if (!out?.dataset.running) {
  setInterval(async () => {
    if (document.hidden || document.querySelector("details[open]")) return;
    try {
      const res = await fetch(latest, { redirect: "error" });
      if (res.ok && (await res.text()) !== job) location.assign(location.href.replace(/&job=\d+/, ""));
    } catch {
      // BranchBox may be restarting; try again.
    }
  }, 5000);
}
