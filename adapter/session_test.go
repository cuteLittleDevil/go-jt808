package adapter

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cuteLittleDevil/go-jt808/protocol"
)

type errReadConn struct {
	net.Conn
	err error
}

func (e *errReadConn) Read([]byte) (int, error) { return 0, e.err }

type trackedConn struct {
	net.Conn
	onClose func()
	closed  atomic.Bool
}

func (c *trackedConn) Close() error {
	if c.closed.CompareAndSwap(false, true) && c.onClose != nil {
		c.onClose()
	}
	return c.Conn.Close()
}

type notifyReadConn struct {
	net.Conn
	once   sync.Once
	onRead chan struct{}
}

func (c *notifyReadConn) Read(p []byte) (int, error) {
	c.once.Do(func() {
		if c.onRead != nil {
			close(c.onRead)
		}
	})
	return c.Conn.Read(p)
}

func pumpConnToChan(c net.Conn, out chan<- []byte) {
	go func() {
		defer func() { _ = c.Close() }()
		buf := make([]byte, 2048)
		for {
			n, err := c.Read(buf)
			if n > 0 {
				out <- bytes.Clone(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
}

func TestBackend_DownlinkUnpackAndOverflow(t *testing.T) {
	// 1. 粘包连续下发零串包 + 多帧拆包 + 坏帧退出
	c1, s1 := net.Pipe()
	defer func() { _ = c1.Close(); _ = s1.Close() }()

	replies := make(chan []byte, 8)
	readDone := make(chan struct{})
	b := newBackend(resolvedTerminal{mode: Leader, targetAddr: "pipe"}, nil,
		func(_ context.Context, data []byte) { replies <- data }, nil)
	go func() {
		defer close(readDone)
		b.readLoop(context.Background(), c1)
	}()

	if _, err := s1.Write(testDownlink8001); err != nil {
		t.Fatal(err)
	}
	combo := append(append(bytes.Clone(testDownlink8001), testDownlink9205...), testBadFrame...)
	if _, err := s1.Write(combo); err != nil {
		t.Fatal(err)
	}
	waitSignal(t, readDone, "readLoop exit on bad frame")
	if len(replies) != 3 {
		t.Fatalf("replies=%d, want 3", len(replies))
	}

	// 2. 粘包缓冲区溢出断开
	ovCli, ovSrv := net.Pipe()
	defer func() { _ = ovCli.Close(); _ = ovSrv.Close() }()
	ovDone := make(chan struct{})
	bOverflow := newBackend(resolvedTerminal{mode: Leader, targetAddr: "pipe-overflow"},
		newOptions([]Option{WithMaxFrameBufferSize(32)}), func(context.Context, []byte) {}, nil)
	go func() {
		defer close(ovDone)
		bOverflow.readLoop(context.Background(), ovCli)
	}()
	_, _ = ovSrv.Write(append([]byte{0x7e}, bytes.Repeat([]byte{0x01}, 32)...))
	waitSignal(t, ovDone, "readLoop exit on buffer overflow")

	// 3. writeLoop 写失败时 serveConn 立刻关闭并唤醒 readLoop 退出
	wCli, wSrv := net.Pipe()
	_ = wSrv.Close()
	bWriteErr := newBackend(resolvedTerminal{mode: Leader, targetAddr: "pipe-write-err"},
		newOptions([]Option{WithWriteTimeout(50 * time.Millisecond)}), nil, nil)
	if !bWriteErr.enqueueUplink(testUplinkHeartbeat) {
		t.Fatal("expected enqueueUplink true")
	}
	bWriteErr.serveConn(context.Background(), wCli, false)
}

func TestBackend_BackoffPreventsReconnectStorm(t *testing.T) {
	var dials atomic.Int32
	b := newBackend(resolvedTerminal{mode: Leader, targetAddr: "instant-drop"},
		newOptions([]Option{WithTimeoutRetry(70 * time.Millisecond)}), nil,
		func(_ context.Context, _, _ string) (net.Conn, error) {
			n := dials.Add(1)
			c1, c2 := net.Pipe()
			go func() {
				if n%2 == 1 {
					_, _ = c2.Write(testBadFrame)
				}
				_ = c2.Close()
			}()
			return c1, nil
		})

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Millisecond)
	defer cancel()
	b.run(ctx)

	if got := dials.Load(); got < 2 || got > 4 {
		t.Fatalf("unexpected dial count under 70ms backoff in 180ms: got=%d (want 2..4)", got)
	}
}

func TestBackend_SingleActiveConnAndDialCancel(t *testing.T) {
	// 1. 单后端任意时刻最多 1 条活跃连接，取消后全部归零
	var active, maxActive, totalDials atomic.Int32
	b := newBackend(resolvedTerminal{mode: Leader, targetAddr: "single-conn"},
		newOptions([]Option{WithTimeoutRetry(15 * time.Millisecond)}), nil,
		func(_ context.Context, _, _ string) (net.Conn, error) {
			if totalDials.Add(1) == 1 {
				return nil, errors.New("initial dial fail")
			}
			cur := active.Add(1)
			for prev := maxActive.Load(); cur > prev && !maxActive.CompareAndSwap(prev, cur); prev = maxActive.Load() {
			}
			c1, c2 := net.Pipe()
			go func() {
				time.Sleep(5 * time.Millisecond)
				_ = c2.Close()
			}()
			return &trackedConn{Conn: c1, onClose: func() { active.Add(-1) }}, nil
		})

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	b.run(ctx)

	if maxActive.Load() > 1 || active.Load() != 0 {
		t.Fatalf("maxActive=%d active=%d, want <=1 and 0", maxActive.Load(), active.Load())
	}

	// 2. 在途 DialContext 被 ctx 取消毫秒级中断
	dialStarted := make(chan struct{})
	bSlow := newBackend(resolvedTerminal{mode: Leader, targetAddr: "slow-dial"},
		newOptions([]Option{WithDialTimeout(10 * time.Second)}), nil,
		func(ctx context.Context, _, _ string) (net.Conn, error) {
			close(dialStarted)
			<-ctx.Done()
			return nil, ctx.Err()
		})
	dialCtx, dialCancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		bSlow.run(dialCtx)
	}()
	waitSignal(t, dialStarted, "slow dial start")
	start := time.Now()
	dialCancel()
	waitSignal(t, done, "slow dial canceled")
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("dial cancel took too long: %v", elapsed)
	}
}

func TestSession_UplinkFrameOverflow(t *testing.T) {
	dev, conn := net.Pipe()
	defer dev.Close()
	defer conn.Close()
	s := newSession(conn, nil, []resolvedTerminal{{mode: Leader}, {mode: Follower}})
	fast, slow := s.backends[0], s.backends[1]
	slow.writeQueue = make(chan []byte, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.readLoop(ctx, cancel)
	write := func(data []byte) {
		t.Helper()
		if _, err := dev.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	check := func(b *backend, want []byte) {
		t.Helper()
		if got := waitBytes(t, b.writeQueue); !bytes.Equal(got, want) {
			t.Fatalf("got %x, want %x", got, want)
		}
	}
	first := []byte{0x7e, 0x7d, 0x02, 0x7e}
	write(append(bytes.Clone(first), testUplinkHeartbeat[:5]...))
	write(testUplinkHeartbeat[5:])
	check(fast, first)
	check(fast, testUplinkHeartbeat)
	// 下一次 Read 开始前，上一帧已向所有后端投递完毕。
	write(first[:1])
	check(slow, first)
	if got := slow.droppedUplink.Load(); got != 1 {
		t.Fatalf("dropped %d frames, want 1", got)
	}
	write(first[1:])
	check(slow, first)
	check(fast, first)
}

func TestSession_UplinkBoundaries(t *testing.T) {
	dev, conn := net.Pipe()
	defer dev.Close()
	defer conn.Close()
	s := newSession(conn, newOptions([]Option{WithMaxFrameBufferSize(4)}), []resolvedTerminal{{mode: Leader}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.readLoop(ctx, cancel)
	// 前导噪声、超限半帧、两个连续完整帧、断连时残留的半帧。
	for _, chunk := range [][]byte{{1, 0x7e, 1, 2, 3}, {4, 0x7e, 0x7e, 1, 2, 0x7e, 0x7e, 3, 0x7e, 0x7e, 4}} {
		if _, err := dev.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	_ = dev.Close()
	waitSignal(t, ctx.Done(), "reader exit")
	queue := s.backends[0].writeQueue
	if len(queue) != 2 {
		t.Fatalf("queued %d frames, want 2", len(queue))
	}
	for _, want := range [][]byte{{0x7e, 1, 2, 0x7e}, {0x7e, 3, 0x7e}} {
		if got := <-queue; !bytes.Equal(got, want) {
			t.Fatalf("got %x, want %x", got, want)
		}
	}
}

func TestSession_SlowBackendIsolationAndFirstPacketBuffered(t *testing.T) {
	devCli, devSrv := net.Pipe()
	defer func() { _ = devCli.Close(); _ = devSrv.Close() }()

	leaderUplink := make(chan []byte, 64)
	leaderReady := make(chan struct{})
	var leaderPeer atomic.Pointer[net.Conn]
	var slowHold []net.Conn
	defer func() {
		for _, c := range slowHold {
			_ = c.Close()
		}
	}()

	opts := newOptions([]Option{
		WithDialTimeout(5 * time.Second),
		WithTimeoutRetry(30 * time.Millisecond),
		WithWriteTimeout(2 * time.Second),
	})
	terminals := prepareTerminals([]Terminal{
		{Mode: Leader, TargetAddr: "leader"},
		{Mode: Follower, TargetAddr: "blackhole-follower"},
		{Mode: Follower, TargetAddr: "slow-follower"},
	}, opts.AllowCommand)

	dial := func(ctx context.Context, _, addr string) (net.Conn, error) {
		switch addr {
		case "blackhole-follower":
			<-ctx.Done()
			return nil, ctx.Err()
		case "slow-follower":
			c1, c2 := net.Pipe()
			slowHold = append(slowHold, c2)
			return c1, nil
		case "leader":
			time.Sleep(25 * time.Millisecond)
			c1, c2 := net.Pipe()
			var p net.Conn = c2
			leaderPeer.Store(&p)
			close(leaderReady)
			pumpConnToChan(c2, leaderUplink)
			return c1, nil
		default:
			return nil, errors.New("unknown addr")
		}
	}

	sess := newSession(devSrv, opts, terminals)
	for _, b := range sess.backends {
		b.dial = dial
	}
	sessDone := make(chan struct{})
	go func() {
		defer close(sessDone)
		sess.run(context.Background())
	}()

	// 首包暂存不丢 + 突发 20 包越过 slow-follower 队列上限不阻塞 Leader
	if _, err := devCli.Write(testUplinkHeartbeat); err != nil {
		t.Fatalf("write first uplink: %v", err)
	}
	waitSignal(t, leaderReady, "leader dialed")
	if got := waitBytes(t, leaderUplink); !bytes.Equal(got, testUplinkHeartbeat) {
		t.Fatalf("leader missed first buffered packet: %x", got)
	}
	for i := 0; i < 20; i++ {
		if _, err := devCli.Write(testUplinkHeartbeat); err != nil {
			t.Fatalf("burst write %d: %v", i, err)
		}
		if got := waitBytes(t, leaderUplink); !bytes.Equal(got, testUplinkHeartbeat) {
			t.Fatalf("leader burst %d got %x", i, got)
		}
	}

	if p := leaderPeer.Load(); p != nil {
		if _, err := (*p).Write(testDownlink8001); err != nil {
			t.Fatalf("leader write downlink: %v", err)
		}
	}
	gotDown := make([]byte, len(testDownlink8001))
	_ = devCli.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := io.ReadFull(devCli, gotDown); err != nil || !bytes.Equal(gotDown, testDownlink8001) {
		t.Fatalf("device downlink got %x, err=%v", gotDown, err)
	}

	_ = devCli.Close()
	waitSignal(t, sessDone, "session exit cleanly")
}

func TestSession_ReconnectDrainsStaleQueueAndEdgeCases(t *testing.T) {
	// 1. 断线重连前清空陈旧积压队列
	var dialNum atomic.Int32
	secondUplink := make(chan []byte, 8)
	secondConnected := make(chan struct{})
	firstClosed := make(chan struct{})

	b := newBackend(resolvedTerminal{mode: Leader, targetAddr: "drain-test"},
		newOptions([]Option{WithTimeoutRetry(25 * time.Millisecond)}), nil,
		func(_ context.Context, _, _ string) (net.Conn, error) {
			c1, c2 := net.Pipe()
			if dialNum.Add(1) == 1 {
				_ = c2.Close()
				close(firstClosed)
				return c1, nil
			}
			pumpConnToChan(c2, secondUplink)
			return &notifyReadConn{Conn: c1, onRead: secondConnected}, nil
		})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.run(ctx)
	}()

	waitSignal(t, firstClosed, "first conn closed")
	b.enqueueUplink([]byte{0xaa, 0xbb})
	waitSignal(t, secondConnected, "second conn open")
	b.enqueueUplink(testUplinkHeartbeat)
	if got := waitBytes(t, secondUplink); !bytes.Equal(got, testUplinkHeartbeat) {
		t.Fatalf("expected fresh uplink after rejoin, got %x", got)
	}
	cancel()
	waitSignal(t, done, "drain backend exit")

	// 2. 非预期读错误、IdleTimeout、writeLoop 写失败、replyQueue 满时 ctx 取消、工具函数边界
	baseA, baseB := net.Pipe()
	defer func() { _ = baseB.Close() }()
	newSession(&errReadConn{Conn: baseA, err: errors.New("boom")}, nil, nil).run(context.Background())

	idleCli, idleSrv := net.Pipe()
	defer func() { _ = idleCli.Close() }()
	idleDone := make(chan struct{})
	go func() {
		defer close(idleDone)
		newSession(idleSrv, newOptions([]Option{WithIdleTimeout(30 * time.Millisecond)}), nil).run(context.Background())
	}()
	waitSignal(t, idleDone, "idle timeout exit")

	writeCli, writeSrv := net.Pipe()
	_ = writeCli.Close()
	sWrite := newSession(writeSrv, newOptions([]Option{WithWriteTimeout(30 * time.Millisecond)}), nil)
	writeCtx, writeCancel := context.WithCancel(context.Background())
	defer writeCancel()
	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		sWrite.writeLoop(writeCtx, writeCancel)
	}()
	sWrite.enqueueReply(writeCtx, testDownlink8001)
	waitSignal(t, writeDone, "write error exit")
	waitSignal(t, writeCtx.Done(), "write error canceled ctx")

	sFull := newSession(nil, nil, nil)
	for len(sFull.replyQueue) < cap(sFull.replyQueue) {
		sFull.replyQueue <- []byte{1}
	}
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	sFull.enqueueReply(canceledCtx, []byte{2})

	if remoteAddrString(nil) != "" {
		t.Fatal("expected empty remote addr for nil conn")
	}
	if s := formatHexSnippet(bytes.Repeat([]byte{0xab}, maxLogHexBytes+10)); !strings.Contains(s, "...(len=") {
		t.Fatalf("expected truncated hex snippet, got %s", s)
	}
	if sleepWithContext(canceledCtx, 0) {
		t.Fatal("expected false for canceled ctx with zero duration")
	}
}

func TestBackend_ReconnectChecksNewUplink(t *testing.T) {
	var dialNum atomic.Int32
	firstRaw := make(chan []byte, 4)
	second := make(chan []byte, 4)
	third := make(chan []byte, 4)
	secondDial := make(chan struct{})
	thirdDial := make(chan struct{})
	var firstPeer atomic.Pointer[net.Conn]
	var secondPeer atomic.Pointer[net.Conn]

	b := newBackend(resolvedTerminal{mode: Leader, targetAddr: "check-reconnect"},
		newOptions([]Option{WithTimeoutRetry(20 * time.Millisecond)}), nil,
		func(_ context.Context, _, _ string) (net.Conn, error) {
			c1, c2 := net.Pipe()
			switch dialNum.Add(1) {
			case 1:
				var peer net.Conn = c2
				firstPeer.Store(&peer)
				pumpConnToChan(c2, firstRaw)
			case 2:
				var peer net.Conn = c2
				secondPeer.Store(&peer)
				pumpConnToChan(c2, second)
				return &notifyReadConn{Conn: c1, onRead: secondDial}, nil
			default:
				pumpConnToChan(c2, third)
				return &notifyReadConn{Conn: c1, onRead: thirdDial}, nil
			}
			return c1, nil
		})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.run(ctx)
	}()

	if !b.enqueueUplink([]byte{0x11, 0x22}) {
		t.Fatal("first conn rejected raw bytes")
	}
	if got := waitBytes(t, firstRaw); !bytes.Equal(got, []byte{0x11, 0x22}) {
		t.Fatalf("first conn = %x", got)
	}
	peer := firstPeer.Load()
	if peer == nil {
		t.Fatal("missing first peer")
	}
	_ = (*peer).Close()
	waitSignal(t, secondDial, "second dial")

	if !waitEnqueue(t, b, testBadFrame) {
		t.Fatal("second conn did not accept uplink")
	}
	expectNoUplink(t, second)
	if !b.enqueueUplink(testUplinkHeartbeat[:8]) {
		t.Fatal("frame head rejected")
	}
	expectNoUplink(t, second)
	tail := append(append([]byte{}, testUplinkHeartbeat[8:]...), 0x01, 0x02)
	if !b.enqueueUplink(tail) {
		t.Fatal("frame tail rejected")
	}
	want := append(append([]byte{}, testUplinkHeartbeat...), 0x01, 0x02)
	if got := waitBytes(t, second); !bytes.Equal(got, want) {
		t.Fatalf("checked frame = %x", got)
	}

	if !b.enqueueUplink([]byte{0x03, 0x04}) {
		t.Fatal("raw bytes rejected")
	}
	if got := waitBytes(t, second); !bytes.Equal(got, []byte{0x03, 0x04}) {
		t.Fatalf("after pass = %x", got)
	}

	peer2 := secondPeer.Load()
	if peer2 == nil {
		t.Fatal("missing second peer")
	}
	_ = (*peer2).Close()
	waitSignal(t, thirdDial, "third dial")
	if !waitEnqueue(t, b, []byte{0x11, 0x22}) {
		t.Fatal("third conn did not accept noise")
	}
	expectNoUplink(t, third)
	if !b.enqueueUplink(testUplinkHeartbeat) {
		t.Fatal("third frame rejected")
	}
	if got := waitBytes(t, third); !bytes.Equal(got, testUplinkHeartbeat) {
		t.Fatalf("third = %x", got)
	}

	cancel()
	waitSignal(t, done, "check backend exit")
	if dialNum.Load() != 3 {
		t.Fatalf("dials = %d, want 3", dialNum.Load())
	}
}

func TestBackend_UplinkCheckDropsOverflowAndContinues(t *testing.T) {
	var dials atomic.Int32
	got := make(chan []byte, 2)
	secondDial := make(chan struct{})
	b := newBackend(resolvedTerminal{mode: Leader, targetAddr: "check-overflow"},
		newOptions([]Option{
			WithTimeoutRetry(15 * time.Millisecond),
			WithMaxFrameBufferSize(16),
		}), nil,
		func(_ context.Context, _, _ string) (net.Conn, error) {
			c1, c2 := net.Pipe()
			if dials.Add(1) == 1 {
				_ = c2.Close()
				return c1, nil
			}
			pumpConnToChan(c2, got)
			return &notifyReadConn{Conn: c1, onRead: secondDial}, nil
		})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.run(ctx)
	}()
	waitSignal(t, secondDial, "second dial")

	incomplete := append([]byte{0x7e}, bytes.Repeat([]byte{0x01}, 20)...)
	if !waitEnqueue(t, b, incomplete) {
		t.Fatal("overflow bytes rejected")
	}
	expectNoUplink(t, got)
	if !b.enqueueUplink(testUplinkHeartbeat) {
		t.Fatal("frame after overflow rejected")
	}
	if gotBytes := waitBytes(t, got); !bytes.Equal(gotBytes, testUplinkHeartbeat) {
		t.Fatalf("after overflow = %x", gotBytes)
	}
	time.Sleep(40 * time.Millisecond)
	if dials.Load() != 2 {
		t.Fatalf("dials = %d, want 2", dials.Load())
	}
	cancel()
	waitSignal(t, done, "overflow backend exit")
}

func waitEnqueue(t *testing.T, b *backend, data []byte) bool {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if b.enqueueUplink(data) {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

func expectNoUplink(t *testing.T, ch <-chan []byte) {
	t.Helper()
	select {
	case got := <-ch:
		t.Fatalf("unexpected uplink %x", got)
	case <-time.After(40 * time.Millisecond):
	}
}

func TestBackend_InitialDialFailReconnectChecksUplink(t *testing.T) {
	var dials atomic.Int32
	firstDialFailed := make(chan struct{})
	secondReady := make(chan struct{})
	got := make(chan []byte, 4)

	b := newBackend(resolvedTerminal{mode: Leader, targetAddr: "initial-dial-fail"},
		newOptions([]Option{WithTimeoutRetry(25 * time.Millisecond)}), nil,
		func(_ context.Context, _, _ string) (net.Conn, error) {
			if dials.Add(1) == 1 {
				close(firstDialFailed)
				return nil, errors.New("backend starting")
			}
			c1, c2 := net.Pipe()
			pumpConnToChan(c2, got)
			return &notifyReadConn{Conn: c1, onRead: secondReady}, nil
		})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.run(ctx)
	}()

	waitSignal(t, firstDialFailed, "first dial fail")
	b.enqueueUplink([]byte{0xaa, 0xbb})
	waitSignal(t, secondReady, "second conn ready")

	// 重连后先收到残包必须丢弃，直到首个合法帧通过才恢复原样转发
	if !b.enqueueUplink(testBadFrame) {
		t.Fatal("bad frame rejected")
	}
	expectNoUplink(t, got)
	if !b.enqueueUplink(testUplinkHeartbeat) {
		t.Fatal("valid frame rejected")
	}
	if data := waitBytes(t, got); !bytes.Equal(data, testUplinkHeartbeat) {
		t.Fatalf("got %x, want %x", data, testUplinkHeartbeat)
	}
	if !b.enqueueUplink([]byte{0x09, 0x0a}) {
		t.Fatal("raw bytes after valid frame rejected")
	}
	if data := waitBytes(t, got); !bytes.Equal(data, []byte{0x09, 0x0a}) {
		t.Fatalf("got %x, want 090a", data)
	}

	cancel()
	waitSignal(t, done, "initial dial fail backend exit")
	if dials.Load() != 2 {
		t.Fatalf("dials = %d, want 2", dials.Load())
	}
}

func TestBackend_SlowDialDrainsInFlightQueue(t *testing.T) {
	var dials atomic.Int32
	secondDialStart := make(chan struct{})
	allowSecondDial := make(chan struct{})
	secondReady := make(chan struct{})
	got := make(chan []byte, 4)

	b := newBackend(resolvedTerminal{mode: Leader, targetAddr: "slow-redial"},
		newOptions([]Option{WithTimeoutRetry(15 * time.Millisecond)}), nil,
		func(_ context.Context, _, _ string) (net.Conn, error) {
			c1, c2 := net.Pipe()
			if dials.Add(1) == 1 {
				_ = c2.Close()
				return c1, nil
			}
			close(secondDialStart)
			<-allowSecondDial
			pumpConnToChan(c2, got)
			return &notifyReadConn{Conn: c1, onRead: secondReady}, nil
		})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.run(ctx)
	}()

	waitSignal(t, secondDialStart, "second dial start")
	// 慢拨号期间写满队列（含旧合法帧和截断半帧），重连成功后必须全部丢弃
	for i := 0; i < defaultWriteQueueSize; i++ {
		if i == defaultWriteQueueSize-1 {
			b.enqueueUplink(testUplinkHeartbeat[:6])
		} else {
			b.enqueueUplink(testUplinkHeartbeat)
		}
	}
	b.enqueueUplink([]byte{0xde, 0xad}) // 队满触发丢包
	close(allowSecondDial)

	waitSignal(t, secondReady, "second conn ready")
	expectNoUplink(t, got)

	fresh := append(bytes.Clone(testUplinkHeartbeat), 0x55)
	if !b.enqueueUplink(fresh) {
		t.Fatal("fresh frame rejected")
	}
	if data := waitBytes(t, got); !bytes.Equal(data, fresh) {
		t.Fatalf("got %x, want %x", data, fresh)
	}

	cancel()
	waitSignal(t, done, "slow dial backend exit")
}

func TestBackend_UplinkCheckFrameBoundariesAndErrors(t *testing.T) {
	// 1. 各种帧边界回溯：7e7e 相邻、前导坏帧+好帧同包、残缺帧头+好帧同包、单 0x7e 跨包、MaxFrameBufferSize=0 不限制
	cases := []struct {
		name   string
		opts   []Option
		chunks [][]byte
		want   []byte
	}{
		{
			name:   "tail-7e-adjacent-new-frame",
			chunks: [][]byte{append([]byte{0x01, 0x02, 0x7e}, testUplinkHeartbeat...)},
			want:   testUplinkHeartbeat,
		},
		{
			name:   "bad-frame-then-valid-frame-same-chunk",
			chunks: [][]byte{append(bytes.Clone(testBadFrame), testUplinkHeartbeat...)},
			want:   testUplinkHeartbeat,
		},
		{
			name:   "incomplete-header-then-valid-frame-same-chunk",
			chunks: [][]byte{append([]byte{0x7e, 0x01, 0x02}, testUplinkHeartbeat...)},
			want:   testUplinkHeartbeat,
		},
		{
			name: "noise-ending-single-7e-across-chunks",
			chunks: [][]byte{
				append(bytes.Repeat([]byte{0xaa}, 64), 0x7e),
				testUplinkHeartbeat[1:],
			},
			want: testUplinkHeartbeat,
		},
		{
			name: "unlimited-buffer-keeps-long-pending",
			opts: []Option{WithMaxFrameBufferSize(0)},
			chunks: [][]byte{
				append([]byte{0x7e}, bytes.Repeat([]byte{0x01}, 64)...),
				append([]byte{0x7e}, testUplinkHeartbeat...),
			},
			want: testUplinkHeartbeat,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cli, srv := net.Pipe()
			defer func() { _ = cli.Close(); _ = srv.Close() }()
			got := make(chan []byte, 4)
			pumpConnToChan(srv, got)

			b := newBackend(resolvedTerminal{mode: Leader, targetAddr: tc.name}, newOptions(tc.opts), nil, nil)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.serveConn(ctx, cli, true)
			}()

			for _, ch := range tc.chunks {
				if !b.enqueueUplink(ch) {
					t.Fatalf("enqueue chunk failed")
				}
			}
			if data := waitBytes(t, got); !bytes.Equal(data, tc.want) {
				t.Fatalf("got %x, want %x", data, tc.want)
			}
			cancel()
			waitSignal(t, done, "serveConn exit")
		})
	}

	// 2. 校验通过但 writeBackend 写失败：serveConn 立即退出
	wCli, wSrv := net.Pipe()
	_ = wSrv.Close()
	bWriteFail := newBackend(resolvedTerminal{mode: Leader, targetAddr: "checked-write-fail"},
		newOptions([]Option{WithWriteTimeout(50 * time.Millisecond)}), nil, nil)
	if !bWriteFail.enqueueUplink(testUplinkHeartbeat) {
		t.Fatal("enqueue heartbeat failed")
	}
	bWriteFail.serveConn(context.Background(), wCli, true)

	// 3. 未等到合法帧即再次断开重连：旧 pending 不污染下一条连接
	var dials atomic.Int32
	secondReady := make(chan struct{})
	thirdReady := make(chan struct{})
	thirdGot := make(chan []byte, 4)
	var secondPeer atomic.Pointer[net.Conn]

	bDropPending := newBackend(resolvedTerminal{mode: Leader, targetAddr: "drop-pending-on-redial"},
		newOptions([]Option{WithTimeoutRetry(15 * time.Millisecond)}), nil,
		func(_ context.Context, _, _ string) (net.Conn, error) {
			c1, c2 := net.Pipe()
			switch dials.Add(1) {
			case 1:
				_ = c2.Close()
				return c1, nil
			case 2:
				var p net.Conn = c2
				secondPeer.Store(&p)
				return &notifyReadConn{Conn: c1, onRead: secondReady}, nil
			default:
				pumpConnToChan(c2, thirdGot)
				return &notifyReadConn{Conn: c1, onRead: thirdReady}, nil
			}
		})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		bDropPending.run(ctx)
	}()

	waitSignal(t, secondReady, "second ready")
	// 写入半帧但未凑齐，随后断开第 2 条连接
	bDropPending.enqueueUplink(testUplinkHeartbeat[:8])
	time.Sleep(15 * time.Millisecond)
	_ = (*secondPeer.Load()).Close()

	waitSignal(t, thirdReady, "third ready")
	// 仅发后半帧不应与第 2 条连接的旧 pending 拼成合法帧
	bDropPending.enqueueUplink(testUplinkHeartbeat[8:])
	expectNoUplink(t, thirdGot)
	bDropPending.enqueueUplink(testUplinkHeartbeat)
	if data := waitBytes(t, thirdGot); !bytes.Equal(data, testUplinkHeartbeat) {
		t.Fatalf("third got %x, want %x", data, testUplinkHeartbeat)
	}
	cancel()
	waitSignal(t, done, "drop pending backend exit")
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func TestBackend_DropUplinkLogThrottleAndResetOnRejoin(t *testing.T) {
	var logBuf syncBuffer
	origLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() {
		slog.SetDefault(origLogger)
	})

	// 1. 队满丢弃：仅第 1、100、200 条打印；队列 9/10 震荡不重置计数
	b := newBackend(resolvedTerminal{mode: Follower, targetAddr: "throttle-follower"}, nil, nil, nil)
	for i := 0; i < defaultWriteQueueSize; i++ {
		if !b.enqueueUplink(testUplinkHeartbeat) {
			t.Fatalf("fill queue %d failed", i)
		}
	}
	if b.enqueueUplink(testUplinkHeartbeat) {
		t.Fatal("expected drop #1")
	}
	// 模拟队列 9/10 边缘震荡：取出 1 条再入队 1 条成功，不应清零丢包计数
	<-b.writeQueue
	if !b.enqueueUplink(testUplinkHeartbeat) {
		t.Fatal("expected enqueue after pop")
	}
	for i := 2; i <= 205; i++ {
		if b.enqueueUplink(testUplinkHeartbeat) {
			t.Fatalf("expected drop #%d", i)
		}
	}
	if got := b.droppedUplink.Load(); got != 205 {
		t.Fatalf("droppedUplink = %d, want 205", got)
	}
	logs := logBuf.String()
	if n := strings.Count(logs, "backend write queue full, drop uplink"); n != 3 {
		t.Fatalf("drop warn count = %d, want 3\nlogs:\n%s", n, logs)
	}
	for _, want := range []string{"dropped=1 ", "dropped=100 ", "dropped=200 "} {
		if !strings.Contains(logs, want) {
			t.Fatalf("missing %q in logs:\n%s", want, logs)
		}
	}

	// 2. rejoin 后汇总输出并清零计数，再次队满时第 1 条重新立即打印
	logBuf.Reset()
	var dials atomic.Int32
	firstFail := make(chan struct{})
	allowSecond := make(chan struct{})
	secondReady := make(chan struct{})
	bRejoin := newBackend(resolvedTerminal{mode: Follower, targetAddr: "throttle-rejoin"},
		newOptions([]Option{WithTimeoutRetry(15 * time.Millisecond)}), nil,
		func(_ context.Context, _, _ string) (net.Conn, error) {
			if dials.Add(1) == 1 {
				close(firstFail)
				return nil, errors.New("offline")
			}
			<-allowSecond
			c1, c2 := net.Pipe()
			t.Cleanup(func() { _ = c2.Close() })
			return &notifyReadConn{Conn: c1, onRead: secondReady}, nil
		})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		bRejoin.run(ctx)
	}()

	waitSignal(t, firstFail, "first dial fail")
	for i := 0; i < defaultWriteQueueSize+5; i++ {
		bRejoin.enqueueUplink(testUplinkHeartbeat)
	}
	if got := bRejoin.droppedUplink.Load(); got != 5 {
		t.Fatalf("dropped before rejoin = %d, want 5", got)
	}
	close(allowSecond)
	waitSignal(t, secondReady, "second conn ready")

	rejoinLogs := logBuf.String()
	if !strings.Contains(rejoinLogs, "msg=rejoin") ||
		!strings.Contains(rejoinLogs, "drained=10") ||
		!strings.Contains(rejoinLogs, "dropped=5") {
		t.Fatalf("expected rejoin log with drained=10 and dropped=5, got:\n%s", rejoinLogs)
	}
	if got := bRejoin.droppedUplink.Load(); got != 0 {
		t.Fatalf("dropped after rejoin = %d, want 0", got)
	}

	// 关闭连接退出，停止消费，再填满队列验证第 1 条丢包立刻再次告警
	cancel()
	waitSignal(t, done, "rejoin backend exit")
	logBuf.Reset()
	bRejoin.drainWriteQueue()
	for i := 0; i < defaultWriteQueueSize; i++ {
		bRejoin.enqueueUplink(testUplinkHeartbeat)
	}
	if bRejoin.enqueueUplink(testUplinkHeartbeat) {
		t.Fatal("expected drop after reset")
	}
	afterResetLogs := logBuf.String()
	if n := strings.Count(afterResetLogs, "backend write queue full, drop uplink"); n != 1 || !strings.Contains(afterResetLogs, "dropped=1 ") {
		t.Fatalf("expected fresh dropped=1 warn after reset, got:\n%s", afterResetLogs)
	}
}

