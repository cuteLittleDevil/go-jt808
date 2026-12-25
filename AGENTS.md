# AGENTS.md

本文件记录 `go-jt808` 仓库的长期稳定设计、模块边界、工程约定与验证规范，作为在本仓库协作时的项目级真源。

## 项目定位与总体架构

`go-jt808` 是基于 Go 1.23+ 的纯 Go 协议库与通信框架，支持 **JT/T 808（2011 / 2013 / 2019）**、**JT/T 1078 音视频**、**主动安全附件（苏标 / 黑标 / 广东 / 湖南 / 四川）** 与 **GB28181 模拟对接**。

核心设计目标：面向二次开发与生产高并发场景，通过 `Option`、`Handler` 与 `Eventer` 事件机制灵活扩展业务，不侵入核心协议编解码与连接调度链路。

### 多模块依赖拓扑

仓库采用**多 `go.mod` 独立子模块架构**（根模块为 `github.com/cuteLittleDevil/go-jt808`），各子模块可独立引用与独立发版：

```text
shared/consts（零外部依赖：协议常量、指令 ID、版本与地标枚举）
      ▲
      │
  protocol（仅依赖 shared 与 golang.org/x/text：帧切分、编解码、41 个消息模型）
      ▲
      ├── service（核心 TCP 服务端：无锁会话路由、双协程连接、主动下发、分包重组）
      ├── terminal（终端模拟器：全量协议报文构造、分包生成、报文详情解析）
      ├── adapter（多平台适配器：一真多仿、Leader / Follower 写白名单转发）
      ├── attachment（主动安全附件 TCP 服务：0x1210~0x1212 状态机、流分片补传与落盘）
      └── gb28181（国标模拟客户端：SIP 注册保活、目录查询、Play 点播与 JT1078 转 PS/RTP）
```

## 核心顶层目录职责

| 目录 | 模块名 / 定位 | 核心职责与设计要点 |
| --- | --- | --- |
| `shared` | `.../shared` | 跨模块共享的协议常量（`consts`）：JT808 / JT1078 / 主动安全指令 ID、协议版本、位置附加项与地标枚举 |
| `protocol` | `.../protocol` | 纯协议层：`jt808`（`FrameReader` 粘包切帧、反转义、异或校验、消息头与 `EncodePackets` 自动分包）、`model`（41 个消息体 `Parse`/`Encode`/`ReplyBody` 与 `BaseHandle`）、`jt1078`（RTP 音视频帧解析）、`utils`（BCD 与编解码工具） |
| `service` | `.../service` | JT808 TCP 服务端核心：`GoJT808` 入口、单协程无锁 `sessionManager`、每连接 `reader`/`write` 双协程、分包重组与 `0x8003` 补传、同步阻塞式 `SendActiveMessage` 主动下发 |
| `terminal` | `.../terminal` | 终端侧联调与仿真工具：构造 2011 / 2013 / 2019 合法帧与分包（覆盖全部 41 个默认协议）、生成预期应答 `ExpectedReply` 与人类可读的 `ProtocolDetails` |
| `adapter` | `.../adapter` | 一真多仿多平台适配代理：基于树形 `context` 管理真实设备与多后端连接，异步并发建连、上行同步非阻塞扇出隔离慢节点；`Leader` 读写全通，`Follower` 读通写受全局与节点白名单控制；单后端独占全生命周期并按 `TimeoutRetry` 退避重连，支持 `RunContext` 优雅停机 |
| `attachment` | `.../attachment` | 独立主动安全附件 TCP 服务：单连接无共享状态驱动 `0x1210 -> 0x1211 -> 文件流(0x30316364) -> 0x1212/0x9212 补传 -> 落盘` 全周期，默认内置路径穿越校验 `safeSavePath` |
| `gb28181` | `.../gb28181` | GB28181 设备侧 SIP 客户端与流转换器：负责注册保活、目录查询与 `Play` 点播信令，并将 JT1078 码流转为 PS/RTP（支持 `JT1078ToPS` / `JT1078ToPSFilterPacket` / `RelayPS`） |
| `example` | 独立示例工程 | 生产落地参考：含 `quick_start`、`web`（完整后台，模块名 `web`）、`jt1078`、`jt808_to_gb28181`、`adapter`、`attachment`、`distributed_cluster`（MQ 广播集群）、`simulator` 等 |
| `docs` | 现行架构文档 | 架构总览图、附件流程图与反向提炼的软件设计说明 `SDD.md` |

## 核心设计原则与运行时不变量

### 1. `service` 并发模型与关键约定

