// Real production SSR and proxy with synthetic local Go APIs. No external requests.
import assert from "node:assert/strict";
import { spawn, type ChildProcess } from "node:child_process";
import { once } from "node:events";
import { createServer } from "node:http";
import type { AddressInfo } from "node:net";
import { after, before, test } from "node:test";
import { fileURLToPath } from "node:url";
import * as cheerio from "cheerio";

let web: ChildProcess;
let origin: string;
let logs = "";
let failAccount = false;
let failCatalog = false;
let registrationEnabled = false;
const cookies: Array<{ path: string; cookie: string | undefined }> = [];
const adminApiPaths: string[] = [];
const goUserPaths: Array<{ path: string; cookie: string | undefined }> = [];
const forwarded: Array<{ host: string | string[] | undefined; ip: string | string[] | undefined }> = [];
const hotQueries: string[] = [];
const goApi = createServer((req,res)=>{
  const pathname = new URL(req.url!,"http://api.local").pathname;
  cookies.push({ path: pathname, cookie: req.headers.cookie });
  res.setHeader("Content-Type","application/json");
  if(pathname==="/api/site/meta") return res.end(JSON.stringify({changelogVersion:null}));
  if(pathname==="/api/auth/login") return res.end(JSON.stringify({owner:"fixture-admin"}));
  if(pathname==="/api/site/echo-client") return res.end(JSON.stringify({forwarded:req.headers["x-forwarded-for"],real:req.headers["x-real-ip"]}));
  if(pathname.startsWith("/api/admin/")){res.statusCode=401;return res.end(JSON.stringify({error:"unauthorized"}));}
  if(req.headers.cookie!=="myhot_session=alice"){res.statusCode=401;return res.end(JSON.stringify({error:"unauthorized"}));}
  if(pathname==="/api/site/reports/daily") return res.end(JSON.stringify({kind:"daily",items:[]}));
  if(pathname==="/api/site/stories/merged"){res.statusCode=308;return res.end(JSON.stringify({mergedInto:"survivor"}));}
  res.statusCode=404;res.end("{}");
});
const account = createServer((req,res)=>{
  const pathname=new URL(req.url!,"http://account.local").pathname;
  goUserPaths.push({path:pathname,cookie:req.headers.cookie});
  res.setHeader("Content-Type","application/json");
  if(pathname==="/api/auth/login"&&req.method==="GET") return res.end(JSON.stringify({owner:"go-admin-auth"}));
  if(pathname==="/api/site/meta") return res.end(JSON.stringify({changelogVersion:null}));
  if(pathname==="/api/site/changelog") return res.end(JSON.stringify({latestVersion:"fixture",releases:[]}));
  if(pathname==="/api/auth/registration-status") return res.end(JSON.stringify({enabled:registrationEnabled}));
  if(pathname==="/api/admin/runs") { adminApiPaths.push(pathname); return res.end(JSON.stringify({checkedAt:"2026-10-07T00:00:00Z",processes:[],jobs:[],timeline:[],queues:[],failedJobs:[],grouping:{waiting:0,needsAttention:0,items:[]},lagging:[],receipts:{counts:{},issues:[]},deliveries:[],errors:[],retrying:{count:0,next:null},ingest:[],modules:{}})); }
  if(pathname==="/api/admin/catalog") {
    adminApiPaths.push(pathname);
    if(!req.headers.cookie?.includes("aihot_admin=")) {
      res.statusCode=401;
      return res.end(JSON.stringify({error:"unauthorized"}));
    }
    if(failCatalog) {
      res.statusCode=503;
      return res.end("{}");
    }
    return res.end(JSON.stringify({subject:"Fixture",categories:[],topicGroups:[],topics:[]}));
  }
  if(pathname.startsWith("/api/admin/")){adminApiPaths.push(pathname);if(pathname==="/api/admin/me"&&!req.headers.cookie?.includes("aihot_admin=")){res.statusCode=401;return res.end(JSON.stringify({error:"unauthorized"}));}if(pathname==="/api/admin/me")return res.end(JSON.stringify({name:"Admin",csrf:"test-admin-csrf",dev:false}));if(pathname==="/api/admin/nav-counts")return res.end(JSON.stringify({feedback:1,sources:2,runs:3}));if(pathname==="/api/admin/sources")return res.end(JSON.stringify({page:1,rows:[],totals:{total:0,enabled:0,failing:0,degraded:0}}));if(pathname==="/api/admin/content")return res.end(JSON.stringify({rows:[]}));}
  if(pathname==="/api/auth/login"&&req.method==="POST"){forwarded.push({host:req.headers["x-forwarded-host"],ip:req.headers["x-forwarded-for"]});return res.end(JSON.stringify({owner:"go-users"}));}
  if(failAccount){res.statusCode=503;return res.end("{}");}
  const user = req.headers.cookie?.includes("myhot_session=alice")?"alice":req.headers.cookie?.includes("myhot_session=bob")?"bob":null;
  if(!user){res.statusCode=401;return res.end(JSON.stringify({error:"unauthorized"}));}
  if(pathname==="/api/me") return res.end(JSON.stringify({id:user==="alice"?1:2,email:`${user}@example.invalid`,csrfToken:"test-csrf"}));
  if(pathname==="/api/me/catalog") {
    if(failCatalog) {
      res.statusCode=503;
      return res.end("{}");
    }
    return res.end(JSON.stringify({subject:"Fixture",categories:[],topicGroups:[],topics:[]}));
  }
  if(pathname==="/api/site/reports/daily") return res.end(JSON.stringify({kind:"daily",items:[]}));
  if (pathname === "/api/me/model/health" || pathname === "/api/me/hot/recovery") {
    const health = {
      model: "test",
      provider: "model.example.invalid",
      version: 2,
      state: user === "alice" ? "failed" : "completed",
      used: 4,
      limit: 100,
      succeeded: 3,
      failed: 1,
      testSucceeded: 2,
      testFailed: 0,
      lastError: user === "alice" ? "模型服务返回 HTTP 502" : "",
    };
    return res.end(JSON.stringify(pathname.endsWith("/health") ? health : {
      health,
      items: [],
      singles: user === "alice" ? 2 : 0,
      batches: 0,
      hasMore: false,
    }));
  }
  if(pathname==="/api/me/model")return res.end(JSON.stringify({configured:true,baseUrl:"https://model.example.invalid/v1",model:"test",apiKeySet:true}));
  if(pathname==="/api/me/interests")return res.end(JSON.stringify({keywords:["AI"],entityIds:[],labelIds:[]}));
  if(pathname==="/api/me/sources")return res.end(JSON.stringify({sources:[
    {id:1,name:"Local source",enabled:true,filterMode:"label",tags:["Agent 智能体"]},
    {id:2,name:"Paused source",enabled:false,filterMode:"label",tags:["Hidden label"]},
  ]}));
  if(pathname==="/api/me/labels")return res.end(JSON.stringify({labels:[{
    id:"agent", name:"Agent 智能体", kind:"topic", status:"active", aliases:["Agent","智能体"], definition:"自主规划与执行任务。", count:2, userCount:1,
  }]}));
  if (pathname === "/api/me/daily/view") {
    const reports = [
      { id: "manual-321", date: "2026-10-05", title: "Latest edition", createdAt: "2026-10-05T00:00:00Z" },
      { id: "scheduled-2026-10-04", date: "2026-10-04", title: "Older edition", createdAt: "2026-10-04T00:00:00Z" },
    ];
    const { searchParams } = new URL(req.url!, "http://account.local");
    const id = searchParams.get("id");
    const date = searchParams.get("date");
    const issue = id ? reports.find((item) => item.id === id) : date ? reports.find((item) => item.date === date) : reports[0];
    if (!issue) {
      res.statusCode = 404;
      return res.end("{}");
    }
    return res.end(JSON.stringify({ reports, report: { ...issue, summary: `Body of ${issue.title}`, entries: [] } }));
  }
  if (pathname === "/api/me/recommended-articles") {
    const page = Number(new URL(req.url!, "http://account.local").searchParams.get("page") ?? 1);
    return res.end(JSON.stringify({
      items: page === 2 ? [{
        articleId: "fixture-recommendation-page-two",
        score: null,
        title: "Second page article",
        summary: "Second page excerpt",
        url: "https://papers.example.invalid/second",
        sourceId: "another-source",
        sourceName: "Second feed",
        sourceKind: "rss",
        isSubscribed: false,
        createdAt: "2026-10-04T00:00:00Z",
        matchedTags: [],
      }] : [{
        articleId: "fixture-recommendation",
        score: 89,
        title: "Fixture recommendation",
        summary: "Fixture summary",
        url: "https://papers.example.invalid/article",
        sourceId: "fixture-source",
        sourceName: "Research feed",
        sourceIconUrl: "/api/img-proxy?fixture=recommendation-logo",
        sourceKind: "rss",
        isSubscribed: false,
        createdAt: "2026-10-04T00:00:00Z",
        matchedTags: [],
      }, {
        articleId: "fixture-recommendation-raw",
        score: null,
        title: "Raw fixture recommendation",
        summary: "Fixture source excerpt",
        url: "https://papers.example.invalid/raw",
        sourceId: "fixture-source",
        sourceName: "Research feed",
        sourceKind: "rss",
        isSubscribed: false,
        createdAt: "2026-10-04T00:00:00Z",
        matchedTags: ["Agent"],
      }],
      page,
      hasMore: page === 1,
    }));
  }
  if(pathname==="/api/me/feed/funnel")return res.end(JSON.stringify({totalScanned:3,passedCount:2,filteredCount:1,filteredItems:[]}));
  if (pathname === "/api/me/articles/fixture-personal") {
    return res.end(JSON.stringify({
      articleId: "fixture-personal",
      title: `${user} personal article`,
      originalTitle: "Original article",
      summary: `${user} personal summary`,
      reason: "Personal model result",
      score: 92,
      source: "My arXiv",
      sourceId: "followed-source",
      isSubscribed: user === "alice",
      author: null,
      url: "https://example.invalid/article",
      publishedAt: null,
      createdAt: "2026-10-04T00:00:00Z",
      media: [],
    }));
  }
  if(pathname==="/api/me/hot")hotQueries.push(req.url!);
  if (["/api/me/feed", "/api/me/hot"].includes(pathname)) {
    const range = new URL(req.url!, "http://account.local").searchParams.get("range");
    return res.end(JSON.stringify({
      items: [{
        articleId: user,
        score: 90,
        title: `${user} private title`,
        summary: `${user} private summary`,
        source: "Local",
        sourceIconUrl: range === "today" ? "/api/img-proxy?fixture=hot-logo" : undefined,
        url: "https://example.invalid/article",
        createdAt: "2026-10-04T00:00:00Z",
      }],
    }));
  }
  res.statusCode=404;res.end("{}");
});
before(async()=>{
  goApi.listen(0,"127.0.0.1");account.listen(0,"127.0.0.1");await Promise.all([once(goApi,"listening"),once(account,"listening")]);
  web=spawn(process.execPath,[fileURLToPath(new URL("../server.ts",import.meta.url))],{env:{...process.env,WEB_PORT:"0",TRUST_PROXY:"false",GO_API_BASE_URL:`http://127.0.0.1:${(account.address() as AddressInfo).port}`},stdio:["ignore","pipe","pipe"]});
  await new Promise<void>((resolve,reject)=>{const timeout=setTimeout(()=>reject(new Error(`web did not start: ${logs}`)),15000);web.on("exit",()=>{clearTimeout(timeout);reject(new Error(logs));});web.stderr!.on("data",chunk=>logs+=String(chunk));web.stdout!.on("data",chunk=>{logs+=String(chunk);const match=logs.match(/"msg":"web started","port":(\d+)/);if(match){origin=`http://127.0.0.1:${match[1]}`;clearTimeout(timeout);resolve();}});});
});
after(async()=>{if(web&&web.exitCode===null){web.kill("SIGTERM");await once(web,"exit");}goApi.closeAllConnections();account.closeAllConnections();await Promise.all([new Promise<void>(resolve=>goApi.close(()=>resolve())),new Promise<void>(resolve=>account.close(()=>resolve()))]);});
const alice={cookie:"myhot_session=alice"};
function privateResponse(response:Response){assert.equal(response.headers.get("Cache-Control"),"private, no-store");assert.equal(response.headers.get("X-Accel-Expires"),"0");}

