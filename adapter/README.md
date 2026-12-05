# 适配器

## 设计参考
![适配原理](../example/adapter/testdata/适配方案.jpg)

1. 真实设备连接到适配器
2. 适配器向多个后端 808 服务发起模拟连接（异步并发建连 + 上行同步非阻塞扇出）
   - **Leader 模式**：相当于真实设备直连，后端下发的任何指令均可写回真实设备
   - **Follower 模式**：服务读正常，写受白名单控制 -- 允许下发「全局默认允许列表 `AllowCommand`」与「该节点 `Terminal.AllowCommands`」的并集指令，其余指令（如 `0x8001` 通用应答、`0x8100` 注册应答）丢弃不写回设备
3. 真实设备断开（或触发空闲超时、写超时、`RunContext` 取消）时，经 `context` 级联取消并回收所有在途拨号与后端连接；单个后端断开或拆包异常时，按 `TimeoutRetry` 退避自动重连

## 运行架构与并发保证

```text
Adapter.RunContext(rootCtx)
   │  Accept 真实终端连接（rootCtx 取消即关闭 Listener 并等待会话回收）
   ▼
session  ── 派生 sessionCtx（取消即关闭真实终端连接）
   ├── readLoop   ── 复用读缓冲拷贝 payload，同步非阻塞投递到固定 []*backend
   ├── writeLoop  ── 消费 replyQueue 写回真实终端，写失败取消整个会话
   └── []*backend ── 每个后端由单个常驻 goroutine 独占全生命周期：
                     DialContext -> serveConn(readLoop/writeLoop) -> 退避重连
```

- **单后端独占生命周期**：每个后端固定由单个 `backend.run` 协程独占管理，旧连接的读写协程完全退出后才发起下一轮重连，杜绝孤儿连接与同一设备双连接互踢。
- **异步建连与慢节点隔离**：真实终端接入后立即启动读写循环并并发拨号；首次拨号期间上行首包暂存在队列（容量 10）不丢失，重连成功后清空断线与拨号期间陈旧积压包；慢 Follower 队满时非阻塞丢弃并告警，不阻塞 Leader 主链路。后端重连后，新到的上行先校验，第一帧通过后从该帧起恢复原样转发；断线与拨号期间没写出的数据直接丢弃。
- **防重连风暴**：无论是拨号失败，还是建连后短时间内被对端踢断、拆包失败或粘包溢出，都会补足至 `TimeoutRetry` 间隔后再重连。
- **配置前置预处理**：`New()` 时一次性完成终端地址去重、白名单转 `map` 复用；空地址跳过，非法 `Mode` 降级为 `Follower` 并告警，重复 `TargetAddr` 或多个 `Leader` 输出告警日志。

### Follower 默认全局放行指令
未调用 `adapter.WithAllowCommand(...)` 覆盖时，Follower 默认全局允许向设备下发以下平台主动指令：
- **基础控制与补传**：`0x8003`（补传分包请求）、`0x8103`（设置终端参数）、`0x8104`（查询终端参数）、`0x8801`（摄像头立即拍摄命令）
- **JT1078 音视频**：`0x9003`（查询终端音视频属性）、`0x9101`（实时音视频传输请求）、`0x9102`（音视频实时传输控制）、`0x9205`（查询资源列表）、`0x9207`（文件上传控制）
- **主动安全扩展**：`0x9208`（报警附件上传指令）

> 若希望禁用全局默认放行列表、仅允许各 Follower 节点通过 `Terminal.AllowCommands` 显式指定的指令，可传入空的 `adapter.WithAllowCommand()`。

## 启动方式与 Option 配置项

- `Adapter.Run()`：阻塞运行直到监听失败退出（兼容常驻进程用法）。
- `Adapter.RunContext(ctx context.Context) error`：支持传入 `ctx` 优雅停机；`ctx` 取消后立即关闭监听、中断所有在途拨号并等待已有会话清理完毕后返回。

