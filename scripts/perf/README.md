# scripts/perf

用于验证 comqtt 接入层在 5,000 / 10,000 台设备下的连接、订阅、下行、上报和集中重连能力。

压测端是一个独立的 Go 程序，通过 paho 模拟设备；被测端是正常启动的 `tio` 进程。两者分开进程运行，避免同进程争抢 GOMAXPROCS。

本机基线、根因分析和完整结果见 [RESULTS.md](RESULTS.md)。本文只保留工具用法、参数和已知限制。

10k Linux 基线、弱网、重启和 SQLite 对照见 [Phase 1 Linux 验证记录](../../docs/2026-12-03-linux-phase1-validation.md)。

## 前置条件

- Go 1.27（与仓库一致）
- MySQL 8（生产同型；SQLite 单连接在设备数上来后会先卡在 DB 排队）
- 从当前分支构建的 `tio` 二进制
- 本机压测时，先按下面的 macOS 参数调整

## macOS 压测参数

### 必调

`ulimit -n` 只对当前 shell 生效，必须在**启动 tio 和压测端的同一个 shell** 里设置；`nohup` 会继承：

```sh
ulimit -n 65536
ulimit -n          # 确认
ulimit -Hn         # 硬限制不够时先调硬限制，可能需要 sudo
```

macOS 默认 `kern.ipc.somaxconn=128`，这是 listen backlog。10k 设备集中连接时 128 很容易造成握手排队或超时，**比端口范围更关键**：

```sh
sudo sysctl -w kern.ipc.somaxconn=4096
```

默认临时端口范围是 `49152-65535`，只有 16,384 个。按设备规模调整 `first`（`last` 保持 65535）：

| 设备数 | `portrange.first` | 可用端口 |
|---:|---:|---:|
| 10k | 32768 | 32,768 |
| 40k | 16384 | 49,152 |
| 50k | 4096 | 61,440 |

```sh
# 例如 50k
sudo sysctl -w net.inet.ip.portrange.first=4096
sudo sysctl -w net.inet.ip.portrange.hifirst=4096
```

`hifirst` 是“高优先级端口范围”的起点，普通 TCP 客户端不依赖它；和 `first` 设为同一个值即可。注意不要把 `first` 设到已占用服务端口以下的范围。

### 可选

10k 台“客户端同时断开后立刻重连”会消耗大量 TIME_WAIT 端口。可以把 MSL 从默认 15000ms 调到 1000ms，让 TIME_WAIT 约 2 秒后释放：

```sh
sudo sysctl -w net.inet.tcp.msl=1000
```

这是系统级参数，会影响本机所有 TCP 连接，**只建议在专用压测机上改**。更稳妥的做法是压测时使用 `-storm-mode kick`（见下文），让服务端主动关闭连接，避免客户端端口进入 TIME_WAIT。

其他建议：

- 确认 `kern.maxfiles` / `kern.maxfilesperproc` 不低于 `ulimit -n`；本机默认分别是 184320 / 92160。
- MySQL：应用 `maxOpenConns` 不要超过 `back_log`（`back_log=151` 时用 120）；要开 300 连接池，需要把 `back_log` 调到 1000 并重启 MySQL，同时 `max_connections` 至少 1000。
- 以上 `sysctl -w` 都是临时的，重启后恢复。需要持久化时写入 `/etc/sysctl.conf` 或用一个 LaunchDaemon 在启动时执行。

## 准备 tio

```sh
cd /path/to/tio-feat_comqtt_nats

# 构建 tio 和压测端
CGO_ENABLED=1 go build -o /tmp/tio ./cmd/tio
go build -o /tmp/perf ./scripts/perf

# 准备运行目录和配置
mkdir -p /tmp/tio-perf
cp scripts/perf/config.example.yaml /tmp/tio-perf/config.yaml
# 按需修改 MySQL 账号、端口、超级用户密码

# 启动（在已经设置好 ulimit 的 shell 中）
cd /tmp/tio-perf
nohup /tmp/tio > tio.log 2>&1 &
echo $! > tio.pid

# 等 API 就绪
curl -s -u admin:public http://127.0.0.1:19000/api/v1/mqttBroker/embed/stats
```

`config.example.yaml` 的关键点：

