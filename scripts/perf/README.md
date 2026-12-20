# scripts/perf

用于对 `nats` 分支（内嵌 NATS + MQTT gateway）执行路灯场景压测。压测端是独立 Go 程序，通过 paho 模拟设备；被测端是正常启动的 `tio` 进程。两者分开进程运行，避免争抢 GOMAXPROCS。

当前压测口径：

- 设备使用 MQTT 3.1.1、`CleanSession=true`
- 6 条路灯订阅统一由 `-sub-qos` 指定；本次 10k/50k 结果使用 **`-sub-qos 0`**
- 发布 QoS 保持 lamp 原始行为：Online / 周期 devStatRpt 为 QoS 1，get / update / method resp 为 QoS 0，方法下行由 superuser 以 QoS 1 发布
- broker 指标从内嵌 NATS 的 monitorPort `/varz` 读取，由 `-monitor` 指定

本机基线、环境和未解决项见 [RESULTS.md](RESULTS.md)。

## 前置条件

- Go 1.27（与仓库一致）
- 可在当前仓库构建 `tio` 和 `perf`
- 运行目录有可写权限；示例使用 SQLite `:memory:`，无需 MySQL
- `nats.yaml` 开启 `server.monitorPort`（示例为 18222）

## 构建与启动

```sh
cd /path/to/tio

# 构建 tio 和压测端
CGO_ENABLED=1 go build -o /tmp/tio-perf/tio ./cmd/tio
go build -o /tmp/tio-perf/perf ./scripts/perf

# 准备运行目录和配置
mkdir -p /tmp/tio-perf
cp scripts/perf/config.example.yaml /tmp/tio-perf/config.yaml
cp scripts/perf/nats.example.yaml /tmp/tio-perf/nats.yaml
# 按需修改端口、superUsers 密码等

# 启动（建议在已设置 ulimit 的 shell 中）
cd /tmp/tio-perf
nohup env GOMAXPROCS=8 ./tio > tio.log 2>&1 &
echo $! > tio.pid

# 确认 API 和 NATS monitor 就绪
curl -s -u admin:public http://127.0.0.1:19000/api/v1/mqttBroker/monitor/overview
curl -s http://127.0.0.1:18222/varz | head -c 200
```

`config.example.yaml` 使用 SQLite `:memory:` 和 `connector.natsConfigFile: ./nats.yaml`。`nats.example.yaml` 默认单节点 NATS、MQTT `11883`、NATS `14222`、monitor `18222`、`storeDir: ./data/nats/perf`。

## macOS 压测参数

`ulimit -n` 只对当前 shell 及其子进程生效，启动 `tio` 和 `perf` 的 shell 都需要设置：

```sh
ulimit -n 65536
```

10k 建议调大 listen backlog 和临时端口范围：

```sh
sudo sysctl -w kern.ipc.somaxconn=4096
sudo sysctl -w net.inet.ip.portrange.first=32768
sudo sysctl -w net.inet.ip.portrange.hifirst=32768
# 可选：仅在专用压测机上建议
sudo sysctl -w net.inet.tcp.msl=1000
```

50k 端口范围改成：

```sh
sudo sysctl -w net.inet.ip.portrange.first=4096
sudo sysctl -w net.inet.ip.portrange.hifirst=4096
```

恢复默认：

```sh
sudo sysctl -w kern.ipc.somaxconn=128
sudo sysctl -w net.inet.ip.portrange.first=49152
sudo sysctl -w net.inet.ip.portrange.hifirst=49152
sudo sysctl -w net.inet.tcp.msl=15000
```

无法调 `somaxconn` 时，可把单进程并发降到 `-concurrency 100` 并用较小 `-wave`，避免 128 的监听队列溢出；本次 10k r4 即使用 `-wave 1000 -concurrency 100`。

## 预置设备

