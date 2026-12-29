# 累积节点池协议 v1

[English](pool.md) · [自行部署 Workers](workers.zh-CN.md) · [原镜像 v1 协议](protocol.zh-CN.md)

节点池累积官方 API 成功响应中的观察记录，并记录 Render 实测的 VPN 连通性。
Git 保存正式状态；KV 只是会过期的探测结果收件箱。原镜像 CSV/JSON 仍对应单次响应。

## 文件与兼容性

| 路径 | 内容 |
| --- | --- |
| `pool/latest.json` | `kind: "vpngate-pool"`、`schema_version: 1`、成功获取时间、生成时间、完整数据 SHA 和文件描述 |
| `pool/servers.json` | 按 ID 排序的去重节点，`servers` 数组内每行一个节点，包含上游指标、观察时间、配置引用与探测状态 |
| `pool/countries.json` | 国家代码、源站名称及节点数，包含未知国家 |
| `pool/configs/<解码内容SHA-256>.json` | 完整原始 Base64 及解码字节的 SHA-256、长度 |
| `pool/probe-plan.json` | v2 探测清单，记录半小时时隙、任务路径、哈希和字节数 |
| `pool/render-task.json` | 最多 250 个 TCP、UDP 节点与四个对照，节点配置按哈希引用 |
| `pool/state.json` | 已消费批次 UUID 及轮次，与池共同提交的维护状态 |

[JSON Schema](../schemas/pool/v1/) 覆盖公开节点池文件。添加可选字段兼容，消费端
可以忽略；改变字段类型、单位、ID、必需路径或语义必须提升版本，协同升级发布器、Worker
和消费端，过渡期保留受支持的 v1 接口。未知版本保留旧缓存并报告不兼容。

全部时间使用 UTC 毫秒精度，如 `2026-09-12T12:00:00.000Z`。`source_fetched_at` 是
本项目成功获取源站的时间，**不是源站目录更新时间**；`generated_at` 是所引用数据的
生成时间，`index_generated_at` 是索引生成时间。成功推送和实际 CDN 可见时间在 Actions
摘要中分别报告，不用推送前生成的索引时间冒充。

索引包含 `source_url`、`server_count`、`workflow_run_url`；`files` 列出两份目录、
探测清单和维护状态的准确 `bytes`、`sha256`。目录携带相同获取时间和总数。探测清单描述
Render 任务，节点描述配置文件。路径相对仓库根目录，全部固定到本索引的完整 40 位 `data_commit`，
不要混用根目录镜像索引。原始文件字节通过校验后再解析，不对重新序列化的 JSON 求哈希。

## 节点字段

