// The output page follows a running run's log, staying at the end unless
// scrolled up.
"use strict";

(() => {
  const INTERVAL = 2000;
  const out = document.querySelector("#output[data-follow]");
  if (out) {
    const atEnd = () => window.innerHeight + window.scrollY >= document.body.scrollHeight - 8;
    window.scrollTo(0, document.body.scrollHeight);
    const timer = setInterval(async () => {
      try {
        const res = await fetch(out.dataset.follow, { credentials: "same-origin" });
        if (!res.ok) return;
        const o = await res.json();
        const end = atEnd();
        if (o.error) return;
        out.textContent = o.text;
        if (end) window.scrollTo(0, document.body.scrollHeight);
        if (!o.live) {
          clearInterval(timer);
          const note = document.getElementById("following");
          if (note) {
            note.classList.add("ended");
            document.getElementById("following-text").textContent = "The run has ended";
          }
        }
      } catch (_) { /* the next tick tries again */ }
    }, INTERVAL);
  }
})();
