# Tio Simple 设备协议

Simple 协议是 legacy 设备协议的替代模式，也可以在 `dual` 模式下与 legacy 并存，由每个 Thing 的通信配置选择：

```yaml
protocol:
  mode: dual         # legacy、simple 或 dual，默认 legacy
  defaultEncoding: json     # json 或 cbor，默认 json
```

空值和未知值都会导致 Tio 拒绝启动。`mode: simple` 只注册 Simple MQTT Topic；
`mode: legacy` 只注册 Legacy 设备 Topic；`mode: dual` 同时注册两套 Topic，并按
`Thing.messageProtocol` 选择处理器。三种模式均优先使用 `Thing.payloadEncoding`，为空时使用 `protocol.defaultEncoding`；共享 Thing、Shadow 和 Method HTTP API。

可运行的设备交互测试见 [Simple 示例](../demos/simple/README.md)，覆盖服务端 Method、Shadow、NTP 和多 Topic 收发。

## 设备通信配置

通过 `POST /api/v1/things/` 创建、`PATCH /api/v1/things/{thingId}` 更新通信字段，配置持久化到 Thing，重连后沿用：

| 字段 | 可选值 | 空字符串含义 |
|---|---|---|
| `messageProtocol` | `legacy`、`simple` | Dual 模式使用 Legacy；单协议模式由部署 `mode` 决定 |
| `payloadEncoding` | `json`、`cbor` | 使用部署 `protocol.defaultEncoding` |

创建时可省略字段；upsert 省略或传空字符串保留已有值；PATCH 省略或传 `null` 保持原值，传空字符串恢复默认值。网关的每个子设备独立配置。

切换协议或编码时，暂停主动下发和设备业务消息，排空在途请求及会话旧消息，再更新配置、验证 Shadow get 和 Method 后恢复业务。配置在各节点缓存 2 秒，本节点写入立即失效；在途操作沿用原配置快照。集群应使用一致的部署配置及同一权威数据库，维护期间串行更新，并等待其他节点缓存过期。必要时使用 clean session，切换协议时清理旧 retained Presence。

## Topic 和权限

```text
tio/{thingId}/up/{type}     设备 -> Tio
tio/{thingId}/down/{type}   Tio -> 设备
tio/{thingId}/event          设备 -> 消费者
tio/{thingId}/data           设备 -> 消费者
```

| 方向 | MQTT Topic | QoS | NATS Subject（仅启用 bridge 时） |
|---|---|---:|---|
| 设备 -> Tio | `tio/{thingId}/up/{type}` | 1 | 仅非控制面 type（如 `ota_status`）转发为 `tio.{thingId}.up.{type}`；`shadow_get`/`shadow_update`/`method_resp`/`ntp_req` 不转发 |
| Tio -> 设备 | `tio/{thingId}/down/{type}` | 1 | 无，下行只走 MQTT |
| 设备 -> 消费者 | `tio/{thingId}/event` | 1 | `tio.{thingId}.event` |
| 设备 -> 消费者 | `tio/{thingId}/data` | 0 | `tio.{thingId}.data` |

普通设备的权限范围：

```text
publish:
  tio/{thingId}/up/+
  tio/{thingId}/event
  tio/{thingId}/data

subscribe:
  tio/{thingId}/down/+
```

网关只能按相同方向访问已绑定设备的 Topic。

控制消息使用 QoS 1，不使用 Retain；`{type}` 使用小写下划线命名，每种类型对应固定的 Payload 格式。转发、存储和诊断时应同时保留 Topic 或 type 与 Payload。

NATS bridge 是单向出口：`nats.enabled: true` 时只转发白名单内的设备上行（`up/` 中非控制面 type、`event`、`data`、`custom/#`）和一条 `tio.{thingId}.presence`。设备下行、控制面消息和 MQTT retained 状态都只留在 comqtt，且没有 NATS → MQTT 回灌路径。设备消息始终经内嵌 comqtt 接入。

