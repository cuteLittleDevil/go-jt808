package stream

import (
	"context"
	"errors"
	"fmt"
	"github.com/cuteLittleDevil/go-jt808/gb28181/command"
	"io"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

type adapterServer struct {
	stopOnce    sync.Once
	stopChan    chan struct{}
	listen      atomic.Pointer[net.TCPListener]
	srcConn     atomic.Pointer[net.Conn]
	dstConn     atomic.Pointer[net.Conn]
	byeMsg      string
	rtpChan     chan [][]byte
	streamPort  int
	gb28181IP   string
	gb28181Port int
	toGB28181er command.ToGB28181er
}

func newAdapterServer(info *command.InviteInfo, toGB28181er command.ToGB28181er) *adapterServer {
	if info.Adapter.Type == command.JT1078ToPS || info.Adapter.Type == command.JT1078ToPSFilterPacket {
		info.Adapter.Port = info.JT1078Info.Port
	}
	return &adapterServer{
		stopOnce:    sync.Once{},
		stopChan:    make(chan struct{}),
		rtpChan:     make(chan [][]byte, 100),
		streamPort:  info.Adapter.Port,
		gb28181IP:   info.IP,
		gb28181Port: info.Port,
		toGB28181er: toGB28181er,
	}
}

func (j *adapterServer) run() {
	addr, err := net.ResolveTCPAddr("tcp", fmt.Sprintf("0.0.0.0:%d", j.streamPort))
	if err != nil {
		slog.Error("resolve tcp addr error",
			slog.Any("err", err))
		return
	}

	in, err := net.ListenTCP("tcp", addr)
	if err != nil {
		slog.Error("tcp listen fail",
			slog.Any("addr", addr),
			slog.Any("err", err))
		return
	}
	j.listen.Store(in)
	select {
	case <-j.stopChan:
		if ln := j.listen.Swap(nil); ln != nil {
			_ = ln.Close()
		}
		return
	default:
	}

	conn, err := in.AcceptTCP()
	if err != nil {
		return
	}
	if ln := j.listen.Swap(nil); ln != nil {
		_ = ln.Close()
	}
	slog.Info("jt1078 connect success",
		slog.String("listen addr", in.Addr().String()),
		slog.Any("conn", conn.RemoteAddr()))

	gb28181Address := net.JoinHostPort(j.gb28181IP, strconv.Itoa(j.gb28181Port))
	dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
	go func() {
		select {
		case <-j.stopChan:
			dialCancel()
		case <-dialCtx.Done():
		}
	}()
	var dialer net.Dialer
	gb28181Conn, err := dialer.DialContext(dialCtx, "tcp", gb28181Address)
	dialCancel()
	if err != nil {
		slog.Warn("dial gb28181 fail",
			slog.String("address", gb28181Address),
			slog.Any("err", err))
		_ = conn.Close()
		j.stop("dial gb28181 fail")
		return
	}
	go j.readPacket(conn)
	go j.writeGB28181Packet(gb28181Conn)
}

func (j *adapterServer) stop(msg string) {
	j.stopOnce.Do(func() {
		j.byeMsg = msg
		close(j.stopChan)
		if ln := j.listen.Swap(nil); ln != nil {
			_ = ln.Close()
		}
		if conn := j.dstConn.Swap(nil); conn != nil {
			_ = (*conn).Close()
		}
		if conn := j.srcConn.Swap(nil); conn != nil {
			_ = (*conn).Close()
			return
		}
		if j.toGB28181er != nil {
			j.toGB28181er.OnBye(msg)
		}
	})
}

func (j *adapterServer) readPacket(conn net.Conn) {
	j.srcConn.Store(&conn)
	// 根据真实设备报文有3w+ byte调整
	data := make([]byte, 10*10*1024)
	defer func() {
		clear(data)
		owned := j.srcConn.Swap(nil) != nil
		_ = conn.Close()
		j.stop("")
		if !owned && j.toGB28181er != nil {
			j.toGB28181er.OnBye(j.byeMsg)
		}
		close(j.rtpChan)
	}()
	for {
		select {
		case <-j.stopChan:
			return
		default:
			if n, err := conn.Read(data); err != nil {
				if errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF) {
					return
				}
				slog.Warn("read packet fail",
					slog.String("address", conn.RemoteAddr().String()),
					slog.Any("err", err))
				return
			} else if n > 0 {
				// 一开始认为处理够快 数据污染就污染了 用模拟流有时间间隔可以 实际流不行 #12
				effectData := make([]byte, n)
				copy(effectData, data[:n])
				if rtps, err := j.toGB28181er.ConvertToGB28181(effectData); err != nil {
					slog.Error("convert to gb28181 packet fail",
						slog.String("address", conn.RemoteAddr().String()),
						slog.Int("len", len(effectData)),
						slog.String("data", fmt.Sprintf("%x", effectData)),
						slog.Any("err", err))
					return
				} else {
					select {
					case <-j.stopChan:
						return
					case j.rtpChan <- rtps:
					}
				}
			}
		}
	}
}

func (j *adapterServer) writeGB28181Packet(conn net.Conn) {
	j.dstConn.Store(&conn)
	defer func() {
		j.dstConn.Swap(nil)
		_ = conn.Close()
		j.stop("")
	}()
	for {
		select {
		case <-j.stopChan:
			return
		case rtps, ok := <-j.rtpChan:
			if !ok {
				return
			}
			for _, rtp := range rtps {
				if len(rtp) > 0 {
					if _, err := conn.Write(rtp); err != nil {
						return
					}
				}
			}
		}
	}
}