- `connector.mqttBroker.storage.type: none`
  历史版本的 comqtt 在存在 storage hook 时，每次 SUBSCRIBE 都会通过 `StoredRetainedMessages` 全量扫描 retained 并解码；那次压测因此使用 `none`。当前 comqtt 已包含上游 PR #200 的修复，单节点存储在启动时加载 retained，订阅从本地 topic 索引回放。详见 [PATCHES.md](../../PATCHES.md)。file/redis 是否满足目标规模需要重新压测；每个 broker 应使用独立的 Redis DB 或 `keyPrefix`。
- `log.level: info`
  与生产一致；调试时可临时改成 `warn` 降低日志量，但会改变结果口径。
- `pprof.enabled: true`
  出现异常时可抓 CPU/heap/goroutine。
- `nats` 默认关闭
  需要测可选出口时再打开，见下文。

## 压测

### 1. 预置设备

通过 REST 批量创建 Thing（同时创建 shadow 和 conn_status）：

```sh
/tmp/perf -scenario seed -n 5000 -prefix lamp \
  -api http://127.0.0.1:19000 -api-user admin -api-pass public \
  -password perf-pass
```

10k 就把 `-n` 改成 10000。重复跑之前先清空 MySQL 数据库和 comqtt 数据，否则会因 Thing 已存在而失败。

### 2. 跑全链路

5k：

```sh
PID=$(cat /tmp/tio-perf/tio.pid)
/tmp/perf -scenario all -n 5000 -prefix lamp \
  -wave 2000 -concurrency 512 \
  -downlink-sample 256 -uplink-sample 1000 -uplink-concurrency 128 \
  -storm-mode kick -pid "$PID" -csv /tmp/perf-5k.csv
```

10k：

```sh
/tmp/perf -scenario all -n 10000 -prefix lamp \
  -wave 2000 -concurrency 512 \
  -downlink-sample 256 -uplink-sample 2000 -uplink-concurrency 128 \
  -storm-mode kick -pid "$PID" -csv /tmp/perf-10k.csv
```

只关心连接/订阅时可以加 `-skip-downlink -skip-uplink -skip-storm`。

### 3. 开 NATS 出口

在 `config.yaml` 增加（并保持 `storage.type: none`）：

```yaml
nats:
  enabled: true
  mode: embedded
  jetStream:
    enabled: false
  server:
    serverName: tio-perf
    port: 14222
    monitorPort: 0
```

重启 tio 后跑同样的压测。打开 JetStream 时把 `jetStream.enabled` 改为 `true`，并按需设置 `storeDir` / `maxMsgs` / `maxBytes`。

### 4. 验证 NATS 消费

压测端内置一个 NATS 消费者，连接 embedded NATS 后订阅 `tio.>` 和 `$iothub.>`，统计 presence、设备数据和消费延迟：

```sh
PID=$(cat /tmp/tio-perf/tio.pid)
/tmp/perf -scenario all -n 10000 -prefix lamp \
  -wave 2000 -concurrency 512 \
  -downlink-sample 256 -uplink-sample 2000 -uplink-concurrency 128 \
  -data-sample 2000 -data-qos 1 \
  -nats-url nats://127.0.0.1:14222 \
  -nats-user '$biz' -nats-pass perf-biz \
  -storm-mode client -pid "$PID"
```

注意：

- `shadow`、`method`、`ntp` 等属于控制面，按设计**不会**转发到 NATS。要验证出口数据，用 `-data-sample` 让设备发布 `tio/{id}/data`（simple）或 `$iothub/user/things/{id}/property`（legacy）。
- 消费者订阅 `tio.>` 和 `$iothub.>` 两个 subject；NATS 的 `>` 不匹配 `$` 开头的 subject，所以不能只订阅 `>`。
- `-nats-url` 不填时消费者不启动，原有压测行为不变。
- 这是 core NATS 实时订阅。开启 JetStream 后消息同时写入 `TIO_MQTT` stream，可以用 JetStream pull/durable consumer 回放；本次没有实现 JS 回放消费者。

### 5. 路灯常规交互（lamp profile）

`-profile lamp` 按路灯设备 `slc-vdev` 的真实交互执行：

1. CONNECT + 6 条订阅
2. `$iothub/user/things/{id}/indicators` QoS 1 发 Online
3. `.../shadows/name/default/get` QoS 0 取 shadow，等待 `get/accepted`（5s 超时）
4. `.../shadows/name/default/update` QoS 0 上报完整 reported（约 1.5KB，生产同型 payload）
5. 周期向 `/indicators` 发 `devStatRpt` QoS 1
6. 收到 `update/delta` 后应用并再次上报
7. 收到 `methods/+/req` 后向 `methods/{name}/resp` 回应

