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
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags "-X github.com/dokipen/claude-cadence/services/agents/internal/hub.Version=${VERSION}" -o agentd ./cmd/agentd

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
