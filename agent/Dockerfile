FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/agent .

FROM scratch

COPY --from=builder /out/agent /agent

ENV CERT_DIR=/certs PORT=8443
EXPOSE 8443
VOLUME ["/certs"]

ENTRYPOINT ["/agent"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s CMD ["/agent", "healthcheck"]
