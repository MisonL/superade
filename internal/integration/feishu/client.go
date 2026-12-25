package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"math/rand"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/superade/superade/internal/observability"
)

// 重连与心跳的边界参数。
const (
	minPingInterval   = 10 * time.Second
	defaultPingPer    = 120 * time.Second
	defaultBackoffOn  = 2 * time.Second
	defaultBackoffMax = 120 * time.Second
	dialTimeout       = 30 * time.Second
	maxFragments      = 64      // sum 头字段的协议合理上限（飞书正常分片远小于此）
	maxReassembled    = 4 << 20 // 重组事件总字节上限（与单帧读上限同量级）
	fragTTL           = 60 * time.Second
	fragMaxEntries    = 128
	// readGrace 叠在 2 倍心跳周期之上：超过即认定静默断线（官方实现同量级口径）。
	readGrace = 60 * time.Second
)

// IngestResult 是一次事件投递的回调结果（由 service 层入站管道产出）。
type IngestResult struct {
	// Verdict ∈ accept|duplicate|dropped|pending_claim|reject|error（与入站指标同枚举）。
	// error 表示系统故障：客户端回 500 ACK 请求飞书重投（去重与建单同事务，重投安全）。
	Verdict string
	IssueID string
}

// Deps 是一个集成长连接的装配参数。Ingest 必填；其余空值取安全默认。
type Deps struct {
	IntegrationID string
	AppID         string
	AppSecret     string
	BaseURL       string
	Ingest        func(ctx context.Context, ev Event) (IngestResult, error)
	Log           *log.Logger
	Metrics       *observability.Metrics

	// 测试缝（生产留空取默认）。
	Dialer       *websocket.Dialer
	HTTP         *http.Client
	BackoffBase  time.Duration
	BackoffMax   time.Duration
	PingInterval time.Duration
	// ReadDeadline 覆盖「2x 心跳 + 宽限」的静默断线判定（契约测试专用）。
	ReadDeadline time.Duration
	// HandshakePing 在连接建立后回调（契约测试用）。
	HandshakePing func()
}

// Client 是一条飞书出站长连接：bootstrap -> dial -> 收帧 -> ACK -> 交 Ingest，
// 断线按指数退避重连，直到 ctx 取消。Run 自身不并发，多集成由 Supervisor 分goroutine 承载。
type Client struct {
	deps Deps
	api  API

	logf func(format string, v ...any)

	writeMu sync.Mutex
	seq     uint64

	fragMu    sync.Mutex
	fragments map[string]*fragment

	pingMu  sync.Mutex
	pingDur time.Duration
}

type fragment struct {
	parts [][]byte
	have  []bool
	got   int
	total int
	seen  time.Time
}

func NewClient(d Deps) *Client {
	if d.BackoffBase <= 0 {
		d.BackoffBase = defaultBackoffOn
	}
	if d.BackoffMax <= 0 {
		d.BackoffMax = defaultBackoffMax
	}
	if d.PingInterval <= 0 {
		d.PingInterval = defaultPingPer
	}
	lg := d.Log
	if lg == nil {
		lg = log.Default()
	}
	return &Client{
		deps:      d,
		api:       API{BaseURL: d.BaseURL, HTTP: d.HTTP},
		logf:      func(format string, v ...any) { lg.Printf("feishu-ws["+shortID(d.IntegrationID)+"] "+format, v...) },
		fragments: map[string]*fragment{},
		pingDur:   d.PingInterval,
	}
}

func (c *Client) ping() time.Duration {
	c.pingMu.Lock()
	defer c.pingMu.Unlock()
	return c.pingDur
}

func (c *Client) setPing(d time.Duration) {
	if d < minPingInterval {
		d = minPingInterval
	}
	c.pingMu.Lock()
	c.pingDur = d
	c.pingMu.Unlock()
}

func (c *Client) nextSeq() uint64 {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.seq++
	return c.seq
}

