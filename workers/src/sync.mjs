export async function dispatchSync(env, fetcher = fetch) {
  if (!/^[\w.-]+\/[\w.-]+$/.test(env.REPOSITORY ?? "") || !env.GH_ACTIONS_TOKEN) {
    throw new Error("Invalid GitHub dispatch configuration");
  }
  const url = `https://api.github.com/repos/${env.REPOSITORY}/actions/workflows/sync.yml/dispatches`;
  const response = await fetcher(url, {
    method: "POST",
    redirect: "manual",
    signal: AbortSignal.timeout(15000),
    headers: {
      "Authorization": `Bearer ${env.GH_ACTIONS_TOKEN}`,
      "Accept": "application/vnd.github+json",
      "Content-Type": "application/json",
      "User-Agent": "vpngate-list-update",
    },
    body: JSON.stringify({ref: "main"}),
  });
  await response.body?.cancel();
  if (!response.ok) throw new Error(`GitHub dispatch HTTP ${response.status}`);
  return {status: "sync_dispatched"};
}

export default {
  async scheduled(controller, env) {
    console.log(JSON.stringify({...(await dispatchSync(env)), scheduled_time: controller.scheduledTime}));
  },
  fetch() {
    return new Response(null, {status: 404});
  },
};