服务端侧会注入：

- `PUT /api/v1/things/{id}/shadows/default/state/desired`，按 `-delta-ratio` 抽样触发 delta
- `POST /api/v1/things/{id}/methods/getSysinfo`，按 `-method-sample` 抽样调用方法

10k 压缩运行示例：

```sh
/tmp/perf -scenario all -profile lamp -n 10000 -prefix lamp \
  -wave 2000 -concurrency 500 \
  -delta-ratio 0.2 -method-sample 200 \
  -report-interval 30s -report-ratio 0.1 \
  -hold 90s -skip-storm
```

50k 用多进程拆分（每个 10k，`-offset` 区分设备段）：

```sh
for k in 0 1 2 3 4; do
  /tmp/perf -scenario all -profile lamp -n 10000 -offset $((k*10000)) -prefix lamp \
    -wave 2000 -concurrency 100 -delta-ratio 0.2 -desired-rate 20 -method-sample 200 \
    -report-interval 30s -report-ratio 0.1 -hold 60s -skip-storm &
done
wait
```

周期上报的压缩规则：保持整机群速率不变。

```text
生产: N 台 / 300s
压缩: N × ratio / interval
=> ratio = interval / 300s
```

例如 `30s / 10%` 与 `300s / 100%` 的总速率相同；`-hold 90s` 可以看到 3 波。需要严格逐设备 300s 语义时，保留一小轮 `300s / 1.0` 的参考运行。

## 参数说明

| 参数 | 说明 |
|---|---|
| `-scenario seed\|all` | `seed` 只预置设备；`all` 跑连接、下行、上报、重连 |
| `-n` | 本进程设备数 |
| `-offset` | 本进程第一个设备序号，用于多进程拆分 |
| `-prefix` / `-password` | 设备 ID 前缀和密码 |
| `-addr` | MQTT 地址，默认 `tcp://127.0.0.1:11883` |
| `-api` / `-api-user` / `-api-pass` | REST API 地址和 Basic Auth |
| `-super-user` / `-super-pass` | 下行发布用的超级用户，默认 `$biz` |
| `-wave` | 每波连接多少台 |
| `-concurrency` | 每波内并发连接/订阅数 |
| `-downlink-sample` | 抽多少台做 method 下行 |
| `-uplink-sample` / `-uplink-concurrency` | 抽多少台做 shadow reported 上报及并发 |
| `-storm-mode kick\|client` | `kick` 由服务端主动断开（推荐，避免本机端口耗尽）；`client` 客户端主动断开 |
| `-storm-wait` | 断开后等待多久再重连，默认 0 |
| `-nats-url` / `-nats-user` / `-nats-pass` | NATS 消费者地址和凭据；不填则不启动消费者 |
| `-data-sample` | 抽多少台发布可被 NATS 转发的设备数据 |
| `-data-qos` | `-data-sample` 的发布 QoS，默认 1；`0` 测协议路径，`1` 测可靠队列 |
| `-data-mode` | 数据 topic：`simple`（`tio/{id}/data`）或 `legacy`（`$iothub/user/things/{id}/property`） |
| `-profile` | `basic` 或 `lamp`；`lamp` 执行路灯常规交互 |
| `-get-timeout` | lamp get/update 等待 accepted 的超时，默认 5s |
| `-report-interval` / `-report-ratio` | lamp 周期上报周期和参与设备比例 |
| `-delta-ratio` | lamp 触发 desired 变更的设备比例，默认 20% |
| `-method-sample` / `-method-concurrency` | lamp 方法调用抽样数和并发 |
| `-desired-concurrency` | lamp desired 变更并发 |
| `-desired-rate` | lamp 每进程 desired 变更速率（条/秒），0 表示不限速 |
| `-hold` | lamp 稳态观察时间，默认 6m |
| `-pid` / `-csv` | 采样 tio 进程 CPU/RSS 和 broker stats，写 CSV |
| `-skip-downlink` / `-skip-uplink` / `-skip-storm` | 跳过对应阶段 |

每台设备订阅 6 条 QoS 1 filter：

```text
$iothub/things/{id}/methods/+/req
$iothub/things/{id}/shadows/name/default/update/delta
$iothub/things/{id}/shadows/name/default/update/accepted
$iothub/things/{id}/shadows/name/default/update/rejected
$iothub/things/{id}/shadows/name/default/get/+
$iothub/things/{id}/ota/task
```

## 输出怎么看

