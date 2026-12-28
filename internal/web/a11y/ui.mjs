// Browser checks of the web interface: the link to the status page and
// the status page on a desktop (1280 px) and a phone (390 px). Called by
// TestStatusPageBrowser:
//   node ui.mjs <base url> status
// and by TestAccessibilityAxe, with a request whose duration is required:
//   node ui.mjs <base url> deny <path of the request>
// Needs MCPORTAL_UI_PASSWORD: the pages are behind the sign-in.
// Exit code 1 when a check fails. Screenshots go to MCPORTAL_UI_SHOTS when set.
import { chromium } from "playwright";
import AxeBuilder from "@axe-core/playwright";
import { mkdirSync } from "node:fs";
import { join } from "node:path";
import { newContext } from "./signin.mjs";

const [base, suite, requestPath] = process.argv.slice(2);
if (!base || !(suite === "status" || (suite === "deny" && requestPath))) {
  console.error("usage: node ui.mjs <base url> status | deny <request path>");
  process.exit(2);
}
if (!process.env.MCPORTAL_UI_PASSWORD) {
  console.error("MCPORTAL_UI_PASSWORD is required: the pages are behind the sign-in");
  process.exit(2);
}
const shots = process.env.MCPORTAL_UI_SHOTS || "";
if (shots) mkdirSync(shots, { recursive: true });

let failed = 0;
function check(ok, what) {
  console.log(`${ok ? "ok  " : "FAIL"} ${what}`);
  if (!ok) failed++;
}
async function shot(page, name) {
  if (shots) await page.screenshot({ path: join(shots, name + ".png"), fullPage: true });
}

const browser = await chromium.launch({ channel: process.env.MCPORTAL_AXE_CHANNEL || undefined });

// The navigation of every signed-in page links to the status page, which lists the build, the checks, the servers and the update hint.
async function statusSuite() {
  for (const width of [1280, 390]) {
    const tag = `[${width}px]`;
    const ctx = await newContext(browser, base, { viewport: { width, height: width < 500 ? 844 : 800 } });
    const page = await ctx.newPage();
    for (const path of ["/unlock", "/servers", "/status"]) {
      await page.goto(base + path, { waitUntil: "load" });
      const f = await page.evaluate(() => {
        const a = document.querySelector('nav[aria-label="Pages"] a[href="/status"]');
        if (!a) return null;
        const r = a.getBoundingClientRect();
        return {
          text: a.textContent.trim(), current: a.getAttribute("aria-current"), left: r.left, right: r.right, height: r.height,
          marked: [...document.querySelectorAll('nav[aria-label="Pages"] a[aria-current="page"]')].map((x) => x.getAttribute("href")),
          footer: !!document.querySelector("footer"), version: document.body.innerText.includes("v9.8.7"),
          scrollWidth: document.documentElement.scrollWidth, innerWidth,
        };
      });
      check(!!f, `${tag} ${path}: the navigation has a link to the status page`);
      if (!f) continue;
      check(f.text === "Status" && (path === "/status") === (f.current === "page"), `${tag} ${path}: link "${f.text}", current page: ${f.current}`);
      check(f.left >= 0 && f.right <= f.innerWidth && f.height >= 24, `${tag} ${path}: the link is inside the viewport and big enough to tap (${Math.round(f.height)}px)`);
      check(f.marked.length === 1 && f.marked[0] === path, `${tag} ${path}: only its own navigation link is the current page (${f.marked.join(", ") || "none"})`);
      check(!f.footer, `${tag} ${path}: no footer`);
      check(f.version === (path === "/status"), `${tag} ${path}: the version is shown on the status page only`);
      check(f.scrollWidth <= f.innerWidth, `${tag} ${path}: no horizontal page scroll (${f.scrollWidth} > ${f.innerWidth})`);
    }
    await page.goto(base + "/unlock", { waitUntil: "load" });
    await page.click('nav[aria-label="Pages"] a[href="/status"]');
    await page.waitForURL("**/status");
    const info = await page.evaluate(() => {
      const text = (el) => el.innerText.replace(/\s+/g, " ").trim();
      const kv = Object.fromEntries([...document.querySelectorAll("dl.kv dt")].map((dt) => [dt.textContent.trim(), text(dt.nextElementSibling)]));
      const lights = Object.fromEntries([...document.querySelectorAll(".light-list li")].map((li) => [li.querySelector(".light-label").textContent.trim(), text(li)]));
      const section = (id) => { const h = document.getElementById(id); return h ? text(h.parentElement) : ""; };
      const upd = document.getElementById("status-updates");
      return {
        h1: document.querySelector("h1")?.textContent.trim(), kv, lights, servers: section("status-servers"), update: section("status-updates"),
        updateLink: upd ? upd.parentElement.querySelector("a")?.getAttribute("href") : "",
        scrollWidth: document.documentElement.scrollWidth, innerWidth, text: document.body.innerText,
      };
    });
    check(info.h1 === "Status", `${tag} the navigation link opens the status page`);
    check(info.kv.Version === "v9.8.7", `${tag} version ${info.kv.Version}`);
    check(info.kv.Commit === "0123456789ab", `${tag} commit ${info.kv.Commit}`);
    check(info.kv.Built === "2026-12-13 10:20 UTC", `${tag} built ${info.kv.Built}`);
    check(/^\d+ (s|min \d+ s) \(since \d{4}-\d\d-\d\d \d\d:\d\d:\d\d UTC\)$/.test(info.kv["Running for"] || ""), `${tag} uptime "${info.kv["Running for"]}"`);
    check(/^Database ok$/.test(info.lights.Database || ""), `${tag} database light "${info.lights.Database}"`);
    check(/^approk !?\s*connected, approval not required the unlock action does not require an approval$/.test(info.lights.approk || ""), `${tag} approk light "${info.lights.approk}"`);
    check(/^Webhook off no callback secret/.test(info.lights.Webhook || ""), `${tag} webhook light "${info.lights.Webhook}"`);
    check(/3 configured: 1 running, 1 sleeping, 1 down\./.test(info.servers) && info.servers.includes("mail running"), `${tag} server overview "${info.servers}"`);
    check(/newer version is available: v99\.0\.0/.test(info.update) && info.updateLink === "https://github.com/WackEarl/MCPortal/releases/tag/v99.0.0", `${tag} update hint "${info.update}"`);
    check(info.scrollWidth <= info.innerWidth, `${tag} no horizontal page scroll (${info.scrollWidth} > ${info.innerWidth})`);
    check(!/\/data|\/config|\/etc\/|bearer|token=|10\.1\.2\.3|connection refused/i.test(info.text.replace(/^[\s\S]*?Status\n/, "")), `${tag} no paths, addresses or secrets on the page`);
    await shot(page, `status-${width}`);
    await ctx.close();
  }
}

