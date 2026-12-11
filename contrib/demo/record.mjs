// Records the README demo of MCPortal with Playwright: a bot calls a tool of
// a locked server through /hub, the request shows up in the web UI, the
// operator approves it, and the bot repeats the call, which wakes the server.
//
// Started by contrib/demo/record-demo.sh, which sets the environment:
//   DEMO_URL, DEMO_TOKEN_FILE, DEMO_PASSWORD_FILE, DEMO_VIDEO_DIR,
//   DEMO_THEME (light|dark), DEMO_PLAYWRIGHT (module path, optional)
import fs from 'node:fs';
import path from 'node:path';
import { createRequire } from 'node:module';
import { setTimeout as sleep } from 'node:timers/promises';

const require = createRequire(import.meta.url);
const { chromium } = require(process.env.DEMO_PLAYWRIGHT || 'playwright-core');

const base = process.env.DEMO_URL;
const token = fs.readFileSync(process.env.DEMO_TOKEN_FILE, 'utf8').trim();
const password = fs.readFileSync(process.env.DEMO_PASSWORD_FILE, 'utf8').trim();
const videoDir = process.env.DEMO_VIDEO_DIR;
const theme = process.env.DEMO_THEME === 'dark' ? 'dark' : 'light';
const chrome = process.env.DEMO_CHROME || '';

const W = 1600, H = 820, PANEL = 540;
const mailArgs = { to: 'team@example.com', subject: 'Team lunch on Friday' };

// ---- the bot: a small MCP client for the /hub endpoint -------------------
let sid = null, rpcId = 0;
async function post(msg) {
  const headers = {
    'content-type': 'application/json',
    accept: 'application/json, text/event-stream',
    authorization: 'Bearer ' + token,
  };
  if (sid) headers['mcp-session-id'] = sid;
  const res = await fetch(base + '/hub', { method: 'POST', headers, body: JSON.stringify(msg) });
  const s = res.headers.get('mcp-session-id');
  if (s) sid = s;
  const body = await res.text();
  if (!body) return null;
  if ((res.headers.get('content-type') || '').includes('text/event-stream')) {
    const line = body.split('\n').find((l) => l.startsWith('data:'));
    return line ? JSON.parse(line.slice(5)) : null;
  }
  return JSON.parse(body);
}
async function rpc(method, params) {
  const r = await post({ jsonrpc: '2.0', id: ++rpcId, method, params });
  if (r.error) throw new Error(method + ': ' + JSON.stringify(r.error));
  return r.result;
}
async function initBot() {
  await rpc('initialize', {
    protocolVersion: '2025-06-18', capabilities: {},
    clientInfo: { name: 'demo-bot', version: '1.0.0' },
  });
  await post({ jsonrpc: '2.0', method: 'notifications/initialized' });
}
const callTool = (server, tool, args) => rpc('tools/call', { name: 'call_tool', arguments: { server, tool, arguments: args } });

// ---- the page: the web UI plus a bot panel and a caption -----------------
const panelCSS = (dark) => `
  body { padding-left: ${PANEL}px !important; }
  header.topbar { padding-left: ${PANEL + 16}px !important; }
  #demo-panel { position: fixed; left: 0; top: 0; bottom: 0; width: ${PANEL}px; box-sizing: border-box;
    padding: 20px 22px; z-index: 50; overflow: hidden;
    background: ${dark ? '#0d1117' : '#1c1c22'}; color: #e6e6e6; border-right: 1px solid ${dark ? '#30363d' : '#2c2c34'};
    font: 16px/1.5 "JetBrains Mono", ui-monospace, monospace; }
  #demo-panel h2 { margin: 0 0 16px; font: 600 17px/1.3 "DM Sans", system-ui, sans-serif; color: #a371f7; }
  #demo-panel .l { white-space: pre-wrap; word-break: break-word; margin: 0 0 10px; }
  #demo-panel .req { color: #f0f0f2; }
  #demo-panel .res { color: #a4aab4; }
  #demo-panel .err { color: #ff9b9b; }
  #demo-panel .ok { color: #7ee2a0; }
  #demo-cap { position: fixed; left: ${PANEL}px; right: 0; bottom: 0; height: 58px; z-index: 50;
    display: flex; align-items: center; justify-content: center; text-align: center; padding: 0 20px; box-sizing: border-box;
    background: ${dark ? 'rgba(21,21,23,.97)' : 'rgba(255,255,255,.97)'};
    border-top: 1px solid ${dark ? '#30363d' : '#d8d8de'};
    font: 600 21px/1.3 "DM Sans", system-ui, sans-serif; color: ${dark ? '#e6e6e6' : '#24292f'}; }
  #demo-cursor { position: fixed; left: 0; top: 0; width: 24px; height: 24px; z-index: 99; pointer-events: none;
    transition: transform .8s ease-in-out; filter: drop-shadow(0 1px 1px rgba(0,0,0,.4)); }
  #demo-cursor.down svg { transform: scale(.85); }
  #demo-ring { position: fixed; width: 34px; height: 34px; margin: -17px 0 0 -17px; border-radius: 50%;
    border: 3px solid #8250df; z-index: 98; pointer-events: none; opacity: 0; }
  #demo-ring.pulse { animation: demo-pulse .45s ease-out; }
  @keyframes demo-pulse { from { opacity: .9; transform: scale(.4); } to { opacity: 0; transform: scale(1.3); } }
`;

