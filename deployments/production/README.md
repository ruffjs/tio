# `tio` 万级设备生产部署与 Linux 验收基线

## 1. OS 与系统服务配置

- **内核参数**（[99-tio-sysctl.conf](./99-tio-sysctl.conf)）：
  - `fs.file-max = 262144`、`net.core.somaxconn = 4096`、`net.ipv4.tcp_max_syn_backlog = 4096`
  - 部署：`sudo cp 99-tio-sysctl.conf /etc/sysctl.d/ && sudo sysctl --system`
- **Systemd 与句柄/停机预算**（[tio.service](./tio.service)）：
  - `LimitNOFILE=65536`（保证 `ulimit -n >= 65536`）
  - `TimeoutStopSec=30s`（覆盖 10s HTTP 停机、10s `presenceBatcher` 刷盘与 10s NATS bridge 排空）

## 2. MySQL 参数约束

- **配置文件**：[mysql-tio.cnf](./mysql-tio.cnf)
  - `max_connections = 1000`、`back_log = 1000`
  - **连接池约束**：应用 `db.mysql.maxOpenConns` 必须严格小于 MySQL `back_log`：
    - 若 MySQL 保持默认 `back_log=151`，应用连接池须控制在 `<= 120`；
    - 如需单节点或集群合计配置 `300` 连接池，须先在 MySQL 生效 `back_log=1000` 并重启 MySQL。

## 3. NATS JetStream 留存配置

- 在 [deployments/nats-cluster/configs](../nats-cluster/configs) 与生产配置中显式设置 `nats.jetStream.maxBytes`、`nats.jetStream.maxAgeSeconds` 与 `replicas`（单机嵌入式下 `maxBytes <= maxStore`）。
- 若 `maxBytes`、`maxAgeSeconds`、`maxMsgs` 全为 `0`，`tio` 启动时会在 `ensureStream()` 输出告警日志，提醒避免写满 `maxStore` 导致拒写。

## 4. Prometheus 监控与告警

- 核心指标由 `/metrics` 暴露（定义见 [metrics.go](../../metrics/metrics.go)，MQTT 指标由 [monitor.go](../../connector/mqtt/monitor/monitor.go) 周期同步）：
  - `bridge_dropped_total`、`bridge_queued`、`bridge_inflight`
  - `mqtt_broker_clients_connected`、`mqtt_broker_inflight_messages`
  - `go_goroutines`、`process_resident_memory_bytes`、`tio_db_errors_total`
- 告警规则模板见 [tio-alerts.yaml](./tio-alerts.yaml)。

## 5. Linux 预发环境压测验收流程

在 2–4 vCPU 目标规格 Linux 主机上按以下顺序完成最终上线前验收：

1. **2–4 vCPU 10k `lamp` 全链路基线**：
   - 使用 [scripts/perf](../../scripts/perf/README.md) 对 10,000 设备运行 `lamp` 模型（周期上报 + `get`/`update`/`delta`/`method`）。
   - 核验 `bridge_dropped_total == 0`、`tio_db_errors_total == 0`、无异常 goroutine/RSS 爬升。
2. **公网弱网与慢设备仿真（`tc netem`）**：
   - 使用 [netem-linux.sh](../../scripts/perf/netem-linux.sh) 注入 200ms ± 50ms 延迟与 2% 丢包：
     ```bash
     sudo ./scripts/perf/netem-linux.sh apply eth0 200ms 50ms 2%
     ```
   - 复跑 `scripts/perf`，观察 `mqtt_broker_messages_dropped_total`、`comqtt` 日志是否出现阻塞或内存持续攀升；测试完成后执行 `sudo ./scripts/perf/netem-linux.sh clear eth0`。
3. **JetStream Durable Pull Consumer 5 分钟断流恢复演练**：
   - 保持 10k `lamp` 上行流量运行，停止外部业务 Pull Consumer 持续 5 分钟让消息在 `TIO_MQTT` 积压，随后重启消费端观察追赶速率、`bridge_queued` 与 `bridge_inflight` 是否平稳无反压、`bridge_dropped_total == 0`。