```sh
# 10k
/tmp/tio-perf/perf -scenario seed -n 10000 -prefix lamp \
  -api http://127.0.0.1:19000 -api-user admin -api-pass public \
  -password perf-pass

# 50k
/tmp/tio-perf/perf -scenario seed -n 50000 -prefix lamp \
  -api http://127.0.0.1:19000 -api-user admin -api-pass public \
  -password perf-pass

# SQLite :memory: 重启后设备丢失，重启 tio 后需要重新 seed。
```

## 10k 压测（单进程，QoS0 订阅）

```sh
/tmp/tio-perf/perf -scenario all -profile lamp -sub-qos 0 \
  -n 10000 -prefix lamp -password perf-pass \
  -addr tcp://127.0.0.1:11883 \
  -api http://127.0.0.1:19000 -api-user admin -api-pass public \
  -super-user '$biz' -super-pass perf-biz \
  -monitor http://127.0.0.1:18222 \
  -wave 1000 -concurrency 100 \
  -delta-ratio 0.2 -method-sample 200 \
  -report-interval 30s -report-ratio 0.1 -hold 90s \
  -storm-mode kick \
  -pid "$(cat /tmp/tio-perf/tio.pid)" \
  -csv /tmp/tio-perf/10k.csv 2>&1 | tee /tmp/tio-perf/10k.log
```

## 50k 压测（5 个进程，每进程 10k）

按 README 的 50k 拆分方式，5 个进程同时运行；每个进程采样同一个 tio PID 并写独立 CSV。`-desired-rate 20` 为每进程 20 条/秒，合计约 100 条/秒 desired 写入。

```sh
cd /tmp/tio-perf
PID=$(cat tio.pid)
for k in 0 1 2 3 4; do
  offset=$((k * 10000))
  ./perf -scenario all -profile lamp -sub-qos 0 \
    -n 10000 -offset "$offset" -prefix lamp -password perf-pass \
    -addr tcp://127.0.0.1:11883 \
    -api http://127.0.0.1:19000 -api-user admin -api-pass public \
    -super-user '$biz' -super-pass perf-biz \
    -monitor http://127.0.0.1:18222 \
    -wave 2000 -concurrency 100 \
    -delta-ratio 0.2 -desired-rate 20 -method-sample 200 \
    -report-interval 30s -report-ratio 0.1 -hold 60s \
    -skip-storm -pid "$PID" \
    -csv "50k-k${k}.csv" \
    > "50k-k${k}.log" 2>&1 &
done
wait
```

50k 默认跳过风暴重连；需要验证风暴时用 10k 用例，或另行设计小规模重连轮次。50k 结束后不要立刻杀 tio，先观察日志和 presence 是否追平（本次压测发现存在积压）。

## lamp profile 行为

`-profile lamp` 按路灯设备真实交互执行：

1. CONNECT（`CleanSession=true`）+ 6 条 `-sub-qos` 订阅，校验每个 SUBACK granted QoS 等于 `-sub-qos`
2. 发布 `$iothub/user/things/{id}/indicators` QoS 1（Online）
3. 发布 `.../shadows/name/default/get` QoS 0，等待 `get/accepted`（`-get-timeout` 默认 5s）
4. 发布 `.../shadows/name/default/update` QoS 0 上报约 1.5KB reported
5. 按 `-report-interval` / `-report-ratio` 周期发布 `/indicators` devStatRpt（QoS 1）
6. 服务端按 `-delta-ratio` 注入 desired 变更，设备收到 delta 后再次 update
7. 服务端按 `-method-sample` 调 `getSysinfo`，设备收到 `methods/+/req` 后回复 `/resp`（QoS 0）

订阅 filter 为：

```text
$iothub/things/{id}/methods/+/req
$iothub/things/{id}/shadows/name/default/update/delta
$iothub/things/{id}/shadows/name/default/update/accepted
$iothub/things/{id}/shadows/name/default/update/rejected
$iothub/things/{id}/shadows/name/default/get/+
$iothub/things/{id}/ota/task
```

