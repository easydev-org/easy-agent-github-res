# syntax=docker/dockerfile:1

FROM golang:1.24-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/github-res ./cmd/github-res

FROM debian:bookworm-slim
# git + git-http-backend (Git Smart HTTP), curl (pre-receive hook callbacks), CA certs (GitHub API).
RUN apt-get update \
 && apt-get install -y --no-install-recommends git curl ca-certificates tzdata \
 && rm -rf /var/lib/apt/lists/*
RUN useradd --system --uid 10001 --home-dir /data --shell /usr/sbin/nologin ghproxy \
 && mkdir -p /data && chown -R ghproxy:ghproxy /data
COPY --from=build /out/github-res /usr/local/bin/github-res
ENV GITHUB_PROXY_DIR=/data
VOLUME ["/data"]
EXPOSE 8095
USER ghproxy
ENTRYPOINT ["/usr/local/bin/github-res"]
CMD ["-dir", "/data", "-addr", "0.0.0.0:8095"]
