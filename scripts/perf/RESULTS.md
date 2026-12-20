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

## 3 节点集群 + MySQL（R3）10k 与故障演练（aaecf3f）

### 环境与启动说明

- 代码：`aaecf3f`
- MySQL：Docker `db-mysql-1`（MySQL 8.0.23），`127.0.0.1:3306`，独立库 `tio_perf_cluster`
- 3 个 Tio 节点，同机不同端口：
  - node1：API `19101`、MQTT `11901`、NATS `14301`、cluster `16301`、monitor `18301`，store `/tmp/tio-perf-cluster/node1/nats`
  - node2：API `19102`、MQTT `11902`、NATS `14302`、cluster `16302`、monitor `18302`，store `/tmp/tio-perf-cluster/node2/nats`
  - node3：API `19103`、MQTT `11903`、NATS `14303`、cluster `16303`、monitor `18303`，store `/tmp/tio-perf-cluster/node3/nats`
- 每节点 `GOMAXPROCS=4`；NATS `clusterName: tio-perf-cluster`、`mqttStreamReplicas: 3`、`presenceReplicas: 3`
- 10k 设备按 `3334/3334/3332` 分给 3 个 `perf` 进程（offset `0/3334/6668`），每进程 `-wave 1000 -concurrency 100 -delta-ratio 0.2 -method-sample 200 -report-interval 30s -report-ratio 0.1 -hold 90s -storm-mode kick`
- 启动限制（测试时使用的临时绕过，未改仓库代码）：
  - 全新 MySQL 库三节点同时启动会并发 AutoMigrate 冲突（`Table 'thing' already exists` 导致部分节点退出）；本次先单节点完成建表再启动集群。
  - `waitForClusterReady` 用 `NumRoutes() >= len(routes)` 判断，而 NATS route pool 每个远端建立 4 条连接，第一台远端连上就满足 `>=2`，导致第三节点未起来时 MQTT gateway 创建 R3 stream 失败（`no suitable peers for placement` / `peer offline`）。本次临时编译的测试二进制把条件改为 `NumRoutes() >= len(routes)*4` 绕过；修复应基于唯一远端 server 集合/就绪判断。
  - `clusterUser` 非空但 `routes` URL 不带凭据时会 `Route Error Authorization Violation`；本次测试配置显式 `clusterUser: ""` / `clusterPassword: ""` 关闭 route 认证后组网成功（或应在 routes URL 中携带凭据）。

### 10k 集群稳态 + kick 风暴

| 指标 | 单节点 10k（9a3f6ff r6） | 3 节点集群 + MySQL 10k |
|---|---:|---:|
| 连接成功 / 失败 | 10k/10k，0 | 10k/10k，0（3334/3334/3332） |
| 连接耗时（各 perf 进程） | 6.807s | 19.97s / 18.36s / 19.20s |
| CONNECT p50 | 22.5ms | 21.7–28.6ms |
| CONNECT p95 | 63.7ms | 273–382ms |
| CONNECT p99 | 88.1ms | 1.05–1.11s |
| CONNECT max | 182.7ms | 4.54–4.55s |
| 订阅 p50 / p99 | 0.141ms / 0.796ms | 2.17–3.94ms / 34–57ms |
| Online | 10k/10k | 10k/10k |
| get shadow | 10k/10k，timeout 0 | 9,999/10k，timeout 1（k0） |
| reported update | 12k/12k，timeout 0 | 11,998/11,998，timeout 0 |
| delta | 2k/2k，fail 0 | 1,998/1,998，fail 0 |
| direct method | 200/200 | **600/600**（每进程 200/200） |
| desired | 2k/2k，0.802s | 1,998/1,998，fail 0 |
| periodic report | 3,000/3,000 | 3,317/3,317，fail 0 |
| kick 重连 | 10k/10k，7.87s | 3,334/3,334×3，0 fail；各进程 15.6s / 23.7s / 19.4s |
| `thing is offline` | 0 | **0** |
| presence 错误 / `$JS.FC` | 0 / 0 | **0 / 0** |
| `Readloop processing time >2s` WARN | 0 | 33 / 30 / 33（共 96） |
| `slow_consumers` | 0 | 0 / 0 / 0 |
| CPU 峰值（每节点） | 569%（总进程） | 219% / 162% / 231% |
| RSS 峰值（每节点） | 2.41GB | 1.16GB / 1.08GB / 1.19GB（合计 3.43GB） |
| JetStream store 磁盘（测试后） | — | 约 33.2MB / 36.3MB / 35.9MB |

说明：集群 3 个 perf 进程并发（总并发 300 对单节点 100），连接阶段 ~18–20s 且 tail latency（p99/max）显著高于单节点；业务成功率和 method 成功率仍为 100% / 近 100%。`Readloop >2s` 在 MySQL 共享 + 3 节点集群下明显出现（96 条），单节点 10k 为 0。

### 单节点故障演练

