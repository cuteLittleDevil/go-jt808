package adapter

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"
)

const acceptRetryDelay = 100 * time.Millisecond

type Adapter struct {
	opts      *Options
	terminals []resolvedTerminal
}

func New(opts ...Option) *Adapter {
	options := newOptions(opts)
	return &Adapter{
		opts:      options,
		terminals: prepareTerminals(options.Terminals, options.AllowCommand),
	}
}

// Run 启动适配器并持续接收真实终端连接.
func (a *Adapter) Run() {
	_ = a.RunContext(context.Background())
}

// RunContext 启动适配器并持续接收真实终端连接，直到 ctx 被取消或启动失败.
func (a *Adapter) RunContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("adapter stopped: %w", err)
	}
	addr, err := net.ResolveTCPAddr("tcp", a.opts.Addr)
	if err != nil {
		slog.Error("resolve tcp addr error", slog.String("addr", a.opts.Addr), slog.Any("err", err))
		return fmt.Errorf("resolve tcp addr %s: %w", a.opts.Addr, err)
	}
	in, err := net.ListenTCP("tcp", addr)
	if err != nil {
		slog.Error("tcp listen fail", slog.Any("addr", addr), slog.Any("err", err))
		return fmt.Errorf("tcp listen %s: %w", addr, err)
	}
	a.serve(ctx, in)
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("adapter stopped: %w", err)
	}
	return nil
}

func (a *Adapter) serve(ctx context.Context, in net.Listener) {
	defer closeOnDone(ctx, in)()

	var wg sync.WaitGroup
	defer wg.Wait()

	for {
		conn, err := in.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			slog.Warn("accept fail", slog.Any("err", err))
			if !sleepWithContext(ctx, acceptRetryDelay) {
				return
			}
			continue
		}

		sess := newSession(conn, a.opts, a.terminals)
		wg.Add(1)
		go func() {
			defer wg.Done()
			sess.run(ctx)
		}()
	}
}

func closeOnDone(ctx context.Context, c io.Closer) func() {
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	return func() {
		stop()
		_ = c.Close()
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
