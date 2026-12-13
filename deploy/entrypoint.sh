#!/bin/sh
# Workshop in one container: its own rootless Docker (where runs live) and
# the app, both as the unprivileged user rootless (uid 1000). If either
# stops, the other is stopped and the container exits, so Docker restarts
# both. Set WORKSHOP_DOCKER_HOST= (empty) for a Forgejo-only Workshop.
set -u
if [ -z "${WORKSHOP_DOCKER_HOST:-}" ]; then
  exec /usr/local/bin/workshop "$@"
fi
# "dockerd" first: otherwise the dind script also adds tcp://0.0.0.0:2375 (no TLS)
dockerd-entrypoint.sh dockerd --host="unix://$XDG_RUNTIME_DIR/docker.sock" &
docker_pid=$!
trap 'kill -TERM "$docker_pid" ${app_pid:+"$app_pid"} 2>/dev/null' TERM INT
i=0
until docker info >/dev/null 2>&1; do
  kill -0 "$docker_pid" 2>/dev/null || { wait "$docker_pid"; exit $?; }
  i=$((i + 1)); [ "$i" -gt 120 ] && { echo "workshop: the inner Docker didn't start in 2 minutes" >&2; exit 1; }
  sleep 1
done
/usr/local/bin/workshop "$@" &
app_pid=$!
while kill -0 "$docker_pid" 2>/dev/null && kill -0 "$app_pid" 2>/dev/null; do sleep 2; done
kill -TERM "$docker_pid" "$app_pid" 2>/dev/null
wait
exit 1