映射到 NATS subject 时，每一级不能包含 `.`、空格、空段或结尾 `/`，也不能包含 `+`/`#`/`*`/`>`。这类 MQTT topic 在 MQTT 侧正常，但 bridge 无法映射，消息会丢弃并计入 `bridge_dropped_total{bridge="nats",reason="invalid_topic"}`。QoS 0 直发路径下，payload 超过 NATS `maxPayload`（默认 1 MB）或 NATS 连接不可用时丢弃并计入 `reason="publish"`；QoS >= 1 在 JetStream 开启时进入队列重试，不走这条直发规则。该计数器是判断出口是否丢数据的地方。LWT（遗嘱消息）由 broker 代发，不经过 bridge，需要离线事件请使用 Presence。

QoS >= 1 的设备上行在 JetStream 开启时进入有界内存队列，由 bridge 通过 JetStream ack 发送：失败重试，队列满丢最旧，允许重复（at-least-once）。`nats.bridgeQueue.maxMessages` / `maxBytes` 默认 `8192` / `16m`，可写成 `3m`、`69k`。QoS 0 的 data 和 presence 仍直接 core publish；开启 JetStream 时 `bridge_inflight` / `bridge_queued` / `bridge_sent_total` 可观察队列和发送状态。同一 QoS 内保序；跨 QoS 不保序，后发的 QoS 0 data 可能先于已入队的 QoS 1 event 到达 NATS，消费端不应依赖跨 QoS 顺序。

## Presence

在线状态快照与上下线事件流按部署模式和 `connector.mqttBroker.presenceTopics` 策略分离：

- **北向在线快照**：统一通过 HTTP API 查询（集群模式下权威状态存储在 NATS KV `TIO_PRESENCE`）。
- **北向事件流**：启用 NATS bridge 时，Tio 发布 `tio.{thingId}.presence`（进入 `TIO_MQTT` Stream），作为 NATS 侧唯一的 presence 事件消息。
- **MQTT Presence Topic（按 `connector.mqttBroker.presenceTopics` 控制，默认 `auto`）**：
  - **单机 `legacy` / `dual`（`auto` 或 `legacy`）**：保持兼容，继续发布 `$iothub/things/{thingId}/presence`（retained 快照）与 `$iothub/events/things/{thingId}/presence`（非 retained 事件流）；可通过 `presenceTopics: disabled` 显式关闭。
  - **单机 `simple` 与集群模式（`cluster.enabled: true`）**：默认（`auto`）不发送任何 MQTT presence topic（集群模式禁止 `legacy` 以避免 `TIO_RETAINED` 写放大）；如需本机服务端（如本机 Rule Engine）通过 MQTT 订阅事件，可配置 `presenceTopics: event`，仅在本机发送非 retained 的 `tio/{thingId}/presence`。

`tio/{thingId}/presence` 仅允许 `superUsers` 订阅，普通设备与绑定网关禁止发布或订阅（含通配符）；同时禁止设备向 `$iothub/things/{thingId}/presence` 写入伪造快照。

所有 Presence 事件均包含 `timestamp`（Unix 毫秒）和 `timestampUs`（Unix 微秒），表示 Tio 观测到状态变更的同一时刻。Payload 编码统一使用部署的 `protocol.defaultEncoding`，不随 Thing 配置变化。

超级用户可通过 MQTT 或 NATS 发布、订阅 `TIO_APP` 账号内的全部 Topic/Subject，不受部署 `mode` 限制；MQTT 支持 `#` 订阅，NATS 支持 `>` 订阅。

### Type 列表

| Type | 方向 | 说明 |
|---|---|---|
| `shadow_get` | 上行 | 获取完整 Shadow |
| `shadow_get_reply` | 下行 | Shadow 获取结果 |
| `shadow_update` | 上行 | 更新 reported |
| `shadow_update_reply` | 下行 | reported 更新结果 |
| `shadow_desired` | 下行 | 单个顶层 desired 属性通知 |
| `method_req` | 下行 | 调用设备方法 |
| `method_resp` | 上行 | 方法执行结果 |
| `ntp_req` | 上行 | 时间同步请求 |
| `ntp_resp` | 下行 | 时间同步响应 |

## 回复格式

以下回复消息必须包含 `code`：

- `shadow_get_reply`、`shadow_update_reply`、`method_resp`、`ntp_resp`

统一规则：

