# `tio` 多活高可用架构设计：无状态单机 `comqtt` + NATS Cluster 协调总线

## 1. 背景、设计目标与边界

### 1.1 背景与选型依据

在 [NATS Server 作为 MQTT Broker 接入 1 万设备性能分析](./nats-mqtt-10k-analysis.md) 中已经分析过两条单一组件路线的局限：

- **纯 NATS Server（`nats` 分支）承担 MQTT + MQ**：每台设备 6 条 QoS 1 订阅会在 `$MQTT_msgs` 上放大为 6 倍 JetStream Consumer（1 万设备 = 6 万 Consumer），重连风暴与 3 节点 Raft 元数据同步极易成为稳定性瓶颈。
- **直接依赖 `comqtt` 自带集群**：`comqtt` 的集群实现尚未在万级生产高可用场景下经过充分验证，一旦将其作为分布式状态底座，将引入难以定位的集群同步与死锁风险。

因此，本设计基于当前 `feat_comqtt_nats` 分支的既有边界，采用**“单机无状态 `comqtt` 网关 + NATS Cluster 协调总线与业务 MQ”**的混合架构：**完全不使用 `comqtt` 集群功能**，仅利用 `comqtt` 承接本机 MQTT TCP/WS 接入，把所有跨节点状态同步、指令路由、会话接管（Takeover）与业务消息持久化全部交给成熟的 **NATS Cluster**。

### 1.2 设计目标

1. **多活高可用（Active-Active）**：多台 `tio` 节点平等接入设备与 HTTP 请求；任意单 `tio` 节点宕机或滚动升级时，设备自动重连至其余节点，业务秒级恢复。
2. **万级以上线性扩展**：单节点已验证可承载 10k–40k 路灯全真模型（见 [RESULTS.md](../scripts/perf/RESULTS.md)），3 节点起步即可稳定支撑 30k–100k 设备，且 NATS Cluster 上的跨节点协调订阅数**只与 `tio` 节点数 K 成正比（O(K)），与设备数 N 无关**。
3. **业务 MQ 持久化高可用**：通过 NATS JetStream `TIO_MQTT` Stream 多副本（`Replicas: 3`）保障设备上行数据与 presence 事件不丢。
4. **演进平滑、可替换性强**：所有跨节点逻辑封装在 [connector.Connector](../connector/connector.go) 接口之后，上层 `shadow`、`method`、`job`、`rule` 基本零感知；同时保留单机模式下零外部依赖的极简启动方式，也为未来替换为自研 MQTT 协议栈或外置 EMQX 集群留出清晰接口边界。

### 1.3 非目标与演进边界

- **默认面向 `CleanSession=true` 设备模型**：本方案不在节点间迁移未确认的 MQTT QoS 1/2 离线会话队列；设备断线重连到新节点后重新建立订阅并按需拉取 shadow（`get`）或接收最新 `desired` delta。
- **未来如需完整 `CleanSession=false` 跨节点离线会话或设备间 M:N 任意主题多播**：届时可通过实现新的 `connector.Connector` 适配器接入外置 EMQX 集群，无需推翻上层业务与 NATS 业务 MQ。

---

## 2. 总体架构与分层职责

```mermaid
flowchart TD
    Devices["物联网设备群 (10k - 100k+ MQTT/TLS)"] --> L4LB["四层负载均衡 (NLB / HAProxy / LVS)"]
    BizAPI["上层业务系统 / 运维控制台"] --> L7LB["七层负载均衡 (HTTP API)"]

    L4LB --> Tio1
    L4LB --> Tio2
    L4LB --> Tio3
    L7LB --> Tio1
    L7LB --> Tio2
    L7LB --> Tio3

    subgraph TioCluster["tio 无状态多活节点群"]
        Tio1["tio-node-1: API + 业务层 + ClusterConnector + 单机 comqtt + NATS Bridge"]
        Tio2["tio-node-2: API + 业务层 + ClusterConnector + 单机 comqtt + NATS Bridge"]
        Tio3["tio-node-3: API + 业务层 + ClusterConnector + 单机 comqtt + NATS Bridge"]
    end

    Tio1 <-->|"Core NATS 路由/Takeover + KV + JetStream"| NatsCluster["NATS Cluster (3 节点, Raft 3 副本)"]
    Tio2 <-->|"Core NATS 路由/Takeover + KV + JetStream"| NatsCluster
    Tio3 <-->|"Core NATS 路由/Takeover + KV + JetStream"| NatsCluster

    Tio1 --> DB[("MySQL 高可用主从 / 集群")]
    Tio2 --> DB
    Tio3 --> DB

    NatsCluster -->|"TIO_MQTT Stream (Durable Consumer) / Core NATS"| BizConsumers["上层业务消费服务集群"]
```

