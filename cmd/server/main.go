package main

import (
	"context"
	"errors"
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
	"github.com/superade/superade/internal/keystore"
	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/store"
	"github.com/superade/superade/internal/vcs"
	"github.com/superade/superade/internal/version"
)

// newRouter 组装健康探针与业务 API。db 为空时只服务探针（没配数据库也能做
// 容器就绪检查），此时 /api/v1 除 ping 外没有路由，ServeMux 自然回 404。
func newRouter(db *pgxpool.Pool, keys *keystore.Store, webhookBaseURL string) (*http.ServeMux, error) {
	mux := http.NewServeMux()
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
			return nil, errors.New("server: keystore required when database is configured")
		}
		if err := mountAPI(mux, db, keys, webhookBaseURL); err != nil {
			return nil, err
		}
	}
	return mux, nil
}

// mountAPI 装配 M4-C（身份/授权/human_override）与 MISON-8（issue/run 领域服务）：
// 两边共用同一把链密钥（keystore chain）、同一个 Gate 与同一个 Handler。
func mountAPI(mux *http.ServeMux, db *pgxpool.Pool, keys *keystore.Store, webhookBaseURL string) error {
	jwtKey, err := keys.Key(keystore.KeyJWT)
	if err != nil {
		return err
	}
	chainKey, err := keys.Key(keystore.KeyChain)
	if err != nil {
		return err
	}
	dataKey, err := keys.Key(keystore.KeyData)
	if err != nil {
		return err
	}
	iss, err := identity.NewTokenIssuer(jwtKey)
	if err != nil {
		return err
	}
	env, err := crypto.NewEnvelope(dataKey, 1)
	if err != nil {
		return err
	}
	appender := &audit.Appender{Key: chainKey}
	idsvc, err := identity.NewService(identity.Deps{Pool: db, Issuer: iss, Envelope: env, Chain: appender})
	if err != nil {
		return err
	}
	gate := authz.RBAC{}
	override, err := service.NewOverride(db, gate, appender)
	if err != nil {
		return err
	}
	hub := handler.NewDaemonHub(log.Default())
	// MISON-11：证据核验以 VCS 该 SHA 的 CI 结论为唯一可信源、合并门调 VCS 合并 MR；
	// 仓库凭据从 secret 表信封解密（repo.auth_secret_id），未配置时匿名访问。
	// MISON-10：Steer 由 daemon hub 提供（能力协商 + 运行中注入投递）。
	domain, err := service.New(db, appender, service.Options{
		VCS:            vcs.NewGitLab(),
		VCSTokens:      &service.SecretRepoTokenSource{Env: env},
		Steer:          hub,
		Secrets:        &service.EnvelopeSecrets{Env: env},
		WebhookBaseURL: webhookBaseURL,
		Log:            log.Default(),
	})
	if err != nil {
		return err
	}
	hub.SetService(domain)
	h, err := handler.New(handler.Deps{
		Identity: idsvc, Issuer: iss, Gate: gate, Override: override,
		Domain: domain, Hub: hub, Log: log.Default(),
	})
	if err != nil {
		return err
	}
	h.Register(mux)
	return nil
}

// 启动即打印版本：自托管排障时第一件事就是确认线上跑的是哪个构建。
func main() {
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

	router, err := newRouter(db, keys, cfg.WebhookBaseURL)
	if err != nil {
		log.Fatalf("server: routes: %v", err)
	}
	srv := &http.Server{Addr: cfg.HTTPAddr, Handler: router, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		log.Printf("server listening on %s", cfg.HTTPAddr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server: %v", err)
		}
	}()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	log.Println("server stopped")
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
