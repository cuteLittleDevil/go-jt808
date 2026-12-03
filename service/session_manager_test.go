package service

import (
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cuteLittleDevil/go-jt808/protocol/jt808"
	"github.com/cuteLittleDevil/go-jt808/shared/consts"
)

// 2013 版心跳：手机号 12345678901
const heartbeatPacketHex = "7e0002000001234567890100008a7e"

var heartbeatPacket = mustHex(heartbeatPacketHex)

func mustHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

func mustDecodeJTMessage(t *testing.T, data []byte) *jt808.JTMessage {
	t.Helper()
	jtMsg := jt808.NewJTMessage()
	if err := jtMsg.Decode(data); err != nil {
		t.Fatalf("Decode() error = %v", err)
	}
	return jtMsg
}

func TestSessionManager_lifecycleAndIsolation(t *testing.T) {
	activeStr := NewActiveMessage("12345678901", consts.P8201QueryLocation, []byte{0x01}, time.Second).String()
	if !strings.Contains(activeStr, "12345678901") {
		t.Fatalf("ActiveMessage.String() = %q, missing key", activeStr)
	}

	msg := newTerminalMessage(mustDecodeJTMessage(t, heartbeatPacket), heartbeatPacket)

	// 1. 非法 key 拒绝加入
	badSM := newSessionManager(func(_ *Message) (string, bool) { return "", false })
	go badSM.run()
	if _, err := badSM.join(msg, make(chan *ActiveMessage, 1)); !errors.Is(err, _errKeyInvalid) {
		t.Fatalf("invalid key join err = %v, want %v", err, _errKeyInvalid)
	}

	// 2. 正常加入、重复加入拒绝、下发往返与下线
	keys := []string{"12345678901", "12345678901", "10000000002"}
	idx := 0
	sm := newSessionManager(func(_ *Message) (string, bool) {
		k := keys[idx]
		idx++
		return k, true
	})
	go sm.run()

	if reply := sm.write(NewActiveMessage("missing", consts.P8201QueryLocation, nil, time.Second)); !errors.Is(reply.ExtensionFields.Err, ErrNotExistKey) {
		t.Fatalf("missing key write err = %v, want %v", reply.ExtensionFields.Err, ErrNotExistKey)
	}

	normalChan := make(chan *ActiveMessage, 1)
	normalKey, err := sm.join(msg, normalChan)
	if err != nil || normalKey != "12345678901" {
		t.Fatalf("join got (%q, %v)", normalKey, err)
	}
	if _, err := sm.join(msg, make(chan *ActiveMessage, 1)); !errors.Is(err, _errKeyExist) {
		t.Fatalf("duplicate join err = %v, want %v", err, _errKeyExist)
	}

	stopNormal := make(chan struct{})
	defer close(stopNormal)
	go func() {
		for {
			select {
			case <-stopNormal:
				return
			case active := <-normalChan:
				active.replyChan <- &Message{Command: consts.T0001GeneralRespond}
			}
		}
	}()

	if got := sm.write(NewActiveMessage(normalKey, consts.P8201QueryLocation, nil, time.Second)); got.ExtensionFields.Err != nil || got.Command != consts.T0001GeneralRespond {
		t.Fatalf("roundtrip got err=%v cmd=%s", got.ExtensionFields.Err, got.Command)
	}

	// 3. 慢终端队列塞满时立即返回 ErrActiveQueueFull，且不阻塞正常终端
	stuckChan := make(chan *ActiveMessage, 1)
	stuckKey, err := sm.join(msg, stuckChan)
	if err != nil {
		t.Fatalf("join stuck terminal err = %v", err)
	}
	inFlight := make(chan *Message, 1)
	go func() {
		inFlight <- sm.write(NewActiveMessage(stuckKey, consts.P8201QueryLocation, nil, time.Second))
	}()
	for len(stuckChan) < 1 {
		time.Sleep(2 * time.Millisecond)
	}

	if full := sm.write(NewActiveMessage(stuckKey, consts.P8201QueryLocation, nil, time.Second)); !errors.Is(full.ExtensionFields.Err, ErrActiveQueueFull) {
		t.Fatalf("full queue err = %v, want %v", full.ExtensionFields.Err, ErrActiveQueueFull)
	}
	if got := sm.write(NewActiveMessage(normalKey, consts.P8201QueryLocation, nil, time.Second)); got.ExtensionFields.Err != nil {
		t.Fatalf("normal terminal blocked or failed: %v", got.ExtensionFields.Err)
	}

	// 清理在途请求与会话
	(<-stuckChan).replyChan <- newErrMessage(ErrWriteDataOverTime)
	<-inFlight

	sm.leave(normalKey)
	if reply := sm.write(NewActiveMessage(normalKey, consts.P8201QueryLocation, nil, time.Second)); !errors.Is(reply.ExtensionFields.Err, ErrNotExistKey) {
		t.Fatalf("after leave write err = %v, want %v", reply.ExtensionFields.Err, ErrNotExistKey)
	}
}