func TestBackend_UplinkCheckDropAndAlignLogs(t *testing.T) {
	var logBuf syncBuffer
	origLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() {
		slog.SetDefault(origLogger)
	})

	// 1. 连续丢弃多种无效字节：仅打印 1 次 drop 告警；首帧对齐后打印 1 次 aligned 汇总总丢弃字节数
	cli, srv := net.Pipe()
	defer func() { _ = cli.Close(); _ = srv.Close() }()
	got := make(chan []byte, 4)
	pumpConnToChan(srv, got)

	b := newBackend(resolvedTerminal{mode: Leader, targetAddr: "check-align-log"}, nil, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.serveConn(ctx, cli, true)
	}()

	noise1 := []byte{0x01, 0x02, 0x03}
	noise2 := []byte{0x04, 0x05}
	prefix := []byte{0x06, 0x07}
	b.enqueueUplink(noise1)
	b.enqueueUplink(noise2)
	b.enqueueUplink(testBadFrame)
	b.enqueueUplink(append(bytes.Clone(prefix), testUplinkHeartbeat...))

	if data := waitBytes(t, got); !bytes.Equal(data, testUplinkHeartbeat) {
		t.Fatalf("got %x, want %x", data, testUplinkHeartbeat)
	}
	cancel()
	waitSignal(t, done, "check align log exit")

	logs := logBuf.String()
	if n := strings.Count(logs, "uplink frame check drop invalid bytes"); n != 1 {
		t.Fatalf("drop invalid bytes warn count = %d, want 1\nlogs:\n%s", n, logs)
	}
	wantDropped := len(noise1) + len(noise2) + len(testBadFrame) + len(prefix)
	wantAligned := "uplink frame check aligned"
	if n := strings.Count(logs, wantAligned); n != 1 ||
		!strings.Contains(logs, "droppedBytes="+strconv.Itoa(wantDropped)) {
		t.Fatalf("expected aligned log with droppedBytes=%d, got:\n%s", wantDropped, logs)
	}

	// 2. 重连首帧即合法：不产生 drop 或 aligned 多余日志
	logBuf.Reset()
	cli2, srv2 := net.Pipe()
	defer func() { _ = cli2.Close(); _ = srv2.Close() }()
	got2 := make(chan []byte, 4)
	pumpConnToChan(srv2, got2)

	b2 := newBackend(resolvedTerminal{mode: Leader, targetAddr: "check-clean-log"}, nil, nil, nil)
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		b2.serveConn(ctx2, cli2, true)
	}()
	b2.enqueueUplink(testUplinkHeartbeat)
	if data := waitBytes(t, got2); !bytes.Equal(data, testUplinkHeartbeat) {
		t.Fatalf("got2 %x, want %x", data, testUplinkHeartbeat)
	}
	cancel2()
	waitSignal(t, done2, "check clean log exit")
	if cleanLogs := logBuf.String(); strings.Contains(cleanLogs, "uplink frame check") {
		t.Fatalf("unexpected uplink frame check log on clean first frame:\n%s", cleanLogs)
	}
}

