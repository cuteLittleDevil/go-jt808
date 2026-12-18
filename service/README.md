# JT808 核心通信服务 (`service`)

`service` 包是 `go-jt808` 的 TCP 服务端核心实现，负责终端长连接接入、粘包切帧与分包重组、无锁会话路由、上下行指令自动应答、平台主动下发（带超时与应答匹配）以及连接全生命周期事件回调。

## 模块文件职责

| 文件 | 职责 |
| --- | --- |
| [service.go](./service.go) | 服务入口 `GoJT808`（`New` / `Run` / `SendActiveMessage`），组装默认指令处理器与主动应答匹配器 |
| [option.go](./option.go) | 函数式配置项 `Option`（监听地址、分包过滤、空闲读超时、粘包缓冲上限、自定义 Key 与事件回调） |
| [session_manager.go](./session_manager.go) | 单协程无锁会话管理器，串行维护在线终端表 `map[key]*session` 并路由主动下发请求 |
| [connection.go](./connection.go) | 单终端长连接会话，由 `reader` 与 `write` 双协程协作驱动上下行全流程 |
| [packet_parse.go](./packet_parse.go) | TCP 字节流切帧解码、多包分包缓存重组、`5s` 缺包补传请求（`0x8003`）生成与 `60s` 超时淘汰 |
| [handle.go](./handle.go) | `Handler`、`JT808Handler`、`TerminalEventer`、`Eventer` 扩展接口与默认实现 |
| [message.go](./message.go) | 上下行统一载体 `Message` 及其扩展上下文 `ExtensionFields` |
| [active_message.go](./active_message.go) | 平台主动下发请求对象 `ActiveMessage` |
| [error.go](./error.go) | 导出错误定义（`ErrNotExistKey`、`ErrActiveQueueFull`、`ErrWriteDataFail`、`ErrWriteDataOverTime`） |

---

## 协程模型与整体执行流程

服务端采用 **“1 个全局会话管理协程 + 每个终端连接 2 个独立协程（`reader` / `write`）”** 的无锁架构，所有跨协程交互均通过有界 Channel 完成：

```mermaid
flowchart TB
    subgraph Server["GoJT808 服务级协程"]
        Accept["Run / serve 监听协程 (Accept 新连接, ErrClosed 退出)"]
        SM["sessionManager.run 协程 (串行维护在线表 map)"]
    end

    subgraph Conn["单终端 connection (每条 TCP 连接独立)"]
        Reader["reader 协程: Read -> FrameReader 切帧与上限保护 -> Decode 与分包重组 -> 首包 join -> OnReadExecutionEvent"]
        Writer["write 协程: 主动指令下发与定时器 -> 应答匹配与超时 -> 0x8003 补传 -> 默认应答 -> 断线 drainBeforeExit"]
    end

    Caller["业务调用方 SendActiveMessage"] -->|"operationFuncChan"| SM
    Accept -->|"启动 go client.run()"| Reader
    Accept -->|"启动 go client.run()"| Writer
    Reader -->|"首包 join / 断线 leave"| SM
    SM -->|"非阻塞投递 activeMsgChan (满则返 ErrActiveQueueFull)"| Writer
    Reader -->|"普通上行包 terminalUplinkMsgChan"| Writer
    Reader -->|"5s 缺包触发 reissuePackChan"| Writer
    Reader -.->|"退出时 close(finallyCompleteChan)"| Writer
    Writer -->|"replyChan 返回结果"| Caller
```

### 连接级关键保护机制
1. **粘包缓冲上限保护**：终端发送未闭合的 `0x7e...` 数据或非 `0x7e` 异常字节流时，`FrameReader.Pending()` 达到 `MaxFrameBufferSize`（默认 `1023 * 3 = 3069` 字节，已为 2019 版包头与转义预留余量）会立即断开连接，防止异常连接无限占用内存。
2. **慢终端隔离**：`sessionManager` 向终端 `activeMsgChan`（容量 10）投递主动消息时采用非阻塞 `select`，单个终端网络淤塞满队列时立即向调用方返回 `ErrActiveQueueFull`，绝不阻塞其他终端的上下线与指令下发。
3. **写超时主动断连**：所有下行写操作均经过 `writeData` 设置写截止时间（默认 `10s`），发生 `os.ErrDeadlineExceeded` 时主动关闭底层连接，唤醒 `reader` 走标准下线清理流程。
4. **常驻会话管理协程约定**：`GoJT808` 定位为随进程常驻的服务实例，`New()` 启动的全局 `sessionManager.run()` 协程设计为永不主动关闭（不提供 `Close`/`Stop` 关闭入口），生命周期随进程统一托管。

