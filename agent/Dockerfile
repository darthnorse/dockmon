# Build stage
FROM golang:1.26.12-alpine AS builder

# Install build dependencies
RUN apk add --no-cache git ca-certificates

WORKDIR /build

# Copy shared module first (required by go.mod replace directive)
COPY shared/ /shared/

# Copy go mod files
COPY agent/go.mod agent/go.sum ./

# Download dependencies
RUN go mod download

# Copy source code
COPY agent/ .

# Build binary
ARG VERSION=dev
ARG COMMIT=unknown
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build \
    -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT}" \
    -o dockmon-agent \
    ./cmd/agent

# Runtime stage
FROM alpine:3.21

ARG VERSION=dev
LABEL org.opencontainers.image.title="DockMon Agent"
LABEL org.opencontainers.image.description="Remote monitoring agent for DockMon"
LABEL org.opencontainers.image.version="${VERSION}"
LABEL org.opencontainers.image.source="https://github.com/darthnorse/dockmon"
LABEL org.opencontainers.image.licenses="MIT"
LABEL org.opencontainers.image.vendor="darthnorse"

# Install runtime dependencies (su-exec for dropping privileges)
RUN apk upgrade --no-cache && apk add --no-cache ca-certificates tzdata su-exec

# Create non-root user
RUN addgroup -g 1000 agent && \
    adduser -D -u 1000 -G agent agent

# Create data directory
RUN mkdir -p /data && chown agent:agent /data

WORKDIR /app

# Copy binary from builder
COPY --from=builder /build/dockmon-agent /app/dockmon-agent
# compose builds through the buildx bake plugin; without it compose falls back to the classic builder.
COPY --from=docker/buildx-bin:0.39.1@sha256:65035f720fc63f266620394a62edcde2318b3611ceb50b77af984578d011a0d6 /buildx /usr/libexec/docker/cli-plugins/docker-buildx

# Create entrypoint script that fixes permissions then drops to agent user
RUN echo '#!/bin/sh' > /entrypoint.sh && \
    echo 'set -e' >> /entrypoint.sh && \
    echo '' >> /entrypoint.sh && \
    echo '# Fix /data permissions if mounted volume has wrong ownership' >> /entrypoint.sh && \
    echo 'if [ -d /data ] && [ "$(stat -c %u /data)" != "1000" ]; then' >> /entrypoint.sh && \
    echo '    echo "Fixing /data permissions (was owned by $(stat -c %U /data))"' >> /entrypoint.sh && \
    echo '    chown -R agent:agent /data' >> /entrypoint.sh && \
    echo 'fi' >> /entrypoint.sh && \
    echo '' >> /entrypoint.sh && \
    echo '# Drop privileges and run agent' >> /entrypoint.sh && \
    echo 'exec su-exec agent /app/dockmon-agent "$@"' >> /entrypoint.sh && \
    chmod +x /entrypoint.sh

# Data directory at /data - mount a named volume to persist agent identity:
#   -v dockmon-agent-data:/data

# Expose no ports (agent connects outbound only)

ENTRYPOINT ["/entrypoint.sh"]
