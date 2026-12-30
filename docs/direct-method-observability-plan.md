# TIO 链路追踪与 Direct Method 监控计划

现有 Direct Method 结果日志已支持分段计时。第一期仅为 Direct Method 接入链路追踪，补齐调用结果分类和未匹配回包诊断，以现有 Prometheus、Loki、Tempo 为后端。后续 Shadow、规则引擎等模块可以直接使用 OpenTelemetry 的 Tracer 和请求上下文。

## 目标和边界

值班人员从一条慢调用日志出发，应能判断耗时集中在设备查询、消息发布、Broker 确认还是等待业务回包。即使关闭追踪或 Tempo 不可用，也应保留这些阶段的耗时。

TIO 记录 Paho Publish 返回和本地等待发布结果结束的时间。两者都无法精确标定 PUBACK 到达或 Broker 向设备发包的时刻。设备收包时间需与设备日志核对。运维侧在持有设备 TCP 连接的节点上核对 RTT、RTO、重传和发送队列，结合故障窗口内的计数增量判断网络异常。单次累计快照无法证明某次调用发生了重传。

首期保持 MQTT 协议、QoS、连接、重试、超时和业务有效期不变。设备连接地址作为独立配套任务交付。

## 采集策略

Direct Method 的调用计数、结果日志和总耗时从请求解析及参数校验通过后开始，包含设备存在性检查。校验失败的 HTTP 400 由 HTTP 指标和访问日志统计。已鉴权路由的服务端 Span 覆盖参数校验。

| 对象 | 策略 | 验收重点 |
|---|---|---|
| Direct Method 指标 | 每次调用计数并观察耗时，独立于 Trace 开关 | 慢调用和失败都参与统计 |
| Direct Method 结果日志 | 按第 3 节的调用结果选择级别 | 每次调用一条结果日志，保留原有 HTTP access log |
| 未匹配回包 | DEBUG 记录可安全提取的关联字段 | 仅作诊断，独立于已结束的调用和 Trace |
| Direct Method Trace | 启用追踪后，已鉴权的 Direct Method 请求全量采集 | 上游未采样时仍能看到本地调用 |

全量采集表示每次调用都参与追踪。进程退出、队列满或导出失败仍可能丢失 Trace。慢调用和失败日志独立写入现有 slog。

## 实施顺序

### 1. 接入 Direct Method 追踪

- 在 `pkg/observability` 初始化 OpenTelemetry Go SDK 和 OTLP/HTTP 导出器，由 `cmd/tio/main.go` 管理启动、限时刷新和关闭。配置仅包含 `tracing.enabled`（默认 false）和 `tracing.endpoint`（启用时必填）。关闭时跳过导出器和后台任务，启用时采用 SDK 有界、非阻塞的异步批量导出。
- `tracing.endpoint` 填写含协议、主机和端口的基础 URL，例如 `http://tempo:4318`。导出器向 `/v1/traces` 发送请求，HTTP 使用明文，HTTPS 使用系统信任的证书验证服务端。资源属性 `service.name=tio`，导出超时沿用 SDK 默认值。用本地测试接收端验证请求路径、TLS 校验和服务名。
- 在鉴权后的 `POST /api/v1/things/{id}/methods/{name}` 处理入口创建服务端 Span。首期只在这条调用链埋点，使用 SDK 的 `AlwaysSample`。通过 W3C Trace Context 延续合法的上游 Trace ID，缺失或非法时创建本地根 Span。上游未采样时，Tempo 可能只展示 TIO 片段。
- 用内存 SpanRecorder 验证已采样、未采样、缺失和非法父上下文下的 Trace ID 与父子关系，确认关闭追踪或访问其他路由时不产生本地 Span。联调时核对 kaibei-svc 的 HTTP 客户端是否注入 `traceparent`。

### 2. 复用现有分段计时

复用 `connector/method_timing.go` 的计时点生成日志和 Span。Prometheus 只统计下述三项耗时。关闭追踪时保留日志和指标。