const state = { lines: [], caption: '' };

// Runs in the page before its own scripts: draws the bot panel, the caption
// and the cursor from the state kept in sessionStorage, as soon as <body>
// exists, so that a navigation never shows the page without them.
function installOverlay(css) {
  const KEY = 'mcportal-demo-overlay';
  const load = () => {
    try { return JSON.parse(sessionStorage.getItem(KEY)) || {}; } catch (e) { return {}; }
  };
  const draw = () => {
    if (!document.body || !document.head) return;
    const st = load();
    if (!document.getElementById('demo-style')) {
      const s = document.createElement('style');
      s.id = 'demo-style';
      s.textContent = css;
      document.head.append(s);
    }
    let panel = document.getElementById('demo-panel');
    if (!panel) {
      panel = document.createElement('div');
      panel.id = 'demo-panel';
      document.body.append(panel);
    }
    const lines = st.lines || [];
    if (panel.dataset.n !== String(lines.length) || !panel.firstChild) {
      panel.replaceChildren();
      const h = document.createElement('h2');
      h.textContent = 'Bot "assistant" · MCP client → /hub';
      panel.append(h);
      for (const [cls, text] of lines) {
        const d = document.createElement('div');
        d.className = 'l ' + cls;
        d.textContent = text;
        panel.append(d);
      }
      panel.dataset.n = String(lines.length);
    }
    let cap = document.getElementById('demo-cap');
    if (!cap) {
      cap = document.createElement('div');
      cap.id = 'demo-cap';
      document.body.append(cap);
    }
    const captionText = st.caption || '';
    if (cap.textContent !== captionText) cap.textContent = captionText;
    if (!document.getElementById('demo-cursor')) {
      const c = document.createElement('div');
      c.id = 'demo-cursor';
      c.innerHTML = '<svg viewBox="0 0 24 24" width="24" height="24"><path d="M4 2l15 9.5-6.6 1.3L9 19z" fill="#fff" stroke="#111" stroke-width="1.6" stroke-linejoin="round"/></svg>';
      const x = st.x ?? 1300, y = st.y ?? 700;
      c.style.transform = `translate(${x}px, ${y}px)`;
      // No sliding from the old position right after a navigation.
      c.style.transition = 'none';
      document.body.append(c);
      requestAnimationFrame(() => requestAnimationFrame(() => { c.style.transition = ''; }));
      const r = document.createElement('div');
      r.id = 'demo-ring';
      document.body.append(r);
    }
  };
  window.__demoSave = (patch) => {
    sessionStorage.setItem(KEY, JSON.stringify({ ...load(), ...patch }));
    draw();
  };
  new MutationObserver(draw).observe(document, { childList: true, subtree: true });
  document.addEventListener('readystatechange', draw);
  draw();
}

async function decorate(page) {
  await page.evaluate((state) => window.__demoSave(state), state);
}

async function log(page, cls, text) {
  state.lines.push([cls, text]);
  await decorate(page);
}
async function caption(page, text) {
  state.caption = text;
  await decorate(page);
}

let cursor = { x: 1300, y: 700 };
async function moveTo(page, locator) {
  const b = await locator.boundingBox();
  const to = { x: b.x + b.width / 2, y: b.y + b.height / 2 };
  await page.evaluate(({ to }) => {
    const c = document.getElementById('demo-cursor');
    c.style.transform = `translate(${to.x}px, ${to.y}px)`;
    window.__demoSave({ x: to.x, y: to.y });
  }, { to });
  await page.mouse.move(to.x, to.y);
  cursor = to;
  await sleep(600);
}
async function click(page, locator) {
  await moveTo(page, locator);
  await page.evaluate(({ cursor }) => {
    document.getElementById('demo-cursor').classList.add('down');
    const r = document.getElementById('demo-ring');
    r.style.left = cursor.x + 'px';
    r.style.top = cursor.y + 'px';
    r.classList.remove('pulse');
    void r.offsetWidth;
    r.classList.add('pulse');
  }, { cursor });
  await sleep(180);
  await Promise.all([page.waitForLoadState('load'), locator.click()]);
  await page.waitForLoadState('networkidle');
  await decorate(page);
  await page.evaluate(() => document.getElementById('demo-cursor').classList.remove('down'));
}
async function go(page, p) {
  await page.goto(base + p);
  await page.waitForLoadState('networkidle');
  await decorate(page);
}
async function waitForText(page, selector, text, timeout = 15000) {
  await page.waitForFunction(([s, t]) => {
    const e = document.querySelector(s);
    return e && e.textContent.includes(t);
  }, [selector, text], { timeout });
}

