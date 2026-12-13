// Signs a browser context in to MCPortal through the password page, so the
// scripts reach the pages behind the login. The password comes from the
// environment (MCPORTAL_UI_PASSWORD), not the command line, so it does not
// show up in a process list. Without it the context stays signed out (the
// sign-in page itself).

// newContext opens a browser context with the given options and, when
// MCPORTAL_UI_PASSWORD is set, a session of the operator.
export async function newContext(browser, base, options) {
  const context = await browser.newContext(options);
  const password = process.env.MCPORTAL_UI_PASSWORD;
  if (!password) return context;
  const page = await context.newPage();
  await page.goto(new URL("/login", base).href, { waitUntil: "load" });
  await page.fill('input[name="password"]', password);
  await Promise.all([page.waitForURL("**/unlock"), page.click('form[action="/login"] button')]);
  await page.close();
  return context;
}
