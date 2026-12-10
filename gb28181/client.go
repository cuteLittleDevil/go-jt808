package gb28181

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cuteLittleDevil/go-jt808/gb28181/command"
	"github.com/cuteLittleDevil/go-jt808/gb28181/internal/stream"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
)

var initSIPOnce sync.Once

type sipClient interface {
	Do(ctx context.Context, req *sip.Request, options ...sipgo.ClientRequestOption) (*sip.Response, error)
	TransactionRequest(
		ctx context.Context, req *sip.Request, options ...sipgo.ClientRequestOption,
	) (sip.ClientTransaction, error)
	Close() error
}

type Client struct {
	Options
	ua         *sipgo.UserAgent
	client     sipClient
	server     *sipgo.Server
	stopOnce   sync.Once
	stopChan   chan struct{}
	runStarted atomic.Bool
	runDone    chan struct{}
	sn         atomic.Uint32
	online     bool
	recipient  sip.Uri
	from       *sip.FromHeader
	to         *sip.ToHeader
	callID     sip.CallIDHeader
	contact    *sip.ContactHeader
	// keepaliveReplyCount 心跳有多少次没有回复了.
	keepaliveReplyCount int
	manage              *stream.Manage
}

func New(sim string, opts ...Option) *Client {
	client := &Client{
		Options: Options{
			Sim:       sim,
			UserAgent: fmt.Sprintf("jt808-sim:%s", sim),
			KeepAlive: 30 * time.Second, // 默认30秒
			Transport: "UDP",            // 默认UDP
			ToGBType:  command.JT1078ToPS,
		},
		stopChan: make(chan struct{}),
		runDone:  make(chan struct{}),
	}
	for _, op := range opts {
		op.F(&client.Options)
	}
	if client.Options.ToGB28181erFunc == nil {
		switch client.Options.ToGBType {
		case command.JT1078ToPSFilterPacket:
			client.Options.ToGB28181erFunc = func() command.ToGB28181er {
				return stream.NewJT1078T0GB28181(func(gb28181 *stream.JT1078ToGB28181) {
					gb28181.HasFilterPacket = true
				})
			}
		case command.RelayPS:
			client.Options.ToGB28181erFunc = func() command.ToGB28181er {
				return stream.NewRelayPS()
			}
		default:
			client.Options.ToGB28181erFunc = func() command.ToGB28181er {
				return stream.NewJT1078T0GB28181()
			}
		}
	}
	return client
}

func (c *Client) Init() error {
	// 不知道查询目录时 通道>4时如何按要求一个个分 干脆一次性发送完成
	initSIPOnce.Do(func() {
		sip.UDPMTUSize = 15000
	})
	ua, err := sipgo.NewUA(
		sipgo.WithUserAgent(c.Options.UserAgent),
	)
	if err != nil {
		return err
	}

	client, err := sipgo.NewClient(ua)
	if err != nil {
		_ = ua.Close()
		return err
	}

	server, err := sipgo.NewServer(ua)
	if err != nil {
		_ = client.Close()
		_ = ua.Close()
		return err
	}

	c.ua = ua
	c.client = client
	c.server = server
	c.server.OnMessage(c.message)
	c.server.OnInvite(c.invite)
	c.server.OnAck(c.ack)
	c.server.OnBye(c.bye)
	c.server.OnNoRoute(func(req *sip.Request, tx sip.ServerTransaction) {
		err := tx.Respond(sip.NewResponseFromRequest(req, sip.StatusNotFound, "目前不支持的请求", nil))
		slog.Warn("OnNoRoute",
			slog.String("req", req.String()),
			slog.Any("err", err))
	})

	c.recipient = sip.Uri{
		User: c.Options.PlatformInfo.ID,
		Host: c.Options.PlatformInfo.IP,
		Port: c.Options.PlatformInfo.Port,
	}
	c.from = &sip.FromHeader{
		Address: sip.Uri{
			User: c.Options.DeviceInfo.ID,
			Host: c.Options.DeviceInfo.IP,
			Port: c.Options.DeviceInfo.Port,
		},
		Params: sip.HeaderParams{{K: "tag", V: sip.GenerateTagN(16)}},
	}
	c.to = &sip.ToHeader{
		Address: sip.Uri{
			User: c.Options.PlatformInfo.ID,
			Host: c.Options.PlatformInfo.IP,
			Port: c.Options.PlatformInfo.Port,
		},
		Params: sip.NewParams(),
	}
	c.contact = &sip.ContactHeader{
		// 这里客户端都用虚假的内网ip 反正客户端的内网ip 服务器那边用不到
		Address: sip.Uri{
			User: c.Options.DeviceInfo.ID,
			Host: c.Options.DeviceInfo.IP,
			Port: c.Options.DeviceInfo.Port,
		},
	}
	customCallID := fmt.Sprintf("%d-%s@%s", time.Now().UnixNano(), sip.GenerateTagN(8), c.Options.Sim)
	c.callID = sip.CallIDHeader(customCallID)

	c.manage = stream.NewManage(c.Options.OnInviteEventFunc, c.Options.ToGB28181erFunc)
	go c.manage.Run()
	return nil
}

