package adapter

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"
)

const (
	defaultReplyQueueSize = 10
	maxLogHexBytes        = 64
)

// session 管理单条真实终端连接到多个后端 808 的上行扇出与下行回写.
type session struct {
	conn       net.Conn
	remoteAddr string
	opts       *Options
	backends   []*backend
	replyQueue chan []byte
}

func newSession(conn net.Conn, opts *Options, terminals []resolvedTerminal) *session {
	if opts == nil {
		opts = newOptions(nil)
	}
	sess := &session{
		conn:       conn,
		remoteAddr: remoteAddrString(conn),
		opts:       opts,
		backends:   make([]*backend, 0, len(terminals)),
		replyQueue: make(chan []byte, defaultReplyQueueSize),
	}
	for _, terminal := range terminals {
		sess.backends = append(sess.backends, newBackend(terminal, opts, sess.enqueueReply, nil))
	}
	return sess
}

func (s *session) run(parentCtx context.Context) {
	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()
	defer closeOnDone(ctx, s.conn)()

	var wg sync.WaitGroup
	for _, b := range s.backends {
		wg.Add(1)
		go func(b *backend) {
			defer wg.Done()
			b.run(ctx)
		}(b)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.writeLoop(ctx, cancel)
	}()

	s.readLoop(ctx, cancel)
	cancel()
	wg.Wait()
}

func (s *session) readLoop(ctx context.Context, cancel context.CancelFunc) {
	readBuf := make([]byte, readBufSize)
	defer cancel()

	for {
		if s.opts.IdleTimeout > 0 {
			_ = s.conn.SetReadDeadline(time.Now().Add(s.opts.IdleTimeout))
		}
		n, err := s.conn.Read(readBuf)
		if n > 0 {
			payload := make([]byte, n)
			copy(payload, readBuf[:n])
			for _, b := range s.backends {
				b.enqueueUplink(payload)
			}
		}
		if err != nil {
			s.logReadError(ctx, err)
			return
		}
	}
}

func (s *session) logReadError(ctx context.Context, err error) {
	if ctx.Err() != nil {
		return
	}
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded):
		slog.Info("terminal idle timeout", slog.String("remoteAddr", s.remoteAddr),
			slog.Duration("idleTimeout", s.opts.IdleTimeout), slog.Any("err", err))
	case errors.Is(err, net.ErrClosed), errors.Is(err, io.EOF), errors.Is(err, io.ErrClosedPipe):
		slog.Debug("terminal close", slog.String("remoteAddr", s.remoteAddr), slog.Any("err", err))
	default:
		slog.Error("read data", slog.String("remoteAddr", s.remoteAddr), slog.Any("err", err))
	}
}

func (s *session) enqueueReply(ctx context.Context, data []byte) {
	select {
	case <-ctx.Done():
	case s.replyQueue <- data:
	}
}

func (s *session) writeLoop(ctx context.Context, cancel context.CancelFunc) {
	for {
		select {
		case <-ctx.Done():
			return
		case data := <-s.replyQueue:
			if s.opts.WriteTimeout > 0 {
				_ = s.conn.SetWriteDeadline(time.Now().Add(s.opts.WriteTimeout))
			}
			if _, err := s.conn.Write(data); err != nil {
				if ctx.Err() == nil {
					slog.Warn("write terminal fail", slog.String("remoteAddr", s.remoteAddr),
						slog.String("data", formatHexSnippet(data)), slog.Any("err", err))
				}
				cancel()
				return
			}
		}
	}
}

func remoteAddrString(conn net.Conn) string {
	if conn == nil || conn.RemoteAddr() == nil {
		return ""
	}
	return conn.RemoteAddr().String()
}

func formatHexSnippet(data []byte) string {
	if len(data) <= maxLogHexBytes {
		return fmt.Sprintf("%x", data)
	}
	return fmt.Sprintf("%x...(len=%d)", data[:maxLogHexBytes], len(data))
}