| 位置 | 观测内容 |
|---|---|
| `shadow/api/http.go` | 设备存在性检查、调用总耗时、结果码和错误分类 |
| `pkg/protocol/method_router.go` | 路由经过的设备 Profile 查询 |
| `pkg/protocol/simple.go`、`shadow/method.go` | 在线检查、编码、可靠发布、等待回包，覆盖 Simple 和 Legacy |
| `connector/nats/mqtt_publisher.go` | Paho Publish 调用和 token.WaitTimeout 等待，作为可靠发布的子阶段 |

- 使用 Span 起止时间记录调用和发布阶段。仅在发布令牌成功完成时标记本地观察到发布成功。超时或失败按实际等待时间记录。
- `reply_wait_ms` 表示可靠发布返回后额外等待回包的时间。匹配响应时记录本地时间并随结果交给调用协程，按 `max(0, matchedAt - publishReturnedAt)` 计算毫秒数。这里的 `publishReturnedAt` 包含发布确认等待。等待超时或取消时记录实际等待时长，未进入等待阶段则省略。总耗时 `total_ms` 独立计时，避免重复累计重叠区间。
- 在 Direct Method 结果日志关联 `trace_id`、`thing_id`、`method`、`client_token` 和适用的 `call_id`。日志和 Span 使用字段白名单，避免采集业务正文、签名 URL、认证头及未经筛选的错误详情。
- 在 `metrics` 复用现有 Prometheus 注册方式，只为调用总耗时、MQTT 发布耗时和发布后等待回包耗时设置直方图。总耗时按协议和结果分类，用其 count 统计调用次数。设备、方法名、会话和追踪 ID 仅用于日志和 Trace。
- 在 Simple 和 Legacy 各自的调用入口，将 `simple` 或 `legacy` 写入请求上下文已有的 `MethodTiming`，覆盖直接进入 Legacy 的部署。指标层将未进入协议处理器的调用统一标为 `unknown`，直接复用当次调用信息。

### 3. 区分调用结果和设备响应

