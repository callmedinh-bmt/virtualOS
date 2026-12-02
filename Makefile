# VirtualOS Makefile. Chạy 'make help' để xem lệnh.
# Dùng shell POSIX (Git Bash trên Windows). CGO tắt vì gogpu/ui là pure Go.
SHELL := bash
# Trong PowerShell/cmd, bash không nằm trong PATH nên make rơi về cmd và hỏng grep/awk/vòng lặp.
# Tìm Git Bash theo đường dẫn 8.3 (tránh khoảng trắng trong "Program Files").
ifeq ($(OS),Windows_NT)
GIT_BASH := $(firstword $(wildcard C:/PROGRA~1/Git/bin/bash.exe C:/PROGRA~2/Git/bin/bash.exe))
ifneq ($(GIT_BASH),)
SHELL := $(GIT_BASH)
endif
endif
.DEFAULT_GOAL := help

APP      := virtualos
CMD      := ./cmd/virtualos
BIN_DIR  := bin
COVER    := coverage.out
export CGO_ENABLED := 0

# Công cụ ghim phiên bản để lặp lại được (override: make lint GOLANGCI_LINT_VERSION=...)
GOIMPORTS_VERSION     ?= v0.30.0
GOLANGCI_LINT_VERSION ?= v1.64.8
GOIMPORTS     := go run golang.org/x/tools/cmd/goimports@$(GOIMPORTS_VERSION)
GOLANGCI_LINT := go run github.com/golangci/golangci-lint/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

ifeq ($(OS),Windows_NT)
EXE := .exe
endif
LDFLAGS := -s -w
# Windows: build kiểu GUI (-H=windowsgui) để mở app không hiện cửa sổ terminal.
# Log đã ghi ra file <data>/logs/virtualos.log nên không cần console.
WIN_LDFLAGS := $(LDFLAGS) -H=windowsgui

.PHONY: help run run-cpu build build-all fmt fmt-check imports vet lint test test-race cover cover-html tidy check ci deps clean

help: ## Liệt kê các lệnh
	@grep -E '^[a-zA-Z_-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-12s %s\n", $$1, $$2}'

run: ## Chạy app (GPU)
	go run $(CMD)

run-cpu: ## Chạy app với render CPU (máy không có GPU)
	GOGPU_RENDER_MODE=cpu go run $(CMD)

build: ## Build binary cho OS hiện tại vào bin/
	go build -trimpath -ldflags "$(if $(EXE),$(WIN_LDFLAGS),$(LDFLAGS))" -o $(BIN_DIR)/$(APP)$(EXE) $(CMD)

build-all: ## Cross-compile windows/linux (amd64 + arm64); darwin lỗi link do dependency gogpu
	@for t in windows/amd64 windows/arm64 linux/amd64 linux/arm64; do \
		os=$$(echo $$t | cut -d/ -f1); arch=$$(echo $$t | cut -d/ -f2); ext=""; flags="$(LDFLAGS)"; \
		[ "$$os" = windows ] && ext=.exe && flags="$(WIN_LDFLAGS)"; \
		echo "build $$os/$$arch"; \
		GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "$$flags" -o $(BIN_DIR)/$(APP)-$$os-$$arch$$ext $(CMD) || exit 1; \
	done

fmt: ## Format code (gofmt -s + goimports)
	gofmt -s -w .
	$(GOIMPORTS) -local github.com/callmedinh-bmt/virtualOS -w .

fmt-check: ## Báo lỗi nếu code chưa format (dùng cho CI)
	@out="$$(gofmt -s -l .)"; \
	if [ -n "$$out" ]; then echo "Chưa format:"; echo "$$out"; exit 1; fi

imports: ## Sắp xếp lại import
	$(GOIMPORTS) -local github.com/callmedinh-bmt/virtualOS -w .

vet: ## go vet
	go vet ./...

lint: ## golangci-lint
	$(GOLANGCI_LINT) run --timeout=5m ./...

test: ## Chạy toàn bộ test
	go test ./... -count=1

test-race: ## Test với -race trong Docker (Windows không có CGO)
	MSYS_NO_PATHCONV=1 docker run --rm -v "$$(pwd):/src" -w /src -e CGO_ENABLED=1 golang:1.27 go test -race ./internal/... -count=1

cover: ## Test kèm coverage, in tổng
	go test ./... -count=1 -coverprofile=$(COVER)
	go tool cover -func=$(COVER) | tail -n 1

cover-html: cover ## Mở báo cáo coverage dạng HTML
	go tool cover -html=$(COVER)

tidy: ## go mod tidy + verify
	go mod tidy
	go mod verify

deps: ## Tải dependency
	go mod download

check: fmt-check vet test ## Kiểm tra nhanh trước khi commit

ci: fmt-check vet lint test build ## Toàn bộ kiểm tra như CI

clean: ## Xóa file build/coverage
	rm -rf $(BIN_DIR) $(COVER)