- **1 + 2N 无锁协程模型**：全局 1 个常驻 `sessionManager.run()` 协程通过 `operationFuncChan` 串行维护 `map[key]*session`（定位为随进程常驻，不提供 `Close`/`Stop`）；每条 TCP 连接独立运行 `reader` 与 `write` 两个协程，跨协程通信全部通过有界 Channel 完成。
- **双协程并发调用约定**：同一连接的 `Handler` 与 `TerminalEventer` 实例会被 `reader`（`OnJoinEvent`、`OnLeaveEvent`、`OnNotSupportedEvent`、上行 `OnReadExecutionEvent`）与 `write`（主动下发 `OnReadExecutionEvent`、`HasReply`、`ReplyBody`、`OnWriteExecutionEvent`）并发调用。自定义实现若维护可变字段，必须自行加锁或在 `ReplyBody` 内使用局部结构体解析。
- **按需解析（绝不自动 `Parse`）**：`service` 帧解码仅解析 `Header` 与校验码，**不会在上行主链路自动调用 `Handler.Parse`**。二次开发需要业务字段时，必须在 `OnReadExecutionEvent` 中显式调用 `h.Parse(msg.JTMessage)`。
- **缓冲复用与零拷贝边界**：`reader` 每连接固定复用 `1023B` 读缓冲以压低十万级连接内存占用。默认所有非分包重组上行包在入队 `terminalUplinkMsgChan` 前深拷贝 `Body` 与 `TerminalData`；若通过 `WithNoCloneCommands` 指定高频指令（如 `0x0002`、`0x0200`、`0x0704`），入队前会直接将两字段置 `nil` 以消除竞态，写事件如需数据可通过 `msg.ExtensionFields.CustomData` 传递。
- **连接保护与慢终端隔离**：
  - 未闭合粘包缓冲达到 `MaxFrameBufferSize`（默认 `1023 * 3 = 3069` 字节）立即断连防 OOM。
  - `sessionManager` 向连接 `activeMsgChan`（容量 10）投递采用非阻塞 `select`，满队列立即返回 `ErrActiveQueueFull`，避免单个慢终端拖死全局路由。
  - 所有下行写均受 `defaultWriteTimeout`（`10s`）保护，写超时主动关闭连接触发标准下线。
- **分包重组与主动下发边界**：
  - 分包记录在首包（`seq == 1`）深拷贝 `initHeader`，只用于 `0x8003` 的原始流水号和 `60s` 超时清理。给业务的完成包头取凑齐的那一包，保持该头，不要回写成 `initHeader`。默认 `WithHasSubcontract(true)` 对业务隐藏中间包；`5s` 缺包触发 `0x8003`（单次最多 255 个序号）与 `60s` 超时清理均在收到该连接新上行报文时顺带驱动；内部以槽位字节长度非 0 判到达，不支持空消息体分包。
  - 主动下发超过 `1000B` 由 `Header.EncodePackets` 自动分包，按**末包流水号**登记等待应答。应答等待默认 `defaultActiveTimeout` 为 `3s`，与下行写超时 `10s` 分开；仅当 `OverTimeDuration > 0` 时覆盖这 `3s`。`0x8801` / `0x9003` / `0x9205` / `0x9206` 自动跳过前置 `0x0001` 等待最终业务应答；断连走 `drainBeforeExit` 排空并收尾在途请求，确保阻塞中的 `SendActiveMessage` 必定返回。
- **接口与 API 约定**：`Message.ExtensionFields` 与 `ActiveMessage.ExtensionFields` 刻意采用匿名结构体，不导出包级 `ExtensionFields` 类型；`WithCustomHandleFunc` 等工厂返回非 `nil` 实例由调用方保证；服务端网络层当前仅面向 TCP，不支持 UDP。

### 2. `protocol` 编解码约定与易错坑点

- **禁止覆盖结构体显式长度 / 数量字段**：在 `protocol/model` 的 `Encode()` 中，凡结构体显式定义了协议长度或数量字段（如 `P0x9101.ServerIPLen`、`P0x8103.ParamTotal`、`ParamContent.Len`、`T0x0104.RespondParamCount`、`T0x0704.Num`、`P0x9206` 各 `*Len` 等），必须严格按字段原样组包，禁止擅自用 `len(...)` 覆写。**唯一例外**：`T0x0704` 单条位置数据项长度按该条位置体加附加信息的实际字节数写入（不取 `item.Len`），但 `Num` 仍原样写。
- **禁止脱离运行时不变量加冗余防御**：
  - `JTMessage` 统一由 `NewJTMessage()`（JT1078 由 `NewPacket()` / `NewCustomPacket()`）创建，且 `Header`、`Header.Property` 与手机号 BCD 在建连首包解码时唯一确定，不加 `Header == nil` 兜底或中途重算手机号 BCD。
  - `FrameReader` 采用严格帧边界策略，不跳过非 `0x7e` 前导字节或连续 `7e7e` 空帧，原样弹出交上层解码判错断连。
  - `P0x8300` 文本超 1000 字节直接按字节截断、湘标 `ActiveSafetyHN` 报警标识固定 32 字节，均属既定约定，勿擅改。
