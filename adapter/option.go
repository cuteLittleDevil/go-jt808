package adapter

import (
	"time"

	"github.com/cuteLittleDevil/go-jt808/shared/consts"
)

type Option struct {
	F func(o *Options)
}

const (
	defaultAddr         = "0.0.0.0:18080" // 服务默认地址
	defaultTimeoutRetry = 10 * time.Second
	defaultDialTimeout  = 10 * time.Second
	defaultWriteTimeout = 10 * time.Second
	defaultIdleTimeout  = 0
	// defaultMaxFrameBufferSize 下行未闭合帧的默认上限。重连后的上行校验达到该值时丢掉未通过的字节.
	defaultMaxFrameBufferSize = readBufSize * 2
)

// Options 连接链路与各超时配置的作用范围：
//
//	真实终端(设备) ◄── [A段: 终端侧连接] ──► Adapter ◄── [B段: 后端侧连接] ──► 后端808服务
//	                   • WithIdleTimeout              • WithDialTimeout
//	                   • WithWriteTimeout             • WithWriteTimeout
//	                                                  • WithTimeoutRetry
//	                                                  • WithMaxFrameBufferSize（下行粘包；重连后上行校验的未完成帧）
type Options struct {
	Addr               string
	TimeoutRetry       time.Duration
	DialTimeout        time.Duration
	WriteTimeout       time.Duration
	IdleTimeout        time.Duration
	MaxFrameBufferSize int
	Terminals          []Terminal
	AllowCommand       []consts.JT808CommandType
}

func newOptions(opts []Option) *Options {
	options := &Options{
		Addr:               defaultAddr,
		TimeoutRetry:       defaultTimeoutRetry,
		DialTimeout:        defaultDialTimeout,
		WriteTimeout:       defaultWriteTimeout,
		IdleTimeout:        defaultIdleTimeout,
		MaxFrameBufferSize: defaultMaxFrameBufferSize,
		AllowCommand: []consts.JT808CommandType{
			// 平台下发的
			consts.P8003ReissueSubcontractingRequest,
			consts.P8103SetTerminalParams,
			consts.P8104QueryTerminalParams,
			consts.P8801CameraShootImmediateCommand,
			// JT1078相关的
			consts.P9003QueryTerminalAudioVideoProperties,
			consts.P9101RealTimeAudioVideoRequest,
			consts.P9102AudioVideoControl,
			consts.P9205QueryResourceList,
			consts.P9207FileUploadControl,
			// 主动安全扩展的
			consts.P9208AlarmAttachUpload,
		},
	}
	for _, op := range opts {
		if op.F != nil {
			op.F(options)
		}
	}
	return options
}

// WithHostPorts 修改运行地址 默认0.0.0.0:18080.
func WithHostPorts(address string) Option {
	return Option{F: func(o *Options) {
		o.Addr = address
	}}
}

// WithTerminals 自定义转发的客户端情况.
func WithTerminals(terminals ...Terminal) Option {
	return Option{F: func(o *Options) {
		o.Terminals = terminals
	}}
}

// WithAllowCommand 覆盖全局Follower模式默认允许下发的命令列表(传空则清空全局默认列表,仅使用各Terminal自身的AllowCommands).
func WithAllowCommand(commands ...consts.JT808CommandType) Option {
	return Option{F: func(o *Options) {
		o.AllowCommand = commands
	}}
}

// WithTimeoutRetry [B段: Adapter -> 后端808] 后端拨号失败或建连后短时断开时的最小重连等待间隔，默认10秒(<=0保持默认).
// 注意：这是「两次重连之间的冷却间隔」，不是单次拨号耗时上限.
func WithTimeoutRetry(timeout time.Duration) Option {
	return Option{F: func(o *Options) {
		if timeout > 0 {
			o.TimeoutRetry = timeout
		}
	}}
}

// WithDialTimeout [B段: Adapter -> 后端808] 单次TCP三次握手拨号超时上限，默认10秒(<=0保持默认).
// 仅在网络黑洞/防火墙丢包(对端无响应)时等待满该时间后报 i/o timeout；
// 若目标端口本机未监听，操作系统会毫秒级返回 connection refused，不会等到 DialTimeout 才失败.
func WithDialTimeout(timeout time.Duration) Option {
	return Option{F: func(o *Options) {
		if timeout > 0 {
			o.DialTimeout = timeout
		}
	}}
}

// WithWriteTimeout [A段 & B段: Adapter -> 真实终端 / Adapter -> 后端808] 单次TCP写操作超时，默认10秒(<=0保持默认).
// A段写真实终端超时会断开整条会话(并回收所有后端连接)；B段写后端超时仅断开该后端并触发重连.
func WithWriteTimeout(timeout time.Duration) Option {
	return Option{F: func(o *Options) {
		if timeout > 0 {
			o.WriteTimeout = timeout
		}
	}}
}

// WithIdleTimeout [A段: 真实终端 -> Adapter] 真实终端读空闲超时，默认0表示不启用(<=0保持默认).
// 真实终端超过该时间未发送任何上行数据时，Adapter 主动断开该终端并级联关闭其所有后端连接.
// 若后端808配置了读空闲超时(如30秒)，建议同步配置相同或略短的 WithIdleTimeout.
func WithIdleTimeout(idleTimeout time.Duration) Option {
	return Option{F: func(o *Options) {
		if idleTimeout > 0 {
			o.IdleTimeout = idleTimeout
		}
	}}
}

// WithMaxFrameBufferSize 未闭合帧的字节上限，默认2048*2(<=0表示不限制；生产环境不建议设为<=0，避免后端异常流导致下行缓冲无限增长).
// 下行：后端数据达到该值仍未组成完整帧时，断开该后端并按 TimeoutRetry 重连.
// 上行：重连后校验到第一帧通过为止，达到该值则丢掉还没通过的字节，不断开连接.
func WithMaxFrameBufferSize(size int) Option {
	return Option{F: func(o *Options) {
		o.MaxFrameBufferSize = size
	}}
}