// Deny sends the form although no duration is chosen.
async function denySuite() {
  const ctx = await newContext(browser, base, { viewport: { width: 390, height: 844 } });
  const page = await ctx.newPage();
  await page.goto(base + requestPath, { waitUntil: "load" });
  check((await page.inputValue("#minutes")) === "", "no duration is chosen");
  await page.click('button[value="deny"]');
  await page.waitForURL("**/unlock?done=denied", { timeout: 5000 }).catch(() => {});
  check(page.url().endsWith("/unlock?done=denied"), `Deny without a duration sends the form (now at ${new URL(page.url()).pathname})`);
  await ctx.close();
  await deadEnd();
}

// A refusal after the session ended links to the sign-in.
async function deadEnd() {
  for (const colorScheme of ["light", "dark"]) {
    const ctx = await newContext(browser, base, { colorScheme, viewport: { width: 390, height: 844 } });
    const page = await ctx.newPage();
    await page.goto(base + "/unlock", { waitUntil: "load" });
    await ctx.clearCookies();
    await page.click('form[action="/logout"] button');
    await page.waitForLoadState("load");
    const link = page.getByRole("link", { name: "Sign in" });
    check((await link.count()) === 1, `[${colorScheme}] the message page links to the sign-in`);
    const { violations } = await new AxeBuilder({ page }).withTags(["wcag2a", "wcag2aa", "wcag21a", "wcag21aa", "best-practice"]).analyze();
    const bad = violations.filter((v) => v.impact === "serious" || v.impact === "critical").map((v) => v.id);
    check(bad.length === 0, `[${colorScheme}] axe on the message page: ${bad.join(", ") || "ok"}`);
    if (await link.count()) {
      await link.click();
      await page.waitForURL("**/login?next=%2Funlock");
    }
    await ctx.close();
  }
}

await (suite === "status" ? statusSuite() : denySuite());
await browser.close();
console.log(failed === 0 ? `${suite}: ok` : `${suite}: ${failed} problem(s)`);
process.exit(failed === 0 ? 0 : 1);