- **关键指令细节**：
  - **`0x0100` 版本判定**：`bit14 == 1` 为 2019。`bit14 == 0` 时消息头仍标成 2013，注册版本只走 `chooseRegisterVersion`，不要改信 `Header.ProtocolVersion`。`len(body) < 37` 按 2011；更长时看 `body[9:29]` 的 20 字节型号：没有 `0x00`，或从首个 `0x00` 起到末尾都是 `0x00`，判 2013；中间出现 `0x00` 后再跟非零字节，仍判 2011。禁止仅用 `len(body) > 36` 判 2013。
  - **`0x0201` 与 `0x0801` 位置体**：均固定为 28 字节基本位置信息，**不包含** `0x0200` 附加信息。
  - **`0x0200` / `0x0704` / `0x0104` 组包**：`0x0200` 按附加信息 ID 升序写入（有 `Data` 用 `Data`，否则按标准字段重建，`Addition.Len` 原样写）；`0x0104` 按参数 ID 排序且跳过 `ParamContent.Len == 0` 的项。
  - **`Time2BCD`**：去除 `-: ` 后为 14 位时去前 2 位世纪编为 6 字节，空串返回 6 个 `0x00`，其他长度行为勿改。
  - **载客状态与 golden 测试**：按 `(statusSign >> 8) & 0x03` 解析（bit8 为低位）；`protocol/model/testdata/0x0200_status_sign_*.txt` 锁住 `String()` 文案，禁止为润色措辞改 golden。
  - **JT1078 与主动安全**：JT1078 仅在 BCD 为空时用 `Sim` 补 12 位，`DataType` 只看低 4 位，透传包不写时间戳；主动安全 `0x64`--`0x70` 按地标计算报警标识长度，且自定义附加信息解析优先于标准 ID 长度校验。
  - **弃用接口**：`Header.Encode` 已 Deprecated，分包及新代码统一使用 `Header.EncodePackets`。

## 代码审查共识与实际负载

以下规模来自项目维护者的实际使用经验，不是协议上限。审查时先核对单条连接的负载。仅凭最坏复杂度或远超常态的压力测试，不应将以下实现判为性能缺陷。若负载分布变化、线上出现瓶颈或能复现业务错误，应重新评估。性能建议需给出代表性负载下的耗时、分配或剖析数据，并说明额外状态和维护成本。

### 优先保持简单的两条路径

- **分包重组**。一条消息通常拆成几十到几百个分包。`service/packet_parse.go` 的 `completePack` 每次写入后从头检查槽位，遇到空槽即返回。顺序到达时累计扫描可达 O(n²)。当前保留直观的槽位检查，避免为重复包、空包覆盖和首包重置额外维护计数器。
- **主动应答匹配**。同一终端通常只有 1～3 条在途请求。即使服务端有大量连接，`onActiveRespondEvent` 也只遍历当前连接的记录。`matchSerial` 可能重复解析同一应答，现阶段保留默认与自定义匹配器共用的逐条判断逻辑。评估时应覆盖常见的 1～3 条请求及命中、未命中场景。

### 终端上报约定

本项目按以下约定接入终端。违反约定的报文归为设备实现问题，常规审查不将其列为库缺陷，也不要求增加兼容逻辑。

- **附件分片**。终端按文件偏移连续切分，正常分片之间不重叠。传输中缺片仍走 `0x9212` 补传，同一偏移的重复上报仍需去重。不同偏移的分片相互重叠属于设备异常。
- **附件文件名**。`0x1212` 上报的文件名应已在本次 `0x1210` 附件清单中登记。未登记的文件名由设备侧排查。
- **JT808 分包总数**。同一条消息的所有分包应声明相同的 `SubPackageSum`。服务端按首包声明的总数重组，后续分包声明不一致由设备侧排查。

### 回调、应答与转发边界

