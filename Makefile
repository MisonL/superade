GO ?= go
BIN := bin
PKGS := ./...

.PHONY: all build vet test tidy run-server migrate-up migrate-down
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
