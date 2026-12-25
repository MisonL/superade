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
// 断言按出现次数收敛（评审 P2-7：只查「串出现过」会被上一阶段的日志提前满足，
// 删除路径即使完全没停连接也能通过），每一步都钉住该步新增的那次跃迁。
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

	starts := func() int { return strings.Count(buf.String(), "connection started for integration itg_a") }
	stops := func() int { return strings.Count(buf.String(), "connection stopped for integration itg_a") }
	waitFor := func(name string, got func() int, want int, d time.Duration) {
		t.Helper()
		deadline := time.Now().Add(d)
		for time.Now().Before(deadline) {
			if v := got(); v >= want {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("%s: got %d, want >= %d (log: %s)", name, got(), want, buf.String())
	}

	src.set(deadCreds("itg_a", "s1"))
	waitFor("starts", starts, 1, 2*time.Second)
	if stops() != 0 {
		t.Fatalf("no stop expected before any change: %s", buf.String())
	}

	src.set(deadCreds("itg_a", "s2")) // 凭据轮换：先停旧再起新
	waitFor("stops after rotation", stops, 1, 2*time.Second)
	waitFor("starts after rotation", starts, 2, 3*time.Second)
	if n := stops(); n != 1 {
		t.Fatalf("rotation must stop exactly once, stops=%d: %s", n, buf.String())
	}

	src.set() // 配置删除：必须停，且不再有第三条起连
	waitFor("stops after removal", stops, 2, 2*time.Second)
	time.Sleep(150 * time.Millisecond) // 让可能的错误重起窗口暴露
	if n := starts(); n != 2 {
		t.Fatalf("removed integration must not restart, starts=%d: %s", n, buf.String())
	}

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
