# 部署 Cloudflare Workers

[English](workers.md) · [节点池协议](pool.zh-CN.md) · [Render 运行手册](render-probe.zh-CN.md)

| Worker | Wrangler 配置 | UTC 定时任务 |
| --- | --- | --- |
| `vgate-list-update` | `wrangler.sync.jsonc` | `29,59 * * * *` 触发 GitHub 发布 |
| `vgate-tcp-probe-0` | `wrangler.render.jsonc` | `5,14,24,35,44,54 * * * *` 唤醒 Render；接收和提供经过认证的 KV 结果 |
| `vgate-tcp-probe-1` | `wrangler.retired.jsonc` | 无定时任务；旧地址返回 HTTP 410 |

每半小时首次派发，9 分钟后补发。补发前检查按时段和任务哈希保存一小时的 KV 完成标记。
只有认证后的最后一个结果分片存储成功后才能设置标记。标记缺失时，运行中的服务自行去重，
未完成任务沿用该时段的流量预算续测。容器重启可能丢失部分进度。先部署 Render 镜像，再
启用新定时器，回滚时顺序相反。单独升级探测调度只需部署 `wrangler.render.jsonc`。

主仓库每次发布节点池后，Actions 从发布端匿名请求一次 Render 的 `/healthz`，
等待最多 75 秒，只有 HTTP 200 且正文为空才表示服务已就绪。失败仅告警，不影响已发布的目录。
该请求不带触发令牌，不执行 VPN 验证。派发仍由 Worker 负责。首次 POST 遇到网络错误或
HTTP 5xx 时，Worker 匿名检查一次服务健康状态，等待 15 秒后再投递同一任务。HTTP 429
时只等待 60 秒。超过时段或全扫时限即取消重试，拒绝认证或重定向时不重试。
排查时查看 `render_post_failed` 和 `render_recovery_health` 的 `http_status`（0 表示无响应），
再核对 Render 的 `dispatch=started` 和下一次发布的 `render_batches_applied`。

### 一次性全池探测

第 24 和 54 分钟仅在全扫时执行探测。维护者将最新已发布的 `pool/latest.json`
所在的 40 位索引提交号写到已有 `RESULTS` 的 `sweep/active`，有效期设为六小时。
该索引提交紧跟在它引用的数据提交之后。全扫没有公开 HTTP 触发入口。
移除该键可停止后续全扫派发。

每次调度从固定目录选取最多 250 个节点，优先复测以前验证成功的节点。
沿用现有实例和单批时间、流量限制。每个结果分片都在 KV 元数据中记录
原目录下标，容器重启后仍可续测。先测未触达的节点，再重试中断的节点。不可用的
配置单列。常规 GitHub 同步每半小时发布同一节点、同一配置的结果，忽略已删除或
已换配置的旧记录。完成全扫、控制键过期或目录满八小时后恢复常规调度。

在 `workers` 目录使用 Wrangler，并登录持有三个 Worker 和共享 `RESULTS` 命名空间的
Cloudflare 工作区。自行部署的分支应在配置中填入自己的仓库、Render 地址、Worker 名称和
KV 命名空间 ID。

```sh
npm ci
npx wrangler deploy --config wrangler.render.jsonc
npx wrangler deploy --config wrangler.retired.jsonc
npx wrangler deploy --config wrangler.sync.jsonc
```

通过 Wrangler 或 Cloudflare 控制台配置 Secret。

| Worker | Secret | 用途 |
| --- | --- | --- |
| 发布调度 | `GH_ACTIONS_TOKEN` | 有仓库 Actions 写权限的 GitHub 凭据 |
| Render 调度 | `RENDER_TRIGGER_TOKEN` | 与 Render 共享，用于认证任务请求 |
| Render 调度 | `RENDER_WRITE_TOKEN` | 与 Render 共享，用于结果回传；与触发令牌不同 |
| Render 调度 | `PROBE_READ_TOKEN` | 与 GitHub Actions 同名 Secret 共享，用于拉取已完成分片 |

GitHub 的 `PROBE_RESULTS_URL` 和 Render 的 `WORKER_RESULTS_ORIGIN` 都填 Render 调度
Worker 的 HTTPS origin。探测由 Render 执行。验收期间关闭提前清理。部署后核对 Worker
日志中的 `sync_dispatched`、`render_accepted`，并确认 GitHub 和 Render 对应的运行记录。
