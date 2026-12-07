// Dispatch immutable Render jobs and exchange result fragments through KV.
const HEX = /^[0-9a-f]{64}$/;
const SHA = /^[0-9a-f]{40}$/;
const NODE = /^v1:[0-9a-f]{64}$/;
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
export const assert = (ok, message) => { if (!ok) throw new Error(message); };
export const roundOf = ms => Math.floor(ms / 21600000);
export const stamp = value => {
  assert(typeof value === "string" && /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z$/.test(value), "Invalid time");
  const n = Date.parse(value);
  assert(Number.isFinite(n) && new Date(n).toISOString() === value, "Invalid date");
  return n;
};
export async function hash(bytes) {
  return [...new Uint8Array(await crypto.subtle.digest("SHA-256", bytes))].map(b => b.toString(16).padStart(2, "0")).join("");
}

export async function readBytes(url, limit, {fetcher = fetch, timeout = 10000} = {}) {
  const response = await fetcher(url, {redirect: "manual", signal: AbortSignal.timeout(timeout),
    headers: {"Accept": "application/json"}});
  if (response.status !== 200) {
    await response.body?.cancel();
    throw new Error(`Input HTTP ${response.status}`);
  }
  assert(response.body, "Missing input body");
  const reader = response.body.getReader(), chunks = [];
  let count = 0;
  try {
    for (;;) {
      const {done, value} = await reader.read();
      if (done) break;
      count += value.byteLength;
      assert(count <= limit, "Input exceeds limit");
      chunks.push(value);
    }
  } catch (error) { await reader.cancel().catch(() => {}); throw error; }
  finally { reader.releaseLock(); }
  const output = new Uint8Array(count);
  let offset = 0;
  for (const value of chunks) { output.set(value, offset); offset += value.length; }
  return output;
}

const parse = bytes => JSON.parse(new TextDecoder("utf-8", {fatal: true}).decode(bytes));
export async function checkedFile(repo, commit, path, meta, read = readBytes, max = 65536) {
  assert(meta && HEX.test(meta.sha256) && Number.isSafeInteger(meta.bytes) && meta.bytes > 0 && meta.bytes <= max, "Invalid file descriptor");
  const bytes = await read(`https://raw.githubusercontent.com/${repo}/${commit}/${path}`, meta.bytes);
  assert(bytes.byteLength === meta.bytes && await hash(bytes) === meta.sha256, "Input hash mismatch");
  return parse(bytes);
}

async function authorized(request, secret) {
  if (typeof secret !== "string" || secret.length < 32) return false;
  const expected = new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(`Bearer ${secret}`)));
  const supplied = new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(request.headers.get("Authorization") ?? "")));
  let difference = 0;
  for (let i = 0; i < expected.length; i++) difference |= expected[i] ^ supplied[i];
  return difference === 0;
}

export async function dispatchRender(controller, env, {read = readBytes, fetcher = fetch, now = Date.now} = {}) {
  const millis = controller.scheduledTime;
  const repo = env.REPOSITORY, origin = new URL(env.RENDER_PROBE_URL);
  assert(/^[\w.-]+\/[\w.-]+$/.test(repo) && origin.protocol === "https:" &&
    origin.href === `${origin.origin}/` && typeof env.RENDER_TRIGGER_TOKEN === "string" &&
    env.RENDER_TRIGGER_TOKEN.length >= 32, "Invalid Render dispatch configuration");
  assert(Math.abs(now() - millis) < 900000, "Stale Render schedule");
  const index = parse(await read(`https://raw.githubusercontent.com/${repo}/main/pool/latest.json`, 65536));
  assert(index.kind === "vpngate-pool" && SHA.test(index.data_commit), "Invalid pool index");
  if (now() - stamp(index.source_fetched_at) > 3600000) return {status: "stale_pool"};
  const path = "pool/probe-plan.json";
  const plan = await checkedFile(repo, index.data_commit, path, index.files[path], read);
  const slot = Math.floor(millis / 1800000);
  if (plan.slot !== undefined && plan.slot !== slot) return {status: "no_task_for_slot", slot};
  const task = plan.render_task;
  if (!task) return {status: "no_render_task"};
  assert(task.path === "pool/render-task.json" && HEX.test(task.sha256) &&
    Number.isSafeInteger(task.bytes) && task.bytes > 0 && task.bytes <= 262144, "Invalid Render task descriptor");
  const body = JSON.stringify({commit: index.data_commit, slot, task});
  for (let attempt = 0; attempt < 2; attempt++) {
    try {
      const response = await fetcher(new URL("/v1/run", origin), {method: "POST", body, redirect: "manual",
        headers: {"Authorization": `Bearer ${env.RENDER_TRIGGER_TOKEN}`, "Content-Type": "application/json"},
        signal: AbortSignal.timeout(120000)});
      await response.body?.cancel();
      if (response.status === 202) return {status: "render_accepted", slot};
      if (response.status < 500) return {status: "render_declined", http_status: response.status};
    } catch {
      // A cold start or a lost response can be retried with the same slot.
    }
  }
  throw new Error("Render dispatch unavailable");
}

