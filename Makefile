.PHONY: build build-all test test-iphone install clean

BUILD_FLAGS := -trimpath -ldflags="-s -w"
DIST := dist
BINDIR ?= $(HOME)/.local/bin

build:
	go build $(BUILD_FLAGS) -o "$(DIST)/uclip" ./cmd/uclip

build-all:
	@mkdir -p "$(DIST)"
	@set -e; for os in linux darwin; do \
		for arch in amd64 arm64; do \
			GOOS=$$os GOARCH=$$arch CGO_ENABLED=0 go build $(BUILD_FLAGS) \
				-o "$(DIST)/uclip-$$os-$$arch" ./cmd/uclip; \
		done; \
	done

test:
	go test -v -race ./...

test-iphone:
	uv run --no-project --python 3.13 --with-requirements iphone/requirements.txt python -m unittest iphone.test_bridge

install:
	GOBIN="$(BINDIR)" go install $(BUILD_FLAGS) ./cmd/uclip
	"$(BINDIR)/uclip" setup $(SETUP_FLAGS)

clean:
	rm -rf "$(DIST)"
