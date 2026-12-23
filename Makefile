GO ?= go
BIN := bin
PKGS := ./...
SQLC ?= sqlc
# PostgreSQL DSN for the migration round-trip test (CI uses the postgres:17 service).
PG_TEST_URL ?= $(SUPERADE_TEST_DATABASE_URL)

.PHONY: all build vet test tidy run-server migrate-up migrate-down sqlc sqlc-check test-db
all: build test

build:
	$(GO) build -o $(BIN)/server ./cmd/server
	$(GO) build -o $(BIN)/daemon ./cmd/daemon
	$(GO) build -o $(BIN)/superade ./cmd/cli

vet:
	$(GO) vet $(PKGS)

test:
	$(GO) test $(PKGS)

tidy:
	$(GO) mod tidy

run-server:
	$(GO) run ./cmd/server

migrate-up:
	$(GO) run ./cmd/cli migrate -url "$(SUPERADE_DATABASE_URL)" up

migrate-down:
	$(GO) run ./cmd/cli migrate -url "$(SUPERADE_DATABASE_URL)" down

# sqlc 版本与 CI 对齐（v1.30.0）；生成代码入库，sqlc-check 校验未漂移。
sqlc:
	$(SQLC) generate
	$(SQLC) vet

sqlc-check:
	$(SQLC) vet
	$(SQLC) diff

# 需要可用的 PostgreSQL 17（本地可用 docker 起一个临时实例）。
# 覆盖：迁移往返、领域服务落库（状态机/租约/审计链）、REST 契约。
test-db:
	@test -n "$(PG_TEST_URL)" || { echo "PG_TEST_URL / SUPERADE_TEST_DATABASE_URL not set"; exit 1; }
	SUPERADE_TEST_DATABASE_URL="$(PG_TEST_URL)" $(GO) test ./internal/store ./internal/service ./internal/handler -count=1 -v
