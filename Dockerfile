# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath \
    -ldflags "-s -w -X main.version=${VERSION}" \
    -o /out/cell-mcp ./cmd/cell-mcp

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=builder /out/cell-mcp /cell-mcp

EXPOSE 8080

# distroless has no shell or curl, so the binary probes its own /healthz.
# If you change -addr below, pass the same address here.
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/cell-mcp", "-healthcheck", "-addr", "127.0.0.1:8080"]

ENTRYPOINT ["/cell-mcp"]
# Listening on 0.0.0.0 requires a bearer token: run with -e CELL_AUTH_TOKEN=<secret>.
# Startup is refused without it (override with -insecure-no-auth only on isolated networks).
CMD ["-auto", "-addr", "0.0.0.0:8080"]