## 主要参数

| 参数 | 说明 |
|---|---|
| `-scenario seed\|all` | `seed` 通过 REST 批量预置 Thing；`all` 跑连接、lamp、可选风暴 |
| `-profile basic\|lamp` | 压测场景；路灯场景用 `lamp` |
| `-sub-qos` | 设备订阅 QoS（0/1/2），默认 1；路灯 QoS0 验证用 0 |
| `-n` / `-offset` / `-prefix` | 本进程设备数、起始序号、设备 ID 前缀 |
| `-password` | 设备密码（与 seed 一致） |
| `-addr` | MQTT 地址，默认 `tcp://127.0.0.1:11883` |
| `-api` / `-api-user` / `-api-pass` | REST API 地址和 Basic Auth |
| `-super-user` / `-super-pass` | 方法下行/超级用户凭据 |
| `-monitor` | 内嵌 NATS monitor 地址（读取 `/varz`） |
| `-wave` / `-concurrency` | 每波连接数和波内并发 |
| `-pid` / `-csv` | 采样 tio 进程资源并写 CSV |
| `-delta-ratio` / `-method-sample` | lamp desired 注入比例、method 抽样数 |
| `-report-interval` / `-report-ratio` | lamp 周期上报间隔与设备比例 |
| `-desired-rate` / `-desired-concurrency` | desired 注入速率/并发 |
| `-hold` | 稳态观察时间 |
| `-skip-storm` / `-storm-mode` / `-storm-wait` | 风暴重连控制；`kick` 用 REST 断开，`client` 客户端断开 |
| `-data-sample` / `-data-mode` / `-data-qos` | basic 场景的设备数据上报抽样 |
| `-nats-url` / `-nats-user` / `-nats-pass` | 可选 core NATS 消费观测；lamp 场景默认不依赖 |

## 输出怎么看

- `connect wave=...`：每波连接/订阅成功数及耗时；`connect latency` / `subscribe latency` 为 p50/p95/p99/max。
- `lamp online=...`、`lamp get ...`、`lamp update ...`、`lamp delta ...`、`lamp method ...`：路灯各环节计数、失败数和延迟。
- `desired sent=...` / `method invoked=...`：服务端注入结果。`method invoked` 中 HTTP 200 只表示 API 调用成功，**实际设备送达看 `lamp method recv/resp`**。
- `after_connect` / `after_hold` / `after_disconnect` / `after_reconnect` 的 `connected`、`subs`、`msgs_in`、`msgs_out`、`dropped`、`heap_mib` 来自 NATS `/varz`：
  - `connected` = `connections`
  - `subs` = `subscriptions`
  - `msgs_in` / `msgs_out` = `in_client_msgs` / `out_client_msgs`
  - `dropped` = `slow_consumers`
  - `heap_mib` = `/varz` 的 `mem`（MB）
  - `inflight` / `retained` / `threads` 在 NATS `/varz` 无对应字段，固定为 0
  - 单节点基线约为 3 条内部连接、95 条内部订阅；QoS0 订阅每台设备新增 6 条 core NATS 订阅，**不创建 MQTT JetStream consumer**
- `thing is offline` / `publish presence event via MQTT` / `update local presence` 等日志需在 tio 日志中单独检查；它们可能表明 presence 写入未追平，而非真实断线。

## 已知限制

- SQLite `:memory:` 单连接只适合单机验证；多实例或生产同型数据量请改用 MySQL。
- `-profile lamp` 当前不会执行 `-skip-downlink` / `-skip-uplink` 分支，且 `-data-sample` / `-nats-url` 主要用于 basic 场景。
- 50k 结果暴露出 presence 串行写 KV + 同步 MQTT presence 发布在集中连接时追平慢；见 [RESULTS.md](RESULTS.md) 的 50k 部分。
- 50k 默认未包含风暴重连（README 命令使用 `-skip-storm`）。
