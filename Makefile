.PHONY: build build-all test test-iphone test-android android-server install clean

BUILD_FLAGS := -trimpath -ldflags="-s -w"
DIST := dist
EXE := $(shell go env GOEXE)
BINDIR ?= $(HOME)/.local/bin

build:
	go build $(BUILD_FLAGS) -o "$(DIST)/uclip$(EXE)" ./cmd/uclip

build-all:
	@mkdir -p "$(DIST)"
	@set -e; for os in linux darwin windows; do \
		ext=; [ $$os != windows ] || ext=.exe; \
		for arch in amd64 arm64; do \
			GOOS=$$os GOARCH=$$arch CGO_ENABLED=0 go build $(BUILD_FLAGS) \
				-o "$(DIST)/uclip-$$os-$$arch$$ext" ./cmd/uclip; \
		done; \
	done

test:
	go test -v -race ./...

test-iphone:
	go test -race ./internal/iphone

test-android:
	go test -race ./internal/android

android-server:
	internal/android/server/build.sh

install:
	GOBIN="$(BINDIR)" go install $(BUILD_FLAGS) ./cmd/uclip
	"$(BINDIR)/uclip" setup $(SETUP_FLAGS)

clean:
	rm -rf "$(DIST)"
