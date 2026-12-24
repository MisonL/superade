package feishu

import (
	"bytes"
	"context"
	"log"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuf 并发安全的日志缓冲（logger 写、断言读）。
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type fakeSource struct {
	mu      sync.Mutex
	list    []IntegrationCreds
	ingests int
}

func (f *fakeSource) ActiveFeishuIntegrations(context.Context) ([]IntegrationCreds, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]IntegrationCreds(nil), f.list...), nil
}

func (f *fakeSource) IngestFeishuEvent(context.Context, string, Event) (IngestResult, error) {
	f.mu.Lock()
	f.ingests++
	f.mu.Unlock()
	return IngestResult{Verdict: "accept"}, nil
}

func (f *fakeSource) set(list ...IntegrationCreds) {
	f.mu.Lock()
	f.list = list
	f.mu.Unlock()
}

func deadCreds(id, secret string) IntegrationCreds {
	return IntegrationCreds{ID: id, WorkspaceID: "ws1", AppID: "cli_" + id, AppSecret: secret,
		BaseURL: "http://127.0.0.1:1"} // endpoint 永远失败：只验监督器生命周期，不验传输
}

// TestSupervisorLifecycle 钉监督器对「active 行 -> 每行一条连接」的调和语义：
// 新增起、删除停、凭据指纹变先停后起、Run 退出收干净。
func TestSupervisorLifecycle(t *testing.T) {
	src := &fakeSource{}
	var buf syncBuf
	sup := NewSupervisor(src, SupervisorOptions{
		PollInterval: 20 * time.Millisecond,
		Log:          log.New(&buf, "", 0),
		BackoffBase:  time.Hour,
		BackoffMax:   time.Hour,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { sup.Run(ctx); close(done) }()

	waitLog := func(sub string, d time.Duration) {
		t.Helper()
		deadline := time.Now().Add(d)
		var snapshot string
		for time.Now().Before(deadline) {
			snapshot = buf.String()
			if strings.Contains(snapshot, sub) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("log never contained %q: %s", sub, snapshot)
	}

	src.set(deadCreds("itg_a", "s1"))
	waitLog("connection started for integration itg_a", 2*time.Second)

	src.set(deadCreds("itg_a", "s2")) // 凭据轮换
	waitLog("connection stopped", 2*time.Second)
	waitLog("started for integration itg_a", 3*time.Second)

	src.set() // 配置删除
	waitLog("connection stopped", 2*time.Second)

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not exit on cancel")
	}
	if sup.connsLen() != 0 {
		t.Fatalf("running map not drained: %d", sup.connsLen())
	}
}
