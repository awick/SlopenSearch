# Multi-stage Dockerfile for SlopenSearch (default: Go, ~26 MB image).
#
# Build Go (default):
#   docker build -t slopensearch .
#
# Build Rust:
#   docker build --target rust -t slopensearch:rust .

FROM golang:1.25-alpine AS go-build
WORKDIR /src
COPY servers/go/go.mod servers/go/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY servers/go/*.go ./
COPY servers/go/internal ./internal
RUN --mount=type=cache,target=/root/.cache/go-build --mount=type=cache,target=/go/pkg/mod \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /slopensearch .

FROM rust:1-bookworm AS rust-build
WORKDIR /src
COPY servers/rust/Cargo.toml servers/rust/Cargo.lock ./
COPY servers/rust/src ./src
RUN --mount=type=cache,target=/usr/local/cargo/registry \
    --mount=type=cache,target=/src/target \
    cargo build --release --locked && cp target/release/slopensearch /slopensearch

FROM debian:bookworm-slim AS rust
COPY --from=rust-build /slopensearch /usr/local/bin/slopensearch
RUN mkdir -p /data && chown nobody:nobody /data
ENV HOST=0.0.0.0 PORT=9200 SLOP_DATA_DIR=/data
EXPOSE 9200
USER nobody
ENTRYPOINT ["slopensearch"]

FROM alpine:3.22 AS go
COPY --from=go-build /slopensearch /usr/local/bin/slopensearch
RUN mkdir -p /data && chown nobody:nobody /data
ENV HOST=0.0.0.0 PORT=9200 SLOP_DATA_DIR=/data
EXPOSE 9200
USER nobody
ENTRYPOINT ["slopensearch"]
