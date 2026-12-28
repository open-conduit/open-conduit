// Open Conduit web view: the shell's progressive behaviour. This adds the theme menu, toasts that dismiss
// themselves, dialogs and menus. Pages add their own scripts.
"use strict";

(() => {
  // The shell's buttons are heard on the document, so a host's bar
  // (--web-bar-script) can have its own of each.
  const pressed = (selector, fn) => document.addEventListener("click", (e) => {
    const el = e.target.closest && e.target.closest(selector);
    if (el) fn(el);
  });

  // Theme: theme.js applies the choice before paint, and applies and keeps a
  // new one. A [data-theme-set] button chooses system, light or dark; a
  // [data-theme-toggle] one, which only a host's bar has, switches between
  // light and dark.
  const chosen = () => document.documentElement.dataset.theme || "system";
  const themes = document.querySelector("[data-theme-menu]");
  const showTheme = () => {
    if (!themes) return;
    themes.querySelector("summary").setAttribute("aria-label", "Theme: " + chosen());
    themes.querySelectorAll("[data-theme-set]").forEach((b) => b.setAttribute("aria-checked", String(b.dataset.themeSet === chosen())));
  };
  const setTheme = (t) => {
    document.dispatchEvent(new CustomEvent("oc:theme", { detail: t }));
    showTheme();
  };
  if (themes) themes.hidden = false;
  showTheme();
  pressed("[data-theme-set]", (b) => {
    setTheme(b.dataset.themeSet);
    if (!themes || !themes.contains(b)) return;
    themes.open = false;
    themes.querySelector("summary").focus();
  });
  pressed("[data-theme-toggle]", () => {
    const dark = chosen() === "dark" || (chosen() === "system" && matchMedia("(prefers-color-scheme: dark)").matches);
    setTheme(dark ? "light" : "dark");
  });

  // Toasts leave after a while, unless one is opened to read; the ✕
  // dismisses one at once.
  document.querySelectorAll("[data-toast]").forEach((t) => {
    const x = t.querySelector("[data-dismiss]");
    if (x) x.addEventListener("click", (e) => { e.preventDefault(); t.remove(); });
    setTimeout(() => { if (!t.querySelector("details[open]")) t.remove(); }, t.classList.contains("tone-warn") ? 12000 : 6000);
  });

  // Dialogs: [data-dialog="id"] opens <dialog id>, [data-close] closes the
  // dialog it is in, and a click on the backdrop closes it. A link that
  // opens a dialog keeps its href for when there is no script.
  window.ocDialog = (id) => {
    const d = document.getElementById(id);
    if (d && !d.open) d.showModal();
    return d;
  };
  document.addEventListener("click", (e) => {
    const open = e.target.closest("[data-dialog]");
    if (open) {
      e.preventDefault();
      window.ocDialog(open.dataset.dialog);
      return;
    }
    const close = e.target.closest("[data-close]");
    if (close) {
      e.preventDefault();
      close.closest("dialog").close();
      return;
    }
    if (e.target instanceof HTMLDialogElement) e.target.close();
    // A click outside an open menu closes it.
    document.querySelectorAll("details.menu-wrap[open]").forEach((m) => {
      if (!m.contains(e.target)) m.open = false;
    });
  });

  // Menus are <details>: Escape closes the open one and returns focus, the
  // arrow keys move between its items.
  document.addEventListener("keydown", (e) => {
    const m = e.target.closest && e.target.closest("details.menu-wrap[open]");
    if (!m) return;
    const items = [...m.querySelectorAll("[role^=menuitem]:not([aria-disabled=true])")];
    const i = items.indexOf(document.activeElement);
    if (e.key === "Escape") {
      e.preventDefault();
      // Not the page's own Escape too, which leaves for the list.
      e.stopImmediatePropagation();
      m.open = false;
      m.querySelector("summary").focus();
    } else if (!items.length) {
      return;
    } else if (e.key === "ArrowDown") {
      e.preventDefault();
      items[(i + 1) % items.length]?.focus();
    } else if (e.key === "ArrowUp") {
      e.preventDefault();
      items[(i - 1 + items.length) % items.length]?.focus();
    }
  });
  // A toggle doesn't bubble, so it is caught on its way down: menus drawn
  // later (view.js) are heard of too. A menu of choices opens on the one made.
  document.addEventListener("toggle", (e) => {
    const m = e.target;
    if (m.matches?.("details.menu-wrap") && m.open) (m.querySelector("[aria-checked=true]") || m.querySelector("[role^=menuitem]:not([aria-disabled=true])"))?.focus();
  }, true);

  // The keyboard help.
  const help = document.querySelector("[data-help]");
  if (help) {
    help.hidden = false;
  }
  pressed("[data-help]", () => window.ocDialog("keys"));

  // ---- Keyboard and the jump palette ----
  // Pages mark what the keys act on: [data-rows] holds [data-row] rows, each
  // with an [data-open] link or button and an optional checkbox;
  // [data-error] marks what failed; [data-search] is the page's search field;
  // [data-back] is where Escape returns to.

  const typing = (el) => el && el.closest && el.closest("input, textarea, select, [contenteditable]");

  const palette = document.getElementById("palette");
  const jump = document.querySelector("[data-palette]");
  let paletteItems = null;
  let paletteAt = 0;

  async function openPalette() {
    if (!palette) return;
    window.ocDialog("palette");
    const input = palette.querySelector(".palette-input");
    input.value = "";
    input.focus();
    if (!paletteItems) {
      try {
        const res = await fetch("/palette.json", { credentials: "same-origin" });
        paletteItems = res.ok ? await res.json() : [];
      } catch (_) {
        paletteItems = [];
      }
    }
    drawPalette();
  }

  function paletteMatches() {
    const q = palette.querySelector(".palette-input").value.trim().toLowerCase();
    const all = paletteItems || [];
    return (q ? all.filter((x) => (x.label + " " + x.hint + " " + (x.find || "")).toLowerCase().includes(q)) : all).slice(0, 12);
  }

  function drawPalette() {
    const list = palette.querySelector(".palette-list");
    const input = palette.querySelector(".palette-input");
    const items = paletteMatches();
    paletteAt = Math.min(paletteAt, Math.max(items.length - 1, 0));
    list.replaceChildren();
    items.forEach((x, n) => {
      const li = document.createElement("li");
      li.id = "pal-" + n;
      li.setAttribute("role", "option");
      li.setAttribute("aria-selected", n === paletteAt ? "true" : "false");
      if (n === paletteAt) li.className = "is-on";
      if (x.mark) {
        li.insertAdjacentHTML("beforeend", x.mark);
      } else {
        const dot = document.createElement("span");
        dot.className = "pal-dot";
        li.append(dot);
      }
      const label = document.createElement("span");
      label.className = "pal-label";
      label.textContent = x.label;
      const hint = document.createElement("span");
      hint.className = "pal-hint";
      hint.textContent = x.hint;
      li.append(label, hint);
      li.addEventListener("mouseenter", () => { paletteAt = n; drawPalette(); });
      li.addEventListener("click", () => { location.href = x.href; });
      list.append(li);
    });
    if (items.length === 0) {
      const li = document.createElement("li");
      li.className = "pal-empty";
      li.textContent = "Nothing matches “" + input.value + "”";
      list.append(li);
    }
    input.setAttribute("aria-activedescendant", items.length ? "pal-" + paletteAt : "");
  }

  if (palette && jump) {
    jump.hidden = false;
    pressed("[data-palette]", openPalette);
    const input = palette.querySelector(".palette-input");
    input.addEventListener("input", () => { paletteAt = 0; drawPalette(); });
    input.addEventListener("keydown", (e) => {
      const items = paletteMatches();
      if (e.key === "ArrowDown") { e.preventDefault(); paletteAt = Math.min(paletteAt + 1, items.length - 1); drawPalette(); }
      if (e.key === "ArrowUp") { e.preventDefault(); paletteAt = Math.max(paletteAt - 1, 0); drawPalette(); }
      if (e.key === "Enter" && items[paletteAt]) { e.preventDefault(); location.href = items[paletteAt].href; }
    });
  }

  // The focused row of a [data-rows] list.
  let rowAt = -1;
  function rows() { return [...document.querySelectorAll("[data-rows] [data-row]")]; }
  function focusRow(i) {
    const rs = rows();
    if (!rs.length) return;
    rowAt = Math.max(0, Math.min(i, rs.length - 1));
    rs.forEach((r, n) => r.classList.toggle("is-focus", n === rowAt));
    rs[rowAt].scrollIntoView({ block: "nearest" });
    (rs[rowAt].querySelector("[data-open]") || rs[rowAt]).focus({ preventScroll: true });
  }

  let chord = false;
  let chordTimer;
  document.addEventListener("keydown", (e) => {
    if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "k") {
      e.preventDefault();
      openPalette();
      return;
    }
    if (typing(e.target) || e.metaKey || e.ctrlKey || e.altKey) return;
    if (document.querySelector("dialog[open]") || document.querySelector("details.menu-wrap[open]")) return;
    if (chord) {
      chord = false;
      const dest = { r: "/", a: "/attention", c: "/config" }[e.key];
      if (dest) { e.preventDefault(); location.href = dest; }
      return;
    }
    switch (e.key) {
      case "g":
        chord = true;
        clearTimeout(chordTimer);
        chordTimer = setTimeout(() => { chord = false; }, 900);
        break;
      case "?":
        e.preventDefault();
        window.ocDialog("keys");
        break;
      case "/": {
        const f = document.querySelector("[data-search]");
        if (f) { e.preventDefault(); f.focus(); f.select(); }
        break;
      }
      case "j":
        if (rows().length) { e.preventDefault(); focusRow(rowAt + 1); };
        break;
      case "k":
        if (rows().length) { e.preventDefault(); focusRow(rowAt - 1); };
        break;
      case "Enter": {
        const r = rows()[rowAt];
        const a = r && r.querySelector("[data-open]");
        if (a && !e.target.closest("a, button")) { e.preventDefault(); a.click(); }
        break;
      }
      case "x": {
        const r = rows()[rowAt];
        const box = r && r.querySelector("input[type=checkbox]");
        if (box) { e.preventDefault(); box.click(); }
        break;
      }
      case "e": {
        const err = document.querySelector(".transcript .is-error, [data-error]");
        if (err) {
          e.preventDefault();
          const d = err.closest("details") || err.querySelector("details");
          if (d) d.open = true;
          err.scrollIntoView({ block: "center" });
          err.classList.add("is-flash");
          setTimeout(() => err.classList.remove("is-flash"), 1200);
        }
        break;
      }
      case "Escape": {
        const back = document.querySelector("[data-back]");
        if (back) { e.preventDefault(); location.href = back.getAttribute("href"); }
        break;
      }
    }
  });

  // ---- Redraws keep accordions open ----
  // ocRedraw replaces a region's contents with fresh HTML and reopens every
  // <details> the operator had open. A [data-key] names one; one without a
  // key (a "Show all lines") is named by its place inside the nearest keyed
  // one. A row that was open and now sits in a closed group it wasn't in
  // before (a tool call that folded once the next one started) opens that
  // group so it stays in sight.
  function detailsKeys(root) {
    const keys = new Map();
    const seen = new Map();
    root.querySelectorAll("details").forEach((d) => {
      if (d.dataset.key) { keys.set(d, d.dataset.key); return; }
      const owner = d.parentElement && d.parentElement.closest("details[data-key]");
      if (!owner || !root.contains(owner)) return;
      const n = (seen.get(owner) || 0) + 1;
      seen.set(owner, n);
      keys.set(d, owner.dataset.key + "/" + n);
    });
    return keys;
  }
  function detailsAround(root, d) {
    const around = [];
    for (let p = d.parentElement && d.parentElement.closest("details"); p && root.contains(p); p = p.parentElement && p.parentElement.closest("details")) around.push(p);
    return around;
  }
  window.ocRedraw = (root, html) => {
    // Each open one, with the keys of those it was in.
    const open = new Map();
    detailsKeys(root).forEach((k, d) => {
      if (d.open) open.set(k, new Set(detailsAround(root, d).map((p) => p.dataset.key)));
    });
    root.innerHTML = html;
    detailsKeys(root).forEach((k, d) => {
      if (!open.has(k)) return;
      d.open = true;
      for (const p of detailsAround(root, d)) {
        if (p.dataset.key && open.get(k).has(p.dataset.key)) break;
        p.open = true;
      }
    });
  };

  // ---- Live regions ----
  // A [data-live] region is redrawn from the same URL every few seconds while
  // the tab is visible, unless something in it has focus, a dialog or menu
  // is open, a checkbox in it is ticked, the operator picked a radio or
  // select option in it, or a password, file or message box in it holds a
  // value: a refresh never takes what the operator is doing
  // away.   // Each redraw ends with a live:redrawn event on the document.
  const live = [...document.querySelectorAll("[data-live]")];
  // A choice the operator changed in a region keeps it from being redrawn.
  document.addEventListener("change", (e) => {
    if (!e.target.matches || !e.target.matches("input[type=radio], select")) return;
    const r = e.target.closest("[data-live]");
    if (r) r.dataset.changed = "1";
  });
  if (live.length) {
    setInterval(async () => {
      if (document.hidden || document.querySelector("dialog[open], details.menu-wrap[open]")) return;
      if (live.some((r) => r.contains(document.activeElement) && typing(document.activeElement))) return;
      if (live.some((r) => r.querySelector("input[type=checkbox]:checked") || r.dataset.changed)) return;
      // A secret or message typed, or a file chosen, even with focus
      // elsewhere, is not in the redrawn HTML, so a redraw would silently
      // drop it.
      if (live.some((r) => [...r.querySelectorAll("input[type=password], input[type=file], textarea[data-grow]")].some((i) => i.value))) return;
      try {
        const res = await fetch(location.href, { credentials: "same-origin" });
        if (!res.ok) return;
        const doc = new DOMParser().parseFromString(await res.text(), "text/html");
        live.forEach((r) => {
          const next = doc.querySelector('[data-live="' + r.dataset.live + '"]');
          if (!next) return;
          window.ocRedraw(r, next.innerHTML);
          if (rowAt >= 0 && r.matches("[data-rows], :has([data-rows])")) focusRow(rowAt);
        });
        document.querySelectorAll("[data-status]").forEach((r) => {
          const next = doc.querySelector('[data-status="' + r.dataset.status + '"]');
          if (next) r.innerHTML = next.innerHTML;
        });
        const title = doc.querySelector("title");
        if (title) document.title = title.textContent;
        const bar = document.getElementById("host-bar");
        const count = doc.getElementById("host-bar")?.dataset.needsYou;
        if (bar && count !== undefined && bar.dataset.needsYou !== count) bar.dataset.needsYou = count;
        // A page script that follows its regions (page.js) hears of it.
        document.dispatchEvent(new CustomEvent("live:redrawn"));
      } catch (_) { /* the next tick tries again */ }
    }, 5000);
  }
  // Confirmations: a link marked [data-action-dialog] opens its confirmation
  // as a dialog, read fresh from the server, instead of the confirmation
  // page it links to. If that read fails the link is followed.
  document.addEventListener("click", async (e) => {
    const a = e.target.closest && e.target.closest("a[data-action-dialog]");
    if (!a || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey) return;
    e.preventDefault();
    const menu = a.closest("details.menu-wrap");
    if (menu) menu.open = false;
    try {
      const res = await fetch(a.href + "&part=1", { credentials: "same-origin" });
      if (!res.ok) throw new Error(String(res.status));
      const holder = document.createElement("div");
      holder.innerHTML = await res.text();
      const d = holder.querySelector("dialog");
      if (!d) throw new Error("no dialog");
      document.body.append(d);
      d.addEventListener("close", () => { d.remove(); a.focus(); });
      d.querySelectorAll("[data-copy]").forEach((b) => { b.hidden = false; });
      d.showModal();
      d.querySelector("[autofocus]")?.focus();
    } catch (_) {
      location.href = a.href;
    }
  });

  // Copy buttons: [data-copy] copies its value, shown only with script.
  document.querySelectorAll("[data-copy]").forEach((b) => { b.hidden = false; });
  document.addEventListener("click", (e) => {
    const b = e.target.closest && e.target.closest("[data-copy]");
    if (!b) return;
    navigator.clipboard?.writeText(b.dataset.copy);
    const was = b.textContent;
    b.textContent = "Copied";
    setTimeout(() => { b.textContent = was; }, 1400);
  });
})();
