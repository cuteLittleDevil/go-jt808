package service

import (
	"time"

	"github.com/cuteLittleDevil/go-jt808/shared/consts"
)

const (
	defaultAddr              = "0.0.0.0:808" // 服务默认地址
	defaultNetwork           = "tcp"         // 服务默认网络协议
	defaultFilterSubcontract = true          // 是否过滤分包的情况
	defaultTimeout           = 0             // 默认不开启超时检测
	// defaultMaxFrameBufferSize 粘包缓冲区默认上限 JT808单包最大1023 留足2019版头与转义余量 3倍仍未组成完整帧视为异常.
	defaultMaxFrameBufferSize = 1023 * 3
)

type (
	Option struct {
		F func(o *Options)
	}

	Options struct {
		// Addr 服务地址 默认0.0.0.0:808.
		Addr string
		// Network 服务协议 默认tcp.
		Network string
		// FilterSubcontract 是否过滤分包的情况 默认true.
		FilterSubcontract bool
		// KeyFunc 用于获取终端唯一标识 默认手机号.
		KeyFunc func(message *Message) (string, bool)
		// CustomTerminalEventerFunc 自定义终端事件.
		CustomTerminalEventerFunc func() TerminalEventer
		// CustomHandleFunc 自定义消息处理.
		CustomHandleFunc func() map[consts.JT808CommandType]Handler
		// CustomActiveRespondHandlerFunc 自定义消息回复处理
		CustomActiveRespondHandlerFunc func() map[consts.JT808CommandType]func(
			platformMsg *ActiveMessage, terminalMsg *Message) bool
		// IdleTimeout 空闲超时,默认0，不设置
		IdleTimeout time.Duration
		// OnTerminalTimeoutEvent 空闲超时事件，设置IdleTimeout时触发
		OnTerminalTimeoutEvent func(TerminalTimeout)
		// MaxFrameBufferSize 粘包缓冲区(7e...未结束的数据)最大字节数,达到后断开连接 默认1023*3.
		MaxFrameBufferSize int
		// NoCloneCommands 上行入队前不深拷贝 Body/TerminalData（直接置 nil）的指令集合，默认为空（全部安全拷贝）.
		NoCloneCommands map[consts.JT808CommandType]struct{}
	}

	TerminalTimeout struct {
		// Key 连接终端唯一标识，通常是sim卡号.
		Key string
		// ConnectionStartTime 连接建立开始时间.
		ConnectionStartTime time.Time
		// Address 客户端的地址. 格式如127.0.0.1:58994.
		Address string
		// FirstPacketTime 收到第一个报文的时间.
		FirstPacketTime time.Time
		// LastPacketTime 收到最后一个报文的时间.
		LastPacketTime time.Time
		// IdleTimeout 设置的空闲超时间隔.
		IdleTimeout time.Duration
	}
)

func newOptions(opts []Option) *Options {
	options := &Options{
		Addr:               defaultAddr,
		Network:            defaultNetwork,
		FilterSubcontract:  defaultFilterSubcontract,
		IdleTimeout:        defaultTimeout,
		MaxFrameBufferSize: defaultMaxFrameBufferSize,
		KeyFunc: func(message *Message) (string, bool) {
			return message.JTMessage.Header.TerminalPhoneNo, true
		},
		CustomTerminalEventerFunc: func() TerminalEventer {
			return &defaultTerminalEvent{}
		},
		CustomHandleFunc: func() map[consts.JT808CommandType]Handler {
			return map[consts.JT808CommandType]Handler{}
		},
		CustomActiveRespondHandlerFunc: func() map[consts.JT808CommandType]func(
			activeMsg *ActiveMessage, terminalMsg *Message) bool {
			return map[consts.JT808CommandType]func(activeMsg *ActiveMessage, terminalMsg *Message) bool{}
		},
	}
	for _, op := range opts {
		if op.F != nil {
			op.F(options)
		}
	}
	return options
}

// WithHostPorts 修改运行地址,默认0.0.0.0:808.
func WithHostPorts(address string) Option {
	return Option{F: func(o *Options) {
		o.Addr = address
	}}
}

// WithNetwork 修改启动协议,默认TCP.(暂不支持udp).
func WithNetwork(network string) Option {
	return Option{F: func(o *Options) {
		o.Network = network
	}}
}

// WithHasSubcontract 是否过滤分包的报文,默认过滤.
func WithHasSubcontract(filter bool) Option {
	return Option{F: func(o *Options) {
		o.FilterSubcontract = filter
	}}
}

