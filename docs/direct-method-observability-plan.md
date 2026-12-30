# TIO 链路追踪与 Direct Method 监控计划

状态为待实施。第一期覆盖业务 HTTP 入口和 Direct Method，以现有 Prometheus、Loki、Tempo 为后端。后续 Shadow、规则引擎等模块可以直接使用 OpenTelemetry 的 Tracer 和请求上下文。

## 目标和边界

值班人员从一条慢调用日志出发，应能判断耗时集中在设备查询、消息发布、Broker 确认还是等待业务回包。即使关闭追踪或 Tempo 不可用，也应保留这些阶段的耗时。

Broker 对发布端的 PUBACK 只说明发布端与 Broker 之间的确认进度。TIO 侧观测无法单独证明设备收包时间、4G 丢包或 TCP 重传。首期保持 MQTT 协议、QoS、连接、重试、超时和业务有效期不变。

## 采集策略

| 对象 | 策略 | 验收重点 |
|---|---|---|
| Direct Method 指标 | 每次调用计数并观察耗时，独立于 Trace 开关 | 慢调用和失败都参与统计 |
| Direct Method 结果日志 | 复用现有日志，正常 DEBUG，成功超过 2 秒 WARN，调用错误 ERROR，设备不存在沿用 WARN | 每次调用一条结果日志，保留原有 HTTP access log |
| Direct Method Trace | 启用追踪后，已鉴权的目标路由 100% 采集 | 普通 HTTP 采样率为 0 或上游未采样时也能看到本地调用 |
| 其他业务 HTTP Trace | 有有效父上下文时跟随上游，本地根请求默认采样 10% | 仅按固定路由模板命名 |
| 静态资源、文档、指标抓取、MQTT 心跳和高频遥测 | 首期跳过 Trace | 日常设备消息路径维持原有开销 |

100% 表示采样决策。进程退出、队列满或导出失败仍可能丢失 Trace。慢调用和失败日志直接写入现有 slog，独立于采样决定。首期采用 SDK 头部采样和异步批量导出，复用现有日志管道。

## 实施顺序

### 1. 接入追踪和采样

- 在 `pkg/observability` 集中初始化 OpenTelemetry Go SDK、OTLP/HTTP 导出器和 HTTP 过滤器。在 `cmd/tio/main.go` 管理启动、限时刷新和关闭。业务代码使用标准 Span API。
- 建议配置为 `tracing.enabled`（默认 false）、`tracing.endpoint`（启用时必填）、`tracing.sampleRatio`（默认 0.1，范围 0 到 1，允许显式 0）。关闭时跳过导出器和后台任务。启用时使用有界、非阻塞批处理队列，导出异常通过运维日志报告。
- 在业务路由匹配和鉴权后、创建 HTTP 服务端 Span 前识别 `POST /api/v1/things/{id}/methods/{name}`。关键路由的采样优先级高于普通 HTTP 的父级采样规则，子 Span 继承本地采样决定。
- 通过 W3C Trace Context 提取合法的上游上下文。上游已采样时延续原链路。上游未采样时保留 Trace ID 并强制采集 TIO 服务端 Span 及子 Span，Tempo 可能只展示 TIO 片段。缺失或非法头按本地根请求处理。
- 核实 kaibei-svc 调用 TIO 的 HTTP 客户端实际注入了 traceparent。跨服务串联以联调结果为准。局部追踪可独立上线。

验收使用内存 SpanRecorder，覆盖有采样父级、未采样父级、无父级、非法请求头、普通采样率 0 和 1、关闭追踪及排除路由。断言关键路由的根与子 Span 均可见，Trace ID 和父子关系正确。

### 2. 复用现有分段计时

以工作区已有的 `connector/method_timing.go` 为起点。每个阶段只取一次起止时间，日志、直方图和 Span 复用这组时间。Trace 关闭时保留日志和指标。其他模块可独立创建标准 Span。

| 位置 | 观测内容 |
|---|---|
| `shadow/api/http.go` | 设备存在性检查、调用总耗时、结果码和错误分类 |
| `pkg/protocol/method_router.go` | 路由经过的设备 Profile 查询 |
| `pkg/protocol/simple.go`、`shadow/method.go` | 在线检查、编码、可靠发布、等待回包，覆盖 Simple 和 Legacy |
| `connector/nats/mqtt_publisher.go` | Paho Publish 调用、PUBACK 等待，作为可靠发布的子阶段 |

- 保留 `reply_wait_ms` 表示发布返回后额外等待的时间。响应可能先于 PUBACK 到达，需在响应匹配时记录到达时间，随结果传回调用协程。另记从发布开始到匹配响应的耗时。该区间与发布重叠，避免相加。超时和取消只记录实际等待时间。
- 在 Direct Method 结果日志关联 `trace_id`、`thing_id`、`method`、`client_token` 和适用的 `call_id`。日志和 Span 使用字段白名单，避免采集业务正文、签名 URL、认证头及未经筛选的错误详情。
- 在 `metrics` 复用现有 Prometheus 注册方式。调用总耗时直方图按协议和有限结果分类，用其 count 统计调用次数。阶段直方图按固定阶段名统计，包含 2、5、8、10 秒边界。设备、方法名、会话和追踪 ID 仅用于诊断，避免引入高基数标签。

验收覆盖正常、慢响应、设备离线、发布失败、超时、取消和响应早于 PUBACK。核对日志条数与级别、指标增量、阶段嵌套和敏感字段。并发请求的关联 ID 应各自独立。

### 3. 验证隔离和灰度

1. 在测试环境对照当前基线、追踪关闭和追踪开启三组。固定请求速率及设备数，记录正常设备 P99、吞吐、CPU、内存和分配次数。单设备延迟 10 秒，同时让其他设备持续正常调用。
2. 模拟 Tempo 不可达和导出队列饱和。验证业务请求不等待导出、队列容量受限、慢调用日志和 Prometheus 统计持续可用。检查关闭过程能在限时内返回。
3. 建议以正常设备 P99 增幅不超过 5%、业务错误率无明显上升为灰度门槛。先核对生产 TIO 的 Prometheus 抓取和 OTLP 接收地址，再在一个实例启用。用一笔测试调用验证从 Loki 的 Trace ID 能打开 Tempo 链路。
4. 若出现明显退化，关闭追踪并按现有配置加载方式重启实例。若退化来自常驻的日志或指标路径，回滚到上一版本。
