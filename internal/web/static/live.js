// Keeps the overview up to date: every few seconds it fetches /unlock/live
// and swaps in the three parts that change (open requests, active unlocks,
// recent activity). Without JavaScript the page still works and is
// refreshed by a reload. The loop stops while the tab is hidden and catches
// up when it is shown again.
"use strict";
(() => {
  const INTERVAL = 5000; // ms between refreshes
  const MAX_DELAY = 60000; // longest wait after repeated failures
  const TIMEOUT = 8000; // ms before a request counts as failed

  const regions = Array.from(document.querySelectorAll("[data-live]"));
  if (regions.length === 0 || !window.fetch || !window.DOMParser || !window.AbortController) return;
  // The page names its refresh address and where to sign in again; the
  // overview uses the defaults.
  const LIVE_URL = document.body.dataset.liveUrl || "/unlock/live";
  const LOGIN_URL = document.body.dataset.loginUrl || "/login?next=/unlock";
  const status = document.getElementById("live-status");
  const announce = document.getElementById("live-announce");
  const baseTitle = document.title;

  let timer = 0;
  let failures = 0;
  let stopped = false;
  let pending = null; // AbortController of the running request

  function setStatus(text, link) {
    if (!status) return;
    status.replaceChildren();
    if (!text) {
      status.hidden = true;
      return;
    }
    status.append(text);
    if (link) {
      const a = document.createElement("a");
      a.href = link.href;
      a.textContent = link.text;
      status.append(" ", a);
    }
    status.hidden = false;
  }

  // The tab title carries the number of open requests, so that a request is
  // noticed from another tab.
  function setTitle(count) {
    document.title = count > 0 ? "(" + count + ") " + baseTitle : baseTitle;
  }

  function requestLinks(region) {
    return new Set(Array.from(region.querySelectorAll('a[href^="/unlock/r/"]'), (a) => a.getAttribute("href")));
  }

  // Replaces the content of one region unless the operator is using it (a
  // focused link or button would lose the focus); it is tried again with the
  // next refresh. Returns false when the region was left alone.
  function swap(region, fresh) {
    if (region.innerHTML === fresh.innerHTML) return true;
    if (region.contains(document.activeElement) && document.activeElement !== document.body) return false;
    const known = requestLinks(region);
    const incoming = document.importNode(fresh, true);
    for (const a of incoming.querySelectorAll('a[href^="/unlock/r/"]')) {
      if (!known.has(a.getAttribute("href"))) {
        const item = a.closest(".item");
        if (item) item.classList.add("is-new");
      }
    }
    region.replaceChildren(...incoming.childNodes);
    return true;
  }

  function apply(doc) {
    const fresh = new Map();
    for (const el of doc.querySelectorAll("[data-live]")) fresh.set(el.dataset.live, el);
    // A page without our parts (an error page) is not applied half.
    if (!regions.every((r) => fresh.has(r.dataset.live))) throw new Error("unexpected answer");
    for (const region of regions) {
      const next = fresh.get(region.dataset.live);
      const before = Number(region.dataset.count || 0);
      if (!swap(region, next)) continue;
      if (region.dataset.live !== "requests") continue;
      const count = Number(next.dataset.count || 0);
      region.dataset.count = String(count);
      setTitle(count);
      if (count > before && announce) {
        const n = count - before;
        announce.textContent = "";
        announce.textContent = n === 1 ? "1 new unlock request." : n + " new unlock requests.";
      }
    }
  }

  function schedule(delay) {
    window.clearTimeout(timer);
    if (stopped || document.hidden) return;
    timer = window.setTimeout(refresh, delay);
  }

  async function refresh() {
    pending = new AbortController();
    const abort = window.setTimeout(() => pending.abort(), TIMEOUT);
    try {
      const resp = await fetch(LIVE_URL, {
        credentials: "same-origin",
        cache: "no-store",
        headers: { Accept: "text/html" },
        signal: pending.signal,
      });
      if (resp.status === 401) {
        stopped = true;
        setStatus("Your session ended, so this page stopped updating.", { href: LOGIN_URL, text: "Sign in again" });
        return;
      }
      if (!resp.ok) throw new Error("status " + resp.status);
      apply(new DOMParser().parseFromString(await resp.text(), "text/html"));
      failures = 0;
      setStatus("");
    } catch (e) {
      if (document.hidden) return; // aborted because the tab was hidden
      failures++;
      setStatus("Could not refresh; trying again.");
    } finally {
      window.clearTimeout(abort);
      pending = null;
      schedule(Math.min(INTERVAL * 2 ** failures, MAX_DELAY));
    }
  }

  document.addEventListener("visibilitychange", () => {
    if (document.hidden) {
      window.clearTimeout(timer);
      if (pending) pending.abort();
      return;
    }
    if (!stopped && !pending) {
      window.clearTimeout(timer);
      refresh();
    }
  });

  schedule(INTERVAL);
})();
