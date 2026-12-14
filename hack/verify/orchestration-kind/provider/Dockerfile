FROM golang:1.26.12-bookworm@sha256:3b99e9aac875be108f84977411858dff8155b1ee26f154a4c025139f7b3353ff AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY hack/verify/orchestration-kind/provider/*.go ./hack/verify/orchestration-kind/provider/
RUN CGO_ENABLED=0 go build -o /provider ./hack/verify/orchestration-kind/provider
FROM scratch
COPY --from=build /provider /provider
USER 65532:65532
ENTRYPOINT ["/provider"]
