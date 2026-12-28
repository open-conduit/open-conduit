// Applies the theme this browser chose before the page paints, and applies
// and keeps the next choice. Without a choice the stylesheet follows the
// system, so choosing "system" forgets the last one.
//
// The choice is kept in localStorage, for this origin alone. When the host
// names a domain to share it over (<html data-theme-domain>), it is kept in
// an oc-theme cookie on that domain instead, "light" or "dark", which the
// host's own site reads and writes too. Any site on the domain can write that
// cookie, so no other value counts.
"use strict";
(() => {
  const root = document.documentElement;
  const domain = root.dataset.themeDomain;
  const known = (t) => t === "light" || t === "dark";

  const stored = () => {
    try { return localStorage.getItem("oc-theme"); } catch (_) { return null; /* storage blocked */ }
  };
  const shared = () => {
    try {
      return document.cookie.split("; ").filter((c) => c.startsWith("oc-theme=")).map((c) => c.slice(9)).find(known);
    } catch (_) { return undefined; /* cookies blocked */ }
  };

  const write = (t, seconds) => {
    const secure = location.protocol === "https:" ? "; Secure" : "";
    try { document.cookie = `oc-theme=${t}; Domain=${domain}; Path=/; Max-Age=${seconds}; SameSite=Lax${secure}`; } catch (_) { /* cookies blocked */ }
  };
  // share keeps t in the cookie and reports whether the browser took it: it
  // refuses one for a domain this page isn't on, as when the view is opened
  // by its address. 400 days is the longest browsers keep a cookie.
  const share = (t) => {
    write(t, 34560000);
    return shared() === t;
  };
  const keep = (t) => {
    try {
      // A copy left behind would come back once the cookie is cleared.
      if (domain && share(t)) localStorage.removeItem("oc-theme");
      else localStorage.setItem("oc-theme", t);
    } catch (_) { /* per-browser convenience only */ }
  };
  const forget = () => {
    if (domain) write("", 0);
    try { localStorage.removeItem("oc-theme"); } catch (_) { /* storage blocked */ }
  };

  let t = stored();
  const s = domain && shared();
  if (s) {
    // The shared choice wins, and an earlier one kept here goes.
    t = s;
    try { localStorage.removeItem("oc-theme"); } catch (_) { /* storage blocked */ }
  } else if (domain && known(t)) {
    keep(t); // a choice from before the domain was named moves to the cookie
  }
  if (known(t)) root.dataset.theme = t;

  // The theme menu (app.js) says what was chosen.
  document.addEventListener("oc:theme", (e) => {
    if (known(e.detail)) {
      root.dataset.theme = e.detail;
      keep(e.detail);
    } else if (e.detail === "system") {
      delete root.dataset.theme;
      forget();
    }
  });
})();
