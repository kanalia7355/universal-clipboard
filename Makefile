.PHONY: build build-all test install-linux install-macos clean

BINARY := uclip
DIST := dist

build:
	go build -trimpath -ldflags="-s -w" -o $(DIST)/$(BINARY) ./cmd/uclip

build-all:
	@mkdir -p $(DIST)
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o $(DIST)/$(BINARY)-linux-amd64 ./cmd/uclip
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o $(DIST)/$(BINARY)-linux-arm64 ./cmd/uclip
	GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o $(DIST)/$(BINARY)-darwin-arm64 ./cmd/uclip
	GOOS=darwin GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o $(DIST)/$(BINARY)-darwin-amd64 ./cmd/uclip

test:
	go test -v -race ./...

install-linux:
	./scripts/install-linux.sh

install-macos:
	./scripts/install-macos.sh

clean:
	rm -rf $(DIST)
