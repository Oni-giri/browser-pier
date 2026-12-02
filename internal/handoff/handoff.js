// Handoff page: the time left, and noticing when the link ends.
//
// Once the link's time is up, or its end is under way (data-ending, the
// server's "Handing back…" page), the page shows that it is handing back
// and asks the link's status, a little less often each time, until the
// handoff is over: it never reloads in a loop while the browser is being
// handed back, which can take a while.
"use strict";
(() => {
  const body = document.body;
  const hasRemaining = "remaining" in body.dataset;
  const remainingInit = Number(body.dataset.remaining || 0);
  const expires = Number(body.dataset.expires || 0);
  const timer = document.getElementById("timer");
  const statusURL = body.dataset.ending || body.dataset.status || body.dataset.endingStatus;
  let ending = false;
  let deadline = hasRemaining
    ? performance.now() + Math.max(0, remainingInit)
    : (expires ? performance.now() + Math.max(0, expires - Date.now()) : 0);

  // pollEnd asks the status with backoff, and reloads once it is final.
  const pollEnd = (delay) => {
    setTimeout(async () => {
      try {
        const r = await fetch(statusURL, { cache: "no-store" });
        if (r.ok) {
          const s = await r.json();
          if (s.handoff && s.handoff !== "pending") { location.reload(); return; }
        } else if (r.status === 404) { location.reload(); return; }
      } catch (_) { /* try again */ }
      pollEnd(Math.min(delay * 1.5, 15000));
    }, delay);
  };

  // showEnding turns the page into the "Handing back…" state, with no
  // controls left: the live view, the finish form and its card go, the
  // file chooser closes, full screen ends. Then it waits for the end.
  const showEnding = () => {
    if (ending) return;
    ending = true;
    window.__bpHandingBack = true;
    body.dataset.handingBack = "";
    window.__bpLift?.();
    if (timer) timer.textContent = "Handing back…";
    body.classList.remove("full-open");
    if (document.fullscreenElement && document.exitFullscreen) {
      document.exitFullscreen().catch(() => { /* gone already */ });
    }
    const chooser = document.getElementById("chooser");
    if (chooser) {
      if (chooser.open) chooser.close();
      chooser.remove();
    }
    if (!document.querySelector("section[data-handing-back]")) {
      const live = document.querySelectorAll("main.ho, .ho-viewer");
      const sec = document.createElement("section");
      sec.className = "cell ho-end";
      sec.dataset.handingBack = "";
      const h = document.createElement("h1");
      h.textContent = "Handing back…";
      const p = document.createElement("p");
      p.textContent = "The browser is going back to the agent. This page updates by itself once it has.";
      sec.append(h, p);
      const wrap = document.createElement("main");
      wrap.className = "ho";
      wrap.append(sec);
      if (live.length > 0) {
        live[0].replaceWith(wrap);
        for (const el of Array.from(live).slice(1)) el.remove();
      } else {
        body.append(wrap);
      }
    }
    if (statusURL) pollEnd(2000);
  };

  if (body.dataset.ending) {
    showEnding();
    return;
  }
  if ((hasRemaining || expires) && timer) {
    if ((hasRemaining && remainingInit <= 0) || (!hasRemaining && expires <= Date.now())) {
      // Past its time on load: never reload, show the end instead.
      showEnding();
      return;
    }
    const tick = () => {
      if (ending) return;
      const left = Math.max(0, Math.round((deadline - performance.now()) / 1000));
      timer.textContent = `${Math.floor(left / 60)}:${String(left % 60).padStart(2, "0")} left`;
      if (left === 0) showEnding();
    };
    tick();
    setInterval(tick, 1000);
  }
  if (body.dataset.status) {
    const poll = setInterval(async () => {
      if (ending) { clearInterval(poll); return; }
      try {
        const r = await fetch(body.dataset.status, { cache: "no-store" });
        if (r.status === 403 || r.status === 404 || r.status === 410) { location.reload(); return; }
        if (!r.ok) return;
        const s = await r.json();
        if (s.ending) { clearInterval(poll); showEnding(); return; }
        if (s.handoff && s.handoff !== "pending") { location.reload(); return; }
        if (typeof s.remaining_ms === "number" && Number.isFinite(s.remaining_ms)) {
          deadline = performance.now() + Math.max(0, s.remaining_ms);
        }
      } catch (_) { /* try again */ }
    }, 3000);
  }
})();