- `connect wave=...`：每波连接/订阅成功数和耗时。
- `connect latency` / `subscribe latency`：p50/p95/p99/max。
- `after_connect` / `after_downlink` / `after_uplink`：comqtt 的 `clients_connected`、`subscriptions`、收发消息数、丢弃数、inflight、goroutines、heap。
- `downlink sent=...`：method 下行送达率和延迟。
- `uplink sent=...`：shadow reported 从 publish 到收到 `update/accepted` 的端到端延迟。
- `data sent=...`：设备发布 `tio/{id}/data` 的 PUBACK 延迟。
- `lamp online=... get ... update ... delta ... method ...`：路灯 profile 的 Online、get、update、delta、method 和周期上报统计；重点看 `get timeout`。
- `desired sent=...` / `method invoked=...`：服务端注入的 desired 变更和方法调用结果。
- `nats_received ...`：NATS 消费者收到的数据条数、presence 条数、字节数和端到端延迟；`after_data` 的 `data` 应等于 `data expected`。
- `storm ...`：断开、重连、订阅完成数和恢复耗时。
- CSV 列：`time,cpu,rss_kb,connected,subscriptions,msgs_in,msgs_out,dropped,inflight,threads,heap_mib`。

注意 `clients_total` 在 `CleanSession=true` 下不直接等于在线数，判断在线用 `clients_connected`。

## 已知限制

- **历史限制：comqtt 2.6.7 的 file/redis storage 在 5k/10k 曾不可用。** 该结果来自 per-subscribe 全量扫描 retained 的版本；当前分支在启动时恢复 retained，订阅从本地 topic 索引回放。file/redis 是否满足目标规模需要重新压测。
- **10k 客户端同时断开重连需要先调大 macOS 端口范围**，否则会 `can't assign requested address`；无 sudo 时用 `-storm-mode kick`。调参后 10k client-mode 重连 100% 成功。
- **NATS 出口没有系统性 4 倍开销。** shadow 上报的 4s 长尾在 shadow/MySQL 路径；JetStream 新 store 的第一波上报有冷启动长尾，建议预热或限速。
- **NATS 消费已验证。** 2,000 条 data 全部收到，presence 数量与预期一致，消费 p99 5.65–23.3ms。
- **Mochi + Redis + MySQL 已对照。** `main` 分支 10k/500 并发下 get shadow 10,000/10,000 成功、timeout 0；生产 2,291 次 get accepted 超时未在本机 loopback 复现，更可能与远端 RTT/慢设备有关。
- **lamp 容量：20k 干净，30k 1 次 get timeout，40k 接近干净，50k delta 写入开始退化。** SQLite `:memory:` + 4 个生成进程时 40k 只有 3 次 get/3 次 update/2 次 delta 偶发；50k 连接/get 全部成功，但 10k 个 delta 触发后有 101 次 update 超时（初次 50k update 全成功），说明瓶颈在并发 delta 写入/SQLite 单连接，不是连接或 get。50k 需要把 `portrange.first` 调到 4096。详见 [RESULTS.md](RESULTS.md)。
- **本机 MySQL 上界约 40k。** P0 presence 批处理 + optimistic `setState` + desired 限速（80–100 条/秒）后，40k 达到 get timeout 0、update 20/48k、delta 20/8k、周期 fail 约 0.5%；50k 仍有 get 3.5% / update 12% / delta 38.7% 超时。50k 的 broker 容量应以 SQLite 结果为准；生产 50k 需要独立/更高 IOPS 的 MySQL、批量写入或降低 delta 速率。

完整数据、环境、CPU/RSS 和未覆盖项见 [RESULTS.md](RESULTS.md)。

## 排错

- `not Authorized`：设备 ID/密码与 MySQL 中的 Thing 不一致，或没有先 seed。
- `subscribe timeout`：先看启动日志是否成功加载 retained；file/redis 已改为启动读取一次。再看 badger/Redis 启动读取耗时和是否存在共享 `keyPrefix` 的多进程。
- `can't assign requested address`：本机端口耗尽，见 [RESULTS.md](RESULTS.md) 或本文 macOS 参数。
- 连接建立慢但 CPU 不高：检查 `kern.ipc.somaxconn`、`ulimit -n` 和 MySQL 连接池。
- 需要定位 CPU：`curl -o cpu.pprof 'http://127.0.0.1:16060/debug/pprof/profile?seconds=5'`，再 `go tool pprof -top /tmp/tio cpu.pprof`。
