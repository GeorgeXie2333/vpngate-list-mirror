# Rolling pool protocol v1

[中文](pool.zh-CN.md) · [Worker deployment](workers.md) · [Single-response v1 protocol](protocol.md)

The pool accumulates observations from successful official API responses. It
covers nodes reported by that source. Git records the published state, and KV temporarily stores Render observations. Original
mirror endpoints retain their existing single-response semantics.

## Files and compatibility

| Path | Purpose |
| --- | --- |
| `pool/latest.json` | `kind: "vpngate-pool"`, `schema_version: 1`, successful source fetch time, generation times, full data commit and file descriptors |
| `pool/servers.json` | Unique nodes sorted by ID, one JSON object per line within the `servers` array, with metrics, observations, config references and probe state |
| `pool/countries.json` | Country codes, original names and counts, including unknown countries |
| `pool/configs/<decoded-sha256>.json` | Exact original Base64 plus decoded configuration SHA-256 and byte size |
| `pool/probe-plan.json` | Version 2 task pointer with the half-hour slot and SHA-256/byte count |
| `pool/render-task.json` | Up to 250 TCP and UDP targets, plus four protocol controls; each record points to a hash-checked configuration |
| `pool/state.json` | Processed batch UUIDs with rounds; maintenance state committed atomically with the pool |

[JSON Schemas](../schemas/pool/v1/) describe the pool documents.
New optional fields are compatible; consumers may ignore them. Changing existing
types, units, ID derivation, required paths or meanings requires a new schema
version and coordinated publisher/Worker/consumer migration. Preserve supported
v1 interfaces during transition. Unknown versions fail closed and keep old caches.

All times are UTC RFC 3339 with milliseconds, e.g. `2026-09-12T12:00:00.000Z`.
`source_fetched_at` is this project's successful source retrieval, **not the
upstream directory update time**. `generated_at` is generation of referenced
data; `index_generated_at` is index creation. Successful push and observed CDN
visibility are reported in Actions, not asserted by pre-push index timestamps.

The index includes `source_url`, `server_count` and `workflow_run_url`.
`files` describes both catalogs, the probe plan and state using exact `bytes`
and `sha256`. Each catalog carries the same source time/count. The probe plan
describes the Render task's path, hash and size. Node descriptors identify config files.
Every referenced path is relative to the repository root, pinned to the index's
full 40-character `data_commit`. Do not use the root mirror index for pool files.

## Node fields

