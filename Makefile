GO ?= go
BIN := bin
PKGS := ./...
SQLC ?= sqlc
# PostgreSQL DSN for the migration round-trip test (CI uses the postgres:17 service).
PG_TEST_URL ?= $(SUPERADE_TEST_DATABASE_URL)

# 版本号真相源是 git tag（见 docs/versioning.md）：这里只从 git 读，
# 不维护一个会与 tag 漂移的第 4 份版本号。
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w \
	-X github.com/superade/superade/internal/version.Version=$(VERSION) \
	-X github.com/superade/superade/internal/version.Commit=$(COMMIT) \
	-X github.com/superade/superade/internal/version.Date=$(DATE)

# 发布目标平台（桌面/服务器主流四件套）；新增平台就加到这里与 release.yml。
DIST_PLATFORMS := darwin/amd64 darwin/arm64 linux/amd64 linux/arm64
DIST_DIR := dist
DIST_NAME  := superade_$(VERSION)

.PHONY: all build desktop dist dist-checksums clean vet test tidy run-server migrate-up migrate-down sqlc sqlc-check test-db
all: build test

# 本地构建：带上 ldflags，`./bin/superade version` 能报出当前提交。
build:
	$(GO) build -ldflags '$(LDFLAGS)' -o $(BIN)/server ./cmd/server
	$(GO) build -ldflags '$(LDFLAGS)' -o $(BIN)/daemon ./cmd/daemon
	$(GO) build -ldflags '$(LDFLAGS)' -o $(BIN)/superade ./cmd/cli

# 交叉编译发布包 + 校验和。产物布局（与 release.yml 一致）：
#   dist/superade_<version>_<goos>_<goarch>/{superade,superade-server,superade-daemon,LICENSE,README.md}
#   dist/superade_<version>_checksums.txt   （sha256，sha256sum -c 可直接校验）
dist:
	@rm -rf $(DIST_DIR) && mkdir -p $(DIST_DIR)
	@set -e; for p in $(DIST_PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; \
		dir=$(DIST_DIR)/$(DIST_NAME)_$${os}_$${arch}; mkdir -p $$dir; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $$dir/superade ./cmd/cli; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $$dir/superade-server ./cmd/server; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $$dir/superade-daemon ./cmd/daemon; \
		cp LICENSE README.md $$dir/; \
		(cd $(DIST_DIR) && tar -czf $(DIST_NAME)_$${os}_$${arch}.tar.gz $(DIST_NAME)_$${os}_$${arch}); \
	done
	@cd $(DIST_DIR) && shasum -a 256 *.tar.gz 2>/dev/null | sort -k2 > $(DIST_NAME)_checksums.txt || \
		sha256sum *.tar.gz | sort -k2 > $(DIST_NAME)_checksums.txt
	@echo "dist: $(DIST_DIR)/$(DIST_NAME)_checksums.txt"

clean:
	rm -rf $(BIN) $(DIST_DIR)

vet:
	$(GO) vet $(PKGS)

test:
	$(GO) test $(PKGS)

tidy:
	$(GO) mod tidy

run-server:
	$(GO) run ./cmd/server

# 桌面开箱（MISON-34）：带 superade_mygo 构建 tag 挂上 MyGo 系统 WebView 窗口壳
# （纯 Go 无 cgo，可交叉编译）。数据全本地（127.0.0.1 + ~/.superade/desktop），
# 与 `make build` 的 bin/server、bin/daemon 同目录自动配对；WebView 不可用时
# 自动降级系统默认浏览器。GUI 手工验收清单见 README「桌面（MyGo 开箱）」。
desktop:
	$(GO) build -ldflags '$(LDFLAGS)' -tags superade_mygo -o $(BIN)/superade-desktop ./cmd/desktop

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
