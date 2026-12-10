package gb28181

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
)

type stubClientTx struct {
	sip.ClientTransaction
	responses chan *sip.Response
	done      chan struct{}
}

func newStubClientTx(responses ...*sip.Response) *stubClientTx {
	ch := make(chan *sip.Response, len(responses)+1)
	for _, res := range responses {
		if res != nil {
			ch <- res
		}
	}
	return &stubClientTx{
		responses: ch,
		done:      make(chan struct{}),
	}
}

func (s *stubClientTx) Responses() <-chan *sip.Response {
	return s.responses
}

func (s *stubClientTx) Done() <-chan struct{} {
	return s.done
}

func (s *stubClientTx) Terminate() {}

type stubSIPClient struct {
	doFn func(ctx context.Context, req *sip.Request) (*sip.Response, error)
	txFn func(ctx context.Context, req *sip.Request) (sip.ClientTransaction, error)
}

func (s *stubSIPClient) Do(ctx context.Context, req *sip.Request, _ ...sipgo.ClientRequestOption) (*sip.Response, error) {
	return s.doFn(ctx, req)
}

func (s *stubSIPClient) TransactionRequest(ctx context.Context, req *sip.Request, _ ...sipgo.ClientRequestOption) (sip.ClientTransaction, error) {
	return s.txFn(ctx, req)
}

func (s *stubSIPClient) Close() error {
	return nil
}

func newTestSIPClient(stub *stubSIPClient) *Client {
	c := New("1001",
		WithPlatformInfo(PlatformInfo{
			Domain:   "3402000000",
			ID:       "34020000002000000001",
			Password: "secret",
			IP:       "127.0.0.1",
			Port:     5060,
		}),
		WithDeviceInfo(DeviceInfo{
			ID:   "34020000001320000001",
			IP:   "127.0.0.1",
			Port: 15060,
		}),
	)
	c.initSIPHeaders()
	c.client = stub
	return c
}

func (c *Client) initSIPHeaders() {
	platform := c.Options.PlatformInfo
	device := c.Options.DeviceInfo
	c.recipient = sip.Uri{
		User: platform.ID,
		Host: platform.IP,
		Port: platform.Port,
	}
	c.from = &sip.FromHeader{
		Address: sip.Uri{
			User: device.ID,
			Host: platform.Domain,
		},
		Params: sip.HeaderParams{{K: "tag", V: "testtag"}},
	}
	c.to = &sip.ToHeader{
		Address: sip.Uri{
			User: device.ID,
			Host: platform.Domain,
		},
	}
	c.callID = sip.CallIDHeader("test-call-id@127.0.0.1")
	c.contact = &sip.ContactHeader{
		Address: sip.Uri{
			User: device.ID,
			Host: device.IP,
			Port: device.Port,
		},
	}
}

func TestClient_handleKeepalive(t *testing.T) {
	netErr := errors.New("udp send failed")

	tests := []struct {
		name    string
		res     *sip.Response
		err     error
		wantErr string
	}{
		{
			name: "200 OK 成功",
			res:  sip.NewResponse(sip.StatusOK, "OK"),
		},
		{
			name:    "401 未鉴权返回错误触发重注册",
			res:     sip.NewResponse(sip.StatusUnauthorized, "Unauthorized"),
			wantErr: "401",
		},
		{
			name:    "403 拒绝返回错误",
			res:     sip.NewResponse(sip.StatusForbidden, "Forbidden"),
			wantErr: "403",
		},
		{
			name:    "空响应返回错误",
			res:     nil,
			wantErr: "nil",
		},
		{
			name:    "网络错误透传",
			err:     netErr,
			wantErr: "udp send failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestSIPClient(&stubSIPClient{
				doFn: func(_ context.Context, _ *sip.Request) (*sip.Response, error) {
					return tt.res, tt.err
				},
			})
			err := c.handleKeepalive(context.Background())
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("handleKeepalive() unexpected error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("handleKeepalive() error = %v, want substring %q", err, tt.wantErr)
			}
		})
	}
}