| 字段 | 含义 |
| --- | --- |
| `id` | 沿用 `v1:` + UTF-8 `vpngate-node-v1\0<规范主机名>\0<规范IP>` 的 SHA-256；配置或端口变化不改变 ID |
| `hostname`、`ip` | 原始源站标识（可含下划线，见 [v1 名称规则](protocol.zh-CN.md#节点字段)）、规范化 CSV IP |
| `country_code`、`country_name` | 大写双字母代码／上游原名称，未知为 `null`，不丢弃未知国家节点 |
| `score`、`ping_ms`、`speed_bps`、`num_vpn_sessions` | 非负安全整数或 `null`；上游评分、毫秒、bit/s、会话数，不是本项目实测 |
| `first_seen_at`、`last_seen_at` | 池保留的首次／最近成功源站观察时间，不回填整个 Git 历史 |
| `present_in_latest_source` | 最新响应是否含此 ID，不是在线标记 |
| `openvpn_config_sha256`、`openvpn_config_bytes` | 解码配置字节的哈希／长度 |
| `config` | 配置 JSON 文件的 `{path, sha256, bytes}`，与解码内容的哈希／大小区分 |
| `probe_targets`、`probe_reason` | 明确端点或空列表；原因为 `tcp`、`udp`、`non_public_ip`、`complex_configuration`、`ambiguous_endpoint`、`ambiguous_protocol` |
| `tcp_probe` | Cloudflare Workers 的历史 TCP 握手观察 |
| `vpn_probe` | Render 对当前配置的 TCP 或 UDP OpenVPN 探测结果 |

`tcp_probe` 包含 `status`、固定 `probe_source: "cloudflare_workers"`、可空的
`checked_at`、`last_success_at`、`round`、`worker_id`、`connect_ms`、
`connected_endpoint`、`last_failure_round`，以及整数 `consecutive_failures`。
状态为 `reachable`、`unreachable`、`unknown`、`not_applicable`。`connect_ms` 只记录
成功建立连接的耗时，与上游 `ping_ms` 分开，不代表 ICMP 延迟或吞吐。成功端点由
`connected_endpoint` 的 IP／端口说明。未检测的时间字段为 `null`；UDP 为不适用，
复杂配置为未知。配置相同时保留旧记录。
可达记录仍是历史观察，必须同时看检查时间。

配置 JSON 的 `kind` 为 `vpngate-pool-config`，版本 1，保存三个字段
`openvpn_config_base64`、`openvpn_config_sha256`、`openvpn_config_bytes`。
严格 Base64 解码，校验解码哈希与长度，不归一化换行或文本。所有示例均不执行其中指令。

## 探测与合并

按当前配置上次实测时间加 12 小时排序，未测配置按节点首次出现时间排序。实测满
9 小时即进入复测队列。WARP 未就绪或探测被中断的节点保留正常排队优先级。无法支持的
配置和已实测但结果未知的节点满一小时后可用剩余名额重试。每批最多 250 个不同节点。

滚动覆盖只统计过去 12 小时实测过的不同当前配置。发布摘要分别列出已过期
（`overdue_12h`）、当前配置尚无实测（`no_attempt`）和一小时内即将过期
（`expiring_1h`）的节点数。5,000 个节点在没有变动时，每 24 个时段至少需要
完成 20 个满批。持续故障、新增节点或配置变化都可能造成缺口。记录过期或长时间未测
会触发发布告警。

Render 通过 usque 和 WARP HTTP/2 建立 OpenVPN 会话。`vpn_probe` 记录协议、出口
`render_warp`、配置哈希、结果与阶段、最近尝试与成功时间，以及 OpenVPN、HTTPS 耗时。
每批先经 usque 检查公网 HTTPS 204，每个分片完成后再检查一次。健康检查与节点均走
IPv4，DNS 查询留在 WARP 内，每次重启交替使用两个首选解析器。外层检查在同一个
5 秒预算内优先访问 Cloudflare，失败后经同一 SOCKS 代理尝试
`https://www.google.com/generate_204`，两者都要求有效的 TLS 证书和空正文 204。
节点验证仍只访问原有 Cloudflare 地址。隧道内通过证书校验
并收到空正文的 HTTPS 204 才记为成功。相同配置首次失败记为 `unknown`，连续两次
及以上记为 `failed`。成功或配置变更重置计数。基础设施故障不计入失败。
`controls` 字段保留，其他节点的探测结果不影响判定。

`vpn_probe.attempted_at` 是最近一次实际发起的 Render 探测时间，`vpn_probe.last_success_at`
是最近一次 Render 验证成功的时间。`vpn_probe.checked_at` 对应当前保留的结果。
探测时间随下一次成功同步写入仓库。两个导出命令都以 UTC
显示所选配置最近一次 Render 实际尝试和最近一次 VPN 验证成功的时间。

启用提前清理后，节点需缺席上游至少 24 小时，且连续三个 12 小时轮次中都记录有效失败。
上游重新列出时会中断清理轮次，保留同配置的连续实测失败次数。`failure_round` 记录
连续清理轮次的起点。七天过期和 5,000 个节点上限继续适用。

合并和清理后超过 5,000 个节点时，只淘汰本次源站响应中缺席的节点。先淘汰探测失败的节点，
再淘汰未探测或结果未知的节点，最后淘汰 VPN 验证成功的节点。以当前配置的
`vpn_probe.status` 为准。没有 Render 结果时，历史 TCP 不可达归入失败档，其余归入中间档。
同档按 `last_seen_at` 从早到晚淘汰，时间相同则按节点 ID 升序。若仅配置文件总大小超过
64 MiB，仍按最后出现时间和节点 ID 升序淘汰。两种情况均计入 `capacity_evicted`。

经维护者启用的本机十轮复测记录在 `local_vpn_probe`。该字段注明固定快照提交、实际尝试数、
成功数、有效失败数和最近成功时间。一次性复测只移除已缺席满 24 小时、当前配置十次均未成功、
且在确认失败后未被 Render 验证成功的节点。满足两次间隔至少六小时的有效失败，或实际发出
UDP 探测却没有收到回应，即可确认失败。`--vpn-verified` 也接受本机复测在有效期内的成功记录。
Render 的常规排程和覆盖独立统计。

## 消费端

发现地址：[pool/latest.json](https://raw.githubusercontent.com/GeorgeXie2333/vpngate-list-mirror/main/pool/latest.json)。
文件地址为 `https://cdn.jsdelivr.net/gh/GeorgeXie2333/vpngate-list-mirror@COMMIT/PATH`；
回退为 `https://raw.githubusercontent.com/GeorgeXie2333/vpngate-list-mirror/COMMIT/PATH`。
COMMIT 使用池索引完整 SHA，PATH 使用已验证的文件描述。两份目录全部通过后整体切换缓存，
配置按需读取并校验 JSON 及解码内容两层哈希。失败保留旧缓存，公共消费端不使用秘密。

```bash
curl --fail --silent --show-error --max-time 30 --max-filesize 65536 \
  https://raw.githubusercontent.com/GeorgeXie2333/vpngate-list-mirror/main/pool/latest.json
python examples/consume_pool.py --country JP --output selected.ovpn --max-age-hours 24
node examples/consume_pool.mjs JP selected.ovpn
```

```python
from mirror.pool_consumer import load_pool, load_pool_config
repo = "GeorgeXie2333/vpngate-list-mirror"
index, servers = load_pool(repo)
japan = [node for node in servers if node["country_code"] == "JP"]
if japan:
    config_bytes = load_pool_config(repo, index, japan[0])
print(index["source_fetched_at"], len(japan))
```

```javascript
import {loadPool, loadPoolConfig} from "./examples/consume_pool.mjs";
let current = null;
async function refresh() {
  const next = await loadPool({previous: current});
  current = next; // 校验全部目录成功后切换；异常时仍保留旧引用。
  const japan = current.servers.filter(n => n.country_code === "JP");
  if (japan.length) {
    const bytes = await loadPoolConfig(current, japan[0]);
    console.log(current.index.source_fetched_at, japan[0].vpn_probe, bytes.length);
  }
}
await refresh(); // 页面应捕获失败并展示旧缓存年龄。
```

浏览器从 HTTPS 页面提供两个 JS 模块，用匿名 Fetch 和 Web Crypto，沿用 Raw/jsDelivr
跨域行为，不携带凭据、不依赖 ETag。Python 缓存位于 `.cache/vpngate-pool`，使用原子目录
指针和内容哈希配置缓存，每个缓存目录只用一个写入者。客户端自行决定过期阈值和本地旧配置
回收。建议源数据超过三小时提示过旧，24 小时提示严重过旧，TCP 观察超过 12 小时提示过旧。
Python `--tcp-reachable` 只选择最近 12 小时内可达的观察。池节点消失也可能因七天过期或
容量淘汰，不能描述为已证实离线。

Node.js CLI 的国家和输出路径参数之后同样可以追加 `--vpn-verified`。