| 配置函数 | 默认值 | 作用连接段与说明 |
| --- | --- | --- |
| `WithHostPorts(addr)` | `"0.0.0.0:18080"` | 适配器监听地址 |
| `WithTerminals(terminals...)` | 空 | 转发目标后端列表（`Leader` / `Follower` 及各自额外放行的 `AllowCommands`） |
| `WithAllowCommand(cmds...)` | 上述 10 条默认指令 | 覆盖全局 Follower 允许下发的指令列表（传空则清空全局默认列表） |
| `WithDialTimeout(timeout)` | `10s` | **[Adapter -> 后端 808]** 单次 TCP 拨号握手超时上限（`<= 0` 保持默认）。仅在对端丢包/网络黑洞无响应时等待至超时；若本机端口未监听会毫秒级返回 `connection refused`，不会等待该时间 |
| `WithTimeoutRetry(timeout)` | `10s` | **[Adapter -> 后端 808]** 后端拨号失败或建连后短时断开时的最小重连冷却间隔（`<= 0` 保持默认） |
| `WithWriteTimeout(timeout)` | `10s` | **[Adapter -> 真实终端 & 后端 808]** 单次 TCP 写超时（`<= 0` 保持默认）。写真实终端超时断开整条会话，写后端超时仅断开该后端并重连 |
| `WithIdleTimeout(timeout)` | `0`（不启用） | **[真实终端 -> Adapter]** 真实终端读空闲超时（`<= 0` 保持默认）。超时无上行则断开终端并回收全部后端连接；若后端 808 配有读超时（如 30s），建议同步配置 |
| `WithMaxFrameBufferSize(size)` | `2048 * 2` (`4096`) | 未闭合帧字节上限（`<= 0` 不限制）。下行粘包达到即断开该后端并按 `TimeoutRetry` 重连。重连后的上行校验达到该值时，丢掉还没通过的字节，不断开连接 |

## 使用案例
- [代码参考](../example/adapter/main.go)

```go
func main() {
	address := "0.0.0.0:18080"
	adapterGroup := adapter.New(
		adapter.WithHostPorts(address),
		// adapter.WithAllowCommand(), // 传空可关闭全局默认放行列表，仅使用下方 Terminal.AllowCommands
		adapter.WithDialTimeout(10*time.Second),  // 连接后端 808 服务的拨号超时
		adapter.WithTimeoutRetry(10*time.Second), // 模拟连接断开或短时秒断后的最小重连退避间隔
		// adapter.WithIdleTimeout(30*time.Second), // 建议与后端 808 读空闲超时保持一致
		adapter.WithTerminals(
			adapter.Terminal{
				Mode:       adapter.Leader,    // 服务和设备之间读写全部正常
				TargetAddr: "127.0.0.1:18081", // 其他项目的jt808服务
			},
			adapter.Terminal{
				Mode:       adapter.Follower,  // 服务读正常 写仅放行全局 AllowCommand + 当前 AllowCommands
				TargetAddr: "127.0.0.1:18082", // go-jt808项目的jt808服务
				AllowCommands: []consts.JT808CommandType{
					consts.P9205QueryResourceList, // 额外指定允许向设备发送的命令
				},
			},
		),
	)
	// 常驻运行使用 Run()；需要优雅停机时可改用 adapterGroup.RunContext(ctx)
	adapterGroup.Run()
}
```

## 测试案例
1. 真实设备连接到适配器
2. leader关闭 follower正常的情况
- 此时真实设备不会收到默认回复（如 `0x8001` / `0x8100`）
- 真实设备可收到允许的指令 如 `0x9205`
3. leader的808服务开启
- 真实设备收到默认回复

```txt
7e010200090000000010010002393837363534333231287e
7e8001000500000000100100000002010201957e
7e010000300000000010010001001f006e63643132337777772e3830382e636f6d0000000000000000003736353433323101b2e2413132333435363738697e
7e81000007000000001001000100010031303031977e
7e010200090000000010010002393837363534333231287e
7e8001000500000000100100020002010201977e
7e920500180000000010010003012412091636532412101636530000000000000000000000857e
7e1205002200000000100100000003000000010124110200000024110200010200000000000004000101010000000b2a7e
7e000200000000000010010003107e
7e000200000000000010010003107e
7e000200000000000010010003107e
7e000200000000000010010003107e
7e000200000000000010010003107e
7e8001000500000000100100000003000200947e
7e000200000000000010010003107e
7e8001000500000000100100010003000200957e
7e000200000000000010010003107e
7e8001000500000000100100020003000200967e
7e000200000000000010010003107e
7e8001000500000000100100030003000200977e
```
