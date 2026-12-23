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
	"github.com/superade/superade/internal/config"
	"github.com/superade/superade/internal/handler"
	"github.com/superade/superade/internal/service"
	"github.com/superade/superade/internal/store"
)

// newRouter 组装健康探针与领域 API。svc 为 nil 时只服务探针
// （没配数据库也能做容器就绪检查），但 /api/v1 会显式 503 而不是假装可用。
func newRouter(db *pgxpool.Pool, svc *service.Service) *http.ServeMux {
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
	if svc != nil {
		mux.Handle("/api/v1/", handler.New(svc, resolverFor()).Routes())
		return mux
	}
	mux.HandleFunc("/api/v1/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"code":"domain_api_disabled","message":"未配置数据库或审计链密钥，领域 API 未启用"}}`))
	})
	return mux
}

// resolverFor 决定身份来源：默认不信任任何请求头（全量 401），
// 只有显式打开 SUPERADE_DEV_TRUST_HEADERS 才启用开发用 header resolver。
func resolverFor() handler.Resolver {
	if os.Getenv("SUPERADE_DEV_TRUST_HEADERS") == "1" {
		log.Printf("WARN: 身份来自请求头（SUPERADE_DEV_TRUST_HEADERS=1）；生产环境请改用 MISON-9 的 JWT 鉴权")
		return handler.HeaderResolver{}
	}
	return nil
}

func main() {
	cfg, err := config.Load()
	if err != nil {
		// 无数据库/无链密钥时仍可跑健康探针，但领域 API 明确关闭（见 newRouter）。
		log.Printf("config: %v (running health-only server; /api/v1 disabled)", err)
		cfg = config.Config{HTTPAddr: envOr("SUPERADE_HTTP_ADDR", ":8080")}
	}

	var db *pgxpool.Pool
	var svc *service.Service
	if cfg.DatabaseURL != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		db, err = store.Open(ctx, cfg.DatabaseURL)
		cancel()
		if err != nil {
			log.Fatalf("server: database: %v", err)
		}
		defer db.Close()
		log.Printf("database connected")

		spine, err := audit.NewSpine(cfg.AuditChainKey)
		if err != nil {
			log.Fatalf("server: audit spine: %v", err)
		}
		svc, err = service.New(db, spine, service.Options{})
		if err != nil {
			log.Fatalf("server: service: %v", err)
		}
	}

	srv := &http.Server{Addr: cfg.HTTPAddr, Handler: newRouter(db, svc), ReadHeaderTimeout: 5 * time.Second}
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
