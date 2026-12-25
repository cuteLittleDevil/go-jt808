package stream

import (
	"fmt"
	"github.com/cuteLittleDevil/go-jt808/gb28181/command"
	"sync"
	"time"
)

const defaultInviteTTL = 60 * time.Second

type eventType uint8

const (
	eventInvite eventType = iota
	eventAck
	eventBye
)

type streamEvent struct {
	kind   eventType
	callID string
	info   *command.InviteInfo
}

type pendingInvite struct {
	info      *command.InviteInfo
	createdAt time.Time
}

type Manage struct {
	stopOnce sync.Once
	stopChan chan struct{}
	// 同一队列保证回调阻塞期间积压的 INVITE、ACK、BYE 按入队顺序处理。
	events        chan streamEvent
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
		events:        make(chan streamEvent, 30),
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
		case event := <-s.events:
			callID := event.callID
			switch event.kind {
			case eventInvite:
				if old, ok := servers[callID]; ok {
					old.stop(fmt.Sprintf("之前的流还存在 callID[%s]", callID))
					delete(servers, callID)
				}
				record[callID] = pendingInvite{
					info:      event.info,
					createdAt: time.Now(),
				}
			case eventAck:
				item, ok := record[callID]
				if !ok {
					continue
				}
				delete(record, callID)
				if server := s.startStream(item.info); server != nil {
					servers[callID] = server
				}
			case eventBye:
				delete(record, callID)
				if v, ok := servers[callID]; ok {
					v.stop("收到bye")
				}
				delete(servers, callID)
			}
		}
	}
}

func (s *Manage) startStream(info *command.InviteInfo) *adapterServer {
	if s.OnInviteEvent != nil {
		info = s.OnInviteEvent(info)
		if info == nil {
			return nil
		}
	}
	toGB := s.ConvertFunc()
	toGB.OnAck(info)
	server := newAdapterServer(info, toGB)
	if info.Adapter.Enable {
		go server.run()
	}
	return server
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

func (s *Manage) submit(event streamEvent) {
	select {
	case <-s.stopChan:
	case s.events <- event:
	}
}

func (s *Manage) SubmitInvite(inviteInfo *command.InviteInfo) {
	s.submit(streamEvent{kind: eventInvite, callID: inviteInfo.CallId, info: inviteInfo})
}

func (s *Manage) SubmitAck(callID string) {
	s.submit(streamEvent{kind: eventAck, callID: callID})
}

func (s *Manage) SubmitBye(callID string) {
	s.submit(streamEvent{kind: eventBye, callID: callID})
}
