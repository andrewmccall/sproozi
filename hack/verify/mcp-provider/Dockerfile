FROM golang:1.26.12-bookworm@sha256:3b99e9aac875be108f84977411858dff8155b1ee26f154a4c025139f7b3353ff AS builder
WORKDIR /workspace
COPY go.mod go.sum ./
RUN go mod download
COPY hack/verify/mcp-provider/main.go ./main.go
RUN CGO_ENABLED=0 go build -o /provider ./main.go
FROM scratch
COPY --from=builder /provider /provider
USER 65532:65532
ENTRYPOINT ["/provider"]
