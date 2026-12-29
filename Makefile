# emby-panel 构建脚本（Ubuntu / 交叉编译均可）
# 依赖代理默认走国内镜像，可用环境变量覆盖：make GOPROXY=https://proxy.golang.org,direct

GO      ?= go
GOPROXY ?= https://goproxy.cn,direct
BINARY  := bin/emby-panel
PKG     := ./cmd/emby-panel
LDFLAGS := -s -w

export GOPROXY
export GOFLAGS := -trimpath

.PHONY: all tidy build linux test vet fmt run clean

all: build

tidy:
	$(GO) mod tidy

build:
	$(GO) build -ldflags '$(LDFLAGS)' -o $(BINARY) $(PKG)

# Ubuntu 服务器部署用：静态编译 Linux amd64 二进制
linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -ldflags '$(LDFLAGS)' -o $(BINARY) $(PKG)

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

fmt:
	$(GO) fmt ./...

run:
	$(GO) run $(PKG)

clean:
	rm -rf bin