func TestBackend_DownlinkInvalidLeadingByte(t *testing.T) {
	// 1. 空输入无副作用
	p := newPackageParse()
	if msgs, err := p.unpack(nil); err != nil || len(msgs) != 0 {
		t.Fatalf("unpack(nil) = (%d, %v), want (0, nil)", len(msgs), err)
	}

	// 2. 空缓冲收到非 0x7e 首字节：直接报 ErrUnqualifiedData，不等待缓冲区满
	if msgs, err := p.unpack([]byte{0x01, 0x02}); !errors.Is(err, protocol.ErrUnqualifiedData) || len(msgs) != 0 {
		t.Fatalf("leading non-7e unpack = (%d, %v), want (0, ErrUnqualifiedData)", len(msgs), err)
	}

	// 3. 合法帧后尾随非 0x7e 垃圾：先返回合法帧，同时报错断开
	p2 := newPackageParse()
	combo := append(bytes.Clone(testDownlink8001), 0x01, 0x02)
	msgs, err := p2.unpack(combo)
	if !errors.Is(err, protocol.ErrUnqualifiedData) || len(msgs) != 1 {
		t.Fatalf("valid+trailing garbage = (%d, %v), want (1, ErrUnqualifiedData)", len(msgs), err)
	}

	// 4. 跨包拼齐合法帧后尾随非 0x7e 垃圾 vs 尾随合法半帧
	p3 := newPackageParse()
	if m, e := p3.unpack(testDownlink8001[:6]); e != nil || len(m) != 0 {
		t.Fatalf("first half = (%d, %v), want (0, nil)", len(m), e)
	}
	secondPart := append(bytes.Clone(testDownlink8001[6:]), testDownlink9205[:5]...)
	if m, e := p3.unpack(secondPart); e != nil || len(m) != 1 {
		t.Fatalf("complete+valid half = (%d, %v), want (1, nil)", len(m), e)
	}
	thirdPart := append(bytes.Clone(testDownlink9205[5:]), 0xaa)
	if m, e := p3.unpack(thirdPart); !errors.Is(e, protocol.ErrUnqualifiedData) || len(m) != 1 {
		t.Fatalf("complete+trailing non-7e = (%d, %v), want (1, ErrUnqualifiedData)", len(m), e)
	}

	// 5. 端到端验证 readLoop 收到非 0x7e 首字节立即退出，不卡死等 MaxFrameBufferSize
	cli, srv := net.Pipe()
	defer func() { _ = cli.Close(); _ = srv.Close() }()
	replies := make(chan []byte, 4)
	done := make(chan struct{})
	b := newBackend(resolvedTerminal{mode: Leader, targetAddr: "invalid-leading"},
		newOptions([]Option{WithMaxFrameBufferSize(0)}),
		func(_ context.Context, data []byte) { replies <- data }, nil)
	go func() {
		defer close(done)
		b.readLoop(context.Background(), cli)
	}()
	if _, err := srv.Write(append(bytes.Clone(testDownlink8001), 0x01, 0x02)); err != nil {
		t.Fatal(err)
	}
	waitSignal(t, done, "readLoop exit on trailing invalid leading byte")
	if len(replies) != 1 {
		t.Fatalf("replies = %d, want 1", len(replies))
	}
}

