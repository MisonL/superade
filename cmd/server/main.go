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
)

func newRouter(db *pgxpool.Pool, keys *keystore.Store) (*http.ServeMux, error) {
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
		if err := mountIdentityAPI(mux, db, keys); err != nil {
			return nil, err
		}
	}
	return mux, nil
}

// mountIdentityAPI 装配 M4-C：身份服务 + 授权 Gate + human_override 用例 + 路由。
func mountIdentityAPI(mux *http.ServeMux, db *pgxpool.Pool, keys *keystore.Store) error {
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
	h, err := handler.New(handler.Deps{
		Identity: idsvc, Issuer: iss, Gate: gate, Override: override, Log: log.Default(),
	})
	if err != nil {
		return err
	}
	h.Register(mux)
	return nil
}

func main() {
	cfg, err := config.Load()
	if err != nil {
		// 无数据库配置时仍可运行健康探针，便于 CI/容器就绪检查；打印告警但不静默。
		log.Printf("config: %v (running limited health server)", err)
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

	router, err := newRouter(db, keys)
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