| Field | Meaning |
| --- | --- |
| `id` | Existing `v1:` + SHA-256 of UTF-8 `vpngate-node-v1\0<normalized-hostname>\0<canonical-ip>`; port/config changes do not change identity |
| `hostname`, `ip` | Original source identifier (underscores allowed; see [v1 name rules](protocol.md#normalized-nodes)) and canonical CSV IP |
| `country_code`, `country_name` | Uppercase two-letter code / original upstream name, or `null`; unknown country remains included |
| `score`, `ping_ms`, `speed_bps`, `num_vpn_sessions` | Nonnegative safe integers or `null`; upstream values in score units, milliseconds, bits/s, session count |
| `first_seen_at`, `last_seen_at` | Earliest/latest successful source observation retained in this pool; no Git-history backfill |
| `present_in_latest_source` | Whether the latest API response contains this ID, not a live/online flag |
| `openvpn_config_sha256`, `openvpn_config_bytes` | Hash/size of decoded configuration bytes |
| `config` | `{path, sha256, bytes}` of the JSON config file, distinct from decoded content hash/size |
| `probe_targets`, `probe_reason` | Explicit validated endpoints, or empty with reason `udp`, `non_public_ip`, `complex_configuration`, `ambiguous_endpoint`, `ambiguous_protocol` |
| `tcp_probe` | Historical TCP-only observation attributed to `cloudflare_workers` |
| `vpn_probe` | Current TCP or UDP OpenVPN result attributed to `render_warp` |

`tcp_probe.status` is `reachable`, `unreachable`, `unknown` or `not_applicable`.
It includes nullable `checked_at`, `last_success_at`, `round`, `worker_id`,
`connect_ms`, `connected_endpoint`, `last_failure_round`, plus integer
`consecutive_failures`. `connect_ms` is successful connection establishment
time, separate from upstream `ping_ms`; it is not throughput or ICMP latency.
`connected_endpoint` identifies the successful IP/port. Unchecked and unsupported
records keep null probe times. UDP is `not_applicable`; ambiguous configs remain
`unknown`. The historical result is retained while its configuration matches. A reachable observation remains historical: check its age.

Config JSON has `kind: "vpngate-pool-config"`, schema 1 and the three fields
`openvpn_config_base64`, `openvpn_config_sha256`, `openvpn_config_bytes`.
Decode canonical Base64 without normalizing text or line endings, verify the
decoded bytes, and save only if needed. No parser or example executes directives.

## Scheduling and merge rules

The planner sorts by the last actual attempt plus 12 hours, or first sighting
for an untested configuration. Retests enter the queue at nine hours. A failed
preflight or an interrupted check leaves the node in the regular queue.
Incompatible profiles and early retries of inconclusive attempts use spare
capacity after one hour. Each plan holds up to 250 distinct nodes.

The summary counts attempts on current configurations over the last 12 hours.
It separates expired attempts (`overdue_12h`) from configurations with no attempt
(`no_attempt`). `expiring_1h` counts observations due within an hour. Covering
5,000 nodes requires at least 20 full batches per 24 slots before churn. The
publisher warns about expired records and long waits. Outages, new nodes and
changed configurations can still leave gaps.

Render uses usque and WARP HTTP/2 to connect to each endpoint. `vpn_probe` records
the protocol, source `render_warp`, configuration hash, outcome and stage, the
most recent attempt and success timestamps, and OpenVPN/HTTPS timing. A verified
result requires an OpenVPN tunnel and a certificate-validated empty HTTPS 204.
Render checks HTTPS 204 through usque before the batch and after each chunk.
The health check uses the same IPv4 path as the nodes. DNS stays inside
WARP, with a different primary resolver on each restart. If Cloudflare's
HTTPS 204 endpoint fails, the outer check also tries Google's
`https://www.google.com/generate_204` over the same SOCKS proxy within the
same five seconds. Both require trusted TLS and an empty 204. Only the
original Cloudflare endpoint can verify a node inside OpenVPN.
The first OpenVPN or HTTPS failure for a configuration is `unknown`. Two or
more consecutive failures are `failed`. Success or a configuration change
resets the count. Infrastructure errors do not count. The task retains
`controls` for compatibility. Other nodes do not determine a node's status.

Use `vpn_probe.attempted_at` for the most recent actual Render attempt and
`vpn_probe.last_success_at` for the most recent successful Render check.
`vpn_probe.checked_at` belongs to the retained result.
Probe timestamps appear when the next successful repository sync publishes the
results. Both export commands display the last Render attempt and most recent
VPN success for the selected configuration in UTC.

When early pruning is enabled, a node is eligible after at least 24 hours of
absence and valid failures in three consecutive 12-hour rounds. The
`failure_round` field records the beginning of this run of rounds. A listing
upstream interrupts the pruning window while preserving the failure count
for an unchanged configuration. Seven-day expiry and the 5,000-node cap still apply.

After merging and cleanup, the pool can hold up to 5,000 nodes and 64 MiB of
referenced config JSON, counting each file once. If either limit is exceeded,
only nodes absent from the latest source response are eligible for eviction.
The publisher removes failed nodes first, then unprobed or unknown nodes,
then VPN-verified nodes. The current configuration's
`vpn_probe.status` determines the group. Without a Render result, historical TCP
`unreachable` counts as failed and all other TCP states fall in the middle group.
Within each group, the oldest `last_seen_at` goes first, with ties broken by
ascending node ID. Eviction stops once both limits are satisfied. The report
counts both cases in `capacity_evicted`.

An operator-authorized ten-pass local sweep publishes its evidence as
`local_vpn_probe`. The result includes the frozen snapshot SHA, attempt and
success counts, and the most recent actual success. It can remove absent nodes
after ten unsuccessful attempts if two confirmed failures are at least six
hours apart or an outgoing UDP probe received no reply. Nodes that were absent
for less than 24 hours or subsequently passed a Render check stay in the pool.
The verified download filter also accepts current configurations with recent
local successes.

## Public consumers

Discovery: [pool/latest.json](https://raw.githubusercontent.com/GeorgeXie2333/vpngate-list-mirror/main/pool/latest.json).
Files: `https://cdn.jsdelivr.net/gh/GeorgeXie2333/vpngate-list-mirror@COMMIT/PATH`.
Fallback: `https://raw.githubusercontent.com/GeorgeXie2333/vpngate-list-mirror/COMMIT/PATH`.
Replace COMMIT with the pool index's complete SHA and PATH with its validated
descriptor. SHA-256 checks integrity and consistency, not independent source trust.

```bash
curl --fail --silent --show-error --max-time 30 --max-filesize 65536 \
  https://raw.githubusercontent.com/GeorgeXie2333/vpngate-list-mirror/main/pool/latest.json
python examples/consume_pool.py --country JP --output selected.ovpn --max-age-hours 24
node examples/consume_pool.mjs JP selected.ovpn
```

```python
from mirror.pool_consumer import load_pool, load_pool_config
repo = "GeorgeXie2333/vpngate-list-mirror"
index, servers = load_pool(repo)  # Verify both catalogs, then atomically switch cache pointer.
japan = [node for node in servers if node["country_code"] == "JP"]
if japan:
    config_bytes = load_pool_config(repo, index, japan[0])  # Lazy file + decoded hash checks.
print(index["source_fetched_at"], len(japan))
```

```javascript
import {loadPool, loadPoolConfig} from "./examples/consume_pool.mjs";
let current = null;
async function refresh() {
  const next = await loadPool({previous: current});
  current = next; // Only after all catalog checks succeed; rejection preserves old data.
  const japan = current.servers.filter(n => n.country_code === "JP");
  if (japan.length) {
    const bytes = await loadPoolConfig(current, japan[0]);
    console.log(current.index.source_fetched_at, japan[0].vpn_probe, bytes.length);
  }
}
await refresh(); // UI should catch errors and show the retained cache's age.
```

Serve both JS modules from an HTTPS origin. Anonymous Fetch and Web Crypto work
with the same Raw/jsDelivr CORS behavior as existing mirror examples; credentials
are omitted and no token/ETag access is needed. Python uses `.cache/vpngate-pool`
with one atomic catalog pointer and content-addressed config cache; use one writer
per cache. Clients choose their own expiry and local config-cache garbage collection.
Suggested warnings: source older than 3 hours, very stale after 24 hours, TCP
observation older than 12 hours. Python `--tcp-reachable` additionally selects
only reachable observations no older than 12 hours. A disappeared pool record
may have expired or hit a capacity limit; do not label it proven offline.

The Node.js CLI also accepts `--vpn-verified` after its country and output arguments.
