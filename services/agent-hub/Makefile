.PHONY: build build-linux test clean deploy-hub verify-hub

BINARY := agent-hub
BINARY_LINUX := agent-hub-linux
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
# Commit time of HEAD (RFC 3339): GET /api/v1/version reports it so the UI can
# tell an older hub build from a newer one (#809).
COMMIT_TIME := $(shell git log -1 --format=%cI 2>/dev/null)
LDFLAGS := -ldflags "-X main.Version=$(VERSION) -X main.CommitTime=$(COMMIT_TIME)"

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
