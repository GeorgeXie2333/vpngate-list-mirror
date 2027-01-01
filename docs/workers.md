# Deploy the Cloudflare Workers

[中文](workers.zh-CN.md) · [Pool protocol](pool.md) · [Render runbook](render-probe.zh-CN.md)

| Worker | Wrangler configuration | Schedule in UTC |
| --- | --- | --- |
| `vgate-list-update` | `wrangler.sync.jsonc` | `29,59 * * * *` dispatches the GitHub publication workflow |
| `vgate-tcp-probe-0` | `wrangler.render.jsonc` | `5,14,24,35,44,54 * * * *` dispatches the hash-checked task reference to Render and serves the authenticated KV inbox |
| `vgate-tcp-probe-1` | `wrangler.retired.jsonc` | No cron. Its previous URL responds with HTTP 410 |

Each half hour has a primary wake and a backup nine minutes later. The backup
checks a one-hour KV completion hint keyed by slot and task hash. Only an
authenticated final result can set the hint after storage. If the hint is
missing, the running service suppresses duplicates and resumes unfinished work
using the same byte budget. A container restart can lose partial progress.
Deploy the Render image before enabling this schedule. Roll back the schedule
first. To update the dispatcher alone, deploy only `wrangler.render.jsonc`.

After each pool publication in the upstream repository, Actions makes one
anonymous GET to Render's `/healthz` with a 75-second timeout. An empty HTTP
200 response indicates readiness. A failure produces a warning without
affecting the published catalog. This check carries no trigger token and
performs no VPN test. The Worker dispatches the job. If the first POST fails
with a network error or HTTP 5xx, it checks readiness anonymously and waits
15 seconds before retrying the same job. For HTTP 429 it only waits 60 seconds.
Retries stop at the slot or sweep deadline. Authentication failures and
redirects are final. Check `http_status` in `render_post_failed` and
`render_recovery_health` (0 means no response), then correlate Render's
`dispatch=started` with the next publication's `render_batches_applied`.

### One-time pool sweep

Minutes 24 and 54 only do work during a sweep. To start one, a maintainer
writes the 40-character commit containing a recent published `pool/latest.json`
to the existing `RESULTS` key `sweep/active` with a six-hour TTL. Use the
index commit, one commit after the data it points to. There is no public HTTP
trigger. Removing the key stops further sweep dispatches.

Each tick selects up to 250 nodes from this fixed catalog on the same service,
within the usual per-run time and traffic limits. Previously verified nodes
go first. Each result fragment carries its original catalog positions in KV
metadata so progress survives a restart. Retry interrupted nodes after untouched
nodes, keeping unsupported profiles separate. The regular sync publishes
matching results every half hour and ignores removed nodes and changed profiles.
Normal scheduling resumes after completion, key expiration or eight hours of
catalog age.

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