test("anonymous landing and auth pages expose no private results and stay uncached",async()=>{
  for(const path of ["/","/_.data?_routes=root","/login","/register","/about","/terms","/privacy"]){const response=await fetch(origin+path);assert.equal(response.status,200,`${path}: ${logs}`);privateResponse(response);const body=await response.text();assert.doesNotMatch(body,/alice@example|bob@example|private summary/);}
});
test("open registration does not require policy checkboxes or version acceptance",async()=>{
  registrationEnabled=true;
  try {
    const response=await fetch(origin+"/register");
    assert.equal(response.status,200,logs);
    const body=await response.text();
    assert.match(body,/注册并登录/);
    assert.match(body,/name="code"/);
    assert.match(body,/获取验证码/);
    assert.match(body,/60秒内有效/);
    assert.doesNotMatch(body,/我已阅读并同意|确认版本：使用规则|name="terms"|name="privacy"/);
  } finally { registrationEnabled=false; }
});
test("personal and API-backed pages require a verified user session before rendering",async()=>{
  for(const path of ["/hot","/daily","/model","/interests","/history","/all","/items/example","/agent","/weekly","/monthly","/hot.data?_routes=root"]){const response=await fetch(origin+path,{redirect:"manual"});assert.equal(response.status,302,path);assert.match(response.headers.get("Location")!,/^\/login\?return=/);assert.equal(response.headers.get("Cache-Control"),"private, no-store");}
});
test("two user workspaces and their single-fetch identity are private and never mixed",async()=>{
  for(const user of ["alice","bob"]){for(const path of ["/","/hot.data?_routes=root","/hot"]){const response=await fetch(origin+path,{headers:{cookie:`myhot_session=${user}`}});assert.equal(response.status,200,logs);privateResponse(response);const body=await response.text();assert.match(body,new RegExp(user));assert.doesNotMatch(body,new RegExp(user==="alice"?"bob@example|bob private":"alice@example|alice private"));}}
  const loggedOut=await fetch(origin+"/");assert.doesNotMatch(await loggedOut.text(),/alice private|bob private/);
});

