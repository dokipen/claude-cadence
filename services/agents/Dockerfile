# Build stage
FROM golang:1.25-alpine AS builder

WORKDIR /build

# Copy the shared module to the path the replace directive expects:
# go.mod has "replace => ../shared"; from WORKDIR /build, ../shared = /shared.
COPY shared/ /shared/

COPY agents/go.mod agents/go.sum ./
RUN go mod download

COPY agents/ .
ARG VERSION=dev
# COMMIT_TIME: RFC 3339 commit time (`git log -1 --format=%cI`), reported to the
# hub (#809). Pass it whenever you pass VERSION: a sha without a commit time is
# treated as older than a stamped UI build, so it is always flagged.
ARG COMMIT_TIME=
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags "-X github.com/dokipen/claude-cadence/services/agents/internal/hub.Version=${VERSION} -X github.com/dokipen/claude-cadence/services/agents/internal/hub.CommitTime=${COMMIT_TIME}" -o agentd ./cmd/agentd

# Runtime stage
FROM alpine:3.21

RUN apk add --no-cache git ca-certificates bash vim

RUN addgroup -S agentd && adduser -S agentd -G agentd

RUN mkdir -p /var/lib/agentd && chown agentd:agentd /var/lib/agentd

WORKDIR /app

COPY --from=builder --chown=agentd:agentd /build/agentd ./

COPY --chown=agentd:agentd agents/config.container.yaml /etc/agentd/config.yaml

ENV AGENTD_CONFIG=/etc/agentd/config.yaml

USER agentd

EXPOSE 4142

CMD ["./agentd"]
