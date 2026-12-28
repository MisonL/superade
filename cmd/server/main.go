package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/superade/superade/internal/audit"
	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/config"
	"github.com/superade/superade/internal/crypto"
	"github.com/superade/superade/internal/handler"
	"github.com/superade/superade/internal/identity"
	"github.com/superade/superade/internal/integration/feishu"
	"github.com/superade/superade/internal/keystore"
	"github.com/superade/superade/internal/observability"
	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/store"
	"github.com/superade/superade/internal/vcs"
	"github.com/superade/superade/internal/version"
)

// newRouter 组装健康探针、/metrics 与业务 API。db 为空时只服务探针（没配数据库
// 也能做容器就绪检查），此时 /api/v1 除 ping 外没有路由，ServeMux 自然回 404。
// /metrics 始终挂载且不走 JWT（M5-E；自托管的访问边界见 docs/observability.md）。
// 返回的 feishu 监督器与出站投递循环（MISON-35/MISON-36）只在 db 装配成功时非 nil，
// 由调用方挂到进程 ctx。
// newRouter 返回 (mux, feishu 监督器, 出站投递循环, domain, err)：domain 非 nil 时
// main 里再挂验收门 PR 留痕的投递循环（MISON-39 返修 P2-4）。
func newRouter(db *pgxpool.Pool, keys *keystore.Store, webhookBaseURL string, modelProviderHosts []string, feishuBaseURL string, m *observability.Metrics) (*http.ServeMux, *feishu.Supervisor, *service.FeishuSender, *service.Service, error) {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", m.Handler())
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if db == nil {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
			return
		}
		if err := store.Health(r.Context(), db); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("database unavailable"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("GET /api/v1/ping", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"service":"superade-server"}`))
	})
	if db != nil {
		if keys == nil {
			return nil, nil, nil, nil, errors.New("server: keystore required when database is configured")
		}
		sup, sender, domain, err := mountAPI(mux, db, keys, webhookBaseURL, modelProviderHosts, feishuBaseURL, m)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		return mux, sup, sender, domain, nil
	}
	return mux, nil, nil, nil, nil
}

// mountAPI 装配 M4-C（身份/授权/human_override）与 MISON-8（issue/run 领域服务）：
// 两边共用同一把链密钥（keystore chain）、同一个 Gate 与同一个 Handler。
// MISON-35：同时产出飞书出站长连接监督器（随 server 进程承载——凭据是
// workspace 级、事件要进多租户入站管道，daemon 侧单机身份不匹配该职责）。
func mountAPI(mux *http.ServeMux, db *pgxpool.Pool, keys *keystore.Store, webhookBaseURL string, modelProviderHosts []string, feishuBaseURL string, m *observability.Metrics) (*feishu.Supervisor, *service.FeishuSender, *service.Service, error) {
	jwtKey, err := keys.Key(keystore.KeyJWT)
	if err != nil {
		return nil, nil, nil, err
	}
	chainKey, err := keys.Key(keystore.KeyChain)
	if err != nil {
		return nil, nil, nil, err
	}
	dataKey, err := keys.Key(keystore.KeyData)
	if err != nil {
		return nil, nil, nil, err
	}
	iss, err := identity.NewTokenIssuer(jwtKey)
	if err != nil {
		return nil, nil, nil, err
	}
	env, err := crypto.NewEnvelope(dataKey, 1)
	if err != nil {
		return nil, nil, nil, err
	}
	appender := &audit.Appender{Key: chainKey, OnAppend: m.ObserveAuditAppend}
	idsvc, err := identity.NewService(identity.Deps{Pool: db, Issuer: iss, Envelope: env, Chain: appender})
	if err != nil {
		return nil, nil, nil, err
	}
	gate := authz.RBAC{}
	override, err := service.NewOverride(db, gate, appender)
	if err != nil {
		return nil, nil, nil, err
	}
	hub := handler.NewDaemonHub(log.Default())
	// MISON-11：证据核验以 VCS 该 SHA 的 CI 结论为唯一可信源、合并门调 VCS 合并 MR；
	// 仓库凭据从 secret 表信封解密（repo.auth_secret_id），未配置时匿名访问。
	// MISON-30：P1b 起按 host_kind 分派（自建 GitLab + Gitee 公开 v5）。
	// MISON-10：Steer 由 daemon hub 提供（能力协商 + 运行中注入投递）。
	domain, err := service.New(db, appender, service.Options{
		VCS:            vcs.NewRouter(vcs.NewGitLab(), vcs.NewGitee()),
		VCSTokens:      &service.SecretRepoTokenSource{Env: env},
		Steer:          hub,
		RunControl:     hub,
		Secrets:        &service.EnvelopeSecrets{Env: env},
		WebhookBaseURL: webhookBaseURL,
		Log:            log.Default(),
		Metrics:        m,
		// MISON-23：BYO 供应商 base_url 白名单（空 = 服务层内置默认清单）。
		ModelProviderHosts: modelProviderHosts,
		// MISON-35：飞书开放平台域名（空 = open.feishu.cn，仅部署级可改）。
		FeishuBaseURL: feishuBaseURL,
	})
	if err != nil {
		return nil, nil, nil, err
	}
	hub.SetService(domain)
	// MISON-22：human_override 是"人已确认"的结论，同事务落进 issue_context，
	// 返工与续跑的 run 才继承得到这条旁路（未接线时 override 保持原行为）。
	override.SetIssueContextSink(domain)
	h, err := handler.New(handler.Deps{
		Identity: idsvc, Issuer: iss, Gate: gate, Override: override,
		Domain: domain, Hub: hub, Log: log.Default(), Metrics: m,
	})
	if err != nil {
		return nil, nil, nil, err
	}
	h.Register(mux)
	// MISON-35：飞书出站长连接监督器——按 active 集成行维持连接，
	// 收到事件进同一条入站三要件管道；随进程 ctx 收尾。
	sup := feishu.NewSupervisor(domain, feishu.SupervisorOptions{
		Log: log.Default(), Metrics: m,
	})
	// MISON-36：出站投递循环——feishu_outbound 到点行的认领、渲染与有界重试；
	// 与监督器同侧随 server 进程承载（凭据与 outbox 都在服务端）。
	sender := service.NewFeishuSender(domain, service.SenderOptions{})
	return sup, sender, domain, nil
}

// 启动即打印版本：自托管排障时第一件事就是确认线上跑的是哪个构建。
func main() {
	// M5-E：先装日志（SUPERADE_LOG_FORMAT=json 可选），再谈其它输出。
	// 未知格式大声告警并退回 text——可观测配置错误不该阻止服务启动，但绝不静默。
	if err := observability.Setup(envOr("SUPERADE_LOG_FORMAT", "text")); err != nil {
		fmt.Fprintf(os.Stderr, "warning: %v (falling back to text log format)\n", err)
		if err := observability.Setup("text"); err != nil {
			log.Fatalf("server: logging: %v", err)
		}
	}
	// 标准库 log（含 http.Server 错误日志与库内 log.Printf）桥接进同一脱敏出口。
	log.SetFlags(0)
	log.SetOutput(observability.LogWriter())

	log.Printf("superade-server %s", version.Get().String())
	cfg, err := config.Load()
	if err != nil {
		// 无数据库时仍可跑健康探针；有库必须有 keystore，见 newRouter。
		log.Printf("config: %v (running health-only server; /api/v1 disabled)", err)
		cfg = config.Config{HTTPAddr: envOr("SUPERADE_HTTP_ADDR", ":8080")}
	}

	var db *pgxpool.Pool
	var keys *keystore.Store
	if cfg.DatabaseURL != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		db, err = store.Open(ctx, cfg.DatabaseURL)
		cancel()
		if err != nil {
			log.Fatalf("server: database: %v", err)
		}
		defer db.Close()
		log.Printf("database connected")
		keys, err = cfg.LoadKeys()
		if err != nil {
			log.Fatalf("server: keystore: %v", err)
		}
	}

	m := observability.NewMetrics()
	router, sup, sender, domain, err := newRouter(db, keys, cfg.WebhookBaseURL, cfg.ModelProviderHosts, cfg.FeishuBaseURL, m)
	if err != nil {
		log.Fatalf("server: routes: %v", err)
	}
	// 中间件链：HTTP 指标 -> request_id -> 业务路由（测试走同一条链，见 main_test）。
	srv := &http.Server{Addr: cfg.HTTPAddr, Handler: observability.Wrap(router, m), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		log.Printf("server listening on %s", cfg.HTTPAddr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server: %v", err)
		}
	}()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if sup != nil {
		go sup.Run(ctx) // MISON-35：长连接随进程启停
	}
	if sender != nil {
		go sender.Run(ctx) // MISON-36：出站投递循环随进程启停
	}
	if domain != nil {
		// MISON-39 返修（P2-4）：验收门降级 PR 留痕的补投循环——合并事务提交后的
		// 即时投递失败（进程死、VCS 抖）由它兜底，attempts 触顶落 failed 可查。
		go domain.RunGateDeliveryLoop(ctx, time.Minute)
		// MISON-43：PR 状态回流的读回循环——入站事件排的 pr_sync_job 由它消费
		// （30s 一泵：CI/合并/冲突事实从托管侧读回，落 PR 行并回流 issue）。
		go domain.RunPRSyncLoop(ctx, 30*time.Second)
	}
	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	if sup != nil {
		_ = sup.WaitIdle(shutdownCtx) // 收干净自己起的连接再退出
	}
	log.Println("server stopped")
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
