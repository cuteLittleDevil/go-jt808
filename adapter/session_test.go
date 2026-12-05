package adapter

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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
	bWriteErr.serveConn(context.Background(), wCli)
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
			close(secondConnected)
			pumpConnToChan(c2, secondUplink)
			return c1, nil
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