分别记录 HTTP 状态、TIO 调用结果 `result` 和设备响应 `code`。只有收到匹配响应才填写设备响应码。监控与 Job 共用 `MethodResp.Successful()`。设备按 [Simple 协议](simple-protocol.md#回复格式) 发送成功码 200，TIO 同时兼容存量设备的 0。HTTP 响应保留设备原始码，具体业务结果由调用方判断。

| result | 判定依据 |
|---|---|
| `success` | 匹配响应的设备码为 200 或 0 |
| `device_error` | 匹配响应的设备码为其他值，包括 201 和 410 |
| `not_found` / `offline` | 设备不存在或在线检查返回离线 |
| `publish_timeout` / `publish_error` | 发布错误满足 `errors.Is(err, connector.ErrPublishTimeout)` 或其他发布失败 |
| `response_timeout` | TIO 等待设备响应的计时器到期 |
| `canceled` / `deadline_exceeded` | 用 `errors.Is` 分别识别 `context.Canceled` 和 `context.DeadlineExceeded` |
| `internal_error` | 其他内部错误 |

以实际结束调用的分支为准。上游截止时间到达可能只表现为 TIO 收到取消，具体原因需关联上游日志。每次调用只统计一次最终结果。

结果日志中，`success` 默认 DEBUG，耗时超过 2 秒时为 WARN。`device_error`、`not_found`、`canceled` 和 `deadline_exceeded` 使用 WARN。其余错误（含 `internal_error`）使用 ERROR。

### 4. 关联调用结束后的回包

在 Simple 和 Legacy 的响应处理入口，未找到等待中的调用时，使用已有编解码信息尽力提取标识。记录接收时间、`thing_id`、协议和可解析的响应码。Simple 使用 `call_id`，Legacy 使用 `client_token`。调用清理后若已缺少可靠的解码信息，只记录时间、设备和协议。沿用现有清理时机，避免额外查库、缓存历史调用、尝试多种解码或输出报文正文。

在 Loki 按设备、协议和调用标识检索之前的结果日志，核对时间顺序后判断是否迟到。外部 MQTT 工具也可能产生未匹配回包。未匹配回包不改变已完成的调用结果。排查时需确认 DEBUG 日志已采集，否则只能借助设备日志核对迟到响应。

### 5. 故障场景验收

在测试环境模拟以下时序，核对日志级别与条数、指标增量、Span 时间和字段脱敏。覆盖两种协议及同设备并发调用，使用模拟设备和可控时钟。

| 场景 | 预期证据 |
|---|---|
| 发布很快，设备约 8.5 秒后返回成功 | 一条慢调用 WARN，发布耗时和等待响应耗时可分别读取 |
| 上游第 10 秒取消，设备第 21 秒返回 410 | 调用以 `canceled` 结束，调用计数仍为一次。开启 DEBUG 时，可解码的回包按标识关联，缺少解码信息时保留时间、设备和协议 |
| 设备在 2 秒内分别返回 200、0、201、410 | HTTP 均为 200，原始设备码保留。前两种为 `success`、DEBUG，后两种为 `device_error`、WARN |
| 发布确认超过等待上限 | 记录 `publish_timeout`，不计入设备响应超时 |
| 响应已匹配，随后发布等待结束 | Trace 显示两个本地时间点，`reply_wait_ms=0`，总耗时独立计量 |
| 请求体或参数校验失败 | HTTP 400 计入 HTTP 指标，Direct Method 调用计数不变 |
| 设备不存在 | 仅计一次 `result=not_found`，`protocol=unknown` |
| Simple、经路由的 Legacy 和直接进入的 Legacy | 主动取消与本地截止时间到期分别记录为 `canceled` 和 `deadline_exceeded`，均为 WARN，协议标签与实际处理器一致 |
| 内部错误 | 记录一条 `internal_error` 结果日志，级别为 ERROR |
| 设备离线、发布失败、响应计时器到期、本地 Context 到期 | 各自命中对应分类，缺失的阶段和响应码留空 |
| 外部工具回包或无法解码的回包 | 不增加调用失败计数，不产生逐条 WARN，不泄露正文 |

### 6. 验证隔离和灰度

1. 在测试环境对照当前基线、追踪关闭和追踪开启三组。固定请求速率及设备数，记录正常设备 P99、吞吐、CPU、内存和分配次数。单设备延迟 10 秒，同时让其他设备持续正常调用。
2. 模拟 Tempo 不可达和导出队列饱和。验证业务请求不等待导出、队列容量受限、慢调用日志和 Prometheus 统计持续可用。检查关闭过程能在限时内返回。
3. 建议以正常设备 P99 增幅不超过 5%、业务错误率无明显上升为灰度门槛。先核对生产 TIO 的 Prometheus 抓取和 OTLP 接收地址，再在一个实例启用。用一笔测试调用验证从 Loki 的 Trace ID 能打开 Tempo 链路。
4. 若出现明显退化，关闭追踪并按现有配置加载方式重启实例。若退化来自常驻的日志或指标路径，回滚到上一版本。

## 设备连接地址配套任务

沿用 `remoteAddr` 和数据库列 `conn_status.remote_addr`，记录 Broker 看到的客户端 IP 和来源端口。用 Go 的 `net.JoinHostPort` 格式化，IPv4 示例为 `192.0.2.10:26075`，IPv6 示例为 `[2001:db8::10]:26075`。历史记录和端口未知的连接保留纯 IP。设备重连时按新连接更新地址。

内嵌 NATS 优先从当前连接对象读取来源端口。外部 NATS 可复用已有 Connz 快照，按节点和连接 ID 匹配。仅有公网 IP 时保留纯 IP，避免误关联共享出口的其他设备。

Presence、Shadow API、设备页面和连接日志使用同一格式。排查时按设备 ID、Broker 节点、连接时间及 `remoteAddr` 关联 TCP 连接。上线前核对按纯 IP 精确匹配或解析地址的调用方。验收覆盖同一公网 IP 不同端口、重连换端口、IPv6、缺失端口和历史纯 IP 记录的查询与展示。
