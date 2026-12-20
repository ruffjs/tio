# NATS lamp 压测结果（2026-12-20）

记录 `nats` 分支单节点内嵌 NATS 2.15.3 在路灯 QoS0 订阅场景下的 10k/50k 结果。工具用法见 [README.md](README.md)。

## 环境与口径

- 仓库版本：`nats` 分支 `9a3f6ff`（含 `$JS.FC.>` 权限修复、presence 热路径优化、retained presence 默认关闭、`reconcile` WatchAll 快照与瞬时超时 `pendingPresence` 自愈）
- 机器：macOS arm64，8 核，24GB（Darwin 24.6）
- tio：SQLite `:memory:`，`GOMAXPROCS=8`，单节点内嵌 NATS 2.15.3，pprof 开启
- 设备：`CleanSession=true`，MQTT 3.1.1，6 条 **QoS 0** 订阅
- 发布 QoS 保持 lamp 原设置：Online/devStatRpt QoS 1，get/update/method resp QoS 0，方法下行 superuser 发布 QoS 1
- 压测端与 tio 同机，独立进程；`sysctl`：`kern.ipc.somaxconn=4096`、`portrange.first=4096`、`hifirst=4096`、`tcp.msl=1000`，`ulimit -n 65536`
- 10k：`-wave 1000 -concurrency 100`，`-report-interval 30s -report-ratio 0.1`，`-delta-ratio 0.2 -method-sample 200`，`-hold 90s`，含一轮 `kick` 风暴
- 50k：5 个 perf 进程，每进程 `-n 10000 -offset k*10000`，`-wave 2000 -concurrency 100`，`-desired-rate 20`（合计约 100/s），`-hold 60s`，`-skip-storm`

## 版本对比

### 10k

| 指标 | 6f61de8 + r4 | 9175b1d | 9a3f6ff |
|---|---:|---:|---:|
| 连接成功 / 耗时 | 10k/10k, 9.014s | 10k/10k, 6.846s | **10k/10k, 6.807s** |
| CONNECT p99 | 119.1ms | 92.0ms | **88.1ms** |
| 订阅 p99 | 5.4ms | 0.865ms | **0.796ms** |
| presence kvprobe 追平 | 18.441s | 7.065s | **7.052s** |
| kick 重连耗时 | 10.346s | 7.907s | **7.869s** |
| RSS 峰值 | 3.04GB | 2.28GB | **2.41GB** |
| CPU 峰值 | 527% | 551% | **569%** |
| direct method | 200/200 | 200/200 | **200/200** |
| `thing is offline` | 0 | 0 | **0** |
| presence 日志错误 | 0 | 0 | **0** |
| `slow_consumers` | 0 | 0 | **0** |

9a3f6ff 10k 明细：

- 连接：10,000/10,000，0 连接/订阅失败；CONNECT p50 22.5ms / p95 63.7ms / p99 88.1ms / max 182.7ms
- 订阅：p50 0.141ms / p95 0.342ms / p99 0.796ms / max 6.94ms
- lamp：Online/get 10,000/10,000，update 12,000/12,000，delta 2,000/2,000，periodic 3,000/3,000，get/update timeout 0，rejected 0
- desired 2,000/2,000，0.802s，p99 87.9ms
- direct method：HTTP 200/200，设备 recv/resp 200/200
- kick 风暴：断开 10,000/10,000（5.58s），重连+订阅 10,000/10,000（7.87s），0 失败
- 日志：`$JS.FC` 权限错误 0，`thing is offline` 0，presence MQTT 发布超时 0，`update local presence` 0，`Readloop processing time` WARN 0
- `/varz`：结束后回到 3 连接 / 95 订阅 / `slow_consumers=0`

### 50k