---

## 指令的生命周期

`service` 中的指令按流向与分包形态分为三类生命周期，统一以 `*Message` 贯穿事件回调。

### 一、终端主动上行指令生命周期（单包）

典型指令：`0x0002`（心跳）、`0x0100`（注册）、`0x0102`（鉴权）、`0x0200`（位置上报）。

```mermaid
sequenceDiagram
    participant T as 车载终端
    participant R as reader 协程
    participant SM as sessionManager
    participant H as Handler / TerminalEventer
    participant W as write 协程

    T->>R: TCP 上行字节流 (0x7e...0x7e)
    R->>R: FrameReader 切帧 + JTMessage.Decode
    opt 连接首包 (!join)
        R->>SM: join(msg) 调用 KeyFunc 注册会话
        R->>H: TerminalEventer.OnJoinEvent(msg, key, err)
    end
    alt 指令未在 handles 注册
        R->>H: TerminalEventer.OnNotSupportedEvent(msg)
    else 指令已注册
        R->>H: Handler.OnReadExecutionEvent(msg)
        R->>H: TerminalEventer.OnReadExecutionEvent(msg)
        R->>W: 默认克隆 Body/TerminalData（命中 WithNoCloneCommands 则置 nil）后入队 terminalUplinkMsgChan
        alt 命中在途主动指令应答 (onActiveRespondEvent)
            W->>W: 走【主动下发完成】路径，跳过默认应答
        else 普通上行且 HasReply() == true
            W->>H: Handler.ReplyBody(jtMsg) 生成应答体
            W->>T: 分配平台流水号，EncodePackets + writeData 写出 (如 0x8001)
            W->>H: Handler.OnWriteExecutionEvent(*msg)
            W->>H: TerminalEventer.OnWriteExecutionEvent(*msg)
        end
    end
```

**阶段细节与约定：**
- **按需解析约定**：框架解码仅解析消息头（`Header`）并校验异或码，**不会自动调用 `Handler.Parse`**。业务若需读取报文体字段，应在 `OnReadExecutionEvent` 中显式调用 `_ = h.Parse(msg.JTMessage)`。
- **零拷贝复用约定**：默认所有非分包重组上行指令在入队前深拷贝 `Body` / `TerminalData`，在 `OnWriteExecutionEvent` 中可直接安全读取；高并发场景可通过 `WithNoCloneCommands` 指定不拷贝的高频指令（如 `0x0002`、`0x0200`、`0x0704`），命中后会在 `OnReadExecutionEvent` 之后将这两个字段置为 `nil` 以消除竞态，如需在写事件中使用业务字段可通过 `msg.ExtensionFields.CustomData` 传递。
- **并发调用约定**：单连接采用 `reader` + `write` 双协程模型，同一个 `TerminalEventer` 或 `Handler` 实例会被两个协程并发调用（`reader` 调用 `OnJoinEvent` / `OnLeaveEvent` / `OnNotSupportedEvent` 及上行 `OnReadExecutionEvent`，`write` 调用主动下发 `OnReadExecutionEvent` / `HasReply` / `ReplyBody` / `OnWriteExecutionEvent`）。若自定义实现中维护了可变字段，须自行加锁或在 `ReplyBody` 中使用局部结构体解析。

---

### 二、分包上行与 `0x8003` 补传生命周期

典型指令：`0x0801`（多媒体数据上传）等 `Header.SubPackageSum > 0` 的多包报文。

```mermaid
flowchart LR
    P1["收到首包 (seq == 1)"] -->|"深拷贝 initHeader, 分配 SubPackageSum 槽位"| Cache["缓存分包 Body, 更新 updateTime"]
    PN["收到后续包 (1 < seq <= sum)"] -->|"若无首包记录则忽略"| Cache
    Cache --> Check{"所有槽位已收齐?"}
    Check -->|"是"| Merge["拼接完整 Body, 标记 SubcontractComplete = true, 进入正常上行流程"]
    Check -->|"否 (中间包默认被 filter 过滤)"| Wait["等待后续包到达"]
    Wait -->|"> 5s 仍缺包且收到新报文"| Reissue["生成 P0x8003 补传请求 (单次最多 255 个缺失序号), 经 reissuePackChan 下发"]
    Reissue -->|"重置 updateTime"| Wait
    Wait -->|"距首包 createTime > 60s"| Expire["deleteTimeoutPackage 超时丢弃记录"]
```

