import {
  chromium,
  expect,
} from "../frontend/node_modules/@playwright/test/index.mjs";
import assert from "node:assert/strict";
import fs from "node:fs";
let input = "";
for await (const c of process.stdin) input += c;
const { base, username, password, local, scanner } = JSON.parse(input);
const browser = await chromium.launch({
  executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH,
  headless: true,
  args: ["--no-sandbox", "--no-zygote", "--single-process"],
});
const page = await browser.newPage({ viewport: { width: 1600, height: 1000 } }),
  errors = [];
page.on("pageerror", (e) => errors.push(e.message));
page.on("dialog", (d) => d.accept());
let jwt;
async function api(path, method = "GET", body, token = jwt, headers = {}) {
  const r = await fetch(base + "/api/" + path, {
    method,
    headers: {
      "X-Auth": token,
      "Content-Type": "application/json",
      ...headers,
    },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const text = await r.text();
  let data;
  try {
    data = JSON.parse(text);
  } catch {
    data = text;
  }
  return { status: r.status, data, headers: r.headers };
}
async function until(fn, desc) {
  for (let i = 0; i < 120; i++) {
    const v = await fn();
    if (v) return v;
    await page.waitForTimeout(150);
  }
  throw Error("Timeout: " + desc);
}
async function job(id) {
  return until(async () => {
    const r = await api("jobs/" + id);
    assert.equal(r.status, 200);
    if (["failed", "needs_review", "cancelled"].includes(r.data.state))
      throw Error(JSON.stringify(r.data));
    return r.data.state === "succeeded" && r.data;
  }, "job");
}
const row = (name) =>
  page
    .locator("article.item")
    .filter({ has: page.getByRole("heading", { name, exact: true }) });
const tab = async (name) => {
  await page.goto(base + "/workspace/" + name);
  await expect(page.locator(".workspace-tabs")).toBeVisible();
};
const ready = async (name) =>
  expect(row(name)).toHaveAttribute("data-status", "ready", { timeout: 30000 });
try {
  await page.goto(base + "/login");
  await page.locator("input[type=text]").first().fill(username);
  await page.locator("input[type=password]").fill(password);
  await page.locator("input[type=submit],button[type=submit]").first().click();
  await page.waitForURL("**/files/**");
  jwt = await page.evaluate(() => localStorage.getItem("jwt"));
  await tab("transfers");
  await page.getByLabel("Upload destination", { exact: true }).fill("/uploads");
  await page
    .getByLabel("Choose files", { exact: true })
    .setInputFiles(local + "/good.txt");
  await ready("good.txt");
  assert.equal((await api("raw/uploads/good.txt")).data, "transfer good.txt");
  // All conflict choices use the same guarded workflow in the transfer center.
  await page
    .getByLabel("Choose files", { exact: true })
    .setInputFiles(local + "/good.txt");
  await expect(page.locator(".upload-conflicts")).toBeVisible();
  await page
    .getByRole("button", { name: "Compare text (up to 256 KiB)", exact: true })
    .click();
  await expect(page.locator(".upload-conflicts pre")).toHaveCount(2);
  await page.locator(".upload-conflicts select").selectOption("keep-both");
  await page
    .locator(".card.floating")
    .getByRole("button", { name: /^ok$/i })
    .click();
  await until(
    async () => (await api("raw/uploads/good%20(1).txt")).status === 200,
    "keep both",
  );
  const beforeSkip = (await api("uploads")).data.length;
  await page
    .getByLabel("Choose files", { exact: true })
    .setInputFiles(local + "/good.txt");
  await expect(page.locator(".upload-conflicts")).toBeVisible();
  await page.locator(".upload-conflicts select").selectOption("skip");
  await page
    .locator(".card.floating")
    .getByRole("button", { name: /^ok$/i })
    .click();
  await page.waitForTimeout(200);
  assert.equal((await api("uploads")).data.length, beforeSkip);
  await page
    .getByLabel("Choose files", { exact: true })
    .setInputFiles({
      name: "good.txt",
      mimeType: "text/plain",
      buffer: Buffer.from("replacement text"),
    });
  await expect(page.locator(".upload-conflicts")).toBeVisible();
  await page
    .locator(".card.floating")
    .getByRole("button", { name: /^ok$/i })
    .click();
  await until(
    async () => (await api("raw/uploads/good.txt")).data === "replacement text",
    "replace",
  );
  await page.goto(base + "/files/uploads/");
  await page
    .locator('#listing [aria-label="good.txt"]')
    .click({ button: "right" });
  await page
    .locator(".context-menu")
    .getByRole("button", { name: "Info", exact: true })
    .click();
  await page.getByText("Version history & recovery", { exact: true }).click();
  await expect(
    page.getByRole("link", { name: "Download previous contents", exact: true }),
  ).toBeVisible();
  await page
    .getByRole("button", { name: "Restore this version", exact: true })
    .click();
  await until(
    async () =>
      (await api("raw/uploads/good.txt")).data === "transfer good.txt",
    "history restore",
  );
  await tab("transfers");
  await page.getByLabel("Upload destination", { exact: true }).fill("/uploads");
  console.log(
    "PASS transfer conflict comparison, keep-both/skip/replace and previous-version UI restore",
  );
  let release, blockedResolve;
  const blocked = new Promise((r) => (blockedResolve = r)),
    gate = new Promise((r) => (release = r));
  await page.route("**/api/uploads/**", async (route) => {
    if (
      route.request().method() === "PATCH" &&
      Number(route.request().headers()["upload-offset"]) > 0
    ) {
      blockedResolve();
      await gate;
      try {
        await route.continue();
      } catch {}
    } else await route.continue();
  });
  await page
    .getByLabel("Choose files", { exact: true })
    .setInputFiles(local + "/resume.bin");
  await Promise.race([
    blocked,
    new Promise((_, r) =>
      setTimeout(() => r(Error("second upload chunk not reached")), 15000),
    ),
  ]);
  await row("resume.bin")
    .getByRole("button", { name: "Pause", exact: true })
    .click();
  release();
  await page.unroute("**/api/uploads/**");
  await page.reload();
  await expect(
    row("resume.bin").getByLabel("Reselect resume.bin", { exact: true }),
  ).toBeVisible();
  await row("resume.bin")
    .getByLabel("Reselect resume.bin", { exact: true })
    .setInputFiles(local + "/wrong.bin");
  await expect(row("resume.bin")).toContainText(/differs|match|original/);
  await expect(
    row("resume.bin").getByLabel("Reselect resume.bin", { exact: true }),
  ).toBeVisible();
  await row("resume.bin")
    .getByLabel("Reselect resume.bin", { exact: true })
    .setInputFiles(local + "/resume.bin");
  await ready("resume.bin");
  const saved = (await api("uploads")).data.find(
    (v) => v.path === "/uploads/good.txt",
  );
  console.log(
    "PASS transfer UI: upload, durable pause/reload, wrong prefix rejection, original reselect and completion",
  );
  let settings = (await api("settings")).data;
  settings.clamav = {
    ...settings.clamav,
    enabled: true,
    url: scanner,
    oversizePolicy: "scan",
    scanTimeout: "15s",
  };
  assert.equal((await api("settings", "PUT", settings)).status, 200);
  await fetch(scanner + "/mode?value=error");
  await page.getByLabel("Upload destination", { exact: true }).fill("/uploads");
  await page
    .getByLabel("Choose files", { exact: true })
    .setInputFiles(local + "/retry.txt");
  await expect(row("retry.txt")).toHaveAttribute("data-status", "failed", {
    timeout: 30000,
  });
  await fetch(scanner + "/mode?value=clean");
  await page
    .getByRole("button", { name: "Retry failed only", exact: true })
    .click();
  await ready("retry.txt");
  assert.equal(
    (await api("uploads")).data.find((v) => v.path === "/uploads/good.txt").id,
    saved.id,
  );
  console.log(
    "PASS failed-only batch processing retry without resubmitting completed uploads",
  );
  // Exercise a terminal scanner refusal with no space left for quarantine.
  const quarantineBytes = settings.product.quarantineBytes;
  settings.product.quarantineBytes = 1;
  assert.equal((await api("settings", "PUT", settings)).status, 200);
  try {
    await fetch(scanner + "/mode?value=infected");
    await page
      .getByLabel("Choose files", { exact: true })
      .setInputFiles(local + "/rejected.txt");
    const rejected = row("rejected.txt");
    await expect(rejected).toHaveAttribute("data-status", "rejected", {
      timeout: 30000,
    });
    await expect(rejected).toContainText(/quarantine/i);
    await expect(rejected.getByRole("button")).toHaveCount(0);
    assert.equal((await api("raw/uploads/rejected.txt")).status, 404);
    await page
      .getByRole("button", { name: "Clear completed", exact: true })
      .click();
    await expect(rejected).toHaveCount(0, { timeout: 15000 });
    assert.ok(
      !(await api("uploads")).data.some(
        (v) => v.path === "/uploads/rejected.txt",
      ),
    );
    assert.equal(
      (await api("raw/uploads/retry.txt")).data,
      "transfer retry.txt",
    );
  } finally {
    await fetch(scanner + "/mode?value=clean");
    settings.product.quarantineBytes = quarantineBytes;
    assert.equal((await api("settings", "PUT", settings)).status, 200);
  }
  console.log(
    "PASS full quarantine rejection, no publication and dismissed terminal transfer",
  );
  await page
    .getByLabel("Files or folders (one full path per line)")
    .fill("/folder");
  await page.getByLabel("Archive name", { exact: true }).fill("fixture.zip");
  await page
    .getByRole("button", { name: "Prepare download", exact: true })
    .click();
  await expect(
    page.getByRole("link", { name: "Download archive", exact: true }),
  ).toBeVisible({ timeout: 30000 });
  const dl = (await api("downloads")).data.find((v) => v.available);
  const ranged = await api("downloads/" + dl.job.id, "GET", undefined, jwt, {
    Range: "bytes=0-15",
  });
  assert.equal(ranged.status, 206);
  assert.equal(
    ranged.headers.get("content-range").startsWith("bytes 0-15/"),
    true,
  );
  let deletion = await api("resources/recover.txt", "DELETE", undefined, jwt, {
    Prefer: "respond-async",
  });
  assert.equal(deletion.status, 202);
  await job(deletion.data.id);
  await tab("recycle");
  await row("/recover.txt")
    .getByRole("button", { name: "Restore…", exact: true })
    .click();
  await page.getByRole("button", { name: "Restore now", exact: true }).click();
  await expect(
    page.getByText("Contents restored.", { exact: true }),
  ).toBeVisible();
  assert.equal((await api("raw/recover.txt")).data, "recover me");
  console.log("PASS prepared folder UI, ranged result and recycle restore");
  await tab("search");
  await page.getByRole("button", { name: /^(Build|Rebuild) index$/ }).click();
  await expect(page.getByText("Updating index…", { exact: true })).toHaveCount(
    0,
    { timeout: 30000 },
  );
  await page.getByLabel("Name contains", { exact: true }).fill("recover");
  await expect(
    page.locator(".panel").first().locator("article.item"),
  ).toHaveCount(1);
  await page
    .locator(".panel")
    .first()
    .getByRole("button", { name: "Add favorite", exact: true })
    .click();
  await expect(
    page.getByRole("button", { name: "Remove favorite", exact: true }),
  ).toBeVisible();
  await tab("storage");
  await expect(
    page.getByRole("heading", { name: "Storage & quotas", exact: true }),
  ).toBeVisible();
  await page
    .getByRole("button", { name: "Reconcile usage", exact: true })
    .click();
  await expect(
    page.getByText("Usage reconciled.", { exact: true }),
  ).toBeVisible({ timeout: 30000 });
  await expect(
    page.getByRole("heading", { name: /[Oo]bject storage/ }),
  ).toBeVisible();
  await tab("activity");
  await expect(page.locator("article.item").first()).toBeVisible();
  await page.getByLabel("State", { exact: true }).selectOption("succeeded");
  await expect(page.locator(".panel").first()).toContainText("succeeded");
  await tab("security");
  await page.getByLabel("File or folder", { exact: true }).fill("/recover.txt");
  await page.getByRole("button", { name: "Scan now", exact: true }).click();
  await expect(page.getByText("Scan completed.", { exact: true })).toBeVisible({
    timeout: 30000,
  });
  await expect(row("/recover.txt")).toContainText("clean");
  await fetch(scanner + "/mode?value=infected");
  await row("/recover.txt")
    .getByRole("button", { name: "Rescan", exact: true })
    .click();
  await expect(row("/recover.txt")).toContainText("infected", {
    timeout: 30000,
  });
  assert.equal((await api("raw/recover.txt")).status, 403);
  await row("/recover.txt")
    .getByRole("button", { name: /Quarantine/ })
    .click();
  await fetch(scanner + "/mode?value=clean");
  const quarantined = page.locator(".panel").last().locator("article.item");
  await expect(quarantined).toHaveCount(1);
  await quarantined
    .getByRole("button", { name: "Rescan", exact: true })
    .click();
  await expect(quarantined).toContainText("clean", { timeout: 30000 });
  await quarantined
    .getByRole("button", { name: "Release…", exact: true })
    .click();
  await page.getByRole("button", { name: "Release now", exact: true }).click();
  await until(
    async () => (await api("raw/recover.txt")).status === 200,
    "clean quarantine release",
  );
  console.log(
    "PASS infected version read block, quarantine, clean rescan and release UI",
  );
  await tab("integrations");
  for (const name of ["ConvertX", "Erugo", "ClamAV"])
    await expect(
      page.getByRole("heading", { name, exact: true }),
    ).toBeVisible();
  await expect(
    page.getByRole("heading", { name: "Build information", exact: true }),
  ).toBeVisible();
  console.log(
    "PASS indexed live filters/favorites, storage reconciliation, activity filters, typed scans and integration matrix",
  );
  await tab("tokens");
  await page.getByLabel("Name", { exact: true }).fill("Browser test");
  await page.getByLabel("Folder scope", { exact: true }).fill("/token-scope");
  await page.getByRole("button", { name: "Create token", exact: true }).click();
  await expect(page.getByLabel("New API token", { exact: true })).toBeVisible();
  const token = await page
    .getByLabel("New API token", { exact: true })
    .inputValue();
  assert.equal(
    (await api("raw/token-scope/allowed.txt", "GET", undefined, token)).status,
    200,
  );
  assert.equal(
    (await api("raw/recover.txt", "GET", undefined, token)).status,
    403,
  );
  await page.getByRole("button", { name: "Revoke token", exact: true }).click();
  await expect(row("Browser test")).toContainText("Revoked");
  assert.equal(
    (await api("raw/token-scope/allowed.txt", "GET", undefined, token)).status,
    401,
  );
  await tab("requests");
  const nativeLink = page.getByRole("button", {
    name: "Create upload-only link",
    exact: true,
  });
  const erugo = page.getByRole("radio", { name: "Erugo", exact: true });
  await expect(nativeLink).toBeVisible();
  await expect(erugo).toHaveCount(0);
  settings.erugo = {
    ...settings.erugo,
    enabled: true,
    url: scanner,
    apiKey: "fixture-token",
    reverseShareEndpoint: "/fixture-invite",
  };
  assert.equal((await api("settings", "PUT", settings)).status, 200);
  await tab("requests");
  await expect(erugo).toBeChecked();
  await expect(nativeLink).toHaveCount(0);
  await page
    .getByRole("button", { name: "Request files with Erugo", exact: true })
    .click();
  const modal = page.locator("#erugo-reverse-share");
  await modal.locator("input[type=text]").fill("Fixture Recipient");
  await modal.locator("input[type=email]").fill("recipient@example.invalid");
  await modal.locator("textarea").fill("Fixture upload");
  await modal.locator("select").selectOption("5000");
  const sent = page.waitForResponse(
    (r) =>
      r.url() === base + "/api/erugo/reverse-share" &&
      r.request().method() === "POST",
  );
  await modal
    .getByRole("button", { name: "Request files with Erugo", exact: true })
    .click();
  const reply = await sent;
  assert.equal(reply.status(), 200);
  assert.equal((await reply.json()).inviteId, 42);
  await expect(modal).toHaveCount(0);
  assert.deepEqual((await api("requests")).data, []);
  const events = (await api("activity?kind=erugo_reverse_share")).data.items;
  assert.deepEqual(
    events.map((e) => e.kind),
    ["erugo_reverse_share"],
  );
  await page
    .getByRole("radio", { name: "File Browser folder", exact: true })
    .check();
  await expect(nativeLink).toBeVisible();
  console.log(
    "PASS Erugo-first invitation via local fixture, activity event and separate native inbox option",
  );
  await page.getByLabel("Title", { exact: true }).fill("Fixture inbox");
  await page.getByLabel("Destination folder", { exact: true }).fill("/inbox");
  await nativeLink.click();
  await expect(page.getByLabel("Request link", { exact: true })).toBeVisible();
  const link = await page
    .getByLabel("Request link", { exact: true })
    .inputValue();
  const request = (await api("requests")).data.find(
    (v) => v.title === "Fixture inbox",
  );
  console.log(
    "PASS scoped token UI, folder confinement, revocation and native request creation",
  );
  for (const section of [
    "transfers",
    "activity",
    "storage",
    "recycle",
    "security",
    "search",
    "requests",
    "integrations",
    "tokens",
  ]) {
    await tab(section);
    await page.setViewportSize({ width: 390, height: 844 });
    await page.waitForTimeout(100);
    assert.ok(
      await page.evaluate(
        () => document.documentElement.scrollWidth <= innerWidth + 1,
      ),
      "mobile overflow in " + section,
    );
    assert.ok(
      (await page.locator(".workspace-tabs").boundingBox()).height < 100,
      "tab navigation height in " + section,
    );
    assert.ok(
      (await page.locator(".workspace-heading").boundingBox()).y >= 64,
      "heading overlaps fixed bar",
    );
  }
  if (process.env.FILEBROWSER_PRODUCT_SCREENSHOT)
    await page.screenshot({ path: process.env.FILEBROWSER_PRODUCT_SCREENSHOT });
  console.log("PASS all nine Workspace views at mobile width");
  await page.evaluate(() => {
    localStorage.removeItem("jwt");
  });
  await page.context().clearCookies();
  await page.goto(link);
  await expect(
    page.getByRole("heading", { name: "Fixture inbox", exact: true }),
  ).toBeVisible();
  await expect(page.locator("#sidebar")).toHaveCount(0);
  await page
    .getByText("Choose files", { exact: true })
    .locator("input")
    .setInputFiles(local + "/guest.txt");
  await expect(row("guest.txt")).toContainText("ready", { timeout: 30000 });
  assert.equal((await api("raw/inbox/guest.txt")).data, "transfer guest.txt");
  let guestRelease, guestBlockedResolve;
  const guestBlocked = new Promise((r) => (guestBlockedResolve = r)),
    guestGate = new Promise((r) => (guestRelease = r));
  await page.route("**/api/requests/public/**", async (route) => {
    if (
      route.request().method() === "PATCH" &&
      Number(route.request().headers()["upload-offset"]) > 0
    ) {
      guestBlockedResolve();
      await guestGate;
      try {
        await route.continue();
      } catch {}
    } else await route.continue();
  });
  await page
    .getByText("Choose files", { exact: true })
    .locator("input")
    .setInputFiles(local + "/resume.bin");
  await Promise.race([
    guestBlocked,
    new Promise((_, r) =>
      setTimeout(() => r(Error("guest second chunk timeout")), 15000),
    ),
  ]);
  await row("resume.bin")
    .getByRole("button", { name: "Pause", exact: true })
    .click();
  guestRelease();
  await page.unroute("**/api/requests/public/**");
  await page.reload();
  await expect(
    row("resume.bin").getByLabel("Reselect resume.bin", { exact: true }),
  ).toBeVisible();
  await row("resume.bin")
    .getByLabel("Reselect resume.bin", { exact: true })
    .setInputFiles(local + "/resume.bin");
  await expect(row("resume.bin")).toContainText("ready", { timeout: 30000 });
  console.log(
    "PASS guest durable pause/reload/reselection and resumed publication",
  );
  assert.equal((await api("requests/" + request.id, "DELETE")).status, 200);
  await page.reload();
  await expect(page.getByRole("alert")).toContainText(/expired|revoked/);
  console.log("PASS anonymous upload-only inbox publication and revocation");
  assert.deepEqual(errors, []);
  console.log("PASS no uncaught browser errors");
} catch (e) {
  console.log("UI alerts:", await page.getByRole("alert").allTextContents());
  console.log("Current marks:", (await api("marks")).data);
  throw e;
} finally {
  await browser.close();
}