- `code == 200` 表示成功；
- `code != 200` 表示失败，并包含 `message`；
- 成功时不发送 `"message": "OK"`。

## Shadow 消息

desired 和 reported 共用一个由 Tio 生成的文档级 `version`，使用相同的增量合并规则：未出现的字段保持不变，嵌套对象递归合并，标量和数组整体替换，`null` 删除字段。设备通过 `shadow_update` 更新 reported，`state` 必须为对象。

### 获取 Shadow

Topic：`tio/{thingId}/up/shadow_get`

Payload 可为空（零字节），也可发送 `{}`；JSON `null` 同样默认获取全部。指定 `type` 可选择状态：

- `{"type":"desired"}`：只获取 desired。
- `{"type":"reported"}`：只获取 reported。
- `{"type":"all"}`：获取 desired 和 reported，与省略 `type` 相同。

响应的 `state` 只包含选中的字段，空状态返回 `{}`。`version` 始终为文档版本；非法 `type` 或格式错误的 payload 返回 400。

成功响应（`tio/{thingId}/down/shadow_get_reply`）：

```json
{
  "code": 200,
  "version": 13,
  "state": {
    "desired": {},
    "reported": {}
  }
}
```

失败响应：

```json
{"code": 500, "message": "Failed to read shadow"}
```

### 更新 Reported

Topic：`tio/{thingId}/up/shadow_update`

```json
{
  "version": 13,
  "state": {
    "light": true
  }
}
```

`version` 可选：未提供时无条件合并；已提供时作为乐观锁。

成功响应（`tio/{thingId}/down/shadow_update_reply`）：

```json
{"code": 200, "version": 14}
```

版本冲突：

```json
{"code": 409, "version": 14, "message": "Shadow version conflict"}
```

desired 和 reported 实际变化均递增 version，no-op 不递增。设备同一时间最多只能存在一个未完成的 Shadow 请求。

Shadow 请求通过对应的回复 Topic 关联。收到 `409` 后，设备应执行 `shadow_get` 获取最新状态，再决定是否重试；条件更新成功但回复丢失时，QoS 1 重复请求也可能返回 `409`。`shadow_get` 不改变 version，主动通知 `shadow_desired` 不受请求串行限制。

### 下发 Desired 属性

Topic：`tio/{thingId}/down/shadow_desired`

```json
{
  "version": 15,
  "name": "network",
  "value": {"ssid": "new", "retry": 3}
}
```

管理端修改 desired 后，每个实际变化的顶层属性分别发送一条通知，`value` 为合并后的完整属性值。嵌套对象和数组由设备整体替换，无需递归合并 Patch；删除顶层属性时发送 `value: null`。通知只由 desired 实际变化触发，与 reported 是否匹配无关；reported 更新和 desired no-op 不触发通知。

同次更新的多个属性共享 Shadow 文档 `version`，消息顺序不作保证。设备应容忍 QoS 1 重复投递，并按属性处理版本；不能按全局“版本小于等于已处理版本”过滤其他同版本属性。

通知使用 QoS 1、Retain=false。设备上线或重连后通过 `shadow_get` 获取完整 desired 和 reported。设备上报继续使用 `shadow_update` 的增量合并规则；删除嵌套 reported 字段需显式传 `null`。

## Method

三种部署模式共用 HTTP 接口 `POST /api/v1/things/{thingId}/methods/{name}`。请求体的 `data` 传给设备，`respTimeout` 指定等待回复的秒数，默认为 30 秒。Dual 模式按设备的 `messageProtocol` 选择设备侧协议。

### 方法请求

Topic：`tio/{thingId}/down/method_req`

```json
{
  "id": "aB3dE5fG7hJ9kL2m",
  "method": "unlock",
  "data": {"door": 1}
}
```

### 方法响应

Topic：`tio/{thingId}/up/method_resp`

成功：

```json
{"id": "aB3dE5fG7hJ9kL2m", "code": 200, "data": {"result": "unlocked"}}
```

失败：

```json
{"id": "aB3dE5fG7hJ9kL2m", "code": 409, "message": "Door is already unlocked"}
```

`id` 由 Tio 使用安全随机数生成，为 16 字符的 Base64URL 字符串（字母、数字、`-`、`_`），设备视为不透明值。Tio 根据 `id` 关联请求和响应。