/** Check personal detail labels for followed and historical sources without presenting them as recommendations. */
test("personal article details distinguish followed sources from archived personal results", async () => {
  const bob = { Cookie: "myhot_session=bob" };
  for (const [headers, expected, excluded] of [
    [alice, "你已关注信源「My arXiv」", "历史个人热点"],
    [bob, "历史个人热点，当前未关注此来源", "你已关注信源"],
  ] as const) {
    const response = await fetch(origin + "/my/articles/fixture-personal", { headers });
    assert.equal(response.status, 200, logs);
    privateResponse(response);
    const $ = cheerio.load(await response.text());
    assert.ok($("main").text().includes(expected));
    assert.ok(!$("main").text().includes(excluded));
    assert.ok(!$("main").text().includes("来自推荐信源"));
    assert.equal($("button").filter((_, element) => $(element).text().includes("关注此信源")).length, headers === bob ? 1 : 0);
  }
});

test("model incidents are private, and test connections do not inflate business success rates", async () => {
  const hot = await fetch(origin + "/hot", { headers: alice });
  privateResponse(hot);
  const text = cheerio.load(await hot.text())("main").text();
  assert.match(text, /2 篇文章/);
  assert.match(text, /查看详情与重试/);
  const other = await fetch(origin + "/hot", { headers: { Cookie: "myhot_session=bob" } });
  assert.doesNotMatch(cheerio.load(await other.text())("main").text(), /查看详情与重试/);
  const model = await fetch(origin + "/model", { headers: alice });
  privateResponse(model);
  const stats = cheerio.load(await model.text())("main").text();
  assert.match(stats, /75%/);
  assert.match(stats, /HTTP 502/);
});

