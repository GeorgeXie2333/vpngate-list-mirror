# Deploy the Cloudflare Workers

[中文](workers.zh-CN.md) · [Pool protocol](pool.md) · [Render runbook](render-probe.zh-CN.md)

| Worker | Wrangler configuration | Schedule in UTC |
| --- | --- | --- |
| `vgate-list-update` | `wrangler.sync.jsonc` | `29,59 * * * *` dispatches the GitHub publication workflow |
| `vgate-tcp-probe-0` | `wrangler.render.jsonc` | `5,14,35,44 * * * *` dispatches the hash-checked task reference to Render and serves the authenticated KV inbox |
| `vgate-tcp-probe-1` | `wrangler.retired.jsonc` | No cron. Its previous URL responds with HTTP 410 |

Each half hour has a primary wake and a backup nine minutes later. The backup
checks a one-hour KV completion hint keyed by slot and task hash. Only an
authenticated final result can set the hint after storage. If the hint is
missing, the running service suppresses duplicates and resumes unfinished work
using the same byte budget. A container restart can lose partial progress.
Deploy the Render image before enabling this schedule. Roll back the schedule
first. To update the dispatcher alone, deploy only `wrangler.render.jsonc`.

Use Wrangler from the `workers` directory. Log in to the workspace that owns the
Workers and its shared `RESULTS` namespace. Forks must set their own repository,
Render URL, Worker names and KV namespace ID in the configurations.

```sh
npm ci
npx wrangler deploy --config wrangler.render.jsonc
npx wrangler deploy --config wrangler.retired.jsonc
npx wrangler deploy --config wrangler.sync.jsonc
```

Set these secrets through Wrangler or the Cloudflare dashboard.

| Worker | Secret | Value |
| --- | --- | --- |
| Publication scheduler | `GH_ACTIONS_TOKEN` | GitHub credential scoped to the repository with Actions write |
| Render dispatcher | `RENDER_TRIGGER_TOKEN` | Shared with Render for the batch trigger |
| Render dispatcher | `RENDER_WRITE_TOKEN` | Shared with Render for results; different from the trigger token |
| Render dispatcher | `PROBE_READ_TOKEN` | Shared with the GitHub Actions secret of the same name |

Set GitHub's `PROBE_RESULTS_URL` to the dispatcher HTTPS origin. Set Render's
`WORKER_RESULTS_ORIGIN` to the same origin. GitHub reads authenticated completed
fragments, and Render is the sole VPN probe executor. Leave early pruning disabled
during acceptance. On a new deployment, observe `sync_dispatched` and
`render_accepted` in Worker logs and the corresponding GitHub and Render runs.