### 2.1 四层职责划分

| 分层 | 核心组件 | 职责 | 是否有状态 |
|---|---|---|---|
| **接入负载均衡层** | L4 LB（TCP/TLS 透传）+ L7 LB | 将设备 MQTT 连接与业务 HTTP 请求均摊至健康 `tio` 节点，节点失联时摘除 | 无状态 |
| **MQTT 接入与控制层** | `tio` 节点（内嵌单机 `comqtt`，`storage.type: none`） | 终结本机 MQTT 连接、设备鉴权/ACL、处理上行 `shadow` / `ntp` / `method resp`、运行本地 `embed-mqtt` 规则 | **仅本机临时会话状态**（可随时丢弃重连恢复） |
| **协调总线与 MQ 层** | NATS Cluster（3 节点） | Core NATS 跨节点下行/踢人/Method 回包转发；NATS KV 维护路由表/Retained/节点租约；JetStream `TIO_MQTT` 持久化设备业务数据 | **强一致集群状态**（Raft 3 副本） |
| **持久化数据层** | MySQL HA | 存储 Thing 元数据、设备 Shadow（乐观锁 `version`）、`conn_status` 在线状态、Job 任务状态 | 持久化主存储 |

### 2.2 NATS Cluster 的两种部署形态

当前 `feat_comqtt_nats` 的 [bridge/nats/bridge.go](../bridge/nats/bridge.go) 与 [bridge/nats/server.go](../bridge/nats/server.go) 已经同时支持 `embedded`（含 `clusterPort`、`routes`、`routeTls`）与 `external` 两种模式：

- **`mode: external`（生产多活推荐）**：独立部署 3 节点 NATS Server 集群，所有 `tio` 节点通过 `nats.url` 连接。**优点**：`tio` 滚动升级或重启时不会引发 NATS Raft Leader 频繁切换，运维边界最清晰，`tio` 扩容到 5~10 个节点时 NATS 仍保持稳定 3 节点规模。
- **`mode: embedded`（轻量一体部署）**：3 台 `tio` 进程各自内嵌 NATS Server 并通过 `routes` 组成 3 节点集群（大于 3 台 `tio` 时其余节点可使用 `external` 模式接入这 3 个内置 NATS 节点）。**优点**：适合中小规模私有化现场，保持 3 个进程开箱即用、不额外增加中间件进程。

---

## 3. 核心设计：基于 NATS Cluster 的跨节点协调层（`ClusterConnector`）

为了不修改上层 `shadow`、`thing`、`rule` 等业务代码，在 [connector/mqtt/embed.Broker](../connector/mqtt/embed/embed_broker.go) 之上新增一层包装器 **`ClusterConnector`**（实现 [connector.Connector](../connector/connector.go) 接口）：

- **单节点模式**：`tio` 直接注入 `*embed.Broker`（零开销，行为与当前 `feat_comqtt_nats` 完全一致）。
- **集群模式**：`tio` 注入 `*cluster.Connector`，内部持有 `local *embed.Broker` 与复用 `bridge/nats` 的 `nats.Conn` / `JetStreamContext`；本地有连接则走内存直发，不在本机则通过 NATS Cluster 透明路由到目标节点。

```text
上层业务 (shadow / method / job / thing / rule / api)
                       │  调用 connector.Connector 接口
                       ▼
           [ ClusterConnector ]  (cluster.enabled = true 时启用)
            ├── 本地路由命中 ──▶ [ embed.Broker (单机 comqtt) ]
            └── 跨节点路由   ──▶ [ NATS Cluster (Core NATS + KV) ]
```

### 3.1 全局在线路由表与 Subject 规划

#### 1. 极简 NATS 路由 Subject（总订阅数 = 3 × 节点数）

每个 `tio` 节点启动时拥有全局唯一 `nodeId`（例如复用 `nats.server.serverName` 或主机名/配置节点 ID），在 NATS 上仅建立 **2 条 Core NATS 订阅**（外加 Method 回包 1 条，共 3 条）：

| Subject | 消费者 | 用途 |
|---|---|---|
| `$tio.node.{nodeId}.down` | 仅 `{nodeId}` 节点 | 接收其他节点转发来的定向设备下行消息（`Publish` / `PublishReliable`） |
| `$tio.node.{nodeId}.ctrl` | 仅 `{nodeId}` 节点 | 接收跨节点控制指令（Session Takeover 踢旧、REST `Close`/`CloseAll`） |
| `$tio.node.{nodeId}.mresp` | 仅 `{nodeId}` 节点 | 接收跨节点 Direct Method 执行结果回包 |

