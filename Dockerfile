# Workshop in one image: the app (dashboard, /api, /mcp, /v1 run gateway)
# and its own Docker, where jobs and workspaces live. Runs never touch the
# host's Docker. The inner Docker runs as root inside this container so it
# can enforce each run's CPU and memory (rootless Docker can't without
# systemd); runs are user-namespaced (userns-remap), so root in a run is an
# unprivileged id here. Only the user guard can reach that Docker's socket;
# the app (user workshop, uid 1000) talks to the guard (internal/guard),
# which passes Workshop's own calls and refuses the rest.
FROM golang:1.24.9-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/workshop ./cmd/workshop

FROM docker:29.9.2-dind
RUN apk add --no-cache ca-certificates tzdata su-exec \
 && addgroup -g 1000 workshop && adduser -D -u 1000 -G workshop -h /home/workshop workshop \
 && addgroup -S guard && adduser -S -D -H -G guard -s /sbin/nologin guard \
 && mkdir -p /data /run/workshop-docker /run/docker-real && chown workshop:workshop /data \
 && chown guard:workshop /run/workshop-docker && chmod 750 /run/workshop-docker \
 && chown root:guard /run/docker-real && chmod 750 /run/docker-real
COPY --from=build /out/workshop /usr/local/bin/workshop
COPY deploy/entrypoint.sh /usr/local/bin/workshop-entrypoint
ENV WORKSHOP_DATA=/data \
    DOCKER_HOST=unix:///run/docker-real/docker.sock \
    WORKSHOP_DOCKER_HOST=unix:///run/workshop-docker/docker.sock \
    DOCKER_TLS_CERTDIR=
EXPOSE 8175
HEALTHCHECK --interval=30s --timeout=5s --start-period=60s CMD wget -qO- http://127.0.0.1:8175/health || exit 1
ENTRYPOINT ["/usr/local/bin/workshop-entrypoint"]
