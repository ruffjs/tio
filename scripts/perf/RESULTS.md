# comqtt 接入压测结果（2026-11-28，本机 macOS）

记录 `/Users/liuyc/code/tio-feat_comqtt_nats`（commit `0ac612b`）在本机 8 核 macOS + MySQL 8 上的基线结果。工具用法见 [README.md](README.md)。

换机器、换版本或换 storage/protocol 配置后，建议新增一份日期报告，不要覆盖这里的结论。

## 环境

- 分支：`feat_comqtt_nats`，commit `0ac612b`
- 机器：macOS 15.7.4，8 核，24GB
- 数据库：MySQL 8.0.23（本地容器）
- tio 与压测端同机，`GOMAXPROCS=8`；服务端和压测端是两个进程
- 协议：`protocol.mode: dual`，`defaultEncoding: json`
- 设备：`CleanSession=true`，同一 Client ID，6 条 QoS 1 订阅
- 规则引擎：未启用
- storage：除特别说明外均为 `connector.mqttBroker.storage.type: none`
- 调参：`kern.ipc.somaxconn=4096`、`ulimit -n` 足够大；`portrange.first/hifirst` 按规模从 32768 扩到 16384（40k）和 4096（50k）

## 1. file/redis storage 在 5k/10k 不可用（历史结果）

> 以下数据来自 `startupRetainedHook` 之前的版本。当前分支启动时只读取一次 retained，之后订阅不再访问存储；这些数字不能代表当前版本，file/redis 需要重新压测。

comqtt 2.6.7 的订阅路径（历史版本）：

```text
processSubscribe
  -> publishRetainedToClient
    -> mergeRetainedMessagesFromRedis
      -> Hooks.StoredRetainedMessages
        -> badgerhold.Find
          -> gob.Decode
```

只要 storage hook 提供 `StoredRetainedMessages`，**每条 SUBSCRIBE** 都会扫描全部 retained 消息。设备数 N、retained 约 N 时，总成本约 `N × 6 × N`。

本机实测（file storage，MySQL，8 核）：

| 规模 | 结果 |
|---|---|
| 500 | 3.67s 全部完成 |
| 2,000 | 第一波就用了 71s |
| 5,000 | 5m11s，只有 2,512/5,000 完成 6 条订阅；CPU 峰值约 620%；badger 报 `Transaction Conflict` |