> **关键点**：整套跨节点路由完全使用 **Core NATS**（内存直通，微秒级延迟）和 **3 个全局固定前缀的 NATS KV Bucket**，**不会为每台设备创建任何 NATS 订阅或 JetStream Consumer**。

#### 2. 全局路由表 KV Bucket：`TIO_PRESENCE`

- **Key**：`{thingId}`（单设备单 Key，10k 设备仅 10k 个 KV 条目，约几 MB 内存/磁盘）
- **配置**：`Replicas: 3`（单节点测试为 1），`History: 1`
- **Value（JSON）**：

```json
{
  "thingId": "lamp-00001",
  "nodeId": "tio-node-1",
  "clientId": "lamp-00001",
  "connected": true,
  "epoch": 1733136000123456789,
  "revision": 42,
  "remoteAddr": "10.0.1.15:54321",
  "updatedAtUs": 1733136000123456
}
```

- **本地路由缓存**：每个 `tio` 节点启动时通过 NATS `kv.WatchAll()` 在内存中维护一张无锁/分片读的 `thingId -> RouteEntry` 映射表。
  - **查询耗时**：`IsConnected(thingId)`、`ClientInfo(thingId)`、`AllClientInfo()` 与下行选路全部先查本地 `liveByUser`（O(1)），未命中再查内存路由缓存（O(1)），**热路径零网络 RTT、零 DB 查询**。
- **与 MySQL `conn_status` 同步**：设备真实上下线仍由当前 owner 节点触发本地 `presenceHandler`，通过现有的 `presenceBatcher`（每批 100 条 / 50ms flush）批量写入 MySQL；跨节点接管时严格携带递增时间戳或 CAS 版本，避免旧节点延迟覆盖新状态。

---

### 3.2 跨节点下行路由（Downlink Forwarding）

当上层业务通过 HTTP API 向 `tio-node-2` 发起 `PUT /api/v1/things/lamp-00001/shadows/default/state/desired`，而设备 `lamp-00001` 当前连在 `tio-node-1` 时，路由流程如下：

```mermaid
sequenceDiagram
    participant API as "HTTP API (tio-node-2)"
    participant CC2 as "ClusterConnector (tio-node-2)"
    participant NATS as "NATS Cluster (Core NATS)"
    participant CC1 as "ClusterConnector (tio-node-1)"
    participant Local as "embed.Broker (tio-node-1)"
    participant Dev as "Device (lamp-00001)"

    API->>CC2: PublishReliable("$iothub/things/lamp-00001/shadows/name/default/update/delta", payload)
    CC2->>CC2: 查本地 liveByUser -> 未在线
    CC2->>CC2: 解析 thingId="lamp-00001", 查路由缓存 -> nodeId="tio-node-1"
    CC2->>NATS: Publish("$tio.node.tio-node-1.down", {topic, payload, reliable: true})
    NATS-->>CC1: 投递消息
    CC1->>Local: local.PublishReliable(topic, payload)
    Local->>Dev: MQTT PUBLISH (QoS 1)
```

#### Topic 到目标 `thingId` 的解析与特殊路由规则

`ClusterConnector.Publish` / `PublishReliable` 需要从 MQTT Topic 中提取路由目标：

1. **单设备定向下行（绝大部分流量）**：
   - Legacy 协议：`$iothub/things/{thingId}/...`、`$iothub/user/things/{thingId}/...`
   - Simple 协议：`tio/{thingId}/...`
   - 规则：先查本地 `local.IsConnected(thingId)`，命中直接本地下发；否则查全局路由缓存得到 `targetNodeId`，仅发往 `$tio.node.{targetNodeId}.down`（单播，不广播）。
   - **路由缓存兜底**：若本地未命中且路由缓存的 `targetNodeId` 记录刚巧过期（极小概率发生于刚切走的窗口），目标节点收到后发现本机已无该设备连接，直接丢弃即可（与本地 MQTT 发布时设备恰好离线语义一致）。
2. **自定义非 `thingId` 主题或通配广播（如规则引擎 Sink 发布自定义公共主题）**：
   - 无法提取 `thingId` 时，若开启集群广播转发，可发往 `$tio.cluster.broadcast.down`（携带 `originNodeId` 防回环），各节点收到后投递给本机订阅该主题的客户端。
