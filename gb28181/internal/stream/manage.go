package stream

import (
	"fmt"
	"github.com/cuteLittleDevil/go-jt808/gb28181/command"
	"sync"
	"time"
)

const defaultInviteTTL = 60 * time.Second

type pendingInvite struct {
	info      *command.InviteInfo
	createdAt time.Time
}

type Manage struct {
	stopOnce      sync.Once
	stopChan      chan struct{}
	inviteChan    chan *command.InviteInfo
	ackChan       chan string
	byeChan       chan string
	inviteTTL     time.Duration
	OnInviteEvent func(*command.InviteInfo) *command.InviteInfo
	ConvertFunc   func() command.ToGB28181er
}

func NewManage(onInviteEvent func(*command.InviteInfo) *command.InviteInfo,
	convertFunc func() command.ToGB28181er) *Manage {
	return &Manage{
		OnInviteEvent: onInviteEvent,
		ConvertFunc:   convertFunc,
		inviteTTL:     defaultInviteTTL,
		stopChan:      make(chan struct{}),
		inviteChan:    make(chan *command.InviteInfo, 10),
		ackChan:       make(chan string, 10),
		byeChan:       make(chan string, 10),
	}
}

func (s *Manage) Run() {
	type handler interface {
		stop(msg string)
	}
	var (
		record  = map[string]pendingInvite{}
		servers = map[string]handler{}
		ttl     = s.inviteTTL
	)
	if ttl <= 0 {
		ttl = defaultInviteTTL
	}
	ticker := time.NewTicker(ttl)
	defer func() {
		ticker.Stop()
		clear(record)
		for _, v := range servers {
			v.stop("模拟器退出")
		}
		clear(servers)
	}()
	for {
		select {
		case <-s.stopChan:
			return
		case now := <-ticker.C:
			evictExpiredInvites(record, now, ttl)
		case v := <-s.inviteChan:
			if old, ok := servers[v.CallId]; ok {
				old.stop(fmt.Sprintf("之前的流还存在 callID[%s]", v.CallId))
				delete(servers, v.CallId)
			}
			record[v.CallId] = pendingInvite{
				info:      v,
				createdAt: time.Now(),
			}
		case callID := <-s.ackChan:
			if item, ok := record[callID]; ok {
				delete(record, callID)
				inviteInfo := item.info
				// 触发回调 让设备把ps流传到gb28181服务端
				if s.OnInviteEvent != nil {
					inviteInfo = s.OnInviteEvent(inviteInfo)
				}
				if inviteInfo == nil {
					continue
				}
				// 监听端口A 有数据时 建立TCP连接 连接到端口B（收流端口)
				// 把端口A收到的数据(默认jt1078) 转ps流数据上传
				toGB := s.ConvertFunc()
				toGB.OnAck(inviteInfo)
				server := newAdapterServer(inviteInfo, toGB)
				if inviteInfo.Adapter.Enable {
					go server.run()
				}
				servers[callID] = server
			}
		case callID := <-s.byeChan:
			delete(record, callID)
			if v, ok := servers[callID]; ok {
				v.stop("收到bye")
			}
			delete(servers, callID)
		}
	}
}

func evictExpiredInvites(record map[string]pendingInvite, now time.Time, ttl time.Duration) {
	for id, item := range record {
		if now.Sub(item.createdAt) >= ttl {
			delete(record, id)
		}
	}
}

func (s *Manage) Stop() {
	s.stopOnce.Do(func() {
		close(s.stopChan)
	})
}

func (s *Manage) SubmitInvite(inviteInfo *command.InviteInfo) {
	select {
	case <-s.stopChan:
	case s.inviteChan <- inviteInfo:
	}
}

func (s *Manage) SubmitAck(callID string) {
	select {
	case <-s.stopChan:
	case s.ackChan <- callID:
	}
}

func (s *Manage) SubmitBye(callID string) {
	select {
	case <-s.stopChan:
	case s.byeChan <- callID:
	}
}
