package feishu

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/superade/superade/internal/observability"
)

// IntegrationCreds 是一条已验证集成的连接参数。AppSecret 明文只在内存中过境：
// 不落日志、不进错误文本、不外拷（由 service 从 secret 信封解出）。
type IntegrationCreds struct {
	ID          string
	WorkspaceID string
	AppID       string
	AppSecret   string
	BaseURL     string
}

// fingerprint 用于识别凭据轮换（改了 app_secret 要重开连接）。绝不可逆。
func (c IntegrationCreds) fingerprint() string {
	h := sha256.Sum256([]byte(c.AppID + "\x00" + c.AppSecret + "\x00" + c.BaseURL))
	return hex.EncodeToString(h[:8])
}

// Source 是监督器对 service 层的最小依赖面（接口定义在本包，实现在 service，
// 避免包环）。Ingest 返回的 error 只代表系统故障，判定结果走 IngestResult。
type Source interface {
	ActiveFeishuIntegrations(ctx context.Context) ([]IntegrationCreds, error)
	IngestFeishuEvent(ctx context.Context, integrationID string, ev Event) (IngestResult, error)
}

// SupervisorOptions 是监督器装配参数。
type SupervisorOptions struct {
	// PollInterval 是集成清单轮询周期，默认 60s。
	PollInterval time.Duration
	Log          *log.Logger
	Metrics      *observability.Metrics

	// 测试缝。
	Dialer      *websocket.Dialer
	HTTP        *http.Client
	BackoffBase time.Duration
	BackoffMax  time.Duration
}

// Supervisor 按「已验证（active）的 feishu integration 行」维持每行一条出站长连接：
// 周期轮询清单，增删随配置走；凭据/应用变更（指纹不同）先停后起；连接客户端
// 自身带指数退避重连，Run 只在 ctx 取消时整体收尾。
type Supervisor struct {
	src   Source
	opts  SupervisorOptions
	logf  func(format string, v ...any)
	mu    sync.Mutex
	conns map[string]*runningConn
}

type runningConn struct {
	id          string // 仅用于可观测日志：停的是哪条连接
	cancel      context.CancelFunc
	fingerprint string
	done        chan struct{}
}

func NewSupervisor(src Source, o SupervisorOptions) *Supervisor {
	if o.PollInterval <= 0 {
		o.PollInterval = 60 * time.Second
	}
	lg := o.Log
	if lg == nil {
		lg = log.Default()
	}
	return &Supervisor{
		src:   src,
		opts:  o,
		logf:  func(format string, v ...any) { lg.Printf("feishu-supervisor "+format, v...) },
		conns: map[string]*runningConn{},
	}
}

// Run 阻塞直到 ctx 取消；退出前收掉全部连接协程。
func (sup *Supervisor) Run(ctx context.Context) {
	tick := time.NewTicker(sup.opts.PollInterval)
	defer tick.Stop()
	sup.reconcile(ctx)
	for {
		select {
		case <-ctx.Done():
			sup.stopAll()
			return
		case <-tick.C:
			sup.reconcile(ctx)
		}
	}
}

func (sup *Supervisor) reconcile(ctx context.Context) {
	listCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	rows, err := sup.src.ActiveFeishuIntegrations(listCtx)
	if err != nil {
		sup.logf("list integrations failed: %v", err)
		return
	}
	desired := make(map[string]IntegrationCreds, len(rows))
	for _, r := range rows {
		desired[r.ID] = r
	}

	sup.mu.Lock()
	// 停：已删除的、凭据指纹变了的。
	var toStop []*runningConn
	for id, rc := range sup.conns {
		creds, want := desired[id]
		if !want || rc.fingerprint != creds.fingerprint() {
			toStop = append(toStop, rc)
			delete(sup.conns, id)
		}
	}
	// 起：新增的与凭据变更后的（旧连接已在上一步收干净）。
	sup.mu.Unlock()
	for _, rc := range toStop {
		rc.cancel()
		<-rc.done
		sup.logf("connection stopped for integration %s", shortID(rc.id))
	}

	for id, creds := range desired {
		sup.mu.Lock()
		_, live := sup.conns[id]
		sup.mu.Unlock()
		if live {
			continue
		}
		sup.start(ctx, creds)
	}
}

func (sup *Supervisor) start(ctx context.Context, creds IntegrationCreds) {
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	rc := &runningConn{id: creds.ID, cancel: cancel, fingerprint: creds.fingerprint(), done: done}
	sup.mu.Lock()
	if _, dup := sup.conns[creds.ID]; dup {
		sup.mu.Unlock()
		cancel()
		return
	}
	sup.conns[creds.ID] = rc
	sup.mu.Unlock()

	deps := Deps{
		IntegrationID: creds.ID,
		AppID:         creds.AppID,
		AppSecret:     creds.AppSecret,
		BaseURL:       creds.BaseURL,
		Log:           sup.opts.Log,
		Metrics:       sup.opts.Metrics,
		Dialer:        sup.opts.Dialer,
		HTTP:          sup.opts.HTTP,
		BackoffBase:   sup.opts.BackoffBase,
		BackoffMax:    sup.opts.BackoffMax,
		Ingest: func(ctx context.Context, ev Event) (IngestResult, error) {
			return sup.src.IngestFeishuEvent(ctx, creds.ID, ev)
		},
	}
	client := NewClient(deps)
	go func() {
		defer close(done)
		defer func() {
			// 本协程退出即摘牌；若集成仍 active，下一轮轮询会重新起连。
			sup.mu.Lock()
			if sup.conns[creds.ID] == rc {
				delete(sup.conns, creds.ID)
			}
			sup.mu.Unlock()
			sup.opts.Metrics.SetIntegrationWSConnected("feishu", creds.ID, false)
		}()
		defer func() {
			if r := recover(); r != nil {
				sup.logf("client panic recovered: %v", r)
			}
		}()
		client.Run(runCtx)
	}()
	sup.logf("connection started for integration %s (workspace %s)", shortID(creds.ID), shortID(creds.WorkspaceID))
}

func (sup *Supervisor) stopAll() {
	sup.mu.Lock()
	list := make([]*runningConn, 0, len(sup.conns))
	for id, rc := range sup.conns {
		list = append(list, rc)
		delete(sup.conns, id)
	}
	sup.mu.Unlock()
	for _, rc := range list {
		rc.cancel()
		<-rc.done
	}
}

func (sup *Supervisor) connsLen() int {
	sup.mu.Lock()
	defer sup.mu.Unlock()
	return len(sup.conns)
}

// WaitIdle 等待当前全部连接协程收尾（测试与优雅停机用；非阻塞轮询语义）。
func (sup *Supervisor) WaitIdle(ctx context.Context) error {
	for {
		sup.mu.Lock()
		n := len(sup.conns)
		var rc *runningConn
		for _, v := range sup.conns {
			rc = v
			break
		}
		sup.mu.Unlock()
		if n == 0 {
			return nil
		}
		select {
		case <-rc.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