**阶段细节：**
1. **首包为准**：仅当 `seq == 1` 到达时创建分包记录（若同指令 ID 存在未完成的旧记录则覆盖）；首包丢失时后续孤儿分包直接忽略。`add` 时会深拷贝初始 `Header`，避免后续补传改写污染已分发的首包消息。
2. **分包过滤（`WithHasSubcontract`）**：默认 `true`。未重组完成的中间分包不会触发 `OnReadExecutionEvent`、`OnWriteExecutionEvent` 及默认应答；重组完成后的总包携带完整 `Body` 触发一次完整读写生命周期。
3. **`255` 分批补传**：`0x8003` 的重传包总数字段为 `BYTE`（上限 `255`），当缺失分包超过 `255` 个时单次最多请求前 `255` 个，剩余缺失序号在后续 `5s` 周期继续补传。
4. **非空分包体约定**：分包重组内部以槽位字节长度是否为 `0` 判断对应分包是否到达，默认所有实际业务分包的消息体均非空，不额外兼容空消息体分包场景。
5. **补传与超时触发时机**：`5s` 缺包补传（`0x8003`）与 `60s` 超时清理均在收到该连接的新上行报文时顺带驱动（默认假设终端心跳周期远小于 `60s`）；若终端分包丢包后长时间静默无任何上行报文，期间不会主动下发 `0x8003`。
6. **分包缓存容量说明**：单连接分包缓存按报文头 `SubPackageSum` 分配槽位且未在连接层额外限制并发分包记录数与总包数，面向不可信网络开放时建议在网关或接入层配合限流与连接保护。

---

### 三、平台主动下发指令生命周期（`SendActiveMessage`）

典型指令：`0x8103`（设置参数）、`0x8201`（位置查询 → `0x0201`）、`0x8801`（立即拍摄 → `0x0001` 跳过 → `0x0805`）。

```mermaid
sequenceDiagram
    participant App as 业务调用方
    participant SM as sessionManager
    participant W as write 协程
    participant H as Handler / TerminalEventer
    participant T as 车载终端

    App->>SM: SendActiveMessage(activeMsg)
    alt 终端不在线 / 下发队列已满
        SM-->>App: 立即返回 ErrNotExistKey / ErrActiveQueueFull
    else 投递成功
        SM->>W: activeMsgChan <- activeMsg
        W->>T: 分配平台流水号，EncodePackets(>1000B 自动分包) + writeData
        W->>H: 触发下行指令的 OnReadExecutionEvent(replyMsg) 或 OnNotSupportedEvent
        alt TCP 写出失败
            W->>H: OnWriteExecutionEvent(replyMsg [含 ErrWriteDataFail])
            W-->>App: replyChan 返回失败 Message
        else 写出成功，挂起等待应答
            W->>W: 按末包流水号存入 record[seq]，启动超时 Timer (默认 3s)
            alt 1. 终端在超时前返回匹配应答
                T->>W: 上行应答报文到达 terminalUplinkMsgChan
                W->>W: activeRespondHandles 匹配成功 (等待型指令自动跳过前置 0x0001)
                W->>W: timer.Stop() 并移除 record[seq]
                W->>H: ① 触发终端应答报文(如 0x0201)的 OnWriteExecutionEvent
                W->>H: ② 触发原平台指令(如 0x8201)的 OnWriteExecutionEvent
                W-->>App: replyChan 返回终端应答 Message (Err == nil)
            else 2. 超时未收到匹配应答
                W->>W: Timer 到期写入 activeTimeoutChan，移除 record[seq]
                W->>H: 触发原平台指令的 OnWriteExecutionEvent (含 ErrWriteDataOverTime)
                W-->>App: replyChan 返回超时 Message
            end
        end
    end
```

**阶段细节：**
1. **两阶段应答的默认策略（`isWaitingCommand`）**。下发 `0x8801`（立即拍摄）、`0x9003`（查音视频属性）、`0x9205`（查资源列表）、`0x9206`（文件上传指令）后，默认匹配器分别等待 `0x0805`、`0x1003`、`0x1205`、`0x1206`。无论 `Result` 表示成功、失败、消息有误还是不支持，`0x0001` 通用应答都不会结束等待，也不会重置计时器。

   例如，终端对 `0x8801` 回复 `0x0001`（`Result=3`，不支持），随后未在期限内回复 `0x0805`，调用方仍会收到 `ErrWriteDataOverTime`。**超时只表示未按时收到匹配的业务应答，终端可能已经回复过通用应答。**

   如需在终端明确拒绝时提前返回，可通过 `WithCustomActiveRespondHandlerFunc` 为 `consts.T0001GeneralRespond` 注册匹配函数，核对应答流水号、消息 ID 和 `Result` 后决定是否结束等待。该函数会替换所有下发指令共用的 `0x0001` 默认匹配规则，需同时处理普通指令的通用应答。
