# NATS lamp 压测结果（2026-12-20，macOS）

记录 `nats` 分支单节点内嵌 NATS 2.15.3 在路灯 QoS0 订阅场景下的 10k/50k 结果。工具用法见 [README.md](README.md)。

## 环境与口径

- 仓库基线：`nats` 分支 `6f61de8`，加上本次验证的 `$JS.FC.>` 权限修复与 `reconcile` 扫描不持 `presenceMu` 修改
- 机器：macOS arm64，8 核，24GB（Darwin 24.6）
- tio：SQLite `:memory:`，`GOMAXPROCS=8`，单节点内嵌 NATS 2.15.3，pprof 开启
- 设备：`CleanSession=true`，MQTT 3.1.1，6 条 **QoS 0** 订阅
- 发布 QoS 保持 lamp 原设置：Online/devStatRpt QoS 1，get/update/method resp QoS 0，方法下行 superuser 发布 QoS 1
- 压测端与 tio 同机，独立进程；`sysctl`：`kern.ipc.somaxconn=4096`、`portrange.first=4096`、`hifirst=4096`、`tcp.msl=1000`，`ulimit -n 65536`
- 10k：`-wave 1000 -concurrency 100`，`-report-interval 30s -report-ratio 0.1`，`-delta-ratio 0.2 -method-sample 200`，`-hold 90s`，含一轮 `kick` 风暴
- 50k：5 个 perf 进程，每进程 `-n 10000 -offset k*10000`，`-wave 2000 -concurrency 100`，`-desired-rate 20`（合计约 100/s），`-hold 60s`，`-skip-storm`

## 10k 结果

### 关键修复过程

| 轮次 | 代码状态 | 主要现象 |
|---|---|---|
| 初始 | 无 `$JS.FC.>` 权限；`reconcile` 持 `presenceMu` 扫描 KV | 17 次 `$JS.FC.KV_TIO_PRESENCE.*` Publish Violation；direct method 190/200，10 次 `thing is offline` |
| r3 | 增加 `$JS.FC.>` 权限 | 权限报错 0；direct method 198/200，2 次 `thing is offline`；probe 显示 presence 记录在方法调用时刻才追平 |
| r4 | `reconcile` 扫描 KV 不再持 `presenceMu` | 全部通过：direct method 200/200，`thing is offline` 0，权限报错 0 |

### 10k 最终结果（r4）

| 项目 | 结果 |
|---|---|
| 连接/订阅 | 10,000/10,000，0 连接失败、0 订阅失败；总耗时 9.014s |
| CONNECT 延迟 | p50 29.9ms / p95 85.9ms / p99 119.1ms / max 220.3ms |
| 6 条 QoS0 订阅 | 全部 SUBACK granted QoS=0；p50 0.2ms / p95 1.85ms / p99 5.4ms / max 26.7ms |
| NATS 计数 | 连接 10,004（基线 3 + 设备 + 采样）；订阅 60,096（基线 95 + 60,000） |
| Online indicators | 10,000/10,000 |
| get shadow | 10,000/10,000，timeout/rejected 0；p99 115.2ms |
| reported update | 10,000/10,000；p50 11.9ms / p95 53.3ms / p99 81.3ms |
| desired | 2,000/2,000；总耗时 0.995s，p99 116.9ms |
| delta | 2,000/2,000 收到且 update 成功；p99 81.0ms |
| 周期 devStatRpt | 90s 内 3,000/3,000 ACK；p99 8.3ms |
| direct method | HTTP 200 共 200 次，设备 recv/resp **200/200** |
| 风暴重连（kick） | 断开 10,000/10,000（4.9s），重连+订阅 10,000/10,000（10.3s），0 失败 |
| 资源 | CPU 峰值 527%，RSS 峰值约 3.04GB；结束后连接回到 3、订阅回到 95、slow_consumers 0 |
| 日志异常 | 无 `Publish Violation`、无 `thing is offline`、无 presence 写超时 |

## 50k 结果

5 个 perf 进程同时运行，wall time 约 5m56s（其中连接阶段约 3m01s、desired 限速阶段约 1m40s、hold 60s）。

| 项目 | 汇总结果 |
|---|---|
| 连接/订阅 | 50,000/50,000，0 连接失败、0 订阅失败；总连接阶段约 3m01s |
| CONNECT 延迟（各进程） | p50 539–546ms / p95 1.85–1.87s / p99 2.69–2.84s / max 5.05–5.68s |
| 订阅延迟（各进程） | p50 0.63–0.65ms / p95 15–20ms / p99 44–61ms |
| NATS 计数（连接完成后） | 连接 50,003；订阅 300,095（基线 95 + 300,000） |
| Online indicators | 50,000/50,000 |
| get shadow | 49,977/50,000，23 次 timeout（0.046%） |
| reported update | 59,996/60,000，4 次 timeout（0.0067%） |
| desired | 10,000/10,000，0 失败；每进程 p99 约 503–538ms |
| delta | 10,000/10,000 收到且 update 成功，失败 0 |
| 周期 devStatRpt | 各进程 sent/ack 基本相等（少量在途），fail 0 |
| direct method | HTTP 200 共 1,000 次；设备实际 recv/resp 仅 **377/1,000**，623 次服务端报 `thing is offline`（各 10k 区间约 123–126 次） |
| 资源 | CPU 峰值 458.7%，RSS 峰值约 4.56GB，`/varz` mem 约 4.64GB |
| 结束后观察 | perf 退出后 tio 仍在处理积压 presence：出现 `publish presence event via MQTT ... timeout`、`publish retained presence via MQTT ... timeout`、`update local presence ... get presence stream: context deadline exceeded`；采样到 `slow_consumers=1` |

50k 日志中 `$JS.FC.>` Publish Violation 为 0，但 `thing is offline` 623 次；按 device 序号每 10k 段分布均匀（123–126），说明不是某一进程或固定设备段，而是集中连接期间 presence 处理能力不足，导致 IsConnected 读取 presence KV 时大量设备尚未写入。GET/UPDATE 的少量超时也与该阶段后台 presence 任务及 SQLite 单连接压力一致，需要进一步分离验证。

## 结论

1. **连接/订阅与 MQTT 数据面**：QoS0 订阅 50k 连接、订阅、Online、delta、desired 均成功；MQTT gateway 路径已可支撑 50k 单节点规模。
2. **`$JS.FC.>` 权限缺失已修复**：`kv.Keys()` watcher 流控回复不再被拒。
3. **presence 是当前 50k 主要瓶颈**：`handleConnectEvent` 串行处理且 `trySyncLocalPresence` 在 `presenceMu` 内做多次 JetStream API 调用、同步发 2 条 MQTT presence 消息；即使 `reconcile` 慢扫描已移出锁，50k 集中上线仍会在 direct method 阶段造成大量 `thing is offline`，压测结束后仍有 presence 积压和超时。
4. **后续修复建议**（按优先级）：
   - 将 `publishMqttPresence` 移出 `presenceMu`，使用有序异步队列，避免单条 MQTT 发布阻塞所有设备上线；
   - 降低每台设备 presence 写入的 JetStream API 次数（减少重复 `presenceStreamEpoch`、评估批量或本地连接索引）；
   - 复测 10k/50k 并观察 `thing is offline`、presence MQTT 发布超时和 `slow_consumers` 是否归零。
5. **未做项**：50k 未跑风暴重连；`IsConnected` 本机连接快路径会改变现有测试的 presence 语义，未保留。