3. **跨节点 Retained 消息（`PublishRetained`）与 Presence 通道分离**：
   - 避开 `comqtt` 文档指出的“不能多进程共享 Redis `keyPrefix`”限制：将需要跨节点生效的业务/规则 Retained 消息（通过 `PublishRetained` 或客户端 `RETAIN=1` 写入）同步写入 NATS KV Bucket **`TIO_RETAINED`**（Key 为 base64url(topic)，Value 包含 payload、原 QoS、可传递 MQTT 5 属性及绝对过期时间；空 payload 删除）。
   - 各节点通过 `WatchAll()` 将 `TIO_RETAINED` 增量同步到本机 `comqtt` 内存 Retained 索引中，设备重连到任意节点均可毫秒级从本机内存读取最新业务 Retained 消息。
   - **Presence 不再写入 `TIO_RETAINED`**：集群模式下彻底关闭旧 MQTT retained presence（`$iothub/things/{id}/presence`），北向在线快照统一走 HTTP API / NATS KV `TIO_PRESENCE`，北向事件流统一走 NATS `tio.{id}.presence`（`TIO_MQTT` Stream）；如需本机服务端/Rule Engine 通过 MQTT 订阅事件，可显式配置 `connector.mqttBroker.presenceTopics: event`，仅在本机发射非 retained `tio/{id}/presence`（仅 `superUsers` 可订阅）。升级时按下述步骤清空旧快照。

从 Phase 2 切换时安排停机窗口，确认 `TIO_RETAINED` 中没有需要保留的业务消息。

1. 外置 NATS 先停止所有 Phase 2 节点，再用 JetStream 管理接口删除 `TIO_RETAINED` bucket。
2. 内嵌 NATS 先关闭写入入口并排空 MQTT 会话，待离线提交完成后，保留 JetStream quorum，通过管理接口清空 `KV_TIO_RETAINED` stream。确认已清空再停止所有 Phase 2 节点。
3. 启动新版本，由应用确保空 bucket 就绪。开放接入前确认旧 presence 不回放，验证新增业务 retained 能跨节点回放。保留其他 JetStream 资源和存储目录。

单机使用 Badger 或 Redis 持久化时，关闭旧 presence 发布后可用 MQTT superuser 订阅 `$iothub/things/+/presence` 收集旧快照，向对应 topic 发送空 payload 的 retained PUBLISH。重启后确认这些快照没有回放，并验证仍需保留的业务 retained。

---

### 3.3 跨节点会话接管（Takeover）与主动踢人（Kick）

#### 1. 跨节点 Takeover（防双活僵尸连接 & 防虚假离线）