- **同步下发**。连接回调不得直接或间接等待当前连接的 `SendActiveMessage`。读协程阻塞会妨碍接收应答，写协程阻塞会导致已入队的指令无法发送，此时应答定时器尚未启动。审查业务接入时仍需指出违反该约束的调用。详见[回调使用约束](service/README.md#回调使用约束)。
- **两阶段应答**。`0x8801`、`0x9003`、`0x9205`、`0x9206` 默认忽略所有前置 `0x0001`，包括失败和不支持。超时表示未按时收到匹配的最终业务应答，不能据此断定终端未回复。
- **设备兼容性**。默认匹配 `0x0001` 时只核对应答流水号，不强制校验应答消息 ID，以兼容 ID 填写不规范的设备。需要严格校验或遇到失败应答提前返回时，使用 `WithCustomActiveRespondHandlerFunc` 覆盖通用应答规则。
- **无流水号的应答**。`0x1003` 仅按指令类型匹配 `0x9003`。同一终端并发查询时不保证匹配顺序，当前业务不依赖该顺序，无需引入排序或限制并发。
- **多平台转发**。`adapter` 在终端入口按成对的 `0x7E` 切帧，各后端共享完整原始帧。Leader 和 Follower 队满时仅丢弃该后端当前整帧，不按 TCP 读取块丢弃，也不因队满主动重连，避免慢节点反复建连。

## 常用命令与验证规范

因仓库为多模块结构，**修改哪个模块，必须先 `cd` 进入对应模块目录执行验证**：

```bash
# 1. 格式检查（无输出即为通过）
gofmt -s -l .

# 2. 静态检查（CI 使用 golangci-lint@v1.62.2；若不在默认 PATH，使用 $(go env GOPATH)/bin/golangci-lint）
golangci-lint run

# 3. 单元测试与竞态 / 覆盖率检测
go test -race -cover -count=1 ./...
```

### CI 与覆盖率约定

- **Lint CI（`.github/workflows/ci.yml`）**：Go 1.23 + `golangci-lint@v1.62.2`，覆盖 `adapter`、`attachment`、`protocol`、`service`、`shared`、`terminal`、`gb28181`、`example/web`。
- **测试 CI（`.github/workflows/coverage.yml`）**：仅运行 `protocol`、`attachment`、`service`、`adapter`、`terminal` 并上报 Codecov，**不包含 `gb28181` 与 `example/*`**，因此本地 `go test -race` 不可省略。
- **覆盖率基准**：`protocol` 核心包（`jt808`、`model`、`utils`、`jt1078`）须保持 **100%** 测试覆盖率；`attachment` 保持高覆盖（目标 100%）。
- **Lint 配置注意**：各子模块有独立 `.golangci.yml`。除 `shared` 外，普遍关闭了 `gci`、`goimports`、`gofumpt`。`shared/.golangci.yml` 是 `enable-all: true`，没有关闭这三项。不要为调整 import 顺序改动无关文件；勿通过删减测试或加忽略标注绕过 lint。
- **子模块发版 Tag**：子模块独立打语义化标签（如 `protocol/vX.Y.Z`、`service/vX.Y.Z`、`gb28181/vX.Y.Z`），修复升补丁号，新指令或新导出能力升次版本号；打标签前先执行 `git tag -l '<module>/v*'` 核对最新版本。

## 文档入口与项目红线

### 核心文档入口

- 总览与协议支持表：`README.md`
- 系统级设计规格与验收矩阵：`docs/SDD.md`
- 模块深度设计：`service/README.md`、`adapter/README.md`、`attachment/README.md`、`shared/README.md`

### 仓库专属红线

1. **禁止提交本地临时与工具产物**：`coverage.out`、`coverage.html`、`*.test`、`.tmp/`、`.agents/`、`.idea/`、`.envrc`、`go.env`、`tasks/`、`tmp/` 与本地运行日志文件不得进入 Git。`.gitignore` 目前只覆盖 `*.test`、`*.out` 和 `.env`；`coverage.out` 能被 `*.out` 挡住，其余路径提交时按具体路径排除，不要当成已被忽略。
2. **禁止擅自修改协议既有语义与 golden 基准**：不覆写 `protocol/model` 显式长度/数量字段，不破坏 `testdata` golden 文件与已发布的 2011 / 2013 / 2019 兼容行为。
3. **跨模块依赖变更需同步核验**：修改 `shared` 或 `protocol` 导出签名后，需确认下游模块（`service`、`terminal`、`adapter`、`attachment`、`gb28181`）兼容性，并按子模块发版节奏更新对应 `go.mod`。