func TestSessionManager_nilActiveAndHeaderPropertyIsolation(t *testing.T) {
	sm := newSessionManager(func(m *Message) (string, bool) {
		return m.Header.TerminalPhoneNo, true
	})
	go sm.run()

	// 1. 传入 nil ActiveMessage 返回错误且不影响 sessionManager 继续服务
	if reply := sm.write(nil); reply == nil || reply.ExtensionFields.Err == nil {
		t.Fatalf("write(nil) expected error, got %+v", reply)
	}

	// 2. join 深拷贝 Header.Property，后续修改首包 Property 不污染会话 header
	msg := newTerminalMessage(mustDecodeJTMessage(t, heartbeatPacket), heartbeatPacket)
	activeCh := make(chan *ActiveMessage, 1)
	key, err := sm.join(msg, activeCh)
	if err != nil {
		t.Fatalf("join err = %v", err)
	}
	msg.Header.Property.PacketFragmented = 1

	done := make(chan *jt808.Header, 1)
	go func() {
		active := <-activeCh
		done <- active.header
		active.replyChan <- &Message{Command: consts.T0001GeneralRespond}
	}()

	reply := sm.write(NewActiveMessage(key, consts.P8201QueryLocation, nil, time.Second))
	if reply.ExtensionFields.Err != nil {
		t.Fatalf("write err = %v", reply.ExtensionFields.Err)
	}
	gotHeader := <-done
	if gotHeader.Property == msg.Header.Property {
		t.Fatal("session header must not share Property pointer with join message")
	}
	if gotHeader.Property.PacketFragmented != 0 {
		t.Fatalf("session header Property.PacketFragmented = %d, want 0", gotHeader.Property.PacketFragmented)
	}
}

func TestOptions_nilFuncGuards(t *testing.T) {
	opts := newOptions([]Option{
		{},
		WithKeyFunc(nil),
		WithCustomHandleFunc(nil),
		WithCustomActiveRespondHandlerFunc(nil),
		WithCustomTerminalEventer(nil),
	})
	msg := newTerminalMessage(mustDecodeJTMessage(t, heartbeatPacket), heartbeatPacket)
	if key, ok := opts.KeyFunc(msg); !ok || key != "12345678901" {
		t.Fatalf("KeyFunc got (%q, %v)", key, ok)
	}
	if opts.CustomHandleFunc() == nil {
		t.Fatal("CustomHandleFunc returned nil")
	}
	if opts.CustomActiveRespondHandlerFunc() == nil {
		t.Fatal("CustomActiveRespondHandlerFunc returned nil")
	}
	if opts.CustomTerminalEventerFunc() == nil {
		t.Fatal("CustomTerminalEventerFunc returned nil")
	}

	resetOpts := newOptions([]Option{
		WithTerminalTimeout(30*time.Second, func(TerminalTimeout) {}),
		WithTerminalTimeout(0, nil),
	})
	if resetOpts.IdleTimeout != 0 {
		t.Fatalf("IdleTimeout = %v, want 0 after reset", resetOpts.IdleTimeout)
	}
}