响应沿用请求 `id`，业务 `data` 可省略。MQTT QoS 1 和调用重试可能造成重复请求；关键 Method 应在设备侧持久化最近的调用 ID 和响应，重复 ID 直接返回原响应。业务可在 `data` 中约定 `expireAt`，由设备校验有效期。

## NTP 时间同步

### 请求

Topic：`tio/{thingId}/up/ntp_req`

```json
{"clientSendTime": 1685428658000}
```

### 响应

Topic：`tio/{thingId}/down/ntp_resp`

```json
{
  "code": 200,
  "clientSendTime": 1685428658000,
  "serverRecvTime": 1685428881508,
  "serverSendTime": 1685428881508
}
```

`clientSendTime` 同时用于关联请求，NTP 不额外使用 `id`。

三个时间字段均为 Unix 毫秒时间戳，分别表示设备发送、服务端接收和服务端发送时间。

## 编码范围

设备控制消息始终优先使用 `Thing.payloadEncoding`，为空时使用 `protocol.defaultEncoding`（默认 JSON），与 `mode` 无关：

- Shadow、Method 和 NTP 使用所选编码；
- Event 和 Data 由 Tio 原字节透传，不解码、不重新编码；
- CBOR 解码后的对象使用字符串键。

HTTP API、数据库 JSON、OpenAPI、connector 内部记录以及 Rule source/sink Payload 不会因该配置自动转换。

## Event 和 Data 约定

Event 推荐使用 `{"id":"evt-001","name":"door_closed","ts":1685428658000,"data":{}}`：`id` 由设备生成，同一设备内唯一，同一事件重试沿用原 ID；`name` 为稳定事件名，`ts` 为 Unix 毫秒时间戳，`data` 为可选业务数据。消费者按 `thingId + id` 去重。Tio 原字节透传，业务双方也可约定其他格式。

Data 适用于高频、允许少量丢失的数据，使用 QoS 0，格式由业务双方约定。

## OTA 透传推荐

业务服务负责创建 OTA 任务、下发任务和记录状态，设备负责执行并上报状态。Tio 按 Topic 和 ACL 原样转发 Payload，消息编码由业务服务和设备约定。以下是推荐的 Topic 和 JSON 格式。

| 方向 | MQTT Topic | NATS Subject（仅启用 bridge 时） |
|---|---|---|
| OTA 服务 → 设备 | `tio/{thingId}/down/ota_task` | 无，下行只走 MQTT |
| 设备 → OTA 服务 | `tio/{thingId}/up/ota_status` | `tio.{thingId}.up.ota_status` |

MQTT 建议使用 QoS 1、Retain=false。业务也可以约定自定义 Topic，例如 `tio/{thingId}/custom/ota/task` 和 `tio/{thingId}/custom/ota/status`。设备可以发布和订阅自己名下的这两个自定义 Topic。需要沿用 ACL 的发布和订阅方向限制时，使用上表的 `down` 和 `up` 路径。启用 NATS bridge 时，设备上报的 `custom/**` 会转发到对应 subject，服务端下发的 `down/**` 不会出现在 NATS。

### 下发任务

```json
{
  "reqId": "req-001",
  "taskId": "ota-001",
  "type": "app",
  "meta": {
    "version": "1.0.3",
    "md5": "5d41402abc4b2a76b9719d911017c592",
    "content-type": "application/octet-stream",
    "content-length": 1570000
  },
  "fileUrl": "https://a/fw-v1.0.3.bin"
}
```

- `reqId` 由任务生成方指定，在同一设备内唯一。OTA 服务保存它与 `taskId` 的对应关系，用于关联设备上报。
- `taskId` 是 OTA 任务 ID。同一次任务下发重试沿用原 `taskId` 和 `reqId`，设备可按 `taskId` 去重并重报当前状态。
- `type` 是升级类型，例如 `app`、`appconfig` 或 `os`。
- `meta` 可省略，字段可按升级类型扩展。示例中的 `version`、`md5`、`content-type` 和 `content-length` 分别表示目标版本、文件 MD5、媒体类型和文件字节数。
- `fileUrl` 是设备下载更新包的地址，通常为 HTTP 或 HTTPS URL，推荐使用 HTTPS。

