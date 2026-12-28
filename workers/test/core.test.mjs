import test from "node:test";
import assert from "node:assert/strict";
import {dispatchRender, serve, hash, roundOf, readBytes} from "../src/core.mjs";
import {dispatchSync} from "../src/sync.mjs";
import retired from "../src/retired.mjs";
import {readFileSync} from "node:fs";

const now = Date.parse("2026-09-01T00:02:00.000Z");
const iso = n => new Date(n).toISOString();
const bytes = o => new TextEncoder().encode(JSON.stringify(o));

test("Render dispatch sends a fixed task reference and opens no Workers socket", async () => {
  const task = {path:"pool/render-task.json", sha256:"d".repeat(64), bytes:120};
  const plan = bytes({render_task:task});
  const index = bytes({kind:"vpngate-pool", data_commit:"a".repeat(40), source_fetched_at:iso(now),
    files:{"pool/probe-plan.json":{sha256:await hash(plan), bytes:plan.length}}});
  const env = {REPOSITORY:"demo/pool", RENDER_PROBE_URL:"https://render.example",
    RENDER_TRIGGER_TOKEN:"t".repeat(32)};
  const result = await dispatchRender({scheduledTime:now}, env, {
    now:() => now, read:async url => new URL(url).pathname.endsWith("latest.json") ? index : plan,
    fetcher:async (url, options) => {
      assert.equal(url.href, "https://render.example/v1/run");
      assert.deepEqual(JSON.parse(options.body), {commit:"a".repeat(40), slot:Math.floor(now/1800000), task});
      return new Response(null, {status:202});
    },
  });
  assert.equal(result.status, "render_accepted");
});

test("Render results require a separate credential and duplicate fragments are immutable", async () => {
  const store = new Map();
  const env = {PROBE_READ_TOKEN:"r".repeat(32), RENDER_WRITE_TOKEN:"w".repeat(32),
    RESULTS:{get:async key => store.get(key) ?? null, put:async (key, value) => store.set(key, value)}};
  const batch = {schema_version:3, batch_id:"12345678-1234-4123-8123-1234567890ab",
    finished_at:iso(now), round:roundOf(now), results:[{}]};
  const upload = (token, report) => {
    const body = JSON.stringify(report);
    return serve(new Request("https://worker.example/v1/render/results", {method:"POST", body,
      headers:{Authorization:`Bearer ${token}`, "Content-Length":String(body.length)}}), env, () => now);
  };
  assert.equal((await upload(env.PROBE_READ_TOKEN, batch)).status, 401);
  assert.equal((await upload(env.RENDER_WRITE_TOKEN, batch)).status, 201);
  assert.equal((await upload(env.RENDER_WRITE_TOKEN, batch)).status, 200);
  assert.equal((await upload(env.RENDER_WRITE_TOKEN, {...batch, results:[{different:true}]})).status, 409);
  assert.equal(store.size, 1);
});

test("fetch explicitly uses manual redirects and bounded response reads",async()=>{
  const result=await readBytes("https://example.test/data",2,{fetcher:async(url,options)=>{
    assert.equal(options.redirect,"manual");return new Response("{}");}});
  assert.equal(result.length,2);
  await assert.rejects(readBytes("https://example.test/data",2,{fetcher:async()=>new Response("123")}),/limit/);
  await assert.rejects(readBytes("https://example.test/data",2,{fetcher:async()=>new Response(null,{status:302})}),/HTTP 302/);
});

test("expired Render task pointers never wake the service", async () => {
  const plan = bytes({slot: Math.floor(now / 1800000) - 1});
  const index = bytes({kind: "vpngate-pool", data_commit: "a".repeat(40), source_fetched_at: iso(now),
    files: {"pool/probe-plan.json": {sha256: await hash(plan), bytes: plan.length}}});
  const env = {REPOSITORY: "demo/pool", RENDER_PROBE_URL: "https://render.example",
    RENDER_TRIGGER_TOKEN: "t".repeat(32)};
  const result = await dispatchRender({scheduledTime: now}, env, {
    now: () => now, read: async url => new URL(url).pathname.endsWith("latest.json") ? index : plan,
    fetcher: async () => assert.fail("Expired tasks must not be submitted"),
  });
  assert.equal(result.status, "no_task_for_slot");
});

