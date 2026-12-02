.PHONY: build build-linux test clean deploy-hub verify-hub

BINARY := agent-hub
BINARY_LINUX := agent-hub-linux
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -ldflags "-X main.Version=$(VERSION)"

build:
	go build $(LDFLAGS) -o $(BINARY) ./cmd/agent-hub

build-linux:
	GOOS=linux GOARCH=amd64 go build $(LDFLAGS) -o $(BINARY_LINUX) ./cmd/agent-hub

test:
	go test -v ./...

# install/deploy.sh rebuilds the binary itself (see #721).
deploy-hub:
	bash install/deploy.sh

verify-hub:
	bash install/verify.sh

clean:
	rm -f $(BINARY) $(BINARY_LINUX)
	go clean ./...
