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
  // The message box answers the open question, or messages when there is
  // none: only what it sends is redrawn, so the box takes its placeholder
  // from the redrawn button, and hides when there is nothing to send.
  document.addEventListener("live:redrawn", () => {
    const t = document.querySelector("textarea[data-composer]");
    if (!t) return;
    const b = t.form.querySelector("[data-live=page-send] button");
    t.form.hidden = !b;
    if (!b) return;
    t.placeholder = b.dataset.placeholder;
    t.setAttribute("aria-label", b.dataset.label);
  });
  // Sending from the bottom keeps the reply in view.
  document.addEventListener("submit", () => { pinned = true; });
})();
