package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/superade/superade/internal/observability"
)

// fakeFeishu 按已核对的公开帧协议扮演开放平台：endpoint bootstrap + WS 事件投递。
// 契约测试即钉在这里：连接/ACK/分片/卡片/断线重连/凭据失败各路径。
type fakeFeishu struct {
	t          *testing.T
	apiSrv     *httptest.Server
	wsSrv      *httptest.Server
	upgrader   websocket.Upgrader
	mu         sync.Mutex
	connHits   int
	endpointOk bool
	onConn     func(ws *websocket.Conn)
}

type wsEvent struct {
	evs chan Event
	ack chan Frame
}

func newFakeFeishu(t *testing.T, endpointCode int) *fakeFeishu {
	f := &fakeFeishu{t: t, endpointOk: endpointCode == 0}
	f.upgrader = websocket.Upgrader{}
	f.wsSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := f.upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		f.mu.Lock()
		f.connHits++
		hook := f.onConn
		f.mu.Unlock()
		if hook != nil {
			hook(c)
		}
		_ = c.Close()
	}))
	t.Cleanup(f.wsSrv.Close)
	wsURL := "ws" + strings.TrimPrefix(f.wsSrv.URL, "http") + "/ws?service_id=42&access_key=fake"
	f.apiSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/callback/ws/endpoint":
			f.mu.Lock()
			defer f.mu.Unlock()
			if !f.endpointOk {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 514, "msg": "auth failed"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "", "data": map[string]any{
				"URL": wsURL, "ClientConfig": map[string]any{"PingInterval": 10},
			}})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.apiSrv.Close)
	return f
}

func (f *fakeFeishu) setConnHook(fn func(ws *websocket.Conn)) {
	f.mu.Lock()
	f.onConn = fn
	f.mu.Unlock()
}

func (f *fakeFeishu) conns() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connHits
}

// writeFrame 服务端下行帧。
func writeFrame(t *testing.T, ws *websocket.Conn, fr Frame) {
	t.Helper()
	if err := ws.WriteMessage(websocket.BinaryMessage, fr.Marshal()); err != nil {
		t.Errorf("server write: %v", err)
	}
}

func readFrame(ws *websocket.Conn) (Frame, error) {
	_, data, err := ws.ReadMessage()
	if err != nil {
		return Frame{}, err
	}
	return UnmarshalFrame(data)
}

// awaitControl 等首帧（客户端握手 ping），并回 pong 带新 ClientConfig。
func awaitHandshake(t *testing.T, ws *websocket.Conn) {
	t.Helper()
	fr, err := readFrame(ws)
	if err != nil {
		return
	}
	if fr.Method != methodControl || fr.typeOf() != msgTypePing {
		t.Errorf("handshake frame = %+v, want control ping", fr)
		return
	}
	pong := controlFrame(fr.SeqID, fr.Service, msgTypePong)
	pong.Payload = []byte(`{"PingInterval":30}`)
	writeFrame(t, ws, pong)
}

func eventJSON(id string) []byte {
	return imMessageEvent("ou_alice", "on_alice", "u_alice", "user", "group", "text",
		fmt.Sprintf(`{"text":"帮我修下收银机 %s"}`, id), []mention{{Key: "@_user_1", ID: openID{OpenID: "ou_bot"}, Name: "助手"}})
}

func dataEventFrame(payload []byte, seq uint64) Frame {
	f := Frame{SeqID: seq, Service: 42, Method: methodData,
		Headers: []Header{{Key: "type", Value: "event"}, {Key: "trace_id", Value: "tr1"}}}
	f.addHeader(hdrMessageID, fmt.Sprintf("m%d", seq))
	f.Payload = payload
	return f
}

func testClient(t *testing.T, f *fakeFeishu, w *wsEvent, m *observability.Metrics, logBuf *bytes.Buffer) *Client {
	t.Helper()
	return NewClient(Deps{
		IntegrationID: "itg_test_1",
		AppID:         "cli_testapp",
		AppSecret:     "app-secret-test-pass",
		BaseURL:       f.apiSrv.URL,
		Metrics:       m,
		Log:           log.New(io.Discard, "", 0),
		BackoffBase:   30 * time.Millisecond,
		BackoffMax:    200 * time.Millisecond,
		PingInterval:  10 * time.Second,
		HTTP:          f.apiSrv.Client(),
		Ingest: func(ctx context.Context, ev Event) (IngestResult, error) {
			w.evs <- ev
			return IngestResult{Verdict: "accept"}, nil
		},
	})
}