2. **多分包下行匹配**：当主动下发 `Body > 1000` 字节时，`EncodePackets` 自动拆分为多个分包并递增平台流水号，`record` 以**最后一包的流水号**登记等待终端应答。
3. **连接断开排空收尾（`drainBeforeExit`）**：当连接在等待应答期间断开时，`reader` 关闭 `finallyCompleteChan`，`write` 协程退出前严格按三步收尾：
   - 先排空 `terminalUplinkMsgChan`，若终端断线前已发回匹配应答则优先正常完成；
   - 再排空 `activeMsgChan`，对尚未发出的指令执行发送（因连接已关，立即以 `ErrWriteDataFail` 收尾返回）；
   - 最后等待 `record` 中剩余在途请求超时归零并逐一写入 `replyChan`，保证业务侧阻塞调用的 `SendActiveMessage` 必定返回且超时语义一致，不会永久挂起（设计如此，建议根据业务需要合理配置 `OverTimeDuration`，避免设置过长导致断连后收尾等待过久）。

---

### 回调使用约束

**禁止在连接的读写回调中同步调用 `SendActiveMessage` 向当前连接下发指令。** 即使另起协程下发，回调也不能通过 Channel 或 `WaitGroup` 等待下发完成。

| 执行协程 | 常见回调 | 同步等待的后果 |
| --- | --- | --- |
| `reader` | `OnJoinEvent`、上行 `OnReadExecutionEvent` | 读协程无法继续读取终端应答，请求可能超时 |
| `write` | `OnWriteExecutionEvent`、主动下发时的 `OnReadExecutionEvent`、`HasReply`、`ReplyBody`、自定义应答匹配函数 | 新指令成功入队后，唯一能取出它的写协程正在等待结果，形成死锁 |

默认 3 秒的应答定时器在指令发送成功后才创建。卡在队列中的指令尚未开始计时，调整 `OverTimeDuration` 无法解除死锁。

**连续下发**时，让回调直接返回，由原业务协程按顺序执行。以下示例假设两条指令属于同一终端，第二条只要求第一条收到应答。若还要求终端执行成功，应先检查应答中的业务结果。

```go
// 在独立业务协程中执行，不在连接回调中调用。
func sendInOrder(server *service.GoJT808, first, second *service.ActiveMessage) *service.Message {
    reply := server.SendActiveMessage(first)
    if reply.ExtensionFields.Err != nil {
        return reply
    }
    return server.SendActiveMessage(second)
}
```

**由上行事件触发下发**时，回调只提取终端 Key 和必要字段，以非阻塞方式提交给业务队列后返回。队列满时按业务策略处理，避免阻塞回调。需要异步使用原始报文时，在回调返回前深拷贝所需字节。

---

## 设计取舍与边界约定

为保持核心链路简洁与高并发长连接下的低内存占用，以下边界场景为有意取舍，调用方按约定使用即可：

1. **自定义扩展非空约定**：`WithCustomHandleFunc`、`WithCustomActiveRespondHandlerFunc`、`WithCustomTerminalEventer` 由调用方保证返回有效的非 `nil` 实例与映射值，框架不对 `nil` 条目做额外兜底。
2. **`0x8003` 分包补传路由**：内部生成的 `0x8003` 补传报文复用消息列表并按指令 ID 路由至 `reissuePackChan`，默认假定终端不会主动上行平台指令 `0x8003`，不做额外来源区分。
3. **未注册指令事件边界**：未在 `handles` 注册的指令统一走 `OnNotSupportedEvent` 单独处理；因 `Handler` 为 `nil`，不再进入常规 `OnReadExecutionEvent` / `OnWriteExecutionEvent` 回调。
4. **分包重组预分配策略**：`completePack` 直接按 `SubPackageSum * 1023` 一次预分配合并缓冲区。真实业务分包中 95% 以上分包长度接近 `1023B`，该策略可避免多次扩容拷贝；同时假定经协议解码得到的 `Header.Property` 始终非空。
5. **单连接 `1023B` 读缓冲**：`reader` 固定复用 `1023B` 读缓冲以压低万级/十万级长连接的常驻内存开销。实际报文中转义字符占比低于 `1%`，少数超长单帧由 `FrameReader` 自动拼帧处理，不为此放大每连接常驻缓冲。
6. **粘包首包上线策略**：连接尚未上线（`!join`）且单次 `Read` 读入多条粘包时，仅取首条报文 `msgs[0]` 执行 `KeyFunc` 注册会话；若返回 `ok=false`，等待下一次 `Read` 再重试，不遍历同批其余报文。

