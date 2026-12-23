// An extension's page (page.html): the conversation stays at its newest
// message while the operator is reading there, whoever wrote it, and
// leaves them where they are once they scroll up. The message box grows
// with what is typed; Enter sends and Shift+Enter starts a new line.
// Without this the forms still post, one line at a time.
"use strict";

(() => {
  const NEAR = 80;
  const page = document.documentElement;
  // The end is the conversation's, not the page's: on a narrow screen the
  // session's details follow it, and the newest message, the changes to
  // decide and the message box are what the operator needs to see.
  const end = () => {
    const c = document.querySelector(".convo");
    if (!c) return null;
    const under = parseFloat(getComputedStyle(c.querySelector(".convo-foot")).bottom) || 0;
    const y = c.getBoundingClientRect().bottom + window.scrollY + under - window.innerHeight;
    return Math.max(0, Math.min(y, page.scrollHeight - window.innerHeight));
  };
  const atEnd = () => { const y = end(); return y !== null && Math.abs(window.scrollY - y) <= NEAR; };
  // With no session open there is no conversation to follow.
  const toEnd = () => { const y = end(); if (y !== null) window.scrollTo(0, y); };
  let pinned = true;
  window.addEventListener("scroll", () => { pinned = atEnd(); }, { passive: true });
  document.addEventListener("live:redrawn", () => { if (pinned) toEnd(); });
  toEnd();

  const grow = (t) => {
    t.style.height = "auto";
    t.style.height = t.scrollHeight + "px";
  };
  const box = (el) => el && el.matches && el.matches("textarea[data-grow]");
  document.addEventListener("input", (e) => { if (box(e.target)) grow(e.target); });
  document.addEventListener("keydown", (e) => {
    if (!box(e.target) || e.key !== "Enter" || e.shiftKey || e.isComposing) return;
    e.preventDefault();
    if (e.target.value.trim() !== "") e.target.form.requestSubmit();
  });
  document.querySelectorAll("textarea[data-grow]").forEach(grow);
  // What was typed outlives a refusal, and a session that ends under it: it
  // goes back in the box, or waits for the next session's. It is stored as
  // it is sent, and forgotten once a page loads without an error.
  const KEY = "oc:draft:" + location.pathname;
  const typedIn = "textarea[data-composer], textarea[name=opening]";
  const draft = {
    get() { try { return JSON.parse(sessionStorage.getItem(KEY)); } catch (_) { return null; } },
    set(text, unsent) { try { sessionStorage.setItem(KEY, JSON.stringify({ text, unsent })); } catch (_) { /* no storage, no draft */ } },
    drop() { try { sessionStorage.removeItem(KEY); } catch (_) { /* nothing kept */ } },
  };
  const sayKept = () => {
    const p = document.querySelector("[data-draft-kept]");
    const d = draft.get();
    if (p) p.hidden = !(d && d.unsent);
  };
  const restore = () => {
    const d = draft.get();
    if (!d) return;
    if (!d.unsent && !document.querySelector("[data-toast].tone-warn")) { draft.drop(); return; }
    const t = document.querySelector(typedIn);
    if (!t || t.form.hidden || t.value) { draft.set(d.text, true); return; }
    t.value = d.text;
    draft.drop();
    grow(t);
  };
  document.addEventListener("submit", (e) => {
    // Any other form, such as End session or Approve, leaves the page with
    // the text unsent.
    const t = document.querySelector(typedIn);
    if (t && t.value.trim() !== "") draft.set(t.value, !e.target.contains(t));
  });
  restore();
  sayKept();
  // The message box answers the open question, or messages when there is
  // none: only what it sends is redrawn, so the box takes its placeholder
  // from the redrawn button, and hides when there is nothing to send.
  document.addEventListener("live:redrawn", () => {
    const t = document.querySelector("textarea[data-composer]");
    if (!t) return;
    const b = t.form.querySelector("[data-live=page-send] button");
    t.form.hidden = !b;
    if (!b && t.value.trim() !== "" && document.querySelector("[data-draft-kept]")) {
      draft.set(t.value, true);
      t.value = "";
    }
    sayKept();
    if (!b) return;
    t.placeholder = b.dataset.placeholder;
    t.setAttribute("aria-label", b.dataset.label);
  });
  // Sending from the bottom keeps the reply in view.
  document.addEventListener("submit", () => { pinned = true; });
})();
