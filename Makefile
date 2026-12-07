# w2x 的构建与检查入口。默认构建 distribution；personal 必须显式指定。
# 产物输出到 $(BIN_DIR)，不进 PATH，不覆盖全局安装的 w2x。

GO ?= go
BIN_DIR ?= bin
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.0.0-dev)
LDFLAGS := -X w2x/internal/buildinfo.Version=$(VERSION)
GO_PKGS := ./cmd/... ./internal/... ./skills/...

.PHONY: build build-personal release check fmt-check vet test test-race test-personal check-flavor

# 每行构建都以 `GOFLAGS=` 开头：环境里带着 `-tags=personal` 时，不清掉就会让默认 build 产出
# personal 产物（分发构建不能靠调用者的环境决定 flavor）。产物生成后立刻用 verify-flavor.sh
# 检查实际编入的 tag，不符就删掉产物并失败。
build:
	@mkdir -p $(BIN_DIR)
	GOFLAGS= $(GO) build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/w2x ./cmd/w2x
	@GO="$(GO)" sh scripts/verify-flavor.sh $(BIN_DIR)/w2x distribution

build-personal:
	@mkdir -p $(BIN_DIR)
	GOFLAGS= $(GO) build -tags personal -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/w2x-personal ./cmd/w2x
	@GO="$(GO)" sh scripts/verify-flavor.sh $(BIN_DIR)/w2x-personal personal

# release 不使用开发构建的 git describe 默认值，必须显式传 VERSION。
release:
	@if [ "$(origin VERSION)" = file ] || [ -z "$(VERSION)" ]; then echo 'usage: make release VERSION=0.1.0' >&2; exit 2; fi
	GO="$(GO)" sh scripts/release/build.sh "$(VERSION)"

fmt-check:
	@out=$$(gofmt -l cmd internal skills); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

vet:
	$(GO) vet $(GO_PKGS)
	$(GO) vet -tags personal $(GO_PKGS)
	$(GO) vet -tags benchmark $(GO_PKGS) ./scripts/...

test:
	$(GO) test $(GO_PKGS)

test-race:
	$(GO) test -race $(GO_PKGS)

test-personal:
	$(GO) test -tags personal $(GO_PKGS)

# 证明构建目标不受外部 GOFLAGS 影响（产物编到临时目录，不动 $(BIN_DIR)）。
check-flavor:
	@GO="$(GO)" sh scripts/check-flavor.sh

# 交付前必须全部通过。
check: fmt-check vet test test-race test-personal check-flavor build build-personal
