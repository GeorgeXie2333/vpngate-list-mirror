# 部署 Render VPN 探测

TCP 和 UDP 由同一个免费 Web Service 探测。外层是 usque 的 WARP HTTP/2 连接，内层是标准 OpenVPN 2.7 会话。OpenVPN 最多等待 15 秒，连接后从对应隧道解析并请求 `https://cp.cloudflare.com/generate_204`，限时 10 秒。外层 WARP 健康检查共用 5 秒预算。首选地址在 2.5 秒内未通过时，经同一 SOCKS 代理尝试 `https://www.google.com/generate_204`。备用地址仅用于外层健康检查。只有 TLS 校验成功且返回空正文的 HTTP 204 才记录为 `verified`。CPU 和流量容量以 Render 实测为准。

升级时先更新结果读取端和目录校验规则，再部署探测容器。旧版读取端会拒绝包含超过 5,000 毫秒耗时的整个分片。回滚时先恢复容器，保留兼容 10 秒的读取端，直到历史目录和收件箱中不再有超过 5,000 毫秒的记录。

构建镜像时会给 OpenVPN 2.7.10 应用一个小补丁。每条 UDP 会话先绑定自己的本地套接字，再在 SOCKS5 `UDP ASSOCIATE` 中声明实际地址和端口，使 usque v4.2.1 能识别并发会话的数据报。

Render 校验有待测节点的任务后才启动共享 WARP 代理。批次结束会回收代理进程和空闲的 GitHub、KV 连接。空闲期间应用只响应 Render 健康检查和经过认证的任务入口。Render 公网入口仍由平台接收入站请求，平台按公网出站计算 Hobby 流量。

## 部署顺序

1. 将本次代码部署到默认分支。用 [render.yaml](../render.yaml) 创建 **Free** Docker Web Service，根目录为 `render-probe`。这个目录会限定自动部署范围，数据快照发布不会触发镜像构建。启动前用同版本 usque 注册一次 WARP Free，在 Render 增加名为 `usque.json` 的 Secret File，放入生成的配置。配置含设备私钥。
2. 保留探测 Worker 0 和原有 KV 绑定。按 [Workers 配置](workers.zh-CN.md)部署相应 Worker。Render 调度定时器为 `5,14,24,35,44,54 * * * *`（UTC），其中第 24 和 54 分钟仅用于[一次性全池探测](workers.zh-CN.md#一次性全池探测)。设置 `RENDER_PROBE_URL` 为 Render 的 HTTPS origin。将 Worker 0 的 HTTPS origin 填入 Render 的 `WORKER_RESULTS_ORIGIN`。负责触发 GitHub Actions 的定时器继续在原时段运行。
3. 分别生成两个至少 32 字符的秘密。Worker 0 与 Render 同时配置相同的 `RENDER_TRIGGER_TOKEN` 和 `RENDER_WRITE_TOKEN`。原有 `PROBE_READ_TOKEN` 和 `PROBE_RESULTS_URL` 继续只供 GitHub Actions 读取已完成分片。Render 的 `/v1/run` 仅接受定时器提供的固定仓库任务引用。
4. 设置 GitHub 仓库变量 `VPN_PRUNE_ENABLED=false`，运行一次已有同步流程发布首个 Render 任务。Worker 日志应出现 `render_accepted`。Render 启动完成后应输出已派发、实际尝试、验证成功和可累计失败数。下一次同步摘要的 `pool.vpn_coverage` 按 12 小时窗口统计结果；只有实际尝试计入覆盖。

## 验收

- usque 仅在探测期间主动建链和重连。每次恢复最多启动 4 次，每次等候 SOCKS 上的 HTTPS 204 最多 20 秒，重启前依次退避 1、2、4 秒。连续失败时查看同一 `slot` 下的 `warp_proxy`、`warp_start`、`warp_primary`、`warp_backup` 和 `warp_unavailable`。未就绪的批次不生成虚假测试记录。
- 每 50 个节点复查一次。分片中途断线或复查失败时保留成功，失去链路保障的失败不计覆盖或失败次数。优先完成剩余节点，再补测一次中断或临时失败的节点。9 分钟后的第二次派发可补救漏发、启动失败或续测未完成项。运行中和已完成的任务会去重。同一实例同一时段共用流量预算，每次运行最多 13 分钟，在下一时段前至少 90 秒截止。剩余缺口由后续时段优先调度。
- 使用 `retry_targets`、`pending` 和下一轮同步的 `vpn_coverage` 核实补测。任务保留 `controls` 字段以兼容已有读者。其他节点的成败不参与判定。
- 用可控的 TCP、UDP 节点分别验证。对同一节点、同一配置，首次 OpenVPN 或隧道内 HTTPS 失败记为 `unknown`，第二次及后续连续失败记为 `failed`。一次成功即记为 `verified` 并清零。配置变化重新计数。上游再次列出节点不会清零实测失败次数，重复回传和基础设施异常不增加次数。断开 VPN、保留 WARP 时，隧道内 HTTPS 必须失败。
- `consecutive_failures` 统计连续实测失败次数。`failure_round` 记录用于提前清理的连续 12 小时轮次起点。同一轮内多次失败可以改变实测状态，但只算一个清理轮次。升级时旧版单次失败先转为 `unknown`，历史 `unknown/control` 不追认为失败。
- 在连续 48 小时试运行中，从首批 10 个逐步提高 `MAX_TARGETS_PER_RUN` 至 250。记录覆盖率、最早未测节点、冷启动、每批耗时、CPU、内存、KV 错误及工作区公网出站流量。每半小时 250 个名额，稳定后每半小时至少需要约 209 个不同节点完成实际尝试才能覆盖满池。
- Render 单批出站达到 `PROBE_EGRESS_BYTES_PER_BATCH`（默认 2,350,000、最高 2,850,000 字节）时停止派发新节点。多用 150,000 字节后取消在途探测，并完成必要的结果回传。用 Render Metrics / Billing 的同期出站字节除以实际尝试数，按每日 10,000 次估算整月用量。根据工作区剩余额度和每批吞吐调整批次字节数及 `MAX_TARGETS_PER_RUN`，记录可持续覆盖。Hobby 额度为工作区共享，账单以 Render 为准。[Render 出站流量](https://render.com/docs/outbound-bandwidth)
- 通过验收后设置 `VPN_PRUNE_ENABLED=true`。只有上游缺席满 24 小时、连续三个 12 小时轮次均有可累计失败的节点，才会因探测被提前清理。出现持续异常时将该变量改回 `false`，暂停提前清理。

消费者可用 `python examples/consume_pool.py --vpn-verified --country JP` 选取当前配置在最近 12 小时验证成功的节点。结果标记为 `render_warp`，覆盖的是从该探测出口出发的 VPN 连通性。