// Run 持续到 ctx 取消。单次连接失败只记指标与日志、按退避重试，不退出。
func (c *Client) Run(ctx context.Context) {
	if c.deps.Ingest == nil {
		c.logf("ingest callback missing, client disabled")
		return
	}
	backoff := c.deps.BackoffBase
	for ctx.Err() == nil {
		reason, live := c.serve(ctx)
		if ctx.Err() != nil {
			return
		}
		c.deps.Metrics.ObserveIntegrationWSReconnect("feishu", reason)
		if live {
			// 这条连接曾经可用：退避序列重置。
			backoff = c.deps.BackoffBase
		}
		delay := backoff + time.Duration(rand.Intn(1000))*time.Millisecond
		c.logf("connection ended (%s), reconnect in %s", reason, delay.Truncate(time.Second))
		if !sleepCtx(ctx, delay) {
			return
		}
		backoff *= 2
		if backoff > c.deps.BackoffMax {
			backoff = c.deps.BackoffMax
		}
	}
}

// serve 建立并服务一条连接；返回 (有界原因, 是否曾进入可读状态)。
// 原因枚举：endpoint_fail|dial_fail|read_error|heartbeat_timeout|closed。
func (c *Client) serve(ctx context.Context) (string, bool) {
	ep, err := c.api.LongConnEndpoint(ctx, c.deps.AppID, c.deps.AppSecret)
	if err != nil {
		c.logf("endpoint bootstrap failed: %v", err)
		return "endpoint_fail", false
	}
	serviceID := serviceIDFrom(ep.URL)
	dialer := c.deps.Dialer
	if dialer == nil {
		dialer = &websocket.Dialer{HandshakeTimeout: dialTimeout}
	}
	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	conn, resp, err := dialer.DialContext(dialCtx, ep.URL, nil)
	cancel()
	if err != nil {
		if resp != nil {
			_ = resp.Body.Close()
		}
		c.logf("websocket dial failed (service %d)", serviceID)
		return "dial_fail", false
	}
	defer func() { _ = conn.Close() }()
	// 单帧上限：超大帧直接断链重连（正常事件远小于此），防服务端异常把内存打满。
	conn.SetReadLimit(4 << 20)
	// ctx 取消时主动关连接：否则 ReadMessage 会挂到读超时才退出。
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stopWatch:
		}
	}()

	c.deps.Metrics.SetIntegrationWSConnected("feishu", c.deps.IntegrationID, true)
	defer c.deps.Metrics.SetIntegrationWSConnected("feishu", c.deps.IntegrationID, false)
	c.resetFragments()
	c.setPing(intervalFrom(ep.ClientConfig, c.deps.PingInterval))

	connMu := &sync.Mutex{}
	writable := func(frame Frame) error {
		frame.Service = serviceID
		b := frame.Marshal()
		connMu.Lock()
		defer connMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		return conn.WriteMessage(websocket.BinaryMessage, b)
	}
	// 握手首帧 ping（服务端 pong 携带最新 ClientConfig；acp-link/官方 SDK 同序）。
	if err := writable(controlFrame(c.nextSeq(), serviceID, msgTypePing)); err != nil {
		c.logf("initial ping failed: %v", err)
		return "dial_fail", false
	}
	if c.deps.HandshakePing != nil {
		c.deps.HandshakePing()
	}

	pingDone := make(chan struct{})
	defer close(pingDone)
	go func() {
		t := time.NewTicker(c.ping())
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-pingDone:
				return
			case <-t.C:
				if err := writable(controlFrame(c.nextSeq(), serviceID, msgTypePing)); err != nil {
					return
				}
				// 间隔可能被服务端 pong 更新：重建 ticker 一次。
				t.Reset(c.ping())
			}
		}
	}()

	live := true
	deadline := 2*c.ping() + readGrace
	if c.deps.ReadDeadline > 0 {
		deadline = c.deps.ReadDeadline
	}
	for ctx.Err() == nil {
		_ = conn.SetReadDeadline(time.Now().Add(deadline))
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return "closed", live
			}
			var ne netError
			if errors.As(err, &ne) && ne.Timeout() {
				return "heartbeat_timeout", live
			}
			return "read_error", live
		}
		if msgType != websocket.BinaryMessage {
			continue // 协议只用 binary 帧
		}
		frame, ferr := UnmarshalFrame(data)
		if ferr != nil {
			c.logf("frame decode failed: %v", ferr)
			continue
		}
		switch frame.Method {
		case methodControl:
			c.handleControl(frame, writable)
		case methodData:
			c.handleData(ctx, frame, writable)
		}
	}
	return "closed", live
}