| 指标 | 旧基线（6f61de8 后） | 9175b1d | 9a3f6ff |
|---|---:|---:|---:|
| 连接成功 / 连接阶段耗时 | 50k/50k, 3m01.4s | 50k/50k, 2m13.4s | **50k/50k, 2m15.1s** |
| CONNECT p50 | 539–546ms | 272–275ms | **266–277ms** |
| CONNECT p95 | 1.85–1.87s | 889–925ms | **931–973ms** |
| CONNECT p99 | 2.69–2.84s | 1.345–1.426s | **1.609–1.762s** |
| 订阅 p99 | 44–61ms | 18.2–21.1ms | **37.6–47.9ms** |
| get timeout | 23/50k | 0/50k | **1/50k** |
| delta 触发 update timeout | 4/60k | 8/60k | **0/60k** |
| direct method 设备 recv/resp | 377/1000 | 1000/1000 | **1000/1000** |
| `thing is offline` | 623 | 0 | **0** |
| presence MQTT 发布超时 | 有 | 0 | **0** |
| 退出清理 `update local presence` 错误 | 5 | 256 | **256** |
| `slow_consumers` | 1 | 1 | **2** |
| `Readloop processing time` WARN | — | 82 | **246** |
| RSS 峰值 | 4.56GB | 4.14GB | **4.58GB** |
| CPU 峰值 | 458.7% | 353.5% | **383.6%** |

9a3f6ff 50k 明细：

- 连接：50,000/50,000，0 连接/订阅失败；连接阶段 2m15.1s，总 wall 约 5m10s
- CONNECT 延迟（各进程）：p50 266–277ms / p99 1.61–1.76s / max 3.67–4.40s
- 订阅延迟（各进程）：p50 0.43–0.44ms / p95 12.0–12.5ms / p99 37.6–47.9ms
- lamp：Online 50,000/50,000；get 49,999/50,000（1 次 timeout，k2 段）；update 60,000/60,000（delta 触发的 10,000 次全部成功）；delta 10,000/10,000；periodic fail 0
- desired 10,000/10,000（每进程 2000，受限速 1m40s；p99 1.01–1.05s）
- direct method：HTTP 1,000/1,000，设备 recv/resp 1,000/1,000（每进程 200/200），`thing is offline` 0
- 运行日志：`$JS.FC` Publish Violation 0，presence MQTT 发布超时 0，主流程 `update local presence` 0
- 退出清理阶段：
  - 压测进程退出后（22:56:49–22:57:06）出现 **256 条** `update local presence` ERROR，全部为 `get presence record: context deadline exceeded`
  - 连接/订阅从 50k 回落到基线 3/95 约需 **90 秒**（结束后 24s 仍有 16,939 连接）
- 其他告警：`Readloop processing time >2s` 246 条（9175b1d 为 82 条），另有 2 条 `Took too long to process subscription` WARN（约 102ms、136ms）；`/varz slow_consumers=2`
- 资源：CSV 峰值 RSS 约 4.58GB，CPU 峰值 383.6%，`/varz mem` 峰值 4793MB

## 结论

1. **10k 全绿**：9a3f6ff 下连接/订阅、lamp 全部动作、direct method、风暴重连均 0 失败、0 超时；presence 追平 7.05s，日志无错误。
2. **50k 主流程核心指标已收敛**：
   - `thing is offline` 从 623 降到 **0**
   - get timeout 从 23 降到 **1/50k**
   - delta 触发 update timeout 从 8 降到 **0/60k**
   - presence MQTT 发布超时 0
3. **50k 仍需关注的尾项**：
   - 压测退出瞬间 50k 连接同时断开时，约 0.5%（256/50k）`update local presence` 仍因 `get presence record: context deadline exceeded` 超时，连接清理到基线约 90s；
   - `Readloop processing time >2s` WARN 从 82 增至 246，`slow_consumers` 从 1 增至 2；
   - 50k 订阅 p99 从 18–21ms 回升到 38–48ms，连接阶段耗时与 9175b1d 基本持平（2m15s vs 2m13s）。
4. 50k 仍未包含风暴重连；如果需要 50k 断开风暴也 0 超时，可继续把退出清理阶段的 KV 写入进一步限流/批处理，或降低 `reconcile` 对每 key 全量扫描的成本（本次 WatchAll 快照已消除 `kv.Keys()` + N 次 `Get` 的 RPC 风暴，但 50k 下 `Readloop >2s` 与清理超时仍存在）。
