FROM golang:1.25-alpine AS builder

WORKDIR /build

# Copy the shared module to the path the replace directive expects:
# go.mod has "replace => ../shared"; from WORKDIR /build, ../shared = /shared.
COPY shared/ /shared/

COPY agent-hub/go.mod agent-hub/go.sum ./
RUN go mod download

COPY agent-hub/ .
# VERSION is reported by GET /api/v1/version; pass --build-arg VERSION=<sha>.
# Production deploys (install/deploy.sh) build via `make build-linux`, which
# sets it from `git describe`; without the build-arg the hub reports "dev",
# which the UI treats as unknown rather than stale.
# COMMIT_TIME (RFC 3339, from `git log -1 --format=%cI`) lets the UI tell an
# older hub from a newer one. Pass it whenever you pass VERSION: a sha without a
# commit time is treated as older than a stamped UI build, so it is always
# flagged (#809).
ARG VERSION=dev
ARG COMMIT_TIME=
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags "-X main.Version=${VERSION} -X main.CommitTime=${COMMIT_TIME}" -o agent-hub ./cmd/agent-hub

FROM alpine:3.21

RUN apk add --no-cache ca-certificates

RUN addgroup -S agent-hub && adduser -S agent-hub -G agent-hub

WORKDIR /app

COPY --from=builder /build/agent-hub ./agent-hub
COPY --chown=agent-hub:agent-hub agent-hub/config.container.yaml /etc/agent-hub/config.yaml

USER agent-hub

EXPOSE 4200

ENV AGENT_HUB_CONFIG=/etc/agent-hub/config.yaml

CMD ["./agent-hub"]