export async function serve(request, env, now = Date.now) {
  const response = (value, status = 200) => Response.json(value, {status, headers: {"Cache-Control": "no-store"}});
  const url = new URL(request.url);
  if (url.pathname === "/v1/render/results" && request.method === "POST") {
    if (!await authorized(request, env.RENDER_WRITE_TOKEN)) return response({error: "unauthorized"}, 401);
    // Render sets Content-Length. Bound the streaming body in case the header is incorrect.
    const limit = 32768;
    if (!(Number(request.headers.get("Content-Length")) > 0) ||
        Number(request.headers.get("Content-Length")) > limit) return response({error: "invalid_length"}, 413);
    let value, body;
    try {
      const reader = request.body.getReader(), bytes = new Uint8Array(limit);
      let offset = 0;
      for (;;) {
        const {done, value: chunk} = await reader.read();
        if (done) break;
        if (offset + chunk.length > limit) {
          await reader.cancel();
          return response({error: "invalid_length"}, 413);
        }
        bytes.set(chunk, offset);
        offset += chunk.length;
      }
      body = new TextDecoder("utf-8", {fatal: true}).decode(bytes.subarray(0, offset));
      value = JSON.parse(body);
      if (value.schema_version !== 3 || typeof value.batch_id !== "string" || !UUID.test(value.batch_id) ||
          value.round !== roundOf(stamp(value.finished_at)) ||
          ![roundOf(now()), roundOf(now()) - 1, roundOf(now()) - 2].includes(value.round) ||
          !Array.isArray(value.results) || value.results.length < 1 || value.results.length > 50)
        return response({error: "invalid_batch"}, 400);
    } catch {
      return response({error: "invalid_batch"}, 400);
    }
    const key = `results/${value.round}/${value.batch_id}`;
    // Retry the same immutable fragment on a lost acknowledgement.
    const current = await env.RESULTS.get(key);
    if (current === body) return response({stored: true});
    if (current !== null) return response({error: "conflicting_batch"}, 409);
    await env.RESULTS.put(key, body, {expirationTtl: 259200});
    return response({stored: true}, 201);
  }
  if (!await authorized(request, env.PROBE_READ_TOKEN)) return response({error: "unauthorized"}, 401);
  if (request.method !== "GET") return response({error: "method_not_allowed"}, 405);
  if (url.pathname === "/v1/batches") {
    const value = url.searchParams.get("round"), cursor = url.searchParams.get("cursor") || undefined;
    if (!/^\d{1,10}$/.test(value ?? "") || ![roundOf(now()), roundOf(now()) - 1, roundOf(now()) - 2].includes(Number(value)) || (cursor?.length ?? 0) > 2048)
      return response({error: "invalid_round_or_cursor"}, 400);
    const listing = await env.RESULTS.list({prefix: `results/${value}/`, limit: 200, cursor});
    return response({batches: listing.keys.map(k => ({key: k.name})), list_complete: listing.list_complete, cursor: listing.cursor ?? ""});
  }
  const match = /^\/v1\/batch\/results\/(\d{1,10})\/([^/]+)$/.exec(url.pathname);
  if (match && UUID.test(match[2]) && [roundOf(now()), roundOf(now()) - 1, roundOf(now()) - 2].includes(Number(match[1]))) {
    const value = await env.RESULTS.get(`results/${match[1]}/${match[2]}`);
    return value === null ? response({error: "not_visible"}, 404) :
      new Response(value, {headers: {"Content-Type": "application/json", "Cache-Control": "no-store"}});
  }
  return response({error: "not_found"}, 404);
}
