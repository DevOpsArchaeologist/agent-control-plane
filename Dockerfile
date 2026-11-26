# syntax=docker/dockerfile:1
# Copyright 2026 Asis Sethi
# SPDX-License-Identifier: Apache-2.0

# Build stage. Images are pinned by digest; Dependabot keeps them current.
FROM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/agentgw ./cmd/agentgw

# Runtime stage: no shell, no package manager, runs as UID 65532.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
LABEL org.opencontainers.image.source="https://github.com/DevOpsArchaeologist/agent-control-plane" \
      org.opencontainers.image.description="Agent control plane gateway" \
      org.opencontainers.image.licenses="Apache-2.0"
COPY --from=build /out/agentgw /usr/local/bin/agentgw
COPY LICENSE NOTICE /licenses/
USER nonroot:nonroot
EXPOSE 8080 9090
ENTRYPOINT ["/usr/local/bin/agentgw"]
CMD ["-config", "/etc/agentgw/agentgw.yaml"]