---

## 配置项与错误码速查

### Option 配置项

| 配置函数 | 默认值 | 说明 |
| --- | --- | --- |
| `WithHostPorts(addr)` | `"0.0.0.0:808"` | TCP 监听地址 |
| `WithNetwork(network)` | `"tcp"` | 网络协议类型 |
| `WithKeyFunc(fn)` | `Header.TerminalPhoneNo` | 自定义终端唯一会话标识（返回 `ok=false` 时暂不注册会话但保持连接继续处理报文，待后续报文返回 `ok=true` 再上线；若 `key` 已在线则断开重复连接） |
| `WithHasSubcontract(filter)` | `true` | 是否过滤未重组完成的中间分包读写事件与默认回复 |
| `WithMaxFrameBufferSize(size)` | `1023 * 3` (`3069`) | 粘包缓冲区最大未闭合字节数，达到即断开连接（`<= 0` 不限制） |
| `WithNoCloneCommands(cmds...)` | 空（全部拷贝） | 配置上行入队前不拷贝 `Body`/`TerminalData`（置 `nil`）的高频指令，后调用覆盖前调用，传空参清空 |
| `WithTerminalTimeout(idle, fn)` | `0`（关闭） | 读空闲超时时长及超时回调 `func(TerminalTimeout)` |
| `WithCustomTerminalEventer(fn)` | `defaultTerminalEvent` | 自定义连接级事件（每个新连接调用一次工厂函数创建独立实例） |
| `WithCustomHandleFunc(fn)` | 空 | 覆盖或扩展单连接指令处理器 `map[JT808CommandType]Handler` |
| `WithCustomActiveRespondHandlerFunc(fn)` | 空 | 自定义主动下发应答匹配规则 |

### 常见导出错误

| 错误变量 | 触发场景 |
| --- | --- |
| `ErrNotExistKey` | 调用 `SendActiveMessage` 时目标 `Key` 未在线或已下线 |
| `ErrActiveQueueFull` | 目标终端 `activeMsgChan`（容量 10）已满，通常因终端网络阻塞导致写协程积压 |
| `ErrWriteDataFail` | 向底层 `net.Conn` 写出数据失败或触发 `10s` 写超时 |
| `ErrWriteDataOverTime` | 平台主动下发指令写出成功，但在 `OverTimeDuration`（默认 `3s`）内未收到匹配的终端应答 |

---

## 快速开始

```go
package main

import (
	"log/slog"
	"time"

	"github.com/cuteLittleDevil/go-jt808/protocol/model"
	"github.com/cuteLittleDevil/go-jt808/service"
	"github.com/cuteLittleDevil/go-jt808/shared/consts"
)

type myLocation struct {
	model.T0x0200
}

func (l *myLocation) OnReadExecutionEvent(msg *service.Message) {
	if err := l.Parse(msg.JTMessage); err != nil {
		slog.Warn("parse 0x0200 fail", slog.Any("err", err))
		return
	}
	slog.Info("location",
		slog.String("key", msg.Key),
		slog.Float64("lat", float64(l.Latitude)/1e6),
		slog.Float64("lng", float64(l.Longitude)/1e6))
}

func (l *myLocation) OnWriteExecutionEvent(_ service.Message) {}

func main() {
	goJt808 := service.New(
		service.WithHostPorts("0.0.0.0:8080"),
		service.WithMaxFrameBufferSize(1023*3),
		// 可选：高并发场景可对高频上报指令关闭入队拷贝（写事件中 Body/TerminalData 将为 nil）
		service.WithNoCloneCommands(
			consts.T0002HeartBeat,
			consts.T0200LocationReport,
			consts.T0704LocationBatchUpload,
		),
		service.WithTerminalTimeout(60*time.Second, func(t service.TerminalTimeout) {
			slog.Info("idle timeout", slog.String("key", t.Key), slog.String("addr", t.Address))
		}),
		service.WithCustomHandleFunc(func() map[consts.JT808CommandType]service.Handler {
			return map[consts.JT808CommandType]service.Handler{
				consts.T0200LocationReport: &myLocation{},
			}
		}),
	)
	go goJt808.Run()

	// 终端上线后可主动下发查询位置（超时 3 秒）
	reply := goJt808.SendActiveMessage(
		service.NewActiveMessage("12345678901", consts.P8201QueryLocation, nil, 3*time.Second),
	)
	if reply.ExtensionFields.Err != nil {
		slog.Warn("active send fail", slog.Any("err", reply.ExtensionFields.Err))
	}
}
```
