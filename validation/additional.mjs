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
  await page.goto(base+"/settings/users");
  await expect(page.getByRole("columnheader",{name:"Quota"})).toBeVisible();
  const user=(await api("users")).data.find(v=>v.username===username);
  await page.goto(base+"/settings/users/"+user.id);
  await page.locator("#quotaBytes").fill("134217728");
  await page.locator("form.card input[type=submit]").click();
  await page.locator("#focus-prompt").fill(password);
  const updated=page.waitForResponse(r=>r.request().method()==="PUT" && r.url().endsWith("/api/users/"+user.id));
  await page.locator(".card.floating button[type=submit]").click();
  assert.equal((await updated).status(),200);
  await tab("storage");
  await expect(page.locator("meter")).toHaveAttribute("max","134217728");
  if(process.env.WRK) await page.screenshot({path:process.env.WRK+"/storage.png"});
  const storage=(await api("storage")).data.items[0];
  assert.equal(storage.quotaBytes,134217728);
  assert.equal(storage.remainingBytes+storage.usedBytes+storage.reservedBytes,134217728);
  const toobig = await fetch(base+"/api/tus/oversize.dat?override=false", {method:"POST",headers:{"X-Auth":jwt,"Tus-Resumable":"1.0.0","Upload-Length":"140000000"}});
  assert.equal(toobig.status,507);
  console.log("PASS quota edited through UI and persisted, remaining usage balances, excessive admission denied");
  await tab("search");
  await page.getByRole("button", {name:/^(Build|Rebuild) index$/}).click();
  const results=page.locator(".panel").first().locator("article.item");
  await expect(results.first()).toBeVisible({timeout:30000});
  await page.getByLabel("Within folder").fill("/folder");
  await page.getByLabel("Name contains").fill("one");
  await page.getByLabel("Type",{exact:true}).selectOption("text");
  await page.getByLabel("Modified after").fill("2020-01-01");
  await page.getByLabel("Modified before").fill("2040-01-01");
  await page.getByLabel("Minimum bytes").fill("10");
  await page.getByLabel("Maximum bytes").fill("12");
  await expect(results).toHaveCount(0);
  await page.getByLabel("Maximum bytes").fill("15");
  await expect(results).toHaveCount(1);
  await expect(results.first()).toContainText("/folder/one.txt");
  await page.getByLabel("Modified before").fill("2021-01-01");
  await expect(results).toHaveCount(0);
  await page.getByLabel("Modified before").fill("2040-01-01");
  await expect(results).toHaveCount(1);
  await results.first().locator("a").click();
  await page.waitForURL("**/files/folder/one.txt");
  await until(async()=> (await api("marks?kind=recent")).data.some(v=>v.path==="/folder/one.txt"),"recent");
  await tab("search");
  await page.getByLabel("Show",{exact:true}).selectOption("recent");
  await expect(page.locator(".panel").last()).toContainText("/folder/one.txt");
  console.log("PASS live folder, name, type, size and date filters together and recently opened file persistence");
  await tab("transfers");
  const list=Array.from({length:8},(_,i)=>({name:"part"+i+".txt",mimeType:"text/plain",buffer:Buffer.from("part"+i)}));
  let release; const gate=new Promise(r=>release=r);
  let count=0;
  await page.route("**/api/uploads/**",async route=>{
    if(route.request().method()==="PATCH"){count++;await gate;}
    try {await route.continue()}catch{}
  });
  await page.getByLabel("Choose files",{exact:true}).setInputFiles(list);
  await until(async()=>count>=2,"concurrent starts");
  await page.getByRole("button",{name:"Pause active"}).click();
  await expect(page.locator('article[data-status="paused"]')).toHaveCount(8,{timeout:10000});
  release();
  await page.unroute("**/api/uploads/**");
  await page.getByRole("button",{name:"Resume available"}).click();
  await expect(page.locator('article[data-status="ready"]')).toHaveCount(8,{timeout:30000});
  for(let i=0;i<8;i++)assert.equal((await api("raw/part"+i+".txt")).data,"part"+i);
  console.log("PASS batch pause held 8 files including queued items, resume and all 8 contents");
  if(process.env.WRK) await page.screenshot({path:process.env.WRK+"/transfers.png"});
  await page.goto(base+"/files/book.epub");
  await expect(page.frameLocator("iframe").getByRole("heading",{name:"Chapter One"})).toBeVisible({timeout:10000});
  await page.waitForTimeout(700);
  assert.deepEqual(errors,[]);
  console.log("PASS bundled EPUB preview rendered chapter one with no page errors");
} catch (e) {
  console.log("UI alerts:", await page.getByRole("alert").allTextContents());
  console.log("Current marks:", (await api("marks")).data);
  throw e;
} finally {
  await browser.close();
}