func (c *Client) handleControl(frame Frame, write func(Frame) error) {
	switch frame.typeOf() {
	case msgTypePong:
		var cfg ClientConfig
		if len(frame.Payload) > 0 && json.Unmarshal(frame.Payload, &cfg) == nil && cfg.PingInterval > 0 {
			c.setPing(time.Duration(cfg.PingInterval) * time.Second)
		}
	case msgTypePing:
		_ = write(controlFrame(c.nextSeq(), frame.Service, msgTypePong))
	}
}

// handleData 处理业务帧：分片重组 -> 交 Ingest 落库 -> 按结果 ACK（200 消费 / 500 重投）。
func (c *Client) handleData(ctx context.Context, frame Frame, write func(Frame) error) {
	hs := headers(frame.Headers)
	sum, seq := hs.int(hdrSum), hs.int(hdrSeq)
	if sum > 1 {
		full := c.combine(hs.str(hdrMessageID), sum, seq, frame.Payload)
		if full == nil {
			return // 等待其余分片，凑齐后再 ACK+处理（官方 SDK 行为）
		}
		frame.Payload = full
	}
	switch frame.typeOf() {
	case msgTypeEvent:
	case msgTypeCard:
		// 卡片回调属 M3-F（回推/审批按钮）范围：ACK 防重推，内容忽略。
		c.sendAckCode(frame, 200, write)
		return
	default:
		return
	}
	// ACK 在入库尝试之后发出（官方 SDK 同序：响应码反映 handler 结果）。
	// 成功/终态 → 200（不再重投）；系统错误 → 500（飞书重投，service 侧
	// 去重行与建单同事务、失败未提交，重放安全——评审 P0：先 ACK 后入库
	// 会在重启/DB 抖动时永久吞掉事件）。入库是本地事务、典型毫秒级；
	// 超 3s 未 ACK 时飞书会重投，并发双投由事件去重唯一键消解。
	ev, err := ParseEvent(frame.Payload)
	if err != nil {
		c.logf("event parse failed, dropped: %v", err)
		c.sendAckCode(frame, 200, write) // 畸形事件重投也不会更好：确认消费
		return
	}
	// 每事件独立超时：一条慢入库不能永久占住读循环。
	ingestCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	res, ierr := c.deps.Ingest(ingestCtx, ev)
	cancel()
	code := 200
	if ierr != nil || res.Verdict == "error" {
		code = 500 // 请求重投（未提交，重放安全）
	}
	c.sendAckCode(frame, code, write)
	if ierr != nil {
		c.logf("ingest error for event %s: %v", shortID(ev.EventID), ierr)
		return
	}
	if res.Verdict != "accept" && res.Verdict != "duplicate" {
		c.logf("event %s -> %s", shortID(ev.EventID), res.Verdict)
	}
}

func (c *Client) sendAckCode(frame Frame, code int, write func(Frame) error) {
	ack := frame
	ack.Payload = ackPayloadFor(code)
	ack.Headers = append(append([]Header(nil), frame.Headers...), Header{Key: hdrBizRT, Value: "0"})
	if err := write(ack); err != nil {
		c.logf("ack write failed: %v", err)
	}
}

