// Fills a demo MCPortal with requests and unlocks and takes the README
// screenshots, each light and dark. make-screenshots.sh sets everything up.
//
// Usage: node contrib/demo/screenshots.mjs <output-dir>
import fs from 'node:fs';
import path from 'node:path';
import { createRequire } from 'node:module';

const require = createRequire(import.meta.url);
const { chromium } = require(process.env.DEMO_PLAYWRIGHT || 'playwright-core');

const base = process.env.DEMO_URL;
const read = (name) => fs.readFileSync(process.env[name], 'utf8').trim();
const out = process.argv[2];

// A small MCP client for the /hub endpoint, one per bot.
async function bot(token) {
  let sid = null, id = 0;
  const post = async (msg) => {
    const headers = {
      'content-type': 'application/json',
      accept: 'application/json, text/event-stream',
      authorization: 'Bearer ' + token,
    };
    if (sid) headers['mcp-session-id'] = sid;
    const res = await fetch(base + '/hub', { method: 'POST', headers, body: JSON.stringify(msg) });
    sid = res.headers.get('mcp-session-id') || sid;
    const body = await res.text();
    if (!body) return null;
    if ((res.headers.get('content-type') || '').includes('text/event-stream')) {
      return JSON.parse(body.split('\n').find((l) => l.startsWith('data:')).slice(5));
    }
    return JSON.parse(body);
  };
  const rpc = async (method, params) => {
    const r = await post({ jsonrpc: '2.0', id: ++id, method, params });
    if (r.error) throw new Error(method + ': ' + JSON.stringify(r.error));
    return r.result;
  };
  await rpc('initialize', { protocolVersion: '2025-06-18', capabilities: {}, clientInfo: { name: 'demo-bot', version: '1.0.0' } });
  await post({ jsonrpc: '2.0', method: 'notifications/initialized' });
  return (server, tool, args) => rpc('tools/call', { name: 'call_tool', arguments: { server, tool, arguments: args } });
}

const chrome = process.env.DEMO_CHROME;
const browser = await chromium.launch(chrome ? { executablePath: chrome } : {});
try {
  const atlas = await bot(read('DEMO_TOKEN_FILE'));
  const nova = await bot(read('DEMO_SECOND_TOKEN_FILE'));

  const context = await browser.newContext({ viewport: { width: 1280, height: 800 } });
  const page = await context.newPage();
  await page.goto(base + '/login');
  await page.fill('#password', read('DEMO_PASSWORD_FILE'));
  await Promise.all([page.waitForURL('**/unlock'), page.click('button.primary')]);

  await atlas('notes', 'list_notes', {});
  // One request is approved: it becomes an active unlock.
  await nova('mail', 'list_messages', {});
  await page.goto(base + '/unlock');
  await page.locator('a:has-text("Decide")').first().click();
  await page.selectOption('#minutes', '30');
  await page.locator('button[value="grant"]').click();
  await page.waitForURL('**/unlock?done=granted');
  await nova('mail', 'list_messages', {});

  // Two requests stay open.
  await nova('calendar', 'add_event', { title: 'Release review', start: '2027-01-08T10:00' });
  await atlas('mail', 'send_mail', { to: 'team@example.com', subject: 'Team lunch on Friday' });

  await page.goto(base + '/unlock');
  const request = await page.locator('a:has-text("Decide")').first().getAttribute('href');

  const state = await context.storageState();
  for (const scheme of ['light', 'dark']) {
    for (const [name, url] of [['unlock-overview', '/unlock'], ['unlock-request', request], ['servers', '/servers']]) {
      const c = await browser.newContext({ viewport: { width: 1280, height: 800 }, deviceScaleFactor: 2, colorScheme: scheme, storageState: state });
      const p = await c.newPage();
      await p.goto(base + url, { waitUntil: 'networkidle' });
      await p.evaluate(() => document.fonts.ready);
      await p.screenshot({ path: path.join(out, name + (scheme === 'dark' ? '-dark' : '') + '.png') });
      await c.close();
    }
  }
} finally {
  await browser.close();
}
