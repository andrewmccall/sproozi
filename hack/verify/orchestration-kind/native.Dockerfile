# The managed-session acceptance image: the native supervisor, checkpoint
# helper and cluster executor over the pinned stock Codex client. It mirrors
# internal/runtime/docker/image/Dockerfile but builds its own client layer, so
# a builder that cannot see local images (the CI buildx cache) can build it.
FROM golang:1.26.12-bookworm@sha256:3b99e9aac875be108f84977411858dff8155b1ee26f154a4c025139f7b3353ff AS builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /workspace
COPY go.mod go.sum ./
RUN go mod download
COPY api/ api/
COPY cmd/ cmd/
COPY internal/ internal/
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -o /native-session ./cmd/native-session && \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -o /checkpoint ./cmd/checkpoint && \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -o /session-profile ./cmd/session-profile

FROM node:22.24.0-bookworm-slim@sha256:c88745c2d38bc82ba20d2bdfdb18423b1d2b8968dbcfc6dbae140044ed14b31e
RUN apt-get update && apt-get install -y --no-install-recommends python3 ca-certificates curl git && \
    rm -rf /var/lib/apt/lists/*
COPY hack/clients/ /opt/sproozi-clients/
RUN sh /opt/sproozi-clients/install.sh codex && codex --version && git --version && \
    mkdir -p /workspace /home/agent && chown 1000:1000 /workspace /home/agent
# Codex reads an administrator's settings here. The supervisor writes the file
# for the launches that need it.
RUN mkdir -p /etc/codex && ln -s /tmp/sproozi-native/codex-requirements.toml /etc/codex/requirements.toml
COPY --from=builder /native-session /usr/local/bin/native-session
COPY --from=builder /checkpoint /usr/local/bin/checkpoint
COPY --from=builder /session-profile /usr/local/bin/session-profile
USER 1000:1000
WORKDIR /workspace
ENTRYPOINT ["/usr/local/bin/native-session"]
