# 部署 Render VPN 探测

TCP 和 UDP 由同一个免费 Web Service 探测。外层是 usque 的 WARP HTTP/2 连接，内层是标准 OpenVPN 2.7 会话。OpenVPN 最多等待 15 秒，连接后从对应隧道解析并请求 `https://cp.cloudflare.com/generate_204`，限时 5 秒。只有 TLS 校验成功且返回空正文的 HTTP 204 才记录为 `verified`。CPU 和流量容量以 Render 实测为准。

构建镜像时会给 OpenVPN 2.7.10 应用一个小补丁。每条 UDP 会话先绑定自己的本地套接字，再在 SOCKS5 `UDP ASSOCIATE` 中声明实际地址和端口，使 usque v4.2.1 能识别并发会话的数据报。

Render 校验有待测节点的任务后才启动共享 WARP 代理。批次结束会回收代理进程和空闲的 GitHub、KV 连接。空闲期间应用只响应 Render 健康检查和经过认证的任务入口。Render 公网入口仍由平台接收入站请求，平台按公网出站计算 Hobby 流量。

## 部署顺序

1. 将本次代码部署到默认分支。用 [render.yaml](../render.yaml) 创建 **Free** Docker Web Service，根目录为 `render-probe`。这个目录会限定自动部署范围，数据快照发布不会触发镜像构建。启动前用同版本 usque 注册一次 WARP Free，在 Render 增加名为 `usque.json` 的 Secret File，放入生成的配置。配置含设备私钥。
2. 保留探测 Worker 0 和原有 KV 绑定。按 [Workers 配置](workers.zh-CN.md)部署三个 Worker。Render 调度定时器为 `14,44 * * * *`（UTC）。设置 `RENDER_PROBE_URL` 为 Render 的 HTTPS origin。将 Worker 0 的 HTTPS origin 填入 Render 的 `WORKER_RESULTS_ORIGIN`。负责触发 GitHub Actions 的定时器继续在原时段运行。
3. 分别生成两个至少 32 字符的秘密。Worker 0 与 Render 同时配置相同的 `RENDER_TRIGGER_TOKEN` 和 `RENDER_WRITE_TOKEN`。原有 `PROBE_READ_TOKEN` 和 `PROBE_RESULTS_URL` 继续只供 GitHub Actions 读取已完成分片。Render 的 `/v1/run` 仅接受定时器提供的固定仓库任务引用。
4. 设置 GitHub 仓库变量 `VPN_PRUNE_ENABLED=false`，运行一次已有同步流程发布首个 Render 任务。Worker 日志应出现 `render_accepted`。Render 启动完成后应输出已派发、实际尝试、验证成功和可累计失败数。下一次同步摘要的 `pool.vpn_coverage` 按 12 小时窗口统计结果；只有实际尝试计入覆盖。

## 验收

- 先以可控的 TCP、UDP OpenVPN 节点做端到端验证。断开 VPN、保留 WARP 时，HTTPS 必须失败。对照节点须来自包含该节点的池，任务选择优先使用最近通过验证的节点。缺少任何一种协议的成功对照时，该协议仍可记成功，其失败保留为未知。
- 在连续 48 小时试运行中，从首批 10 个逐步提高 `MAX_TARGETS_PER_RUN` 至 250。记录覆盖率、最早未测节点、冷启动、每批耗时、CPU、内存、KV 错误及工作区公网出站流量。每半小时 250 个名额，稳定后每半小时至少需要约 209 个不同节点完成实际尝试才能覆盖满池。
- Render 单批出站达到 `PROBE_EGRESS_BYTES_PER_BATCH`（默认 2,350,000、最高 2,850,000 字节）时停止派发新节点。多用 150,000 字节后取消在途探测，并完成必要的结果回传。用 Render Metrics / Billing 的同期出站字节除以实际尝试数，按每日 10,000 次估算整月用量。根据工作区剩余额度和每批吞吐调整批次字节数及 `MAX_TARGETS_PER_RUN`，记录可持续覆盖。Hobby 额度为工作区共享，账单以 Render 为准。[Render 出站流量](https://render.com/docs/outbound-bandwidth)
- 通过验收后设置 `VPN_PRUNE_ENABLED=true`。只有上游缺席满 24 小时、连续三个 12 小时轮次均有可累计失败的节点，才会因探测被提前清理。出现持续异常时将该变量改回 `false`，暂停提前清理。

消费者可用 `python examples/consume_pool.py --vpn-verified --country JP` 选取当前配置在最近 12 小时验证成功的节点。结果标记为 `render_warp`，覆盖的是从该探测出口出发的 VPN 连通性。
