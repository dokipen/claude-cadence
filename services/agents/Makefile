.PHONY: build build-linux test test-e2e clean deploy-agent

BINARY := agentd
BINARY_LINUX := agentd-linux
MODULE := github.com/dokipen/claude-cadence/services/agents
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
# Commit time of HEAD (RFC 3339), reported to the hub at register so the UI
# can tell an older agentd build from a newer one (#809).
COMMIT_TIME := $(shell git log -1 --format=%cI 2>/dev/null)
LDFLAGS := -ldflags "-X $(MODULE)/internal/hub.Version=$(VERSION) -X $(MODULE)/internal/hub.CommitTime=$(COMMIT_TIME)"

# NAME is required for deploy-agent (e.g., make deploy-agent NAME=bootsy)
NAME ?=

build:
	go build $(LDFLAGS) -o $(BINARY) ./cmd/agentd

build-linux:
	GOOS=linux GOARCH=amd64 go build $(LDFLAGS) -o $(BINARY_LINUX) ./cmd/agentd

deploy-agent:
ifndef NAME
	$(error NAME is required. Usage: make deploy-agent NAME=bootsy or make deploy-agent NAME=mac)
endif
# install/deploy.sh rebuilds the binary itself (see #721).
ifeq ($(NAME),mac)
	bash install/deploy.sh --name $(NAME)
else
	bash install/deploy.sh --name $(NAME) --host $(NAME)
endif

test:
	go test -v ./...

test-e2e:
	go test -v -count=1 -timeout 120s ./test/e2e/

clean:
	rm -f $(BINARY) $(BINARY_LINUX)
	go clean ./...