// combine 攒分片；凑齐返回完整 payload，否则 nil。sum 来自对端头字段，必须
// 先夹到协议合理上限再分配（评审 P1：不设界时一帧 sum=1e8 就是 2.4GB 预分配，
// 内存打爆是 runtime throw、recover 挡不住）；重组总字节同样有界。
func (c *Client) combine(msgID string, sum, seq int, part []byte) []byte {
	if msgID == "" || sum <= 0 || sum > maxFragments || seq < 0 || seq >= sum {
		return nil
	}
	c.fragMu.Lock()
	defer c.fragMu.Unlock()
	now := time.Now()
	c.sweepFragments(now)
	f := c.fragments[msgID]
	if f == nil || len(f.parts) != sum {
		f = &fragment{parts: make([][]byte, sum), have: make([]bool, sum), seen: now}
		if len(c.fragments) >= fragMaxEntries {
			// 容量顶格：丢最旧一条（宁可少一帧，不可涨内存）。
			var oldest string
			var when time.Time
			for k, v := range c.fragments {
				if oldest == "" || v.seen.Before(when) {
					oldest, when = k, v.seen
				}
			}
			delete(c.fragments, oldest)
		}
		c.fragments[msgID] = f
	}
	f.seen = now
	if !f.have[seq] {
		f.have[seq] = true
		f.parts[seq] = append([]byte(nil), part...) // 零长度分片也要记为已到
		f.got++
		f.total += len(part)
	}
	if f.total > maxReassembled {
		delete(c.fragments, msgID) // 重组超预算：整组作废（远端不可信，宁缺毋滥）
		return nil
	}
	if f.got < sum {
		return nil
	}
	var out []byte
	for _, p := range f.parts {
		out = append(out, p...)
	}
	delete(c.fragments, msgID)
	return out
}

func (c *Client) sweepFragments(now time.Time) {
	for k, f := range c.fragments {
		if now.Sub(f.seen) > fragTTL {
			delete(c.fragments, k)
		}
	}
}

func (c *Client) resetFragments() {
	c.fragMu.Lock()
	c.fragments = map[string]*fragment{}
	c.fragMu.Unlock()
}

// ---- 小工具 ----

type headers []Header

func (h headers) str(k string) string {
	for _, e := range h {
		if e.Key == k {
			return e.Value
		}
	}
	return ""
}

func (h headers) int(k string) int {
	v, _ := strconv.Atoi(h.str(k))
	return v
}

// netError 只需超时判定这一维（避免直接绑 net 包错误类型）。
type netError interface {
	error
	Timeout() bool
}

func serviceIDFrom(rawURL string) int32 {
	u, err := url.Parse(rawURL)
	if err != nil {
		return 0
	}
	v, _ := strconv.Atoi(u.Query().Get("service_id"))
	return int32(v)
}

func intervalFrom(cfg ClientConfig, def time.Duration) time.Duration {
	if cfg.PingInterval > 0 {
		d := time.Duration(cfg.PingInterval) * time.Second
		if d < minPingInterval {
			d = minPingInterval
		}
		return d
	}
	return def
}

// sleepCtx 等待 d，期间 ctx 取消返回 false。
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// shortID 把外部 id 收成日志安全短指纹：rune 边界截断、只留可打印字符
// （防换行伪造日志行与非法 UTF-8 进日志流）。
func shortID(s string) string {
	var b []rune
	for _, r := range s {
		if len(b) >= 12 {
			break
		}
		if r < 0x21 || r > 0x7e {
			b = append(b, '.')
			continue
		}
		b = append(b, r)
	}
	return string(b)
}

// snapshotFrags 仅测试可见：当前分片缓存的浅拷贝。
func (c *Client) snapshotFrags() map[string]*fragment {
	c.fragMu.Lock()
	defer c.fragMu.Unlock()
	out := make(map[string]*fragment, len(c.fragments))
	for k, v := range c.fragments {
		out[k] = v
	}
	return out
}
