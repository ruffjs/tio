# Phase 1 Linux 验证记录（2026-12-03）

单节点 `tio` 在文件型 SQLite 下完成了外置和内嵌 NATS 两种模式的 10k 基线、弱网、停机与重连验证。外置模式验证了 JetStream 消费追赶和单容器切主，内嵌模式验证了 JetStream 随 `tio` 重启后的恢复。Shadow 文件型超时的归因另用 `:memory:` 对照。

## 测试环境

| 项目 | 设置 |
| --- | --- |
| 测试版本 | `feat_comqtt_nats`，提交 `75e2e2a7bf65e2e42871b5082a0c41628cfa8932`，Go 1.27.4，comqtt `v2.6.7-tio.5`，NATS Server `v2.15.3` |
| 主机与隔离 | 单台 Jenkins Linux x86_64，8 vCPU、5.8 GiB 内存。容器共用宿主机，`tio` 与压测端各限 2 vCPU。外置 NATS 基线轮次的 `tio` 内存上限为 1,792 MiB，其余主轮次为 2,176 MiB |
| 接入与存储 | 单节点 comqtt，MQTT broker 存储 `none`。除 SQLite 对照外，业务库使用文件型 SQLite，连接池上限为 1 |
| NATS | 外置三容器、`TIO_MQTT` 三副本，或 `tio` 内嵌 NATS、JetStream 单副本 |
| 设备负载 | 10,000 台 `lamp`，每台 6 条 QoS 1 订阅。每波 1,000 台、并发 160。每轮注入 2,000 次 Desired（100 次/秒）和 200 次 Method。周期上报为 10% 设备每 30 秒一次，整机群约 33 条/秒 |
| 弱网 | 仅在压测容器出站注入 200ms ± 50ms 延迟和 2% 丢包。下表外置弱网取放宽 `netem` 队列后重跑的结果，避免默认队列溢出影响口径 |

## 10k 基线与弱网

本节耗时取压测工具的 `connect done`，包括设备建连、订阅、上线与首次 Shadow 读取和更新。停机重连另行记录最后一条 SUBACK 的时间。

| 模式 | 基线连接阶段总耗时 | 弱网连接阶段总耗时 |
| --- | ---: | ---: |
| 外置三节点 NATS | 57.44 秒 | 111.97 秒 |
| `tio` 内嵌 NATS | 48.59 秒 | 100.81 秒 |

四轮均完成 10,000 台连接、60,000 条订阅，Shadow 读取 10,000/10,000、更新 12,000/12,000，Delta 后更新 2,000/2,000，Method 200/200。弱网轮次结束采样时，外置模式有 2 条、内嵌模式有 9 条周期上报尚未观察到 MQTT ACK。该采样是结束时点的状态，是否最终收到 ACK 未核实。

## SIGTERM 停机与重连

在 10,000 台设备在线时发送 SIGTERM。重启后用相同设备 ID，按每波 1,000 台、并发 160 主动重新建连和订阅。下列时间从发送 SIGTERM 起算。

| 里程碑 | 外置三节点 NATS | `tio` 内嵌 NATS |
| --- | ---: | ---: |
| 旧连接全部断开 | 0.52 秒 | 0.40 秒 |
| `tio` 正常退出 | 2.76 秒 | 2.17 秒 |
| HTTP 恢复就绪 | 3.43 秒 | 2.70 秒 |
| 最后一条 SUBACK | 66.42 秒 | 41.41 秒 |

两轮 SQLite 均确认 10,000 台设备离线，重连后又确认 10,000 台在线。两轮重连的 Method 均成功 200/200，周期上报在排空后分别确认 2,955/2,955 和 2,420/2,420。停机窗口内，外置和内嵌分别有 18 条和 11 条周期上报未取得 MQTT ACK。这些记录只反映客户端 ACK 结果。

内嵌轮次的 Shadow 读取和更新均无超时。外置轮次停机前有 9 次读取、32 次更新超时，重连后有 3 次读取、19 次更新超时。单轮数据不足以把两种模式的耗时差异归因于 NATS。两轮均未触发 OOM，`tio` 容器内存峰值约 2.12–2.13 GiB，接近 2,176 MiB 上限。

## JetStream 消费与故障恢复

- **外置模式消费停拉**。弱网下保持 10k `lamp` 设备在线并上报。显式 ACK 的 durable 停拉 5 分钟后积压 10,011 条实际指标消息，恢复后 6.1 秒确认首批积压，最终确认 12,560 条并排空。另一个探针 durable 的 60 条连续编号消息均收到并确认。
- **外置模式单节点切主**。停止 Stream leader 容器后，新的 leader 被观测到。跨切换发送的 40 条连续编号消息全部收到并确认，旧节点启动后两个 follower 均追平。
- **外置模式随 `tio` 停机**。在 `tio` 停机期间，外置 Stream 和 durable 仍可查询。重启后原 durable 的 20 条积压全部确认并排空。
- **内嵌模式随 `tio` 重启**。独立恢复轮次中，重启前后 Stream 的末尾序号和 durable 的 20 条积压一致。恢复后全部确认，新增消息也能发布和消费。10k SIGTERM 轮次同样确认了原 durable 的 20 条积压。

## 文件型 SQLite 与内存型对照

沿用外置三节点 NATS、2 vCPU、10k `lamp`、每波 1,000 台和并发 160。两轮各自新建数据库并预置设备，SQLite 连接池均为 1。对照只跑连接阶段的 Shadow 读取和 reported 更新，客户端等待 Shadow 响应的阈值为 5 秒。临时诊断版本按请求 token 记录分段耗时。

| 指标 | 文件型 SQLite | `:memory:` |
| --- | ---: | ---: |
| 10,000 台连接阶段总耗时 | 55.62 秒 | 10.76 秒 |
| Shadow 读取 P99 | 1.97 秒 | 186 毫秒 |
| Shadow 更新 P99 | 2.55 秒 | 281 毫秒 |
| Shadow 更新超时 | 5 / 10,000 | 0 / 10,000 |
| 发生连接池等待的操作平均等待时间 | 207 毫秒 | 38 毫秒 |

文件型复现的 5 次更新超时均有完整追踪。读库和写库耗尽了请求的等待预算，客户端在 5.01–6.42 秒收到回复。文件型和内存型各有约 4 万次连接池等待。内存型的每次等待明显缩短，支持文件型 SQLite 的数据库开销放大单连接排队。历史 SIGTERM 外置轮次的 63 次超时缺少逐请求记录，无法逐条归因。内存型数据库随进程退出而消失。

## 适用范围与原始记录

这份数据适用于单台 Linux 主机上的容器级测试。跨物理机故障、MQTT 多活、MySQL 生产拓扑和长时间稳定性属于后续验收范围。重连耗时包含压测端的分波调度。

原始日志在 Jenkins 主机的 `~/tio-phase1-75e2e2a.h6plhz`，目录中包含压测输出、指标快照、停机时间戳、SQLite 状态验证和 Shadow 追踪。

| 场景 | 相对目录 |
| --- | --- |
| 外置 NATS 基线、停拉和切主 | `validation-external/results` |
| 内嵌 NATS 基线、弱网和重启 | `validation-embedded-checked/results` |
| 外置 NATS 弱网与 10k 在线停拉 | `validation-external-loaded/results` |
| 两种模式的 10k SIGTERM | `validation-external-restart/results`、`validation-embedded-restart/results` |
| 三轮 Shadow 分段诊断 | `validation-external-shadow-diag/results` |
| 文件型与内存型 SQLite 对照 | `validation-external-sqlite-file/results`、`validation-external-sqlite-memory/results` |
