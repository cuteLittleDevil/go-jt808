package adapter

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cuteLittleDevil/go-jt808/protocol/jt808"
	"github.com/cuteLittleDevil/go-jt808/shared/consts"
)

const (
	// readBufSize 单次读取缓冲区大小（JT808-2019 理论最大单帧约 2090B，超长单帧由 FrameReader 拼接）.
	readBufSize           = 2048
	defaultWriteQueueSize = 10
	// minFrameBytes 一帧至少包含首尾两个 0x7e.
	minFrameBytes = 2
	// dropUplinkLogEvery 队满丢弃上行时，首条必打日志，之后每累计该条数再打印一次.
	dropUplinkLogEvery = 100
)

type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// backend 独占管理单个后端 808 连接的拨号、读写、断连清理与退避重连.
type backend struct {
	terminal      resolvedTerminal
	opts          *Options
	onReply       func(ctx context.Context, data []byte)
	dial          dialFunc
	writeQueue    chan []byte
	droppedUplink atomic.Uint64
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
		dropped := b.droppedUplink.Add(1)
		if dropped == 1 || dropped%dropUplinkLogEvery == 0 {
			slog.Warn("backend write queue full, drop uplink",
				slog.String("addr", b.terminal.targetAddr),
				slog.Uint64("dropped", dropped),
				slog.String("data", formatHexSnippet(data)))
		}
		return false
	}
}

func (b *backend) drainWriteQueue() int {
	drained := 0
	for {
		select {
		case <-b.writeQueue:
			drained++
		default:
			return drained
		}
	}
}

func (b *backend) run(ctx context.Context) {
	reconnecting := false
	for ctx.Err() == nil {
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
			// 断线与拨号期间的上行不再保留，重连后只校验新到的数据。
			drained := b.drainWriteQueue()
			slog.Info("rejoin",
				slog.String("addr", b.terminal.targetAddr),
				slog.Int("drained", drained),
				slog.Uint64("dropped", b.droppedUplink.Swap(0)))
		}
		b.serveConn(ctx, conn, reconnecting)
		reconnecting = true
		if ctx.Err() != nil {
			return
		}
		if wait := b.opts.TimeoutRetry - time.Since(dialAt); wait > 0 && !sleepWithContext(ctx, wait) {
			return
		}
	}
}

func (b *backend) serveConn(sessionCtx context.Context, conn net.Conn, uplinkCheck bool) {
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

	b.writeLoop(connCtx, conn, uplinkCheck)
	cancel()
	wg.Wait()
}

func (b *backend) writeLoop(ctx context.Context, conn net.Conn, uplinkCheck bool) {
	var (
		pending      []byte
		droppedBytes int
		warnedDrop   bool
	)
	for {
		select {
		case <-ctx.Done():
			return
		case data := <-b.writeQueue:
			if !uplinkCheck {
				if !b.writeBackend(ctx, conn, data) {
					return
				}
				continue
			}
			pending = append(pending, data...)
			res := b.writeCheckedUplink(ctx, conn, pending)
			if !res.ok {
				return
			}
			droppedBytes += res.skipped
			if res.matched {
				uplinkCheck = false
				pending = nil
				if droppedBytes > 0 {
					slog.Info("uplink frame check aligned",
						slog.String("addr", b.terminal.targetAddr),
						slog.Int("droppedBytes", droppedBytes))
				}
				continue
			}
			pending = res.pending
			if !warnedDrop && droppedBytes > 0 {
				warnedDrop = true
				slog.Warn("uplink frame check drop invalid bytes",
					slog.String("addr", b.terminal.targetAddr),
					slog.Int("droppedBytes", droppedBytes))
			}
			if maxBufSize := b.opts.MaxFrameBufferSize; maxBufSize > 0 && len(pending) >= maxBufSize {
				droppedBytes += len(pending)
				slog.Warn("uplink frame check overflow",
					slog.String("addr", b.terminal.targetAddr),
					slog.Int("pending", len(pending)), slog.Int("max", maxBufSize))
				pending = nil
			}
		}
	}
}

type uplinkCheckResult struct {
	pending []byte
	skipped int
	matched bool
	ok      bool
}

// writeCheckedUplink 在 buf 里找第一帧校验通过的位置。
// 通过后从该帧起到 buf 末尾原样写出，返回 matched=true。
// 没通过的前缀丢掉，还没凑齐的后缀留到下次。
func (b *backend) writeCheckedUplink(ctx context.Context, conn net.Conn, buf []byte) uplinkCheckResult {
	originLen := len(buf)
	for {
		start := bytes.IndexByte(buf, jt808.FrameSign)
		if start < 0 {
			return uplinkCheckResult{skipped: originLen, ok: true}
		}
		buf = buf[start:]
		if len(buf) < minFrameBytes {
			return uplinkCheckResult{
				pending: retainPending(buf, originLen),
				skipped: originLen - len(buf),
				ok:      true,
			}
		}
		end := bytes.IndexByte(buf[1:], jt808.FrameSign)
		if end < 0 {
			return uplinkCheckResult{
				pending: retainPending(buf, originLen),
				skipped: originLen - len(buf),
				ok:      true,
			}
		}
		n := end + minFrameBytes
		if n > minFrameBytes && jt808.NewJTMessage().Decode(buf[:n]) == nil {
			if !b.writeBackend(ctx, conn, buf) {
				return uplinkCheckResult{}
			}
			return uplinkCheckResult{
				skipped: originLen - len(buf),
				matched: true,
				ok:      true,
			}
		}
		buf = buf[n-1:]
	}
}

func retainPending(rest []byte, originLen int) []byte {
	if len(rest) == originLen {
		return rest
	}
	return bytes.Clone(rest)
}

func (b *backend) writeBackend(ctx context.Context, conn net.Conn, data []byte) bool {
	if b.opts.WriteTimeout > 0 {
		_ = conn.SetWriteDeadline(time.Now().Add(b.opts.WriteTimeout))
	}
	if _, err := conn.Write(data); err != nil {
		if ctx.Err() == nil {
			slog.Warn("write backend fail", slog.String("addr", b.terminal.targetAddr),
				slog.String("data", formatHexSnippet(data)), slog.Any("err", err))
		}
		return false
	}
	return true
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
			b.logReadError(ctx, err)
			return
		}
	}
}

func (b *backend) logReadError(ctx context.Context, err error) {
	if ctx.Err() != nil {
		return
	}
	switch {
	case errors.Is(err, net.ErrClosed), errors.Is(err, io.EOF), errors.Is(err, io.ErrClosedPipe):
		slog.Debug("backend close", slog.String("addr", b.terminal.targetAddr), slog.Any("err", err))
	default:
		slog.Warn("read backend fail", slog.String("addr", b.terminal.targetAddr), slog.Any("err", err))
	}
}