func newUnauthorizedResp(withChallenge bool) *sip.Response {
	res := sip.NewResponse(sip.StatusUnauthorized, "Unauthorized")
	if withChallenge {
		res.AppendHeader(sip.NewHeader("WWW-Authenticate", `Digest realm="3402000000", nonce="abc123", algorithm=MD5`))
	}
	return res
}

func TestClient_handleRegister(t *testing.T) {
	tests := []struct {
		name        string
		hasRegister bool
		responses   []*sip.Response
		wantOK      bool
		wantErr     string
		wantReqs    int
		wantExpires string
	}{
		{
			name:        "注册直接 200 OK",
			hasRegister: true,
			responses:   []*sip.Response{sip.NewResponse(sip.StatusOK, "OK")},
			wantOK:      true,
			wantReqs:    1,
			wantExpires: "3600",
		},
		{
			name:        "注册 401 鉴权后 200 OK",
			hasRegister: true,
			responses: []*sip.Response{
				newUnauthorizedResp(true),
				sip.NewResponse(sip.StatusOK, "OK"),
			},
			wantOK:      true,
			wantReqs:    2,
			wantExpires: "3600",
		},
		{
			name:        "注销 401 鉴权后 200 OK",
			hasRegister: false,
			responses: []*sip.Response{
				newUnauthorizedResp(true),
				sip.NewResponse(sip.StatusOK, "OK"),
			},
			wantOK:      true,
			wantReqs:    2,
			wantExpires: "0",
		},
		{
			name:        "注册 401 鉴权后 403 返回错误",
			hasRegister: true,
			responses: []*sip.Response{
				newUnauthorizedResp(true),
				sip.NewResponse(sip.StatusForbidden, "Forbidden"),
			},
			wantOK:      false,
			wantErr:     "403",
			wantReqs:    2,
			wantExpires: "3600",
		},
		{
			name:        "注册直接 403 返回错误",
			hasRegister: true,
			responses:   []*sip.Response{sip.NewResponse(sip.StatusForbidden, "Forbidden")},
			wantOK:      false,
			wantErr:     "403",
			wantReqs:    1,
			wantExpires: "3600",
		},
		{
			name:        "401 缺少 WWW-Authenticate 返回错误",
			hasRegister: false,
			responses:   []*sip.Response{newUnauthorizedResp(false)},
			wantOK:      false,
			wantErr:     "auth not exist",
			wantReqs:    1,
			wantExpires: "0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var reqs []*sip.Request
			c := newTestSIPClient(&stubSIPClient{
				txFn: func(_ context.Context, req *sip.Request) (sip.ClientTransaction, error) {
					idx := len(reqs)
					reqs = append(reqs, req)
					return newStubClientTx(tt.responses[idx]), nil
				},
			})

			ok, err := c.handleRegister(context.Background(), tt.hasRegister)
			if ok != tt.wantOK {
				t.Fatalf("handleRegister() ok = %v, want %v (err=%v)", ok, tt.wantOK, err)
			}
			if tt.wantErr == "" && err != nil {
				t.Fatalf("handleRegister() unexpected error = %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("handleRegister() error = %v, want substring %q", err, tt.wantErr)
			}
			if len(reqs) != tt.wantReqs {
				t.Fatalf("sent %d requests, want %d", len(reqs), tt.wantReqs)
			}
			for i, req := range reqs {
				exp := req.GetHeader("Expires")
				if exp == nil || exp.Value() != tt.wantExpires {
					t.Fatalf("req[%d] Expires = %v, want %q", i, exp, tt.wantExpires)
				}
				if i == 1 && req.GetHeader("Authorization") == nil {
					t.Fatalf("req[1] missing Authorization header")
				}
			}
		})
	}
}