test("two wakes per slot rescue a missing dispatch; only an authenticated final upload suppresses a repeat", async () => {
  const config = JSON.parse(readFileSync(new URL("../wrangler.render.jsonc", import.meta.url)));
  assert.deepEqual(config.triggers.crons, ["5,14,35,44 * * * *"]);
  const store = new Map();
  const slot = Math.floor(now / 1800000);
  const key = "f".repeat(64);
  const task = {path: "pool/render-task.json", sha256: key, bytes: 120};
  const plan = bytes({slot, render_task: task});
  const index = bytes({kind: "vpngate-pool", data_commit: "a".repeat(40), source_fetched_at: iso(now),
    files: {"pool/probe-plan.json": {sha256: await hash(plan), bytes: plan.length}}});
  const env = {REPOSITORY: "demo/pool", RENDER_PROBE_URL: "https://render.example",
    RENDER_TRIGGER_TOKEN: "t".repeat(32), RENDER_WRITE_TOKEN: "w".repeat(32),
    RESULTS: {get: async k => store.get(k) ?? null, put: async (k, v) => store.set(k, v)}};
  const wake = (minute, fetcher, clock) => {
    const tick = slot * 1800000 + minute * 60000;
    return dispatchRender({scheduledTime: tick}, env, {now: () => clock ?? tick,
      read: async url => url.includes("latest.json?tick=" + tick) ? index : plan, fetcher});
  };
  await assert.rejects(wake(5, async () => new Response(null, {status: 503})), /unavailable/);
  const accepted = async () => new Response(null, {status: 202});
  assert.equal((await wake(14, accepted)).status, "render_accepted");
  const body = JSON.stringify({schema_version: 3, batch_id: "12345678-1234-4123-8123-1234567890ab",
    finished_at: iso(now), round: roundOf(now), results: [{}]});
  const upload = (token, complete) => serve(new Request("https://worker.example/v1/render/results", {
    method: "POST", body, headers: {Authorization: "Bearer " + token, "Content-Length": String(body.length),
      "X-Render-Complete": complete}
  }), env, () => now);
  const marker = slot + "/" + key;
  assert.equal((await upload(env.RENDER_TRIGGER_TOKEN, marker)).status, 401);
  assert.equal((await upload(env.RENDER_WRITE_TOKEN, (slot - 1) + "/" + key)).status, 201);
  assert.equal(store.size, 1);
  assert.equal((await wake(14, accepted)).status, "render_accepted");
  assert.equal((await upload(env.RENDER_WRITE_TOKEN, marker)).status, 200);
  assert.equal(store.get("complete/" + marker), "1");
  assert.equal((await wake(14, () => assert.fail("completed slot was replayed"))).status, "render_complete");
  store.clear();
  assert.equal((await wake(14, () => assert.fail("old slot"), slot * 1800000 - 1)).status, "expired_slot");
  env.RESULTS.get = async () => { throw new Error("temporary KV outage"); };
  assert.equal((await wake(14, accepted)).status, "render_accepted");
});

test("mirror scheduler only dispatches the GitHub workflow and retired worker serves 410", async () => {
  const result = await dispatchSync({REPOSITORY: "demo/pool", GH_ACTIONS_TOKEN: "test-secret"}, async (url, options) => {
    assert.equal(url, "https://api.github.com/repos/demo/pool/actions/workflows/sync.yml/dispatches");
    assert.equal(options.method, "POST");
    assert.equal(options.redirect, "manual");
    assert.deepEqual(JSON.parse(options.body), {ref: "main"});
    return new Response(null, {status: 204});
  });
  assert.equal(result.status, "sync_dispatched");
  assert.equal(retired.fetch().status, 410);
});
