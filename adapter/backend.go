package adapter

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/cuteLittleDevil/go-jt808/shared/consts"
)

const (
	// readBufSize 单次读取缓冲区大小（JT808-2019 理论最大单帧约 2090B，超长单帧由 FrameReader 拼接）.
	readBufSize           = 2048
	defaultWriteQueueSize = 10
)

type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// backend 独占管理单个后端 808 连接的拨号、读写、断连清理与退避重连.
type backend struct {
	terminal   resolvedTerminal
	opts       *Options
	onReply    func(ctx context.Context, data []byte)
	dial       dialFunc
	writeQueue chan []byte
}

func newBackend(
	terminal resolvedTerminal,
	opts *Options,
	onReply func(context.Context, []byte),
	dial dialFunc,
) *backend {
	if opts == nil {
		opts = newOptions(nil)
	}
	if dial == nil {
		dial = (&net.Dialer{Timeout: opts.DialTimeout}).DialContext
	}
	return &backend{
		terminal:   terminal,
		opts:       opts,
		onReply:    onReply,
		dial:       dial,
		writeQueue: make(chan []byte, defaultWriteQueueSize),
	}
}

func (b *backend) enqueueUplink(data []byte) bool {
	select {
	case b.writeQueue <- data:
		return true
	default:
		slog.Warn("backend write queue full, drop uplink",
			slog.String("addr", b.terminal.targetAddr),
			slog.String("data", formatHexSnippet(data)))
		return false
	}
}

func (b *backend) drainWriteQueue() {
	for {
		select {
		case <-b.writeQueue:
		default:
			return
		}
	}
}

func (b *backend) run(ctx context.Context) {
	reconnecting := false
	for ctx.Err() == nil {
		if reconnecting {
			b.drainWriteQueue()
		}
		dialAt := time.Now()
		conn, err := b.dial(ctx, "tcp", b.terminal.targetAddr)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Warn("dial backend error", slog.String("addr", b.terminal.targetAddr),
				slog.Bool("reconnecting", reconnecting), slog.Any("err", err))
			reconnecting = true
			if !sleepWithContext(ctx, b.opts.TimeoutRetry) {
				return
			}
			continue
		}
		if reconnecting {
			slog.Info("rejoin", slog.String("addr", b.terminal.targetAddr))
		}
		reconnecting = true
		b.serveConn(ctx, conn)
		if ctx.Err() != nil {
			return
		}
		if wait := b.opts.TimeoutRetry - time.Since(dialAt); wait > 0 && !sleepWithContext(ctx, wait) {
			return
		}
	}
}

func (b *backend) serveConn(sessionCtx context.Context, conn net.Conn) {
	connCtx, cancel := context.WithCancel(sessionCtx)
	defer cancel()
	defer closeOnDone(connCtx, conn)()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer cancel()
		b.readLoop(connCtx, conn)
	}()

	b.writeLoop(connCtx, conn)
	cancel()
	wg.Wait()
}

func (b *backend) writeLoop(ctx context.Context, conn net.Conn) {
	for {
		select {
		case <-ctx.Done():
			return
		case data := <-b.writeQueue:
			if b.opts.WriteTimeout > 0 {
				_ = conn.SetWriteDeadline(time.Now().Add(b.opts.WriteTimeout))
			}
			if _, err := conn.Write(data); err != nil {
				if ctx.Err() == nil {
					slog.Warn("write backend fail", slog.String("addr", b.terminal.targetAddr),
						slog.String("data", formatHexSnippet(data)), slog.Any("err", err))
				}
				return
			}
		}
	}
}

func (b *backend) readLoop(ctx context.Context, conn net.Conn) {
	readBuf := make([]byte, readBufSize)
	pack := newPackageParse()
	defer func() {
		clear(readBuf)
		pack.clear()
	}()

	maxBufSize := b.opts.MaxFrameBufferSize
	for {
		n, err := conn.Read(readBuf)
		if n > 0 {
			msgs, unpackErr := pack.unpack(readBuf[:n])
			for _, msg := range msgs {
				if b.terminal.allowReply(consts.JT808CommandType(msg.JTMessage.Header.ID)) && b.onReply != nil {
					b.onReply(ctx, bytes.Clone(msg.originalData))
				}
			}
			if unpackErr != nil {
				slog.Warn("unpack downlink data", slog.String("addr", b.terminal.targetAddr),
					slog.String("effective data", formatHexSnippet(readBuf[:n])), slog.Any("err", unpackErr))
				return
			}
			if pending := pack.frameReader.Pending(); maxBufSize > 0 && pending >= maxBufSize {
				slog.Warn("frame buffer overflow", slog.String("addr", b.terminal.targetAddr),
					slog.Int("pending", pending), slog.Int("max", maxBufSize))
				return
			}
		}
		if err != nil {
			return
		}
	}
}