func TestClient_getResponseSkipsProvisional(t *testing.T) {
	c := newTestSIPClient(&stubSIPClient{})

	// 1. 100 Trying 后跟 200 OK 应跳过 1xx 并返回 200 OK
	tx := newStubClientTx(
		sip.NewResponse(sip.StatusTrying, "Trying"),
		sip.NewResponse(sip.StatusRinging, "Ringing"),
		sip.NewResponse(sip.StatusOK, "OK"),
	)
	res, err := c.getResponse(context.Background(), tx)
	if err != nil || res.StatusCode != sip.StatusOK {
		t.Fatalf("getResponse() = (%v, %v), want 200 OK", res, err)
	}

	// 2. 100 Trying 后事务终止返回错误
	txDone := newStubClientTx(sip.NewResponse(sip.StatusTrying, "Trying"))
	close(txDone.done)
	if _, err := c.getResponse(context.Background(), txDone); err == nil {
		t.Fatal("expected error when tx is done after provisional response")
	}

	// 3. 响应通道关闭返回错误
	txClosed := newStubClientTx()
	close(txClosed.responses)
	if _, err := c.getResponse(context.Background(), txClosed); err == nil {
		t.Fatal("expected error when responses channel is closed")
	}

	// 4. context 取消返回 ctx.Err()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.getResponse(ctx, newStubClientTx()); !errors.Is(err, context.Canceled) {
		t.Fatalf("getResponse() err = %v, want context.Canceled", err)
	}
}

func TestClient_RunKeepaliveReconnectAndUnregister(t *testing.T) {
	var (
		mu             sync.Mutex
		registerExps   []string
		keepaliveCalls atomic.Int32
	)
	c := newTestSIPClient(&stubSIPClient{
		txFn: func(_ context.Context, req *sip.Request) (sip.ClientTransaction, error) {
			mu.Lock()
			if exp := req.GetHeader("Expires"); exp != nil {
				registerExps = append(registerExps, exp.Value())
			}
			mu.Unlock()
			return newStubClientTx(
				sip.NewResponse(sip.StatusTrying, "Trying"),
				sip.NewResponse(sip.StatusOK, "OK"),
			), nil
		},
		doFn: func(_ context.Context, _ *sip.Request) (*sip.Response, error) {
			// 前 3 次心跳失败触发重新注册，之后成功
			if keepaliveCalls.Add(1) <= 3 {
				return nil, errors.New("timeout")
			}
			return sip.NewResponse(sip.StatusOK, "OK"), nil
		},
	})
	c.Options.KeepAlive = 10 * time.Millisecond

	go c.Run()

	// 等待初始注册(1) + 3 次心跳失败触发的重注册(2) + 至少 1 次心跳成功
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(registerExps)
		mu.Unlock()
		if n >= 2 && keepaliveCalls.Load() >= 4 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	c.Stop()

	mu.Lock()
	defer mu.Unlock()
	if len(registerExps) < 3 {
		t.Fatalf("registerExps = %v, want at least [3600, 3600, 0]", registerExps)
	}
	if registerExps[0] != "3600" || registerExps[len(registerExps)-1] != "0" {
		t.Fatalf("registerExps = %v, want first=3600 last=0", registerExps)
	}
}

func TestClient_InitUniqueCallIDAndClosesUA(t *testing.T) {
	c1 := New("1001")
	c2 := New("1001")
	if err := c1.Init(); err != nil {
		t.Fatalf("c1.Init() error = %v", err)
	}
	defer c1.Stop()
	if err := c2.Init(); err != nil {
		t.Fatalf("c2.Init() error = %v", err)
	}
	defer c2.Stop()

	if c1.ua == nil || c2.ua == nil {
		t.Fatal("expected Init() to retain sipgo.UserAgent")
	}
	if c1.callID.Value() == c2.callID.Value() {
		t.Fatalf("same-second Init produced duplicate Call-ID %q", c1.callID.Value())
	}
}