function text(result) {
  return (result.content || []).map((c) => c.text).join('\n');
}

// ---- the story ------------------------------------------------------------
const launchOpts = { args: ['--no-sandbox', '--hide-scrollbars'] };
if (chrome) launchOpts.executablePath = chrome;
const browser = await chromium.launch(launchOpts);
const context = await browser.newContext({
  viewport: { width: W, height: H },
  colorScheme: theme,
  bypassCSP: true, // only to add the demo panel, caption and cursor to the pages
  recordVideo: { dir: videoDir, size: { width: W, height: H } },
});
await context.addInitScript(installOverlay, panelCSS(theme === 'dark'));
const page = await context.newPage();
const started = Date.now();

try {
  await initBot();

  // Sign in as the operator before the recording starts.
  await page.goto(base + '/login');
  await page.fill('#password', password);
  await Promise.all([page.waitForURL('**/unlock'), page.click('button.primary')]);

  await go(page, '/servers');
  await caption(page, 'Servers start on demand and sleep while idle');
  await log(page, 'res', 'connected to /hub as bot "assistant"');
  const storyStart = (Date.now() - started) / 1000;
  await sleep(1600);

  await caption(page, 'An open server: the bot calls a tool, the server wakes');
  await log(page, 'req', '→ call_tool "notes" / "list_notes"');
  const notes = await callTool('notes', 'list_notes', {});
  if (notes.isError) throw new Error('notes call failed: ' + text(notes));
  await log(page, 'ok', '← ' + text(notes));
  await waitForText(page, '[data-live="servers"]', 'running');
  await sleep(1700);

  await caption(page, 'A locked server: the call is refused, an unlock request is created');
  await log(page, 'req', '→ call_tool "mail" / "send_mail"\n   ' + ('to: ' + mailArgs.to + '\n   subject: ' + mailArgs.subject));
  const locked = await callTool('mail', 'send_mail', mailArgs);
  const info = locked.structuredContent || {};
  if (!locked.isError || info.code !== 'locked') throw new Error('expected locked, got: ' + text(locked));
  const code = info.unlock.code;
  await log(page, 'err', '← locked: unlock request pending,\n   code ' + code);
  await sleep(1500);

  await caption(page, 'The unlock request appears on the Unlock page');
  await click(page, page.locator('nav a[href="/unlock"]'));
  await waitForText(page, '[data-live="requests"]', code);
  await decorate(page);
  await sleep(1700);

  await caption(page, 'The operator compares the code and approves');
  await click(page, page.locator('a:has-text("Decide")').first());
  await page.waitForSelector('button[value="grant"]');
  await decorate(page);
  await sleep(1700);
  await click(page, page.locator('button[value="grant"]'));
  await page.waitForURL('**/unlock?done=granted');
  await decorate(page);
  await sleep(1500);

  await caption(page, 'The bot repeats the same call: it goes through and wakes the server');
  await log(page, 'req', '→ call_tool "mail" / "send_mail"\n   ' + ('to: ' + mailArgs.to + '\n   subject: ' + mailArgs.subject));
  const sent = await callTool('mail', 'send_mail', mailArgs);
  if (sent.isError) throw new Error('approved call failed: ' + text(sent));
  await log(page, 'ok', '← ' + text(sent));
  await sleep(1700);

  await click(page, page.locator('nav a[href="/servers"]'));
  await caption(page, 'The Servers page shows "mail" running');
  await page.locator('tr', { hasText: 'mail' }).filter({ hasText: 'running' }).waitFor();
  await decorate(page);
  await sleep(2800);
  const storyEnd = (Date.now() - started) / 1000;

  const video = page.video();
  await context.close();
  const file = await video.path();
  fs.writeFileSync(path.join(videoDir, 'timing.json'), JSON.stringify({ file, storyStart, storyEnd }));
  console.log(`recorded ${file}: story ${storyStart.toFixed(1)}s..${storyEnd.toFixed(1)}s`);
} catch (err) {
  await context.close().catch(() => {});
  console.error(err);
  process.exitCode = 1;
} finally {
  await browser.close();
}