func TestBackend_ReadErrorLogging(t *testing.T) {
	var logBuf syncBuffer
	origLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(origLogger)
	})

	// 1. 对端正常关闭 (EOF) -> Debug 级 backend close
	cli, srv := net.Pipe()
	_ = srv.Close()
	b := newBackend(resolvedTerminal{mode: Leader, targetAddr: "eof-backend"}, nil, nil, nil)
	b.readLoop(context.Background(), cli)
	_ = cli.Close()
	if logs := logBuf.String(); !strings.Contains(logs, "level=DEBUG") || !strings.Contains(logs, "msg=\"backend close\"") {
		t.Fatalf("expected debug backend close log, got:\n%s", logs)
	}

	// 2. 非预期网络错误 -> Warn 级 read backend fail
	logBuf.Reset()
	errA, errB := net.Pipe()
	defer func() { _ = errA.Close(); _ = errB.Close() }()
	b.readLoop(context.Background(), &errReadConn{Conn: errA, err: errors.New("connection reset by peer")})
	if logs := logBuf.String(); !strings.Contains(logs, "level=WARN") || !strings.Contains(logs, "msg=\"read backend fail\"") {
		t.Fatalf("expected warn read backend fail log, got:\n%s", logs)
	}

	// 3. ctx 已取消时不打读错误日志
	logBuf.Reset()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	b.readLoop(canceledCtx, &errReadConn{Conn: errA, err: errors.New("closed by cancel")})
	if logs := logBuf.String(); logs != "" {
		t.Fatalf("expected no log when ctx canceled, got:\n%s", logs)
	}
}