流程：10k 在线稳态后 `SIGKILL` node1（同时终止其 perf 进程），观察剩余两节点；等待 presence reconcile 清理后，把 node1 原有 3,334 台设备拆成 `1667 + 1667` 分别重连到 node2/node3。

- **Raft 多数派可用性**：node1 被 kill 后，node2/node3 API 持续 HTTP 200；每节点 routes 从 8/remotes 2 降为 4/remotes 1；所有 `$MQTT_*` / `KV_TIO_PRESENCE` stream leader 均在 node2/node3；`slow_consumers=0`。
- **presence 清理宕机节点残留**：8 个 node1 设备采样点从 `server=tio-cluster-1 connected=true` 在杀进程后约 **2.35–3.35s** 内变为 `connected=false`（命中一次 reconcile 周期）；清理期间出现 2 条 `reconcile: put stale presence ... key revision mismatch`（node2 lamp-00599、node3 lamp-02327）。
- **存活节点设备保持在线**：node2/node3 连接数保持 3,338 / 3,335，未被误断；对存活设备直接调用 method **6/6 成功**（3.5–7.9ms）；两个原存活进程日志显示 method 200（场景）+ 3（探针）=203/203 响应。
- **宕机节点设备切到存活节点重连**：
  - node2 接收 offset0 1,667 台：连接+6 QoS0 订阅 9.764s，0 失败；node3 接收 offset1667 1,667 台：9.091s，0 失败（并行 wall ~9.8s）。
  - 重连进程 lamp 全链路成功：Online 1667/1667，get 1667/1667 timeout 0，update 2,001/2,001 / 2,332/2,332 timeout 0，delta 全部成功，direct method 均 200/200（两进程合计 **400/400** 送达/响应）。
  - 重连后 node2/node3 连接数升至 5,005 / 5,002；重连进程（含 hold 30s）总 wall 53.14s。
- **演练日志与异常**：
  - node2/node3 各自持续打印 `Error trying to connect to route ... 16301 connection refused`：每节点约 **580 条**（约 4 条/秒，node1 宕机期间一直重试）。
  - `Readloop processing time >2s`：node2 101 条，node3 28 条（重连与清理阶段；node1 kill 前 37 条）。
  - 2 个存活节点各 1 条 reconcile CAS revision mismatch（见上）。
  - 直接 method 的 10 条 `thing is offline` 是探针脚本在重连 perf 进程 hold 结束退出后才发请求造成的（非集群故障）；重连期间的 400 次 method 全部成功。
- **演练后磁盘**：node1 ~35.5MB、node2 ~43.1MB、node3 ~26.5MB（测试结束后仍有 NATS stream 状态与 compaction 变化）；空闲基线均回到 3 连接 / 273 订阅（node1 宕机后 route 减少导致订阅基线降低）。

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

## 集群与故障演练结论

1. **3 节点 + MySQL R3 的 10k 业务链路可用**：连接/订阅 10k 全成功，Online 10k、direct method 600/600、delta/desired/update 接近 100% 成功；相对单节点 10k，连接阶段从 6.8s 拉长到约 18–20s，CONNECT p99 从 88ms 升到 1.05–1.11s，订阅 p99 从 0.8ms 升到 34–57ms，RSS 总量从 2.41GB 升到约 3.43GB，并出现 96 条 `Readloop >2s` 告警。
2. **单节点故障恢复符合 Raft 多数派预期**：`SIGKILL` node1 后 node2/node3 API 与 stream leader 持续可用，存活设备保持在线，存活设备 direct method 6/6 成功；node1 的 3,334 台设备在约 9.1–9.8s 内重连到 node2/node3，重连后 400/400 method 成功。
3. **集群启动与故障日志问题需后续修复**（本次测试绕过后记录）：
   - `waitForClusterReady` 用 `NumRoutes() >= len(routes)` 会被 route pool 连接数提前满足，三节点冷启动时可能让部分节点在全部 peer 就绪前启动 MQTT gateway；应按唯一远端 peer 判断（或用 Routez/等待全部 remote）。
   - 全新 MySQL 空库三节点同时启动时并发 AutoMigrate 会报 `Table 'thing' already exists` 并退出部分节点；需要迁移串行化/重试。
   - `clusterUser` 与不带凭据的 `routes` URL 组合会出现 route `Authorization Violation`；部署配置需带 route URL 凭据或显式关闭 route 认证。
   - 节点长时间宕机时存活节点每秒约 4 条 `Error trying to connect to route`（每节点本次约 580 条），日志噪音大；presence reconcile 在故障切换清理中出现少量 `key revision mismatch` 属于 CAS 重试可收敛的情况，但建议降低错误级别或重试。
4. 3 节点失败演练后磁盘占用：node1 约 35.5MB、node2 约 43.1MB、node3 约 26.5MB（测试结束 compaction 后）；10k 集群测试结束时约为 33.2 / 36.3 / 35.9MB。
