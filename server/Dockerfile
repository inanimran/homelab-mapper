FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS builder

ARG TARGETOS
ARG TARGETARCH

WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download

COPY . .
# CGO_ENABLED=0 is allowed since modernc.org/sqlite is purely Go.
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/server .

# Prepare a writable data directory for the unprivileged runtime user.
RUN mkdir -p /data

FROM scratch
COPY --from=builder /out/server /server
COPY --from=builder --chown=65532:65532 /data /data

ENV PORT=8080
ENV DB_PATH=/data/data.db

EXPOSE 8080
VOLUME ["/data"]

USER 65532:65532

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s CMD ["/server","healthcheck"]

ENTRYPOINT ["/server"]
