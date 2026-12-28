# 部署 Cloudflare Workers

[English](workers.md) · [节点池协议](pool.zh-CN.md) · [Render 运行手册](render-probe.zh-CN.md)

| Worker | Wrangler 配置 | UTC 定时任务 |
| --- | --- | --- |
| `vgate-list-update` | `wrangler.sync.jsonc` | `29,59 * * * *` 触发 GitHub 发布 |
| `vgate-tcp-probe-0` | `wrangler.render.jsonc` | `5,14,35,44 * * * *` 唤醒 Render；接收和提供经过认证的 KV 结果 |
| `vgate-tcp-probe-1` | `wrangler.retired.jsonc` | 无定时任务；旧地址返回 HTTP 410 |

每半小时首次派发，9 分钟后补发。补发前检查按时段和任务哈希保存一小时的 KV 完成标记。
只有认证后的最后一个结果分片存储成功后才能设置标记。标记缺失时，运行中的服务自行去重，
未完成任务沿用该时段的流量预算续测。容器重启可能丢失部分进度。先部署 Render 镜像，再
启用新定时器，回滚时顺序相反。单独升级探测调度只需部署 `wrangler.render.jsonc`。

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
