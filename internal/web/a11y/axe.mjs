// Runs axe-core against pages of a running MCPortal, in the light and the
// dark theme, and checks keyboard focus. Called by TestAccessibilityAxe:
//   node axe.mjs <base url> <path>...
// The pages are checked signed in (password in MCPORTAL_UI_PASSWORD), or
// signed out when it is not set. Exit code 1 when a page has a serious or
// critical violation (WCAG 2.0/2.1 A and AA plus axe's best practices), or
// when the skip link or the keyboard focus is not visible.
import { chromium } from "playwright";
import AxeBuilder from "@axe-core/playwright";
import { newContext } from "./signin.mjs";

const [base, ...paths] = process.argv.slice(2);
if (!base || paths.length === 0) {
  console.error("usage: node axe.mjs <base url> <path>...");
  process.exit(2);
}

const browser = await chromium.launch({ channel: process.env.MCPORTAL_AXE_CHANNEL || undefined });
let failed = 0;

// Every page is checked at 1000 px; the status and servers pages also at
// the width of a phone (390 px).
const narrow = new Set(["/status", "/servers"]);
for (const scheme of ["light", "dark"]) {
 for (const width of [1000, 390]) {
  const atWidth = width === 1000 ? paths : paths.filter((p) => narrow.has(new URL(p, base).pathname));
  if (atWidth.length === 0) continue;
  const context = await newContext(browser, base, { colorScheme: scheme, viewport: { width, height: 800 } });
  for (const path of atWidth) {
    const label = `${scheme}, ${width}px`;
    console.log(`check [${label}] ${path}`);
    const page = await context.newPage();
    await page.goto(new URL(path, base).href, { waitUntil: "load" });
    const results = await new AxeBuilder({ page })
      .withTags(["wcag2a", "wcag2aa", "wcag21a", "wcag21aa", "best-practice"])
      .analyze();
    const bad = results.violations.filter((v) => v.impact === "serious" || v.impact === "critical");
    for (const v of results.violations) {
      const level = bad.includes(v) ? "FAIL" : "note";
      console.log(`${level} [${label}] ${path}: ${v.id} (${v.impact}): ${v.help}`);
      for (const n of v.nodes.slice(0, 3)) console.log(`       ${n.target.join(" ")}  ${n.failureSummary?.split("\n")[1] ?? ""}`);
    }
    failed += bad.length;

    // Keyboard: the first Tab stop is the skip link, it is visible and its
    // target exists; every following focus shows an outline.
    await page.evaluate(() => {
      document.body.tabIndex = -1;
      document.body.focus();
      document.body.removeAttribute("tabindex");
    });
    await page.keyboard.press("Tab");
    const first = await page.evaluate(() => {
      const el = document.activeElement;
      if (!el || el === document.body) return { ok: false, why: "nothing focused after Tab" };
      const r = el.getBoundingClientRect();
      const target = el.getAttribute("href")?.startsWith("#") ? document.querySelector(el.getAttribute("href")) : null;
      return {
        ok: el.classList.contains("skip-link") && r.width > 1 && r.height > 1 && r.top >= 0 && !!target,
        why: `first Tab stop is <${el.tagName.toLowerCase()} class="${el.className}"> ${Math.round(r.width)}x${Math.round(r.height)} at top ${Math.round(r.top)}`,
      };
    });
    if (!first.ok) {
      failed++;
      console.log(`FAIL [${label}] ${path}: skip link: ${first.why}`);
    }
    for (let i = 0; i < 12; i++) {
      const outline = await page.evaluate(() => {
        const el = document.activeElement;
        if (!el || el === document.body) return null;
        const s = getComputedStyle(el);
        return { tag: el.tagName.toLowerCase(), text: (el.textContent || el.getAttribute("aria-label") || "").trim().slice(0, 30), visible: s.outlineStyle !== "none" && parseFloat(s.outlineWidth) >= 2 };
      });
      if (outline && !outline.visible) {
        failed++;
        console.log(`FAIL [${label}] ${path}: no visible focus on <${outline.tag}> "${outline.text}"`);
      }
      await page.keyboard.press("Tab");
    }
    await page.close();
  }
  await context.close();
 }
}
await browser.close();
console.log(failed === 0 ? "axe: ok" : `axe: ${failed} problem(s)`);
process.exit(failed === 0 ? 0 : 1);
