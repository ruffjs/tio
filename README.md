# tio

[![Test](https://github.com/ruffjs/tio/workflows/test/badge.svg)](https://github.com/ruffjs/tio/actions?query=workflow:test)
[![Release](https://img.shields.io/github/v/release/ruffjs/tio)](https://github.com/ruffjs/tio/releases)
[![API Docs](https://img.shields.io/badge/api-documentation-blue)](https://ruffjs.github.io/tio/)
[![license][license]](LICENSE)

[中文](README.md) | [English](README_en.md)

`tio` 是一个轻量的 IotHub 核心实现。

  
>`t` 代表 **tiny**（微小），`io` 代表其职责是在设备与服务端之间提供通信渠道，也可理解为 iothub。


## 为什么会有这个项目

在我们实际的项目和产品中，使用过和深度了解过 AWS IoT、Azure IotHub、阿里云物联网平台等。曾经遇到过以下场景和问题： 

- **私有化部署**：部署到客户指定的环境下，没有使用公有云的条件
- **物联网定向卡问题**：有些提供方只支持 IP 白名单，但公有云的服务往往会有多个 IP ，甚至不同区域解析到的 IP 也不一样，且 IP 过一段时间会发生变化
- **被公有云厂商绑定**：切换到不同公有云厂商的物联网平台，有比较大的成本
- **低成本运行**：初期业务尝试或规模比较小的项目，客户抱着尝试探索的目的，比较在乎成本控制，而公有云平台服务往往开通服务后有一个起步的每月费用
 
当我们去寻找一个支持私有化部署的 “IotHub”时，在开源社区中没找到一个这样定位的项目，大多是作为“物联网平台”的形式出现。然而，一些场景是不需要物联网平台中其他各种用不到的功能，也不愿意承受其比较重的代码实现和部署运维，加之各自的抽象设计和公有云厂商“经典”的抽象设计差异比较多。  

于是，就设想能不能基于各大云厂商通过多年实践和相互间学习借鉴而形成的 IoTHub 的核心抽象和设计，开发一个轻量实用的 “IoTHub”。一个完整的 IotHub 是个庞大的东西（见个云厂商的产品文档），但其核心内涵其实是对“物模型”（或叫设备模型）的抽象和设计，而物模型中 Shadow（设备影子或叫设备孪生）又是一个大家都事实上非常雷同的一个核心抽象。

基于此，tio 在 2022-09-07 日诞生。通过在多个项目和产品中的实践，确实能解决问题。想着其他有类似需求的人或许也需要这样的东西，于是将其完整开源出来。  


## 主要特点

- **轻量**：部署最简可以只有一个 golang 编译出的二进制程序（特别适合于开发、测试和设备数量不多的场景）；当然也可以根据需要使用不同的数据库和消息中间件来提供更好的性能
- **简单**：专注于 IotHub 的核心功能，不求大而全，保持简单稳定。并提供了 web 调试管理后台，便于调试和对 tio 接口的熟悉
- **实用**：简化与物联网设备的交互过程和实现，特别是通过`设备影子`（Shadow）的抽象简化了服务端和设备的交互
- **生产可用**：已在生产环境多个项目和产品中使用
- **与主流公有云 IotHub 一脉相承**：深度参考了主流公有云厂商的设计抽象，经得起推敲；对于熟悉这部分的人，其知识可被迁移使用；对于既有私有化部署又有公有云部署（使用公有云IotHub）的场景，其对接方式非常类似，不会对原有流程和代码带来大的影响

## 主要组件

- Thing：用于设备的基本管理，例如：CRUD、授权认证
- Connector：设备连接层，基于内嵌 comqtt MQTT Broker，支持 MQTT/TLS/mTLS/WS 接入；NATS 是可选的出口
- Shadow：设备影子，类似于 [AWS IoT Shadow](https://docs.aws.amazon.com/iot/latest/developerguide/device-shadow-document.html)、[Azure Device Twin](https://learn.microsoft.com/zh-cn/azure/iot-hub/iot-hub-devguide-device-twins)、[阿里云设备影子](https://help.aliyun.com/document_detail/53930.html)，各大公有云厂商都有设备影子（名称各有不同）的抽象，且其内涵都高度一致，在我们实际的项目开发中确实是非常有用的工具，极大地减少上层业务系统和设备交互的复杂度和心智负担
- 设备直接方法（Direct Method）：服务端对设备的方法调用，采用“请求-响应”模式，类似于 HTTP 请求。参考了 [Azure Direct method](https://learn.microsoft.com/zh-cn/azure/iot-hub/iot-hub-devguide-direct-methods) 的设计
- Job: 任务管理。通过批量、定时地将任务发送给设备执行，并管理任务的状态和生命周期，任务操作可以是设备直接方法调用、 Shadow 更新、自定义操作等 —— 一方面，加强了设备直接方法调用、 Shadow 更新的功能性和易用性，批量定时异步执行这些操作、并且有操作记录（即 Job 和 Task 的记录）；另一方面，自定义 Job 提供了一个通用的机制方便在设备上执行各类远程操作。


Shadow：

```
            Thing app                                     Back end
                          ┌───────────────────────┐
                          │        Shadow         │
                          │  ┌─────────────────┐  │
                          │  │      Tags       ├──┼─────── Read,write
                          │  └─────────────────┘  │
                          │  ┌─────────────────┐  │
                          │  │     States      │  │
                          │  │   ┌──────────┐  │  │
        Read,receive ─────┼──┼───┤ Desired  ├──┼──┼─────── Read,write
change notifications      │  │   └──────────┘  │  │        change notifications
                          │  │   ┌──────────┐  │  │
          Read,write ─────┼──┼───┤ Reported ├──┼──┼─────── Read
                          │  │   └──────────┘  │  │        change notifications
                          │  └─────────────────┘  │
                          └───────────────────────┘
                          
```

Shadow Query:  

Shadow 查询接口采用类 SQL 的方式查询，配合上灵活可扩展的 Shadow 属性，给到上层使用方很大自由，按需要的视图和查询条件让 Shadow 的数据获取有了很大的适应性。参考 [Azure](https://learn.microsoft.com/zh-cn/azure/iot-hub/iot-hub-devguide-query-language)。


## 连接层（Connector）

基于内嵌的 [comqtt](https://github.com/wind-c/comqtt) MQTT Broker，无需额外部署消息中间件。

- 支持 MQTT v3.1.1 协议接入（TCP、TLS/mTLS、WS/WSS）
- 支持密码、客户端证书、provision 和网关绑定认证
- 设备协议可在启动时选择 `legacy` 或 [Simple 协议](docs/simple-protocol.md)，并全局选择 JSON/CBOR 编码
- 无跨节点设备会话；NATS 只是可选的出口 bridge，不是设备入口

## 支持的数据库

- MySQL：用于生产环境
- sqlite3：用于测试、开发或轻量使用场景。当配置为 `":memory:"` 时，sqlite3 甚至支持内存模式，方便测试。请查看 `config.yaml` 进行相应配置

SQLite 只有一条连接，所有读写串行执行：设备数或写入频率上去后，Shadow、Job、Presence 会互相排队。生产环境请使用 MySQL；SQLite 仅用于开发和小规模部署。

## 运行

- 单机直接使用内嵌默认配置：MQTT `1883`、WebSocket `8083`、API `9000`；应用设置可通过 `config.yaml` 修改。
- 运行 `cd web && yarn && yarn build && cd - && go run cmd/tio/main.go`
- 访问 [http://127.0.0.1:9000](http://127.0.0.1:9000) 打开调试管理后台
- 访问 [http://127.0.0.1:9000/docs](http://127.0.0.1:9000/docs) 查看 API 文档

### 生产部署检查

默认配置面向本机开发，上线前至少确认：

- 替换默认凭证：API `basicAuth`、MySQL、`connector.mqttBroker.superUsers`，以及启用 NATS 时的 `nats.appClient`/`nats.systemClient`（见 `config-nats.default.yaml`）。NATS 内部账号密码为空时启动直接报错。
- 关闭调试：`log.level: info`，SQLite/MySQL 的 `showSql: false`，`pprof.enabled: false`。
- 不要把 `/docs`、`/metrics`、pprof 暴露到公网。
- NATS 凭证必须显式改成非空值；省略字段会沿用内置默认值（`public`），不会清除。不需要超级用户时写 `connector.mqttBroker.superUsers: []`。
- 请求体上限：普通接口 1 MiB，批量导入与规则配置 8 MiB；方法调用的 `data` 也受 1 MiB 限制。

**升级说明**：`auth.allowPasswordBootstrap` 默认关闭。之前依赖“设备首次连接时用上报密码写入 authValue”的部署，升级后空 authValue 的设备会认证失败。升级前请批量设置 authValue；或临时把 `auth.allowPasswordBootstrap` 设为 `true` 完成一轮接入，再改回 `false`。

### NATS 桥接（可选）

NATS 是可选的出口，不参与设备接入、认证、presence 或会话。`nats.enabled: false`（默认）时 tio 只运行内嵌 comqtt，全部 MQTT 功能正常。

启用后，bridge 只把白名单内的设备上报和一条 presence（`tio.{thingId}.presence`）转发到 NATS；Shadow、Method、NTP、Job 等控制面消息不会出现在 NATS。`nats.jetStream.enabled: false` 时消息即发即弃；启用后按 `maxAgeSeconds`/`maxMsgs`/`maxBytes` 保留，外部消费者可 replay。MQTT retained 状态始终由 comqtt 的 `storage` 保存，与 JetStream 无关。

单机部署直接使用默认 NATS 配置；需要修改端口、存储、TLS 或集群设置时，再创建独立配置文件。完整默认值及选项注释见 [config-nats.default.yaml](config-nats.default.yaml)，该文件在构建时嵌入程序。实际端口、TLS、数据目录和集群状态可查看 Info 日志 `NATS ready`。

需要定制时，复制默认文件：

```bash
cp config-nats.default.yaml nats.yaml
```

在 `config.yaml` 中引用（也可以直接内联 `nats:` 块）：

```yaml
nats:
  enabled: true
  mode: embedded            # embedded | external
  url: ""                   # external 模式
  configFile: ./nats.yaml
```

`embedded` 启动内嵌 NATS Server（端口、集群、TLS 见 `nats.server`）；`external` 用 `url` 和 `appClient` 凭据连接外部 NATS。`appClient`/`systemClient` 是 tio 内部账号，与设备认证无关。NATS 只接受 `$tio-app`/`$tio-sys` 和配置的超级用户，设备/thing 凭证不再能认证 NATS。

`nats.yaml` 只需保留要覆盖的字段，列表整体替换。文件引用路径相对于主配置；存储和证书路径相对于进程工作目录。修改源码中的默认文件需重新构建；日常定制使用 `nats.yaml` 后重启即可。

从旧版本迁移：`connector.type`、`connector.nats`、`connector.natsConfigFile` 已移除，NATS 配置改为顶层 `nats`；`nats.server.mqttPort`/`mqttTls` 改为 `connector.mqttBroker` 的端口和 TLS 字段；`nats.superUsers` 移到 `connector.mqttBroker.superUsers`；`nats.mqttPublisher` 已删除。旧的 NATS MQTT 会话/retained 数据和 JetStream stream 与新 bridge 不兼容，建议更换或清理 `jetStream.storeDir`。

### 设备协议与编码

```yaml
protocol:
  mode: legacy              # legacy、simple 或 dual
  defaultEncoding: json     # 设备未设置 payloadEncoding 时使用 json 或 cbor
```

所有模式下，Shadow、Method、NTP 控制消息优先使用 Thing 的 `payloadEncoding`。单协议模式由 `mode` 决定协议；`dual` 按 Thing 的 `messageProtocol` 选择，空值使用 Legacy。Presence 通知统一使用部署默认编码，Data/Event 原字节透传。

已有 `protocol.encoding` 配置需改为 `protocol.defaultEncoding`；单协议部署中已有的 Thing 编码字段也会生效，升级前应与设备实际编码核对。

### 设备交互测试

运行 `./demos/simple/test-device.sh test`，脚本按 thingId 从本地 `tio.sqlite` 只读获取密码，测试服务端 Method、Shadow 设置、NTP 和多 Topic 收发。环境变量、测试范围及清理说明见 [脚本说明](demos/simple/README.md)。

## 构建

```bash
# 构建 web 后台
cd web && yarn && yarn build

# 构建 go 主程序
# CGO_ENABLED=1 用于 sqlite3，如果你不使用 sqlite，可以删除此参数。

CGO_ENABLED=1 go build -o tio cmd/tio/main.go

# 运行

./tio

```

构建 Docker 镜像

```bash
bash build/docker/build.sh
```

构建适用于基于 Debian 的 Linux 发行版的 deb 软件包

```bash
# deb 软件包在 ./dist 目录下
bash build/deb/build.sh
```

## 开发

使用 Go 1.27.4。日常开发命令：

```bash
make fix-diff # 预览 go fix 建议
make fix      # 应用建议，更新源码
make fmt      # 格式化
make check    # 静态检查和测试
```

### 启用 Git 钩子

```bash
chmod +x ./githooks/*
git config core.hooksPath githooks
```

### 代码目录结构说明

```bash
.
├── api           # api 配置和 swagger 配置等
├── auth          # 设备认证
├── shadow        # tio 的核心，含 shadow、direct method 的定义和实现（涉及到消息通信的部分在 connector 中)
├── thing         # thing 基本的 CRUD
├── job           # 任务管理。任务操作含设备直接方法调用、更新Shadow、自定义操作等
├── ntp           # 设备 ntp 服务
├── connector     # 设备连接层（comqtt MQTT Broker）
├── bridge        # 可选 NATS 出口
├── cmd           # main 入口代码
│   └── tio
├── web           # 调试管理后台
├── config        # 程序配置
├── db            # db 配置
│   ├── mysql
│   └── sqlite
├── demos
│   └── light     # 以路灯控制为示例，展示设备侧和服务端对 tio 的集成
│       ├── README.md
│       ├── device
│       └── server
├── build         # 构建脚本和配置
│   ├── deb       # debian 类系统中用到的 deb 包构建
│   └── docker
├── githooks      # 代码规范和提交相关的 githooks
└── pkg           # 业务无关的一些库
```

### 集成示例

参考 [Light Demo](demos/light/README.md)，有比较完整的[设备侧](./demos/light/device/)和[服务端](./demos/light/server/)的代码示例


### 技术栈

golang + sqlite/mysql + comqtt（可选 NATS）

前端（调试管理后台）：vue3 + element-plus


## License

[MIT](LICENSE)

[license]: https://img.shields.io/badge/license-MIT-blue.svg