func TestClientConnectEventAck(t *testing.T) {
	f := newFakeFeishu(t, 0)
	w := &wsEvent{evs: make(chan Event, 4), ack: make(chan Frame, 4)}
	f.setConnHook(func(ws *websocket.Conn) {
		awaitHandshake(t, ws)
		fr := dataEventFrame(eventJSON("A"), 101)
		writeFrame(t, ws, fr)
		got, err := readFrame(ws)
		if err == nil {
			w.ack <- got
		}
		// 保持连接直到测试结束（由 client ctx 取消收尾）。
		time.Sleep(2 * time.Second)
	})
	m := observability.NewMetrics()
	c := testClient(t, f, w, m, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	select {
	case ev := <-w.evs:
		if ev.EventType != "im.message.receive_v1" || ev.EventID != "se_evt_001" ||
			ev.Sender.UnionID != "on_alice" || !strings.Contains(ev.Message.Text, "收银机 A") {
			t.Fatalf("ingested event = %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no event delivered")
	}
	select {
	case ack := <-w.ack:
		var resp struct {
			Code int `json:"code"`
		}
		if ack.Method != methodData || ack.SeqID != 101 || ack.Service != 42 {
			t.Fatalf("ack frame identity mismatch: %+v", ack)
		}
		if err := json.Unmarshal(ack.Payload, &resp); err != nil || resp.Code != 200 {
			t.Fatalf("ack payload = %s", ack.Payload)
		}
		if headers(ack.Headers).str(hdrBizRT) != "0" || headers(ack.Headers).str("type") != "event" {
			t.Fatalf("ack headers = %v", ack.Headers)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no ack sent")
	}
	// 连接态指标：在线期间为 1。
	if v := gaugeValue(t, m, "superade_integration_ws_connected"); v != 1 {
		t.Fatalf("connected gauge = %v, want 1", v)
	}
}

func TestClientFragmentedEvent(t *testing.T) {
	f := newFakeFeishu(t, 0)
	w := &wsEvent{evs: make(chan Event, 4), ack: make(chan Frame, 4)}
	full := eventJSON("FRAG")
	f.setConnHook(func(ws *websocket.Conn) {
		awaitHandshake(t, ws)
		base := Frame{SeqID: 200, Service: 42, Method: methodData,
			Headers: []Header{{Key: "type", Value: "event"}}}
		base.addHeader(hdrMessageID, "frag_msg")
		n := 3
		piece := len(full) / n
		for i := 0; i < n; i++ {
			part := full[i*piece:]
			if i < n-1 {
				part = full[i*piece : (i+1)*piece]
			}
			fr := base
			fr.SeqID = uint64(200 + i)
			fr.addHeader(hdrSum, fmt.Sprint(n))
			fr.addHeader(hdrSeq, fmt.Sprint(i))
			fr.Payload = part
			writeFrame(t, ws, fr)
		}
		got, err := readFrame(ws)
		if err == nil {
			w.ack <- got
		}
		time.Sleep(1500 * time.Millisecond)
	})
	c := testClient(t, f, w, observability.NewMetrics(), nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	select {
	case ev := <-w.evs:
		if !strings.Contains(ev.Message.Text, "FRAG") {
			t.Fatalf("reassembled event = %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("fragmented event not delivered")
	}
	select {
	case ack := <-w.ack:
		if ack.SeqID == 0 {
			t.Fatal("ack missing seq echo")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no ack for fragmented event")
	}
}

func TestClientCardFrameAckedNotIngested(t *testing.T) {
	f := newFakeFeishu(t, 0)
	w := &wsEvent{evs: make(chan Event, 1), ack: make(chan Frame, 1)}
	f.setConnHook(func(ws *websocket.Conn) {
		awaitHandshake(t, ws)
		fr := dataEventFrame([]byte(`{"action":"x"}`), 300)
		fr.Headers[0] = Header{Key: "type", Value: "card"}
		writeFrame(t, ws, fr)
		if got, err := readFrame(ws); err == nil {
			w.ack <- got
		}
		time.Sleep(1500 * time.Millisecond)
	})
	c := testClient(t, f, w, observability.NewMetrics(), nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	select {
	case ack := <-w.ack:
		if ack.SeqID != 300 {
			t.Fatalf("card ack = %+v", ack)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("card frame must still be acked (M3-F 前只回不处理)")
	}
	select {
	case ev := <-w.evs:
		t.Fatalf("card must not reach ingest: %+v", ev)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestClientReconnectAfterServerClose(t *testing.T) {
	f := newFakeFeishu(t, 0)
	w := &wsEvent{evs: make(chan Event, 8), ack: make(chan Frame, 8)}
	f.setConnHook(func(ws *websocket.Conn) {
		awaitHandshake(t, ws)
		f.mu.Lock()
		hits := f.connHits
		f.mu.Unlock()
		writeFrame(t, ws, dataEventFrame(eventJSON(fmt.Sprintf("R%d", hits)), uint64(400+hits)))
		time.Sleep(100 * time.Millisecond) // 让 ACK 先落地
		_ = ws.Close()                     // 模拟服务端断链
	})
	m := observability.NewMetrics()
	c := testClient(t, f, w, m, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	seen := map[string]bool{}
	deadline := time.After(5 * time.Second)
	for len(seen) < 2 {
		select {
		case ev := <-w.evs:
			if strings.HasSuffix(ev.Message.Text, "R1") {
				seen["R1"] = true
			}
			if strings.HasSuffix(ev.Message.Text, "R2") {
				seen["R2"] = true
			}
		case <-deadline:
			t.Fatalf("expected events from 2 connections, got %v (conns=%d)", seen, f.conns())
		}
	}
	if f.conns() < 2 {
		t.Fatalf("reconnect did not redial: conns=%d", f.conns())
	}
	if v := counterValue(t, m, "superade_integration_ws_reconnects_total"); v < 1 {
		t.Fatalf("reconnect metric = %v, want >=1", v)
	}
}

func TestClientEndpointFailureNoSecretLeak(t *testing.T) {
	f := newFakeFeishu(t, 514)
	w := &wsEvent{evs: make(chan Event, 1), ack: make(chan Frame, 1)}
	var buf bytes.Buffer
	c := NewClient(Deps{
		IntegrationID: "itg_x", AppID: "cli_testapp", AppSecret: "super-secret-test-pass",
		BaseURL: f.apiSrv.URL, HTTP: f.apiSrv.Client(),
		Metrics: observability.NewMetrics(), Log: log.New(&buf, "", 0),
		BackoffBase: 20 * time.Millisecond, BackoffMax: 100 * time.Millisecond,
		Ingest: func(ctx context.Context, ev Event) (IngestResult, error) {
			w.evs <- ev
			return IngestResult{}, nil
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	go c.Run(ctx)
	time.Sleep(400 * time.Millisecond)
	cancel()
	select {
	case ev := <-w.evs:
		t.Fatalf("nothing should ingest on bootstrap failure: %+v", ev)
	default:
	}
	if !f.endpointOk && !strings.Contains(buf.String(), "endpoint bootstrap failed") {
		t.Fatalf("log should record failure: %q", buf.String())
	}
	if strings.Contains(buf.String(), "super-secret-test-pass") {
		t.Fatal("app secret leaked into logs")
	}
}

func gaugeValue(t *testing.T, m *observability.Metrics, name string) float64 {
	t.Helper()
	mfs, err := m.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, g := range mf.GetMetric() {
			return g.GetGauge().GetValue()
		}
	}
	t.Fatalf("gauge %s not present", name)
	return 0
}

func counterValue(t *testing.T, m *observability.Metrics, name string) float64 {
	t.Helper()
	mfs, err := m.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, c := range mf.GetMetric() {
			return c.GetCounter().GetValue()
		}
	}
	t.Fatalf("counter %s not present", name)
	return 0
}