func (c *Client) Run() {
	c.runStarted.Store(true)
	defer close(c.runDone)

	select {
	case <-c.stopChan:
		return
	default:
	}

	runCtx, runCancel := context.WithCancel(context.Background())
	defer runCancel()
	go func() {
		<-c.stopChan
		runCancel()
	}()

	keepAlive := c.Options.KeepAlive
	if keepAlive <= 0 {
		keepAlive = 30 * time.Second
	}
	ticker := time.NewTicker(keepAlive)
	registerChan := make(chan bool, 1)
	defer func() {
		ticker.Stop()
		close(registerChan)
	}()
	triggerRegister := func() {
		select {
		case registerChan <- true:
		default:
		}
	}
	triggerRegister()

	for {
		select {
		case <-c.stopChan:
			if c.online {
				unregisterCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				if _, err := c.handleRegister(unregisterCtx, false); err != nil {
					slog.Warn("unregister fail",
						slog.String("sim", c.Options.Sim),
						slog.String("id", c.Options.DeviceInfo.ID),
						slog.Any("err", err))
				}
				cancel()
			}
			return
		case <-registerChan:
			if ok, err := c.handleRegister(runCtx, true); err != nil {
				slog.Warn("register fail",
					slog.String("sim", c.Options.Sim),
					slog.String("id", c.Options.DeviceInfo.ID),
					slog.Any("err", err))
			} else if ok {
				c.online = true
				slog.Info("register success",
					slog.String("sim", c.Options.Sim),
					slog.String("id", c.Options.DeviceInfo.ID))
			}
		case <-ticker.C: // 心跳保活
			if !c.online {
				triggerRegister() // 不在线就注册
				continue
			}
			if err := c.handleKeepalive(runCtx); err != nil {
				c.keepaliveReplyCount++
				if c.keepaliveReplyCount == 3 { // 服务器一段时间不回复就触发注册
					c.online = false
					c.keepaliveReplyCount = 0
					triggerRegister() // 保活指令失败就重新注册
				}
			} else {
				c.keepaliveReplyCount = 0
			}
		}
	}
}

func (c *Client) Stop() {
	c.stopOnce.Do(func() {
		close(c.stopChan)
		if c.runStarted.Load() {
			<-c.runDone
		}
		if c.client != nil {
			if err := c.client.Close(); err != nil {
				slog.Warn("client close fail",
					slog.String("sim", c.Options.Sim),
					slog.String("id", c.Options.DeviceInfo.ID),
					slog.Any("err", err))
			}
		}
		if c.server != nil {
			if err := c.server.Close(); err != nil {
				slog.Warn("server close fail",
					slog.String("sim", c.Options.Sim),
					slog.String("id", c.Options.DeviceInfo.ID),
					slog.Any("err", err))
			}
		}
		if c.ua != nil {
			if err := c.ua.Close(); err != nil {
				slog.Warn("ua close fail",
					slog.String("sim", c.Options.Sim),
					slog.String("id", c.Options.DeviceInfo.ID),
					slog.Any("err", err))
			}
		}
		if c.manage != nil {
			c.manage.Stop()
		}
	})
}

func (c *Client) newSIPRequest(method sip.RequestMethod, transport string, freshFromTag bool) (*sip.Request, uint32) {
	req := sip.NewRequest(method, c.recipient)
	req.AppendHeader(&sip.ViaHeader{
		ProtocolName:    "SIP",
		ProtocolVersion: "2.0",
		Transport:       c.Options.Transport,
		Host:            c.PlatformInfo.IP,
		Port:            c.PlatformInfo.Port,
		Params: sip.HeaderParams{
			{K: "branch", V: sip.GenerateBranchN(16)},
			{K: "rport", V: ""}, // 不知道实际使用的端口
		},
	})
	if freshFromTag {
		from := *c.from
		from.Params = sip.HeaderParams{{K: "tag", V: sip.GenerateTagN(16)}}
		req.AppendHeader(&from)
	} else {
		req.AppendHeader(c.from)
	}
	req.AppendHeader(c.to)
	if transport != "" {
		req.SetTransport(transport)
	}
	req.AppendHeader(&c.callID)
	maxForwardsHeader := sip.MaxForwardsHeader(70)
	req.AppendHeader(&maxForwardsHeader)
	sn := c.nextSN()
	req.AppendHeader(&sip.CSeqHeader{
		SeqNo:      sn,
		MethodName: method,
	})
	return req, sn
}

func (c *Client) nextSN() uint32 {
	return c.sn.Add(1)
}

func (c *Client) getResponse(ctx context.Context, tx sip.ClientTransaction) (*sip.Response, error) {
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-tx.Done():
			return nil, fmt.Errorf("事务已终止")
		case res, ok := <-tx.Responses():
			if !ok {
				return nil, fmt.Errorf("事务响应通道已关闭")
			}
			if res == nil || res.IsProvisional() {
				continue
			}
			return res, nil
		}
	}
}