当时单节点、设备 `CleanSession=true` 的场景建议使用 `storage.type: none`。当前分支已通过 `startupRetainedHook` 改为启动时读取一次 retained，之后订阅使用本地 topic 索引；单节点可以重新评估 file/redis，但共享 Redis `keyPrefix` 的多进程部署仍不支持。上游通用修复见 [comqtt issue #199](https://github.com/wind-c/comqtt/issues/199)。

## 2. 10k 客户端同时断开重连的本机限制

macOS 单地址临时端口只有 16,384 个（即使调到 32768 起也只有 32,768 个）。10k 客户端断开后立刻重连，旧连接还在 TIME_WAIT，容易出现：

```text
dial tcp 127.0.0.1:11883: connect: can't assign requested address
```

这不是服务端容量问题。压测时用 `-storm-mode kick`，由服务端关闭连接；或者先调大端口范围/缩短 MSL，或者用 `-storm-wait` 等待 TIME_WAIT 释放。`kick` 模式会先调用 10k 次 `DELETE /api/v1/mqttBroker/clients/{id}`，这段耗时单独算在断开阶段，不计入重连恢复时间。

调参后复测（`kern.ipc.somaxconn=4096`，`portrange.first/hifirst=32768`）：

```text
10k client-mode storm（调参后，两次）: 10000/10000 连接并完成 6 条订阅，5.13s / 12.85s
未调参同场景:                        5462/10000，其余 can't assign requested address
```

所以 10k 客户端主动断开重连是可以跑通的，前提是先放开本机端口范围；`kick` 模式仍是无 sudo 权限时的备用方案。

## 3. NATS 出口的上行延迟

调参后复测（10k，`storage.type: none`，embedded NATS）：

| 配置 | 2,000 条 shadow 上行 | 说明 |
|---|---:|---|
| NATS 关闭 | 约 1.1s | 基线 |
| NATS 开启，JetStream 关闭 | 约 0.90s | 与基线相当 |
| NATS 开启，JetStream 开启（首次） | 约 4.42s | 新 store 首次突发有明显长尾 |
| NATS 开启，JetStream 开启（第二轮） | 约 0.72s | 预热后恢复 |

之前未调参时看到的 3.8–4.1s 不能直接归因于 NATS：调参后无 JetStream 的上行约 0.90s，JetStream 的 4.42s 只出现在新 store 的第一次突发，第二轮降到 0.72s。结论是 NATS 出口本身没有系统性 4 倍开销，但 JetStream 冷启动后的第一波上报需要预热或限速。

`Forward` 仍然是在 comqtt publish 路径上同步调用的，突发时值得继续观察长尾。

## 4. NATS 消费验证

10k 设备，2,000 台发布 `tio/{id}/data`，消费者订阅 `tio.>` 和 `$iothub.>`：

| 配置 | presence 收到 | data 收到 | 消费 p99 | data PUBACK p99 |
|---|---:|---:|---:|---:|
| NATS 开启，无 JetStream | 10,000（连接后）/ 30,000（风暴后） | 2,000 / 2,000 | 23.3ms | 23.9ms |
| NATS 开启，JetStream 开启 | 10,000 / 30,000 | 2,000 / 2,000 | 5.65ms | 3.98ms |

presence 数量与预期完全一致：10k 连接产生 10k 条，风暴断开+重连再产生 20k 条。data 也是 2,000/2,000，没有丢失。

同一轮里 shadow 上行仍有 4.07s 的长尾（无 JetStream 轮），但 2,000 条 data 的 PUBACK 只有 55ms、消费 p99 23ms；JetStream 轮 shadow 上行 1.15s、data 消费 p99 5.65ms。说明 **shadow 的 4s 长尾在 shadow/MySQL 路径，不是 NATS 转发**。

这里是 core NATS 实时消费。开启 JetStream 后消息同时写入 `TIO_MQTT` stream，可以用 JetStream pull/durable consumer 回放；本次没有实现 JS 回放消费者。

## 5. 路灯常规交互（lamp profile）

按 `slc-vdev` 的真实行为模拟：上线 Online、get shadow、完整 reported update、20% delta 后再次 update、300s 周期 devStatRpt、以及 direct method。

### 5,000 台（完整 300s 周期）

| 指标 | 结果 |
|---|---|
| 连接 + 6 订阅 | 4.73s，5000/5000 |
| Online `/indicators` | 5000/5000 |
| get shadow | 5000/5000 成功，timeout 0，p99 573ms |
| update shadow | 5000/5000 成功，p99 430ms |
| desired 20% | 1000/1000，delta 1000/1000 |
| delta→update | 1000/1000，p99 257ms |
| method | 100/100，p99 73ms |
| 周期 devStatRpt | 5000/5000，p99 5.5ms |

### 10,000 台（压缩周期：30s / 10%，hold 90s）

| 指标 | 结果 |
|---|---|
| 连接 + 6 订阅 | 12.18s，10000/10000 |
| Online `/indicators` | 10000/10000 |
| get shadow | **10000/10000 成功，timeout 0**，p99 661ms，max 1.49s |
| update shadow | 12000/12000 成功，p99 525ms |
| desired 20% | 2000/2000，delta 2000/2000 |
| delta→update | 2000/2000，p99 453ms |
| method | 200/200，p99 88ms |
| 周期 devStatRpt | 3000/3000（1000 台 × 3 波），p99 9.9ms |
| CPU / RSS | 峰值约 194% / 2.0GB |

压缩周期按 `ratio = interval / 300s` 保持整机群速率：30s / 10% 与 300s / 100% 都是约 33 条/秒。这样 hold 从 6 分钟降到 90 秒，不影响周期上报的总负载。

**没有复现生产的 get accepted 超时。** 生产 18:40–18:50 的 2,291 次 `Send accepted msg error` 在当前 comqtt 分支、10k/500 并发、生产同型 payload 下没有出现。说明该问题更可能来自当时运行的 NATS 分支或其他条件，而不是 comqtt 接入本身；需要与生产版本做对照才能确认。

## 6. Mochi MQTT + Redis + MySQL 对照（main 分支）

生产昨天运行的是 `main` 分支的 Mochi MQTT，storage 为 Redis，DB 为 MySQL。用同一个 `lamp` profile 在本机复测：

- main 分支：`4c120f8`
- Mochi：`mochi-mqtt/server/v2 v2.6.4`
- Redis：本地 `db-redis-1`，db 1
- MySQL：8.0.23
- storage：`connector.mqttBroker.storage.type: redis`
- 周期上报：`30s / 10%`，hold 90s（与 300s / 100% 总速率一致）

### 5,000 台

| 指标 | 结果 |
|---|---|
| 连接 + 6 订阅 | 10.71s，5000/5000 |
| get shadow | 5000/5000 成功，timeout 0，p99 571ms，max 3.37s |
| update shadow | 5000/5000 成功，p50 380ms，p99 666ms |
| desired 20% / delta | 1000/1000，delta 1000/1000，p99 221ms |
| method | 100/100，p99 75ms |
| 周期 devStatRpt | 1500/1500（500 台 × 3 波） |
| CPU / RSS | 峰值约 154% / 1.05GB |

### 10,000 台

| 指标 | 结果 |
|---|---|
| 连接 + 6 订阅 | 19.03s，10000/10000，60k 订阅 |
| get shadow | **10000/10000 成功，timeout 0**，p99 685ms，max 1.38s |
| update shadow | 12000/12000 成功，p50 387ms，p99 854ms |
| desired 20% / delta | 2000/2000，delta 2000/2000，p99 361ms |
| method | 200/200，p99 94ms |
| 周期 devStatRpt | 3397/3397（1000 台 × 约 3.4 波），p99 22.7ms |
| CPU / RSS | 峰值约 226% / 2.07GB |

### 对照结论

- Mochi 的 update 明显慢于 comqtt：p50 387ms vs 55ms，p99 854ms vs 525ms；连接 19s vs 12s。
- 但 **Mochi + Redis + MySQL 在本机 10k/500 并发下同样没有复现 get accepted 超时**。
- 本机是 loopback，生产是公网/蜂窝设备；生产 burst 约 27 台/秒，本机 10k 约 500 台/秒，纯吞吐压力更大却没超时。说明 get accepted 超时更可能与**远端链路 RTT、慢设备、半开连接**有关，而不是 broker/Redis/MySQL 的本地处理能力。
- 要复现，需要在压测端或网络层加入延迟/丢包/限速（例如 TCP 代理或 `dnctl`/`pfctl`），或者对比生产同时间段的设备侧 RTT。

## 7. 容量阶梯（comqtt + MySQL/SQLite，lamp profile）

用压缩周期（30s / 10%，hold 60–90s）逐级增加设备数，记录第一个出现失败的规模。

| 规模 | 连接+订阅 | get shadow | update shadow | delta | method | 周期上报 | CPU/RSS 峰值 |
|---:|---|---|---|---|---|---|---|
| 10,000 | 12.18s | 10000/10000，timeout 0 | 12000/12000 | 2000/2000 | 200/200 | 3000/3000 | 194% / 2.0GB |
| 15,000（pool 300，back_log 151） | 46.93s，16 auth fail | 14984/14984，timeout 0 | 17978/17978 | 2994/2994 | 299/299 | 4384/4384 | 208% / 2.6GB |
| 20,000 | 25.20s | 20000/20000，timeout 0 | 24000/24000 | 4000/4000 | 400/400 | 5698/5698 | 225% / 2.9GB |
| 30,000 | 55.66s | **29999/30000，timeout 1** | 36000/36000 | 6000/6000 | 600/600 | 13286/13286 | 248% / 3.1GB |
| 40,000（pool 120） | 121.84s | **39677/40000，timeout 323** | 39693/40000，timeout 307 | 7963/8000 | 800/800 | 32346/32346 | 229% / 3.3GB |
| 40,000（pool 300 + back_log 1000） | 122.44s | **39939/40000，timeout 61** | 47902/48000，timeout 98 | 7985/8000 | 800/800 | 30125/30125 | 263% / 3.3GB |
| 40,000（SQLite `:memory:`，4×10k） | — | **39997/40000，timeout 3** | 47997/48000，timeout 3 | 7998/8000 | 800/800 | 15058/15059 | 362% / 3.4GB |
| 50,000（SQLite `:memory:`，5×10k） | — | **50000/50000，timeout 0** | 59899/60000，timeout 101 | 9899/10000，fail 101 | 1000/1000 | 22103/22697 ack | 442% / 4.37GB |

40k 用 pool 120 时 get/update 各有约 0.8% 超时，delta 有 37 次 update 失败；把 MySQL 调到 `back_log=1000`、应用池 300 后，get timeout 323 → 61，update timeout 307 → 98，delta fail 37 → 15，MySQL 仍是 0 错误。改善明显，但 40k 仍未达到 100%。

剩余超时不是 MySQL 连接问题：40k 时服务端 CPU 约 263%、RSS 3.3GB，未饱和；单进程 40k paho 客户端本身可能已经成为瓶颈。要判断 40k+ 是服务端还是压测端先到极限，需要把生成器拆到多进程/多机，或者按生产到达速率放行连接。

SQLite `:memory:` 40k（4 个生成进程 × 10k）结果：get 39997/40000（3 次 timeout）、update 47997/48000（3 次 timeout）、delta 7998/8000（2 次失败）、method 800/800、周期上报 15058/15059，0 DB 错误；CPU 362%、RSS 3.4GB。相比 MySQL 40k 的 get 61 / update 98 / delta 15，SQLite 把 DB 相关的超时降到接近 0，说明 **40k 的主要瓶颈是 MySQL 连接/提交延迟，comqtt 本身可以承载 40k lamp 交互**。剩余 3/3/2 属于生成器/GC 级偶发；要严格 100%，可以跑 30k SQLite 或重复 40k。注意 SQLite 组用了 4 个生成进程，MySQL 组是单进程，进程数也影响结果。

SQLite `:memory:` 50k（5 个生成进程 × 10k，端口范围扩到 4096 起）结果：连接 50000/50000、订阅 300k、get 50000/50000（0 timeout）、method 1000/1000、0 DB 错误；但 update 59899/60000（101 timeout）、delta 9899/10000（101 次失败）。这 101 次 update timeout 基本都落在 delta 后的第二次 update（初次 50k update 全部成功），说明 **50k 的连接/get/首次上报都正常，瓶颈在并发 delta 写入**：10k 个 desired/delta 同时触发时，SQLite 单连接写入队列开始超时。CPU 442%、RSS 4.37GB，服务端资源仍未饱和，剩余压力来自 SQLite 单连接 + 5 个生成进程的 CPU 竞争。

MySQL 50k 对照没有跑完，而且结果明显不可用：5×10k、pool 300、back_log 1000 下，desired `PUT` 单次耗时 **276–308 秒**，get timeout 约 10%，update timeout 约 12–17%，delta update 失败 30–56%，服务端日志出现 `dial tcp 127.0.0.1:3306: i/o timeout`。运行中途取消，tio 进程最后只能用 SIGKILL 结束。说明 50k 的并发写入/desired 已经超过本机 MySQL 容器能力；50k 的 broker 容量应以 SQLite 结果为准。生产要支撑 50k，需要独立/更高 IOPS 的 MySQL、批量写入，或降低 delta 注入速率。

### MySQL 连接池是第一个瓶颈

- 20k / 15k 首轮使用 `maxOpenConns: 300` 时，MySQL `back_log` 只有 151，首波连接风暴出现 `invalid connection`：
  - 15k：16 次 `not authorized`（auth 查询失败）
  - 20k：4 次 auth 失败 + 184 次 presence `update conn error`
- 把应用连接池降到 **120（低于 back_log 151）**，同时设置：
  - `max_connections=1000`
  - `max_connect_errors=100000`
  - `thread_cache_size=100`
  - `innodb_buffer_pool_size=1G`
  - `FLUSH HOSTS`
  之后：
  - **20k 完全干净，0 DB 错误**
  - 30k 也 0 DB 错误，仅 1 次 get timeout
  - 40k 仍 0 DB 错误，但 get/update 出现约 0.8% 超时
- 结论：MySQL 是 lamp 场景下第一个需要调的组件。应用 `maxOpenConns` 不应超过 MySQL `back_log`，或者把 `back_log` 调大（需要重启 MySQL）。

`back_log` 是只读变量，运行时不能改。如果要用大于 151 的连接池，需要在 MySQL 配置中加：

```ini
[mysqld]
max_connections=1000
max_connect_errors=100000
back_log=1000
thread_cache_size=100
innodb_buffer_pool_size=1G
```

然后重启 MySQL。当前测试用应用池 120 + `back_log=151` 即可，不需要重启。

### 40k/50k 与端口范围

- macOS 临时端口最初是 `32768-65535`（32,768 个），30k 已接近上限；40k 需要 `first=16384`（49k），50k 需要 `first=4096`（61k）。
- **40k（SQLite `:memory:`）接近干净**：get 3/40,000、update 3/48,000、delta 2/8,000 次偶发，0 DB 错误，CPU 362%、RSS 3.4GB。
- **50k（SQLite `:memory:`）连接/get 全通过，但 delta 写入开始退化**：get 0 timeout、初次 update 全成功，delta 后的 update 有 101/10,000 超时；CPU 442%、RSS 4.37GB，服务端资源未饱和。
- 因此在本机 SQLite 单连接 + 单机生成器条件下：**40k 接近稳定上限，50k 是写入路径的边界**。要判断 50k+ 的真实 broker 上限，需要换 MySQL（更多连接/更低提交延迟）或把生成器拆到多机，并单独给 delta 写入做限速。

## 8. P0 优化验证：presence 批处理 + 客户端索引

代码改动：

- presence 事件不再 `go HandleLocalPresence` 一条一条写库，改为按 thingId 合并、每批最多 100 条、每 50ms flush 的批处理器。
- 失败只 requeue 当前批次（不再把整个 pending map 重新塞进事务），并退避 1s。
- 客户端在线状态增加 username 索引，`IsConnected`/`ClientInfo` 从 O(N) 变为 O(1)，`AllClientInfo` 从 O(N²) 变为 O(N)。

### 20k MySQL（2×10k，pool 300）

| 指标 | 结果 |
|---|---|
| 连接 / 订阅 | 20000/20000，120k 订阅 |
| get shadow | 20000/20000，timeout 0 |
| update shadow | 24000/24000，timeout 0 |
| delta | 4000/4000 |
| method | 400/400 |
| presence `batch update conn error` | **0** |
| `update conn error` / auth 失败 | 0 / 0 |

### 50k MySQL（5×10k，pool 300）

presence 批处理把 batch 错误从上一轮的 **约 18,000 次降到 41 次**，auth 失败 2 次；但 shadow/desired 写路径仍然打满 MySQL：

| 指标 | 结果 |
|---|---|
| get shadow | 约 3.6% timeout |
| update shadow | 约 9.3% timeout |
| delta | 约 28.7% 失败 |
| desired `PUT` | 2–3s（上一轮 276–308s） |
| CPU / RSS | 未饱和 |

结论：**P0 修掉了 presence 写库风暴，但 50k MySQL 仍受 shadow/desired 写路径限制**。50k 的 broker 容量仍以 SQLite 结果为准；生产 50k 需要独立/更高 IOPS 的 MySQL，或对 shadow/desired 写入做批量/限速。

### 50k MySQL：optimistic setState + desired 限速验证

在 P0 基础上再做两项：

- `setState` 去掉 `ExecWithTx`/`GetForUpdate`，改为 `Get + Update WHERE version`，版本冲突最多重试 3 次。
- 压测端 desired 限速：每进程 20 条/秒，5 个进程共 100 条/秒。

结果：

| 指标 | 结果 |
|---|---|
| desired `PUT` | 38–160ms（不再出现 276–308s） |
| get shadow | 约 3.5% timeout |
| update shadow | 约 12% timeout |
| delta | 约 38.7% 失败 |
| 周期上报 | p99 约 6–7s，fail 约 598 |
| presence batch 错误 / auth 失败 | 46 / 3 |
| 服务端 CPU/RSS | 未饱和 |

结论：**desired 限速解决了 PUT 长时间卡住，optimistic setState 去掉了行锁/长事务，但 50k 的 shadow 写吞吐仍然超过本机 MySQL 能力**。50k MySQL 不可用；需要在独立/更高 IOPS 的 MySQL 上复测，或把上限降到 40k 以下。测试脚本最后“卡住”是 wrapper 的 `wait` 把后台 tio 也等进去了，worker 实际都已完成，不是业务卡死。

### 40k MySQL：optimistic setState + desired 限速

4×10k，desired 每进程 20 条/秒（总 80 条/秒），optimistic `setState` + presence 批处理：

| 指标 | 结果 |
|---|---|
| 连接 / 订阅 | 40000/40000，240k 订阅 |
| get shadow | 40000/40000，**timeout 0**，p99 约 1.4s |
| update shadow | 47980/48000，timeout 20（0.04%） |
| delta | 7980/8000，fail 20（0.25%） |
| method | 800/800 |
| 周期上报 | sent 28386，ack 28069，fail 147（约 0.5%） |
| desired `PUT` | 235–656ms |
| presence batch / update conn / auth 错误 | 8 / 8 / 0 |
| CPU / RSS | 212% / 3.1GB |

结论：**40k MySQL 已经接近干净**，相比之前 40k 的 get 61 / update 98 / delta 15 明显改善。50k 仍然不可用（get 3.5% / update 12% / delta 38.7%）。当前本机 MySQL 的上界可以定为 **40k 左右**，50k 需要独立/更高 IOPS 的 MySQL。

### Benchmark 基线（Apple M2）

```text
BenchmarkPresenceBatcherSubmit-8   27.04 ns/op   0 B/op    0 allocs/op
BenchmarkIsConnected50k-8          13.99 ns/op   0 B/op    0 allocs/op
BenchmarkTopicAclOwnPublish-8      1060 ns/op   1168 B/op 22 allocs/op
BenchmarkTopicAclCrossThing-8      2152 ns/op   1425 B/op 28 allocs/op
BenchmarkParseTopic-8                34 ns/op     48 B/op  1 allocs/op
BenchmarkJSONUnmarshalShadow-8     5321 ns/op   5850 B/op 120 allocs/op  # encoding/json/v2
BenchmarkJSONV1UnmarshalShadow-8  11319 ns/op   6426 B/op 163 allocs/op  # encoding/json v1
BenchmarkCBORUnmarshalShadow-8     6672 ns/op   5832 B/op 160 allocs/op
```

`testing.B` 适合这些纯函数/组件；它不能替代 lamp 20k/50k 的 DB/连接级压测。JSON codec 已经使用 `encoding/json/v2`，同一 1.5KB shadow payload 下 v2 约是 v1 的 2.1 倍快、分配更少。`shadow/merge.go` 仍 import v1 只是为了 `json.Number` 类型判断，不做 encode/decode，切换 v2 对性能没有实际收益。

## 本机参考结果汇总

标注“调参后”的行对应 `kern.ipc.somaxconn=4096`、`ulimit -n` 足够大；10k/30k 用 `portrange.first=32768`，40k 用 16384，50k 用 4096。

| 配置 | 5,000 | 10,000 |
|---|---|---|
| file storage | 2,512/5,000 完成订阅，5m11s | 未跑（5k 已失败） |
| storage none（未调参） | 3.63s，5000/5000；客户端重连 2.54s | 6.59s，10000/10000；客户端重连仅 5,462/10,000（本机端口耗尽） |
| storage none（调参后） | 3.80s，5000/5000；客户端重连 2.89s | **8.1–15.5s，10000/10000；客户端重连 5.1–12.9s，两次均 100%** |
| storage none + NATS（调参后，无 JetStream） | — | 3.8–4.0s，10000/10000；客户端重连 8.9–9.4s；上行 2,000 条约 0.90–4.07s；0 丢弃 |
| storage none + NATS + JetStream（调参后） | — | 6.9–9.7s，10000/10000；客户端重连 5.7–6.2s；上行 2,000 条约 0.72–1.15s（首次 4.42s）；0 丢弃 |

调参后的 10k 跑了两轮：连接分别 8.1s / 15.5s，客户端断开重连分别 12.85s / 5.13s，两轮都是 10,000/10,000 完成 6 条订阅、0 丢弃。波次耗时抖动较大，单轮时间不要当成稳定值。其中一轮测了下行 p99 约 27ms、上行 p99 约 300ms；CPU 峰值约 382%，RSS 峰值约 2.5GB。

NATS 开启后的 10k：

- 无 JetStream：连接 3.82s，客户端重连 9.40s，下行 p99 约 8.7ms，上行 p99 约 279ms；CPU 峰值约 634%，RSS 峰值约 2.96GB。
- 开启 JetStream：连接 9.2–9.7s，客户端重连 5.71s，下行 p99 约 15.1ms；上行首次 4.42s、第二轮 0.72s；CPU 峰值约 452%，RSS 峰值约 2.87GB。
- 两种配置都是 10,000/10,000 连接和 60,000 订阅，0 丢弃。
- NATS 消费：2,000 条 data 全部收到（2,000/2,000），presence 10,000 条（连接后）/ 30,000 条（风暴后），消费 p99 5.65–23.3ms。

连接/重连时间与 NATS 关闭时的范围重叠，NATS 开关对建连耗时的差异被波次抖动掩盖；可稳定比较的是上行突发和 CPU/内存。

调参的主要收益是让 10k 客户端主动重连从 5,462/10,000 变为 100% 成功；连接耗时与未调参（6.59–8.63s）相比没有明显改善，仍在波次抖动范围内。

这些是本机 8 核、同机压测的数字，不能直接等同于 2 vCPU 生产环境；生产 2C 下 10k 的 CPU 和延迟会更差。

## 未覆盖

- NATS JetStream pull/durable consumer 回放
- 5k + NATS 组合
- 2 vCPU Linux 对照
- file storage 在调参后的复测（算法问题，预计仍失败）
- 多轮取中位数；当前 connect/storm 时间波动较大，建议后续每组跑 3 轮

## 8. NATS bridge 内存队列回归（2026-11-29）

分支 `feat_comqtt_nats`，内存队列实现（QoS>=1 入队，JetStream ack）。本机 8 核 macOS + MySQL 8.0.23（库 `tio_perf_queue`），10k 设备，embedded NATS + JetStream 开启，`storage.type: none`，队列默认 8192 条 / 16 MiB。为隔离 data 路径，使用 `-skip-downlink -skip-uplink -skip-storm`，只跑连接 + 2,000 条 data。

| 路径 | data 发送 | NATS 收到 | PUBACK p99 | 消费 p99 |
|---|---:|---:|---:|---:|
| QoS 0（core，`-data-qos 0`） | 2,000 | 2,000 | 4.05ms | 49.4ms |
| QoS 1（内存队列 + JetStream，`-data-qos 1`） | 2,000 | 2,000 | 12.65ms | 106.1ms |
| 2026-11-28 基线（QoS1 core，无队列，commit `0ac612b`） | 2,000 | 2,000 | 3.98ms | 5.65ms |

加大到 10,000 条 data（`-data-sample 10000`，仍隔离 data 路径）：

| 路径 | data 发送 | NATS 收到 | queue_full | PUBACK p99 | 消费 p99 |
|---|---:|---:|---:|---:|---:|
| QoS 0 core | 10,000 | 10,000 | 0 | 3.92ms | 111.4ms |
| QoS 1，队列 8192/16m（默认） | 10,000 | 8,372 | 1,628 | 9.78ms | 412.2ms |
| QoS 1，队列 20,000/64m | 10,000 | 10,000 | 0 | 19.02ms | 570.5ms |

- 默认队列在 ~52k msg/s 的 10k 集中突发下丢最旧 1,628 条，`queue_full` 计数与缺口一致；没有其他丢弃。
- 把队列放大到 20k 后不再丢，但消费 p99 从 412ms 升到 570ms，PUBACK p99 从 9.78ms 升到 19ms：吞吐瓶颈仍是单 worker 的同步 JetStream ack，队列只决定“丢还是等”。
- QoS 0 core 路径 10k 全部到达，PUBACK p99 与 2k 时一致（约 4ms）。

- QoS 0 与基线基本一致，说明 core 路径没有退化。
- QoS 1 全部 2,000 条到达，`bridge_queued=0`、`bridge_inflight=0`、无丢弃；队列能吸收突发并排空。
- 单 worker、单 inflight 的同步 JetStream ack 在 2,000 条集中突发（data 阶段 64ms，约 31k msg/s）下产生长尾：PUBACK p99 12.65ms、消费 p99 106ms。实际 QoS 1 event/OTA 上报速率远低于这个突发；如果这个长尾不可接受，需要引入有界 async inflight 窗口或批量发送（另行设计）。
- 本次没有重跑完整 downlink/uplink/storm 组合；上面的 2026-11-28 基线来自完整跑。
