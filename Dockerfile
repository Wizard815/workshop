# Workshop in one image: the app (dashboard, /api, /mcp, /v1 run gateway)
# and its own rootless Docker, where jobs and workspaces live. Runs never
# touch the host's Docker.
FROM golang:1.24.9-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/workshop ./cmd/workshop

FROM docker:29.9.2-dind-rootless
USER root
RUN apk add --no-cache ca-certificates tzdata \
 && mkdir -p /data /run/workshop-docker && chown rootless:rootless /data /run/workshop-docker \
 && chmod 700 /run/workshop-docker
COPY --from=build /out/workshop /usr/local/bin/workshop
COPY deploy/entrypoint.sh /usr/local/bin/workshop-entrypoint
USER rootless
ENV WORKSHOP_DATA=/data \
    XDG_RUNTIME_DIR=/run/workshop-docker \
    DOCKER_HOST=unix:///run/workshop-docker/docker.sock \
    WORKSHOP_DOCKER_HOST=unix:///run/workshop-docker/docker.sock \
    DOCKER_TLS_CERTDIR=
EXPOSE 8175
HEALTHCHECK --interval=30s --timeout=5s --start-period=60s CMD wget -qO- http://127.0.0.1:8175/health || exit 1
ENTRYPOINT ["/usr/local/bin/workshop-entrypoint"]