// WithCustomHandleFunc 自定义报文处理方式.
// 用于覆盖或扩展默认的 JT808 指令处理逻辑,每一个连接都是独立的.
func WithCustomHandleFunc(customFunc func() map[consts.JT808CommandType]Handler) Option {
	return Option{F: func(o *Options) {
		if customFunc != nil {
			o.CustomHandleFunc = customFunc
		}
	}}
}

// WithCustomActiveRespondHandlerFunc 自定义主动消息回复报文处理.
func WithCustomActiveRespondHandlerFunc(customFunc func() map[consts.JT808CommandType]func(
	activeMsg *ActiveMessage, terminalMsg *Message) bool) Option {
	return Option{F: func(o *Options) {
		if customFunc != nil {
			o.CustomActiveRespondHandlerFunc = customFunc
		}
	}}
}

// WithKeyFunc 自定义Key方式,key必须唯一,默认是手机号.
func WithKeyFunc(keyFunc func(message *Message) (string, bool)) Option {
	return Option{F: func(o *Options) {
		if keyFunc != nil {
			o.KeyFunc = keyFunc
		}
	}}
}

// WithCustomTerminalEventer 自定义终端事件,包括加入,退出,读取数据等事件.
func WithCustomTerminalEventer(customTerminalEventerFunc func() TerminalEventer) Option {
	return Option{F: func(o *Options) {
		if customTerminalEventerFunc != nil {
			o.CustomTerminalEventerFunc = customTerminalEventerFunc
		}
	}}
}

// WithTerminalTimeout 设置终端空闲超时时间和超时事件处理函数
//
// 参数说明：
//
//		idleTimeout    - 空闲超时时间（单位：秒建议使用 N * time.Second）
//		                 设置为 <= 0 表示不启用超时检测（默认行为）
//		onTimeoutEvent - 超时事件回调函数，为 nil 时使用默认处理
//	                  firstPacketTime为首次报文时间，lastPacketTime为最后一次报文时间
//
// 使用示例：
//
//	service.WithTerminalTimeout(30*time.Second, func(t TerminalTimeout) {
//		fmt.Println(fmt.Sprintf("key=[%s] addr[%s] 首次报文时间[%s] 最后一次报文时间[%s] 运行时间[%v]",
//			t.Key, t.Address, t.FirstPacketTime.Format(time.DateTime),
//			t.LastPacketTime.Format(time.DateTime), time.Since(t.ConnectionStartTime)))
//	}),
func WithTerminalTimeout(idleTimeout time.Duration, onTimeoutEvent func(TerminalTimeout)) Option {
	return Option{F: func(o *Options) {
		o.IdleTimeout = max(idleTimeout, 0)
		if onTimeoutEvent != nil {
			o.OnTerminalTimeoutEvent = onTimeoutEvent
		}
	}}
}

// WithMaxFrameBufferSize 设置粘包缓冲区最大字节数,默认1023*3.
// 收到的数据(如7e开头但迟迟没有结束的7e,或非0x7e开头的异常数据)无法组成完整帧时会暂存在缓冲区,
// 暂存数据达到该值时断开TCP连接,防止异常数据导致内存无限增长. size<=0表示不限制.
func WithMaxFrameBufferSize(size int) Option {
	return Option{F: func(o *Options) {
		o.MaxFrameBufferSize = size
	}}
}

// WithNoCloneCommands 配置上行入队前不深拷贝 Body 与 TerminalData 的指令（默认为空，所有指令均安全拷贝）.
// 多次调用以后一次配置为准（覆盖式），传空参表示清空并恢复默认全拷贝。
//
// 命中该集合的指令在 OnReadExecutionEvent 执行完毕后会将 msg.Body 与 msg.ExtensionFields.TerminalData 置为 nil，
// 避免与读缓冲复用产生并发竞态；仅建议用于无需在 ReplyBody、主动应答匹配或 OnWriteExecutionEvent 中
// 读取原始字节的高频上报指令（如 0x0002、0x0200、0x0704）。
// 若写事件仍需读取解析后的业务字段，可在 OnReadExecutionEvent 中写入 msg.ExtensionFields.CustomData 传递.
func WithNoCloneCommands(commands ...consts.JT808CommandType) Option {
	return Option{F: func(o *Options) {
		if len(commands) == 0 {
			o.NoCloneCommands = nil
			return
		}
		m := make(map[consts.JT808CommandType]struct{}, len(commands))
		for _, cmd := range commands {
			m[cmd] = struct{}{}
		}
		o.NoCloneCommands = m
	}}
}