在单机 `comqtt` 中，同 ClientID 新连接顶掉旧连接时，`comqtt` 会给旧连接记录 `packets.ErrSessionTakenOver`，[presence_hook.go](../connector/mqtt/embed/presence_hook.go#L64-L66) 据此跳过发布 `disconnected` 事件，防止误报离线。

跨节点后，设备因网络切换从 `tio-node-1` 漂移重连到 `tio-node-2`，需在集群层面复刻这一语义：

```mermaid
sequenceDiagram
    participant Dev as "Device (lamp-00001)"
    participant Tio2 as "tio-node-2"
    participant KV as "NATS KV (TIO_PRESENCE)"
    participant NATS as "NATS Cluster"
    participant Tio1 as "tio-node-1"

    Dev->>Tio2: MQTT CONNECT (clientId=lamp-00001)
    Tio2->>Tio2: 鉴权通过, 本地建连 (newEpoch)
    Tio2->>KV: 读取旧记录 (oldNode=tio-node-1, oldRev, oldEpoch)
    Tio2->>KV: CAS Put(nodeId=tio-node-2, epoch=newEpoch, expectedRev=oldRev)
    Tio2->>NATS: Publish("$tio.node.tio-node-1.ctrl", Takeover{thingId, clientId, maxEpoch: newEpoch})
    Tio2->>Tio2: 本地批处理写 MySQL conn_status (online, epoch=newEpoch)
    NATS-->>Tio1: 收到 Takeover 指令
    Tio1->>Tio1: 检查本地连接 epoch < newEpoch -> 标记 suppressed, CloseWithTakeover(clientId)
    Note over Tio1: 因已被标记 takeover, tio-node-1 不写 KV 离线, 不写 DB 离线, 不发 disconnected 事件
```

- **并发竞态保护**：若两个节点几乎同时收到同一设备的重连请求，NATS KV 的 **Revision CAS（`kv.Update`）** 与 **单调递增时间戳/混合逻辑时钟 `epoch`** 决定唯一胜出者；`tio-node-1` 仅在收到 `maxEpoch > localConnEpoch` 时才关闭旧连接，绝不会误杀更晚建立的新连接。

#### 2. 主动踢人（`Close` / `CloseAll` / `Remove`）

当管理 API `DELETE /api/v1/mqttBroker/clients/{thingId}` 打到 `tio-node-2` 时：
1. 若本机存在该设备连接，先关闭本机连接。
2. 查路由表得知还连在（或可能连在）`tio-node-1`，通过 **Core NATS Request-Reply** 向 `$tio.node.tio-node-1.ctrl` 发送 `Kick{thingId}`（超时 2s）。
3. `tio-node-1` 调用本地精确物理会话关闭并返回确认结果（`found` + `closedRev`）；`Remove(thingId)` 仅在确认关闭物理会话或 KV 已离线时按 revision CAS 清理 `TIO_PRESENCE`（集群模式不再写/删 presence retained）。

---

### 3.4 Direct Method 跨节点同步调用（[shadow/method.go](../shadow/method.go)）

当前 `shadow/method.go` 的 `mqttMethod` 在单机下工作方式是：
1. 启动时调用 `connector.Subscribe("$iothub/things/+/methods/+/resp", ...)`。
2. 调用 `InvokeMethod` 时生成 16 字符唯一 `clientToken`，存入本机内存 `pending sync.Map`，发布请求后阻塞等待 `outCh` 或 `RespTimeout`。

**多节点下的问题**：HTTP `POST /api/v1/things/{id}/methods/{name}` 打到 `tio-node-2`，请求通过 `$tio.node.tio-node-1.down` 发给了 `tio-node-1` 上的设备；但设备回传的 `methods/{name}/resp` 只会被 `tio-node-1` 自己的 `embed.Broker` 收到，`tio-node-2` 的 `pending` 等不到回包而超时。

#### 跨节点 Method 回包方案

结合现有代码改动最小的方案如下（**无需广播全量设备消息**）：

1. **请求携带发起方 `replyNodeId`**（推荐）：
   - 扩充 `MethodReq` 传输封装或通过全局/本地 `clientToken -> originNodeId` 轻量映射，或者直接在 `ClusterConnector` 的 Method 通道中使用 **Core NATS 订阅响应**：
   - 更干净的方式：利用 `clientToken` 本身全局唯一（`NewClientToken()` 为 96-bit 随机 Base64URL），在 `ClusterConnector.PublishReliable` 识别到 topic 为 `methods/{name}/req`（或 simple `tio/{id}/down/method_req`）时，将 `{originNodeId, clientToken}` **随跨节点转发信封一起发给 `tio-node-1`**，并在 `tio-node-1` 本地记录一张带 TTL（如 `max(30s, respTimeout)`）的 `tokenOriginCache[clientToken] = originNodeId`。
   - 当 `tio-node-1` 上设备返回 `methods/{name}/resp` 时：
     - `tio-node-1` 本机的 `mqttMethod` 回调先检查本机 `pending`；若存在（说明请求本就打在 `tio-node-1`），直接本地唤醒；
     - 若本机 `pending` 不存在，查 `tokenOriginCache[clientToken]` 得到 `tio-node-2`，通过 Core NATS 发往 `$tio.node.tio-node-2.mresp`；
     - `tio-node-2` 收到 `$tio.node.tio-node-2.mresp` 后注入本地 `mqttMethod` 响应处理器，唤醒等待中的 HTTP goroutine！
2. **兜底（如果 `tokenOriginCache` 缺失，例如极端异常）**：不盲目广播全集群，直接等待超时或可配置仅在 `clientToken` 未命中时返回 debug 日志；因为 100% 的跨节点 method 下行都是经由 `tio-node-2 -> tio-node-1` 路由的，`tio-node-1` 在下发请求给设备前就已把 `tokenOriginCache[clientToken] = tio-node-2` 写入本机内存，**先写映射再下发给设备，逻辑上不存在时序竞态**。

> **Simple 协议同理**：若设备使用 `tio/{id}/down/call` 与 `tio/{id}/up/call_resp`（dual/simple 模式），使用完全相同的 `clientToken` 回包路由机制即可。

---

### 3.5 节点存活租约与僵尸在线清理（Reconciliation）

单节点模式无宕机残留问题；多节点模式下如果 `tio-node-1` 进程被 `kill -9` 或宿主机断电，其上承载的数千台设备来不及发 `DISCONNECT`，`TIO_PRESENCE` 和 MySQL 中的在线状态会暂时滞留为 `online`。

#### 基于 NATS KV TTL 的节点租约 + 清理巡检

1. **节点租约 Bucket：`TIO_NODES`**
   - Key：`{nodeId}`
   - 配置：`TTL: 8s`（NATS Server 2.12+ 支持 KV Bucket/Per-Key TTL；或者 Value 中写入 `heartbeatUnixMs` 由巡检判断超时）。
   - 每个 `tio` 节点每 **2s** 更新一次自身租约 Key。
2. **故障检测与接管清理**：
   - 所有存活节点每 **1s** 执行一次轻量巡检（可通过分布式锁 Key `TIO_LOCKS/reconciler` CAS 抢占，同一时刻仅 1 个存活节点担任巡检 Leader）。
   - 发现某个 `deadNodeId` 在 `TIO_NODES` 中已过期（超过 8s 未续约）：
     - 扫描 `TIO_PRESENCE` 中 `connected == true && nodeId == deadNodeId` 的条目（按批处理，避免瞬时冲击 DB）；
     - 注意：如果设备已经先一步自动重连到了 `tio-node-2`，其 `TIO_PRESENCE` 中的 `nodeId` 早已通过 CAS 变为 `tio-node-2`，**不会被误清理**；
     - 仅针对仍停留在 `deadNodeId` 的条目：CAS 更新 `TIO_PRESENCE` 为 `connected: false`，提交本地 `presenceBatcher` 批量更新 MySQL `conn_status`，并向业务 NATS `TIO_MQTT` Stream 补发 `disconnected` presence 事件（reason: `"node-lost"`）。
   - **15s 清理预算**：租约过期和巡检合计最多预算 9s，剩余 6s 用于扫描、CAS、写库及事件发布。故障注入从进程退出计时，按受影响设备数验证端到端耗时。

---

## 4. 全子系统多节点适配清单

基于仓库现有模块检查，除核心 `connector` 外，各上层子系统在多节点模式下的适配策略如下：

| 子系统 | 代码位置 | 单节点现状 | 多节点多活适配方案 |
|---|---|---|---|
| **Shadow** | [shadow/service.go](../shadow/service.go) | 已改为无行锁乐观锁 `setState`（`WHERE version` 重试）+ `presenceBatcher` | **天然兼容多节点写 DB**。需要注意 `shadow.Cache`（内存中缓存 Thing 状态/启用标志）：当某节点通过 HTTP 修改/删除 Thing 或更新 Shadow 时，通过 Core NATS `$tio.cluster.cache.invalidate` 广播失效消息给其他节点清理本地缓存（或缩短缓存逻辑）。 |
| **Direct Method** | [shadow/method.go](../shadow/method.go) | `pending` 仅存单机内存 | 采用 3.4 节的 `tokenOriginCache` + `$tio.node.{originNodeId}.mresp` 定向回包。 |
| **NTP** | `ntp/` | 收到设备请求后就地调用 `Publish` 回包 | **天然无状态**：设备连在哪个节点，就在哪个节点就地回复，无需跨节点转发。 |
| **Job 调度器** | [job/runner.go](../job/runner.go) | 每台 `tio` 启动后全量拉取并调度 DB 中的 Job，通过 `r.conn.IsConnected` 过滤在线设备并执行 | **必须改造避免多节点重复执行同一 Job**！推荐做法：使用 NATS KV `TIO_LOCKS/job-leader`（TTL 15s）做 **Active-Standby 调度器选主**，同一时刻仅 Leader 节点的 `JobRunner` 负责派发任务；由于 `r.conn` 注入了 `ClusterConnector`，`IsConnected` 与下行 `PublishReliable` 会自动透明跨节点触达任意节点上的在线设备，Leader 宕机后 15s 内由备用节点接管。 |
| **Rule Engine** | [rule/source/embedmqtt.go](../rule/source/embedmqtt.go) / `rule/sink/embedmqtt.go` | `embed-mqtt` source 订阅本机 MQTT；`embed-mqtt` sink 调用 `mainConn.PublishReliable`/`PublishRetained` | **Source 天然分片不重复**：设备连在哪个节点，仅由该节点的 `embed-mqtt` source 触发规则（避免多节点重复触发同一条设备上报）；**Sink** 自动经由 `ClusterConnector` 跨节点路由下行或写入 `TIO_RETAINED`。<br>（若规则引擎使用 `nats` / `amqp` / `mqtt` 等外部 source，则建议在对应 source 配置 Queue Group / 共享订阅，避免全集群重复消费。） |
| **NATS Egress Bridge** | [bridge/nats/worker.go](../bridge/nats/worker.go) | 单 `queueWorker` 同步调用 `js.Publish` 等待 ack | 多节点下每台 `tio` 均分上报流量，单机突发压力已按节点数稀释 K 倍；同时建议将 `jetStreamPublisher` 升级为 **有界异步 `PublishAsync` 窗口**（例如 `MaxAckPending=256`）或分片多 worker，彻底消除 50k msg/s 极端突发长尾。 |
| **HTTP 监控与踢人** | `connector/mqtt/http.go` | 仅查询/操作本机 `embed.Broker` | 连接状态查询与踢人接口直接走 `ClusterConnector`（全局 `TIO_PRESENCE` + 跨节点 Kick）；`/mqttBroker/embed/stats` 保持返回本机节点指标（用于单机运维观测）。 |

---

## 5. 故障场景与容错设计（Failure Modes）

| 故障场景 | 影响范围 | 恢复机制与行为 | RTO（恢复时间目标） |
|---|---|---|---|
| **单台 `tio` 节点宕机 / 发版重启** | 仅影响连在该节点上的设备（例如 1/3 连接） | 1. L4 LB 健康检查摘除故障节点；<br>2. 设备侧 MQTT KeepAlive 超时或 TCP RST 后自动重连至其余健康 `tio` 节点；<br>3. 未能在重启前重连的僵尸连接由 `TIO_NODES` 租约超时后被巡检 Leader 统一标记离线并补发事件。 | 设备重连 **2–10s**；僵尸清理 **≤ 15s** |
| **NATS Cluster 单节点宕机（3 节点挂 1 个）** | 零消息丢失；可能出现 1–2s 短暂 Raft Leader 重选抖动 | 1. 剩余 2 节点维持多数派 quorum，Core NATS、KV 与 `TIO_MQTT` Stream（`Replicas: 3`）继续正常服务；<br>2. Bridge 的内存环形队列（`bridgeQueue`）自动缓冲抖动期间的 QoS >= 1 上行消息并在重连后 flush。 | **1–3s**（对设备连接零中断） |
| **网络闪断引发跨节点重连竞态（半开连接）** | 单设备出现新旧两个 TCP 连接跨在不同节点 | `TIO_PRESENCE` CAS 更新 + 单调 `epoch` 驱动旧节点 Takeover 静默踢旧，**不发虚假 `disconnected` 事件**，最终状态严格收敛到新连接。 | **毫秒级** |
| **10k 设备同时集中重连风暴** | 连接瞬时冲击鉴权、DB 与 NATS KV | 1. `comqtt` `storage.type: none` 保障 60k 订阅在内存秒级完成，无 Consumer 建删阻塞；<br>2. MySQL 配置满足 `maxOpenConns < back_log`，并可为 Thing 密码校验增加短期本地缓存（如 30s TTL + 变更广播失效）减轻 DB 读压力；<br>3. `presenceBatcher` 将万级上下线写库合并为 ~100 次批量 SQL。 | **5–12s** 全量恢复 |
| **MySQL 主库短暂不可用或主从切换** | Shadow 读写、新设备鉴权暂受影响 | 已建立连接的设备上报（data/event）继续通过内存队列进入 NATS MQ 不受 DB 阻塞；`presenceBatcher` 失败批次仅重入队当前批次并退避 1s 重试，恢复后自动补齐在线状态。 | 依赖 MySQL HA 切换时间 |

---

## 6. 代码落点与配置设计

### 6.1 建议的代码模块边界

```text
tio/
├── connector/
│   ├── connector.go              # 现有接口保持不变（新增可选 ClusterStats / RouteInfo 接口）
│   ├── mqtt/embed/               # 保持纯单机 comqtt 适配，新增 CloseWithTakeover(clientId, maxEpoch)
│   └── cluster/                  # [新增] ClusterConnector 实现
│       ├── connector.go          # 实现 connector.Connector：本地优先 + NATS 定向转发
│       ├── route.go              # TIO_PRESENCE KV 读写、CAS Takeover、WatchAll 本地缓存
│       ├── retained.go           # TIO_RETAINED KV 同步与本地 comqtt 内存回放
│       ├── method_router.go      # tokenOriginCache + $tio.node.{id}.mresp 跨节点回包
│       ├── lease.go              # TIO_NODES 心跳租约 + 宕机节点僵尸状态清理
│       └── topic.go              # legacy / simple topic -> thingId 解析器
├── bridge/nats/
│   ├── bridge.go                 # 暴露 AppConn() / JetStream()，支持 Stream Replicas 配置
│   └── worker.go                 # [优化] jetStreamPublisher 改为有界异步 PublishAsync 窗口
├── shadow/
│   ├── method.go                 # 配合 ClusterConnector 支持注入/拦截 token 回包
│   └── service.go                # 增加 Thing/Shadow 缓存跨节点失效通知
├── job/
│   └── runner.go                 # 增加基于 NATS KV 租约锁的 Leader 选主，防止多节点重复调度
└── config/
    └── config.go                 # 新增 cluster: 配置段（向后兼容默认关闭）
```

### 6.2 配置示例（兼容现有单机配置，按需开启集群）

在现有 `config.yaml` 与 [config-nats.default.yaml](../config-nats.default.yaml) 基础上，仅需增加精简的 `cluster` 配置段即可实现单机向多活集群的平滑切换：

```yaml
# config.yaml（以 3 节点多活，接入独立 3 节点 NATS Cluster 为例）
connector:
  mqttBroker:
    tcpPort: 11883
    wsPort: 0
    storage:
      type: none          # 必须保持 none 或单机独立存储；集群状态下禁止多节点共享同一 Redis keyPrefix

cluster:
  enabled: true
  nodeId: tio-node-1      # 集群内唯一标识；未填时默认复用 nats.server.serverName 或 hostname
  heartbeatInterval: 2s
  leaseTTL: 8s
  reconcileInterval: 1s
  presenceReplicas: 3     # TIO_PRESENCE / TIO_RETAINED 副本数（3 节点集群设为 3）
  jobLeaderLock: true     # 启用基于 NATS KV 的 Job 调度单活选主

nats:
  enabled: true
  mode: external          # 生产多活推荐 external；轻量 3 节点一体部署可用 embedded + routes
  url: "nats://10.0.0.11:4222,nats://10.0.0.12:4222,nats://10.0.0.13:4222"
  jetStream:
    enabled: true
    replicas: 3           # TIO_MQTT Stream 副本数（需在 bridge.ensureStream 中透传）
    maxMsgs: 1000000
    maxBytes: 10737418240 # 10 GiB
  bridgeQueue:
    maxMessages: 20000
    maxBytes: 64m
  appClient:
    user: $tio-app
    password: strong-password
```

---

## 7. 分阶段演进路线图与验收标准

### 7.1 分阶段落地计划

1. **Phase 1：稳住 1 万设备生产基线（短期，1–2 周）**
   - 保持 `feat_comqtt_nats` 当前单节点接入架构上线，先将 **NATS MQ 层**通过 `mode: external` 接入 3 节点 NATS Cluster（`TIO_MQTT` Stream 配置 `Replicas: 3`），保障上层业务消费高可用；
   - 优化 [bridge/nats/worker.go](../bridge/nats/worker.go) 为有界异步 `PublishAsync` 窗口，消除极端突发长尾；
   - 增加 `Thing` 鉴权短期缓存（TTL + 变更失效），防止连接风暴冲击 MySQL `back_log`。
   - 10k 单节点 Linux 实测与适用范围见 [Phase 1 Linux 验证记录](2026-12-03-linux-phase1-validation.md)。
2. **Phase 2：`ClusterConnector` 多活核心闭环（中期，2–3 周）**
   - 实现 `connector/cluster/`：`TIO_PRESENCE` 路由表与缓存、跨节点下行转发、跨节点 Takeover / Kick、Direct Method 跨节点回包；
   - 补充 `Shadow` 缓存失效广播与 `TIO_RETAINED` 同步；
   - 完成 2~3 节点本地/容器集成测试，验证任意节点 API 与任意节点设备互通。
3. **Phase 3：全系统高可用与混沌压测验收（长期，1–2 周）**
   - 实现 `TIO_NODES` 租约巡检清理与 `JobRunner` 分布式选主；
   - 使用 `scripts/perf` 在 **3 节点 `tio` + 3 节点 NATS Cluster + HAProxy L4 LB + MySQL** 拓扑下完成规模化压测与故障注入演练。

### 7.2 多节点高可用验收标准（基于 `scripts/perf`）

1. **基准容量**：3 节点 `tio` 接入 **30,000 台** `lamp` 模型设备（180k 订阅），HTTP 流量随机打到任意节点，跨节点 `get` / `update` / `delta` / `method` 成功率 ≥ 99.9%，NATS `TIO_MQTT` 消费 0 丢消息。
2. **节点宕机故障注入**：在 10,000 台设备稳态运行期间直接 `kill -9` 其中 1 台 `tio` 节点：
   - 其余 2 台节点与业务 API 零报错；
   - 掉线约 3,333 台设备经 LB 自动重连在 **15s 内全部恢复上线**；
   - 人工制造未重连设备（断网模拟）在 **15s 内**被健康节点清理并补发 `disconnected` 事件，数据库 `conn_status` 与真实在线完全一致。
3. **跨节点 Takeover 压测**：对 2,000 台设备强制通过 LB 切到另一台 `tio` 节点重连，旧节点无残留连接、无虚假离线告警，新节点下行与 method 100% 立即生效。
4. **NATS 节点故障注入**：在持续上报期间重启 1 台 NATS 节点，3 节点集群自动切主，`tio` 桥接内存队列无丢弃或可控缓冲后全量补发到 `TIO_MQTT`。
