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
		// 服务端下行 ping：客户端必须回 pong 控制帧。
		writeFrame(t, ws, controlFrame(7, 42, msgTypePing))
		if resp, err := readFrame(ws); err == nil {
			w.ack <- resp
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
	// 事件 ACK 之后入库（评审 P0：先 ACK 会让重启/DB 抖动永久吞事件）。
	select {
	case pong := <-w.ack:
		if pong.Method != methodControl || pong.typeOf() != msgTypePong {
			t.Fatalf("expected pong response to server ping, got %+v", pong)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no pong response to server ping")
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
	var buf syncBuf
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
	done := make(chan struct{})
	go func() { c.Run(ctx); close(done) }()
	time.Sleep(400 * time.Millisecond)
	cancel()
	<-done // join：读日志前 Run 协程必须退出（-race）
	select {
	case ev := <-w.evs:
		t.Fatalf("nothing should ingest on bootstrap failure: %+v", ev)
	default:
	}
	if strings.Count(buf.String(), "endpoint bootstrap failed") == 0 {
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

// TestClientIngestErrorAcks500 钉 P0 修复的契约面：入库系统故障必须回
// code=500 的 ACK（请求飞书重投），而不是 200 把事件确认掉。
func TestClientIngestErrorAcks500(t *testing.T) {
	f := newFakeFeishu(t, 0)
	ackCh := make(chan Frame, 2)
	f.setConnHook(func(ws *websocket.Conn) {
		awaitHandshake(t, ws)
		writeFrame(t, ws, dataEventFrame(eventJSON("ERR"), 501))
		if got, err := readFrame(ws); err == nil {
			ackCh <- got
		}
		time.Sleep(1200 * time.Millisecond)
	})
	c := NewClient(Deps{
		IntegrationID: "itg_err", AppID: "cli_testapp", AppSecret: "s-test-pass",
		BaseURL: f.apiSrv.URL, HTTP: f.apiSrv.Client(),
		Metrics: observability.NewMetrics(), Log: log.New(io.Discard, "", 0),
		BackoffBase: 30 * time.Millisecond, BackoffMax: 200 * time.Millisecond,
		Ingest: func(ctx context.Context, ev Event) (IngestResult, error) {
			return IngestResult{Verdict: "error"}, context.DeadlineExceeded
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	select {
	case ack := <-ackCh:
		var resp struct {
			Code int `json:"code"`
		}
		if err := json.Unmarshal(ack.Payload, &resp); err != nil {
			t.Fatalf("ack payload = %s", ack.Payload)
		}
		if resp.Code != 500 {
			t.Fatalf("ingest failure must ack 500 (redelivery), got %d: %s", resp.Code, ack.Payload)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no ack after ingest error")
	}
}

// TestClientHeartbeatTimeout 钉静默断线检测：服务端保持 TCP 但不发帧，
// 读超时后按 heartbeat_timeout 重连（CHANGELOG 承诺的能力）。
func TestClientHeartbeatTimeout(t *testing.T) {
	f := newFakeFeishu(t, 0)
	held := make(chan struct{})
	f.setConnHook(func(ws *websocket.Conn) {
		awaitHandshake(t, ws)
		once := sync.Once{}
		once.Do(func() { close(held) })
		// 挂住不发任何帧，直到客户端超时断开。
		ws.SetReadLimit(1 << 20)
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	})
	m := observability.NewMetrics()
	c := NewClient(Deps{
		IntegrationID: "itg_hb", AppID: "cli_testapp", AppSecret: "s-test-pass",
		BaseURL: f.apiSrv.URL, HTTP: f.apiSrv.Client(),
		Metrics: m, Log: log.New(io.Discard, "", 0),
		BackoffBase: 20 * time.Millisecond, BackoffMax: 100 * time.Millisecond,
		ReadDeadline: 300 * time.Millisecond, // 测试缝：把静默判定压到亚秒级
		Ingest: func(ctx context.Context, ev Event) (IngestResult, error) {
			return IngestResult{Verdict: "accept"}, nil
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	<-held
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if f.conns() >= 2 && counterWithReason(t, m, "heartbeat_timeout") >= 1 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("heartbeat timeout reconnect not observed: conns=%d", f.conns())
}

func counterWithReason(t *testing.T, m *observability.Metrics, reason string) float64 {
	t.Helper()
	mfs, err := m.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "superade_integration_ws_reconnects_total" {
			continue
		}
		for _, metric := range mf.GetMetric() {
			got := false
			for _, l := range metric.GetLabel() {
				if l.GetName() == "reason" && l.GetValue() == reason {
					got = true
				}
			}
			if got {
				return metric.GetCounter().GetValue()
			}
		}
	}
	return 0
}

// TestCombineBounds 直接钉分片缓存的内存防线（评审 P1：sum 由对端头字段控制）。
func TestCombineBounds(t *testing.T) {
	c := NewClient(Deps{IntegrationID: "x", Ingest: func(context.Context, Event) (IngestResult, error) {
		return IngestResult{}, nil
	}})
	// sum 超上限：拒收、不分配。
	if c.combine("m_big", maxFragments+1, 0, []byte("x")) != nil {
		t.Fatal("sum above bound must be rejected")
	}
	if len(c.snapshotFrags()) != 0 {
		t.Fatalf("oversized sum must not allocate fragment state: %d", len(c.snapshotFrags()))
	}
	// 零长度分片也要记为已到（评审 P3-11），否则永不凑齐。
	if c.combine("m_zero", 2, 0, nil) != nil {
		t.Fatal("first empty part should be held")
	}
	if got := c.combine("m_zero", 2, 1, []byte("a")); string(got) != "a" {
		t.Fatalf("reassembled = %q", got)
	}
	// 重组总量超预算：整组作废。
	big := make([]byte, (maxReassembled/2)+1)
	if c.combine("m_huge", 2, 0, big) != nil {
		t.Fatal("part 0 held")
	}
	if c.combine("m_huge", 2, 1, big) != nil {
		t.Fatal("over-budget reassembly must drop the set")
	}
	if _, ok := c.snapshotFrags()["m_huge"]; ok {
		t.Fatal("over-budget fragment set must be removed")
	}
}