test("unified hotspots carry today's funnel, date controls, and the requested desktop and mobile navigation", async () => {
  const home = await fetch(origin + "/", { headers: alice, redirect: "manual" });
  assert.equal(home.status, 302);
  assert.equal(home.headers.get("Location"), "/hot");
  const response = await fetch(origin + "/hot?range=date&date=2000-01-02&page=2", { headers: alice });
  assert.equal(response.status, 200, logs);
  privateResponse(response);
  const $ = cheerio.load(await response.text());
  assert.equal($("h1").text(), "个人热点榜单");
  assert.match($("main").text(), /今日信息流与过滤动态/);
  const funnelBtn = $('main button[aria-haspopup="dialog"]').filter((_, element) => $(element).text().includes("查看 1 篇待加工/已拦截清单"));
  assert.equal(funnelBtn.length, 1);
  assert.equal(funnelBtn.text().includes("▼"), false);
  assert.equal($("#filtered-articles").length, 0);
  assert.match($("main").text(), /2000-01-02 · 北京时间全天/);
  const sidebar = $('nav[aria-label="主导航"]');
  assert.deepEqual(sidebar.find("a").slice(0, 6).map((_, element) => $(element).text().trim()).get(), ["个人热点榜单", "为你推荐", "我的日报", "信源", "标签", "模型配置"]);
  assert.deepEqual($('nav[aria-label="底部导航"] a').map((_, element) => $(element).text().trim()).get(), ["个人热点榜单", "为你推荐", "我的日报", "设置"]);
  assert.deepEqual($('nav[aria-label="快捷导航抽屉"] a').map((_, element) => $(element).text().trim()).get(), ["信源", "标签", "经济行情", "模型配置", "历史归档", "关于 MyHOT"]);
  assert.equal(sidebar.find("button").length, 0);
  assert.equal($('aside[aria-label="问候与天气"]').length, 0);
  assert.equal($('nav[aria-label="内容模式切换"]').length, 0);
  assert.equal($('article [title="https://example.invalid/article"] [aria-hidden="true"]').text(), "E");
  assert.deepEqual($('nav[aria-label="热点时间范围"]').children().map((_, element) => $(element).text().trim()).get(), ["今日", "48小时", "其他日期"]);
  assert.equal($('input[type="date"]').attr("value"), "2000-01-02");
  assert.ok(hotQueries.includes("/api/me/hot?range=date&page=2&date=2000-01-02"));
  assert.equal($("aside").text().includes("我的热点"), false);
  for (const range of ["today", "48h"]) {
    const selected = await fetch(origin + `/hot?range=${range}`, { headers: alice });
    assert.equal(selected.status, 200);
    const hotPage = cheerio.load(await selected.text());
    if (range === "today") {
      assert.equal(hotPage('article [title="https://example.invalid/article"] img').attr("src"), "/api/img-proxy?fixture=hot-logo");
    }
    assert.equal(hotQueries.at(-1), `/api/me/hot?range=${range}&page=1`);
  }
  const recommended = await fetch(origin + "/recommendations", { headers: alice });
  assert.equal(recommended.status, 200, logs);
  const recommendationPage = cheerio.load(await recommended.text());
  assert.equal(recommendationPage('nav[aria-label="内容模式切换"]').length, 0);
  assert.equal(recommendationPage('nav[aria-label="底部导航"] [aria-current="page"]').attr("href"), "/recommendations");
  assert.equal(recommendationPage('article [title="Research feed"] img').attr("src"), "/api/img-proxy?fixture=recommendation-logo");
  assert.equal(recommendationPage("article h2 a").first().attr("href"), "/items/fixture-recommendation");
  assert.equal(recommendationPage("article h2 a").last().attr("href"), "https://papers.example.invalid/raw");
  assert.match(recommendationPage("article").last().text(), /原文摘要.*Agent/s);
  const nextPage = recommendationPage('nav[aria-label="推荐分页"] a').attr("href");
  assert.equal(nextPage, "/recommendations?page=2");
  const next = await fetch(origin + nextPage, { headers: alice });
  assert.equal(next.status, 200);
  const secondPage = cheerio.load(await next.text());
  assert.match(secondPage("article").text(), /Second page article/);
  assert.deepEqual(secondPage('nav[aria-label="推荐分页"] a').map((_, element) => secondPage(element).attr("href")).get(), ["/recommendations"]);

  for (const [suffix, expected, excluded] of [
    ["", "Latest edition", "Older edition"],
    ["?id=scheduled-2026-10-04", "Older edition", "Latest edition"],
    ["?date=2026-10-04", "Older edition", "Latest edition"],
  ]) {
    const daily = await fetch(origin + "/daily" + suffix, { headers: alice });
    assert.equal(daily.status, 200);
    const html = await daily.text();
    assert.ok(html.includes(`Body of ${expected}`));
    assert.ok(!html.includes(`Body of ${excluded}`));
    const dailyPage = cheerio.load(html);
    assert.equal(dailyPage('aside nav[aria-label="今日看点"]').length, 1);
    assert.equal(dailyPage('nav[aria-label="往期日报"]').length, 0);
    assert.equal(dailyPage('button[aria-haspopup="dialog"]').length, 1);
  }

  const account = await fetch(origin + "/more", { headers: alice });
  assert.equal(account.status, 200, logs);
  const accountPage = cheerio.load(await account.text());
  assert.equal(accountPage("h1").text().trim(), "设置");
  assert.ok(accountPage('nav[aria-label="主导航"]').text().includes("设置"));
  assert.equal(accountPage('nav[aria-label="主导航"]').text().includes("我的账号"), false);
  const langSwitch = accountPage('main [role="radiogroup"][aria-label="语言切换"]');
  assert.equal(langSwitch.length, 1);
  assert.equal(langSwitch.closest(".lg\\:hidden").length, 0);
  const themeSwitch = accountPage('main [role="radiogroup"][aria-label="外观"]');
  assert.equal(themeSwitch.length, 1);
  assert.equal(themeSwitch.closest(".lg\\:hidden").length, 1);
  const locationBtn = accountPage("main button").filter((_, element) => accountPage(element).text().includes("修改城市"));
  assert.equal(locationBtn.length, 1);
  assert.equal(locationBtn.closest(".lg\\:hidden").length, 0);
  const deleteRow = accountPage("main button").filter((_, element) => accountPage(element).text().includes("删除账号"));
  assert.equal(deleteRow.length, 1);
  assert.equal(deleteRow.closest(".card").find('a[href="/terms"]').length, 1);
  assert.equal(deleteRow.closest(".card").find('a[href="/privacy"]').length, 1);
  assert.equal(accountPage("#confirmPassword").length, 0);
  const logout = accountPage("main button").filter((_, element) => accountPage(element).text().trim() === "退出登录");
  assert.equal(logout.length, 1);
  assert.equal(logout.closest(".lg\\:hidden").length, 0);
  assert.equal(accountPage('main a[href="/interests"] span').first().text(), "标签");
  assert.equal(accountPage('main a[href="/sources"] span').first().text(), "信源");
});
test("the verified workspace renders stable label choices with scoped recommendation counts", async () => {
  const response = await fetch(origin + "/interests", { headers: alice });
  assert.equal(response.status, 200, logs);
  privateResponse(response);
  const $ = cheerio.load(await response.text());
  assert.equal($("fieldset input[type=checkbox]").length, 1);
  assert.match($("fieldset").text(), /技术主题.*Agent 智能体.*2 篇/s);
  assert.match($("fieldset").text(), /1 位用户关注/);
  assert.equal($('[aria-label="信源自动关注"]').length, 0);
  assert.match($("fieldset button").text(), /\+ 关注/);
  assert.ok(goUserPaths.some(row => row.path === "/api/me/labels" && row.cookie === alice.cookie));
});
test("report archive SSR forwards the user's own Cookie to Go and remains private",async()=>{
  const response=await fetch(origin+"/daily/archive",{headers:alice});assert.equal(response.status,200,logs);privateResponse(response);await response.text();assert.ok(goUserPaths.some(row=>row.path==="/api/site/reports/daily"&&row.cookie===alice.cookie));assert.ok(!cookies.some(row=>row.path==="/api/site/reports/daily"));
  const missing=await fetch(origin+"/items/missing",{headers:alice});assert.equal(missing.status,404);privateResponse(missing);await missing.text();
});
test("account outage returns 503 instead of redirecting a valid session to login",async()=>{
  failAccount=true;try{const response=await fetch(origin+"/hot",{headers:alice,redirect:"manual"});assert.equal(response.status,503);assert.equal(response.headers.get("Location"),null);assert.equal(response.headers.get("Cache-Control"),"private, no-store");await response.text();}finally{failAccount=false;}
});
test("catalog outages show a retryable error for users and administrators",async()=>{
  failCatalog=true;
  try {
    for(const [path,cookie] of [["/hot","myhot_session=alice"],["/admin/sources","aihot_admin=admin-session"]] as const) {
      const response=await fetch(origin+path,{headers:{cookie},redirect:"manual"});
      assert.equal(response.status,503,path);
      assert.match(await response.text(),/重新加载/);
    }
  } finally {
    failCatalog=false;
  }
});
test("user and admin login entrypoints go to Go, forwarded headers cannot be spoofed",async()=>{
  const response=await fetch(origin+"/api/auth/login",{method:"POST",headers:{"Content-Type":"application/json","X-Forwarded-Host":"evil.invalid","X-Forwarded-For":"6.6.6.6"},body:"{}"});assert.deepEqual(await response.json(),{owner:"go-users"});assert.deepEqual(forwarded.at(-1),{host:new URL(origin).host,ip:"127.0.0.1"});
  const admin=await fetch(origin+"/api/auth/login");assert.deepEqual(await admin.json(),{owner:"go-admin-auth"});
});
test("single-fetch errors and admin redirects remain private plain text",async()=>{
  for(const [path,status] of [["/items/missing.data",404],["/admin/sources.data?_routes=admin-layout",202]] as const){const response=await fetch(origin+path,{headers:alice});assert.equal(response.status,status,path);privateResponse(response);assert.equal(response.headers.get("Content-Type"),"text/plain; charset=utf-8");await response.text();}
});
test("admin SSR identity and navigation counts go directly to the Go API",async()=>{
  const response=await fetch(origin+"/admin/sources.data?_routes=admin-layout",{headers:{cookie:"aihot_admin=admin-session"}});
  assert.equal(response.status,200);
  assert.ok(adminApiPaths.includes("/api/admin/me"));
  assert.ok(adminApiPaths.includes("/api/admin/nav-counts"));
  assert.ok(adminApiPaths.includes("/api/admin/catalog"));
  assert.ok(!cookies.some(row=>row.path==="/api/admin/nav-counts"));
  privateResponse(response);
  await response.text();

  const sources=await fetch(origin+"/admin/sources",{headers:{cookie:"aihot_admin=admin-session"}});
  assert.equal(sources.status,200,logs);
  assert.ok(adminApiPaths.includes("/api/admin/sources"), `Go paths: ${adminApiPaths.join(",")}; unexpected paths: ${cookies.map(row=>row.path).join(",")}`);
  assert.ok(!cookies.some(row=>row.path==="/api/admin/sources"));
  privateResponse(sources);
  await sources.text();

  const content=await fetch(origin+"/admin/content?q=fixture",{headers:{cookie:"aihot_admin=admin-session"}});
  assert.equal(content.status,200,logs);
  assert.ok(adminApiPaths.includes("/api/admin/content"));
  assert.ok(!cookies.some(row=>row.path==="/api/admin/content"));
  privateResponse(content);
  await content.text();

  const runs=await fetch(origin+"/admin/runs",{headers:{cookie:"aihot_admin=admin-session"}});
  assert.equal(runs.status,200,logs);
  assert.ok(adminApiPaths.includes("/api/admin/runs"));
  assert.ok(!cookies.some(row=>row.path==="/api/admin/runs"));
  privateResponse(runs);
  await runs.text();
});
