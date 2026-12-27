// The Update page stays open while a release installs and the daemon
// restarts on it, and loads again only once the new version answers. A page
// loaded in between would be the browser's error or a reverse proxy's
// gateway timeout, which nothing reloads. Without this the form still
// posts, and the page it leads to reloads itself.
"use strict";

(() => {
  const root = document.querySelector("[data-update]");
  if (!root) return;
  const EVERY = 2000;
  // A proxy may hold a request to a stopped server until its own timeout;
  // asking again finds the server sooner.
  const PATIENCE = 5000;
  // How long without an answer before the page says what to check.
  const LATE = 120000;
  const version = root.dataset.update;

  const show = (state) => root.querySelectorAll("[data-state]").forEach((el) => {
    el.hidden = el.dataset.state !== state;
  });
  const late = (on) => root.querySelectorAll("[data-late]").forEach((el) => { el.hidden = !on; });
  const load = () => location.replace("/update");

  // What the view answered: its JSON as status, or that it, or the sign-in
  // proxy, wants the person to sign in (away), or refused the request.
  // Anything else, a proxy's error page included, is no answer.
  const ask = async (options) => {
    try {
      const res = await fetch("/update?format=json", { credentials: "same-origin", redirect: "manual", ...options });
      if (res.type === "opaqueredirect" || res.status === 401) return { away: true };
      if (res.ok && res.headers.get("Content-Type")?.startsWith("application/json")) return { status: await res.json() };
      return { refused: res.status >= 400 && res.status < 500 };
    } catch (_) {
      return {};
    }
  };

  const wait = () => {
    let heard = Date.now();
    const next = () => setTimeout(async () => {
      const { away, status } = await ask({ signal: AbortSignal.timeout(PATIENCE) });
      if (away) return load();
      if (status?.running) {
        // Nothing under way on another version: it failed, and the page
        // says how.
        if (status.running === version || !status.state) return load();
        show(status.state);
        if (status.state === "installing") heard = Date.now();
      }
      late(Date.now() - heard >= LATE);
      next();
    }, EVERY);
    next();
  };

  const form = root.querySelector("form[data-install]");
  form?.addEventListener("submit", async (e) => {
    e.preventDefault();
    const body = new URLSearchParams(new FormData(form));
    show("installing");
    const { away, refused, status } = await ask({ method: "POST", body });
    // Refused before anything was installed, as a stale form is: post it as
    // a page, which shows why.
    if (refused) return form.submit();
    if (away || (status && !status.state)) return load();
    if (status) show(status.state);
    // With no answer the install may still be going on: the view knows.
    wait();
  });

  if (root.hasAttribute("data-waiting")) wait();
})();