### 上报状态

```json
{
  "reqId": "req-001",
  "taskId": "ota-001",
  "status": "ongoing",
  "progress": 80,
  "timestamp": 1662514061000
}
```

失败时携带错误信息：

```json
{
  "reqId": "req-001",
  "taskId": "ota-001",
  "status": "failed",
  "errCode": 1400,
  "errMsg": "invalid url",
  "timestamp": 1662514061000
}
```

`reqId` 原样回传，`taskId` 为 OTA 任务 ID，OTA 服务按 `thingId` 和 `reqId` 关联任务。`status` 由设备上报，只取 `ongoing`、`done` 或 `failed`。`progress` 只在 `ongoing` 时携带，取值 0–100。`errCode` 和 `errMsg` 只在 `failed` 时携带，分别表示错误码和错误描述。`timestamp` 是设备上报时的 Unix 毫秒时间戳。

### 任务状态

| 状态 | 含义 | 来源 |
|---|---|---|
| `pending` | 任务已创建，等待设备开始执行 | OTA 服务 |
| `ongoing` | 设备正在执行任务 | 设备上报 |
| `done` | 升级已完成，目标版本或配置已生效 | 设备上报 |
| `failed` | 设备执行升级失败 | 设备上报 |
| `canceled` | OTA 服务已取消任务 | OTA 服务 |

需要重启的升级，建议设备保存任务关联信息，重启后确认更新已生效再上报 `done`。OTA 服务应允许设备直接上报终态，并避免迟到的进度更新已记录的终态。若业务需要中止设备上已开始的升级，由 OTA 服务和设备另行约定取消交互。

## 协议扩展与兼容

通用控制能力通过新增 `{type}` 扩展，业务事件和高频数据使用 Event/Data。已发布的类型名称和方向保持稳定；Payload 可增加向后兼容的可选字段，不兼容变化使用新类型或协议版本。

## 业务服务订阅 Data/Event

data 和 event 消息不被 Tio 处理，启用 NATS bridge 时直接透传到对应 NATS subject。`nats.jetStream.enabled: true` 时消息保留在 Tio 创建的 `TIO_MQTT` stream 中，业务服务通过 durable consumer 消费；未启用 JetStream 时消息即发即弃，没有离线保留。

### 连接

使用 super-user 凭证通过 **NATS 协议**连接（非 MQTT），默认端口为 `4222`，可在 `nats.server.port` 中设置：

```go
nc, _ := nats.Connect("nats://host:port", nats.UserInfo("$biz", "password"))
js, _ := nc.JetStream()
```

### 消费 TIO_MQTT Stream

启用 `nats.jetStream.enabled: true` 时，Tio 在 bridge 启动时创建 stream `TIO_MQTT`，subjects 为 `$iothub.>` 和 `tio.>`，保留上限来自 `nats.jetStream.maxAgeSeconds`/`maxMsgs`/`maxBytes`。业务服务直接在该 stream 上创建 durable consumer，不要另建 subjects 与之重叠的 stream（NATS 会拒绝重叠定义）。

未启用 JetStream 时没有 stream 可消费，消息也不保留。

### Durable Consumer

Pull 模式（主动拉取）：

```go
sub, _ := js.PullSubscribe("tio.*.data", "biz-data", nats.ManualAck())
msgs, _ := sub.Fetch(10, 5*time.Second)
for _, msg := range msgs {
    fmt.Printf("%s: %s\n", msg.Subject, msg.Data)
    msg.Ack()
}
```

Push 模式（自动推送）：

```go
js.Subscribe("tio.*.event", func(msg *nats.Msg) {
    fmt.Printf("%s: %s\n", msg.Subject, msg.Data)
    msg.Ack()
}, nats.Durable("biz-event"), nats.ManualAck())
```

相同 durable name 的多实例**负载均衡**（每条消息只投递给一个实例）；不同 durable name 的多服务**独立消费**（各收全量消息）。

业务服务离线时消息在 stream 中保留（受 `MaxAge` 限制），重连后从上次 ack 位置继续消费。
