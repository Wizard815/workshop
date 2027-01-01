#!/bin/sh
# Workshop in one container: its own Docker (where runs live) and the app.
# If Docker, the guard or the app stops, all stop and the container exits,
# so Docker restarts them. Set WORKSHOP_DOCKER_HOST= (empty) for a Forgejo-only Workshop.
#
# At boot Workshop splits the CPUs and memory it was given (compose cpuset,
# cpus and mem_limit) with cgroup v2:
#   /self  the app and its Docker: the first WORKSHOP_SELF_CPUS CPUs
#   /jobs  every run: the other CPUs, and WORKSHOP_TOTAL_MEMORY_MB at most
# and each run gets its own cgroup under /jobs with its cpus and memory_mb,
# so a run can try to use more but is held to what it was given.
set -u
app() { exec su-exec workshop:workshop /usr/local/bin/workshop "$@"; }
if [ -z "${WORKSHOP_DOCKER_HOST:-}" ]; then
  app "$@"
fi

cg=/sys/fs/cgroup
parent=
docker_cg=
if [ -f "$cg/cgroup.controllers" ]; then
  # 0-3,8-11 -> one CPU per line
  cpus=$(tr ',' '\n' < "$cg/cpuset.cpus.effective" | awk -F- 'NF{e=($2=="")?$1:$2; for(i=$1;i<=e;i++)print i}')
  n=$(echo "$cpus" | wc -l)
  keep=${WORKSHOP_SELF_CPUS:-1}
  if [ "$n" -le "$keep" ]; then
    echo "workshop: only $n CPUs here, so the app and runs share them" >&2
    self_cpus=$(echo "$cpus" | paste -sd, -); job_cpus=$self_cpus
  else
    self_cpus=$(echo "$cpus" | head -n "$keep" | paste -sd, -)
    job_cpus=$(echo "$cpus" | tail -n +"$((keep + 1))" | paste -sd, -)
  fi
  mkdir -p "$cg/self" "$cg/jobs"
  # cgroup v2: no processes in a cgroup that hands controllers down
  for p in $(cat "$cg/cgroup.procs"); do echo "$p" > "$cg/self/cgroup.procs" 2>/dev/null || :; done
  ctl=$(sed -e 's/ / +/g' -e 's/^/+/' < "$cg/cgroup.controllers")
  echo "$ctl" > "$cg/cgroup.subtree_control"
  echo "$self_cpus" > "$cg/self/cpuset.cpus"
  echo "$job_cpus" > "$cg/jobs/cpuset.cpus"
  if [ -n "${WORKSHOP_TOTAL_MEMORY_MB:-}" ]; then
    echo $((WORKSHOP_TOTAL_MEMORY_MB * 1024 * 1024)) > "$cg/jobs/memory.max"
  fi
  [ -f "$cg/jobs/memory.swap.max" ] && echo 0 > "$cg/jobs/memory.swap.max"
  echo "$ctl" > "$cg/jobs/cgroup.subtree_control"
  parent=--cgroup-parent=/jobs
  # dockerd checks a run's --cpus against the CPUs it can run on itself, so on
  # the app's one CPU it refused any run over 1 CPU. It gets its own group
  # with all of them (it does little work); runs still land in /jobs.
  mkdir -p "$cg/dockerd"
  all_cpus=$(echo "$cpus" | paste -sd, -)
  echo "$all_cpus" > "$cg/dockerd/cpuset.cpus"
  docker_cg="$cg/dockerd/cgroup.procs"
  echo "workshop: app and Docker on CPU $self_cpus; runs on CPUs $job_cpus ($(echo "$job_cpus" | tr ',' '\n' | wc -l)), ${WORKSHOP_TOTAL_MEMORY_MB:-no} MB" >&2
else
  echo "workshop: no cgroup v2 here, so runs' CPU and memory are not enforced" >&2
fi

# The real Docker socket: only root and the user guard can reach it.
real=/run/docker-real/docker.sock
guarded=${WORKSHOP_DOCKER_HOST#unix://}
# "dockerd" first: otherwise the dind script also adds tcp://0.0.0.0:2375 (no TLS)
# DNS for runs and builds: Docker drops the 127.0.0.11 resolver this container
# has and falls back to 8.8.8.8, which a LAN that forces its own DNS refuses.
# WORKSHOP_DNS (comma list) sets it; else the host's servers Docker names in
# resolv.conf ("ExtServers: [host(192.168.20.1)]").
# A loopback address there is the host's own stub (systemd-resolved's
# 127.0.0.53): runs can't reach it, so it is left out.
dns=${WORKSHOP_DNS:-$(sed -n 's/.*ExtServers: \[\(.*\)\].*/\1/p' /etc/resolv.conf | tr ' ' '\n' | sed -n 's/^host(\(.*\))$/\1/p' | grep -Ev '^(127\.|::1$)' | paste -sd, -)}
if [ -z "$dns" ] && grep -Eq 'ExtServers: \[.*host\((127\.|::1)' /etc/resolv.conf; then
  echo "workshop: this host's DNS server is a loopback stub runs can't reach; set WORKSHOP_DNS to your DNS server" >&2
fi
dnsflags=
for d in $(echo "$dns" | tr ',' ' '); do dnsflags="$dnsflags --dns=$d"; done
sh -c '[ -n "$1" ] && echo $$ > "$1"; shift; exec "$@"' sh "${docker_cg:-}" \
  dind dockerd --host="unix://$real" --group=guard --userns-remap=default $parent $dnsflags &
docker_pid=$!
trap 'kill -TERM "$docker_pid" ${guard_pid:+"$guard_pid"} ${app_pid:+"$app_pid"} 2>/dev/null' TERM INT
i=0
until DOCKER_HOST="unix://$real" docker info >/dev/null 2>&1; do
  kill -0 "$docker_pid" 2>/dev/null || { wait "$docker_pid"; exit $?; }
  i=$((i + 1)); [ "$i" -gt 120 ] && { echo "workshop: the inner Docker didn't start in 2 minutes" >&2; exit 1; }
  sleep 1
done
# The guard: the app's only way to Docker (internal/guard).
su-exec guard:guard /usr/local/bin/workshop guard "$real" "$guarded" &
guard_pid=$!
i=0
until [ -S "$guarded" ]; do
  kill -0 "$guard_pid" 2>/dev/null || { echo "workshop: the Docker guard didn't start" >&2; kill -TERM "$docker_pid"; wait; exit 1; }
  i=$((i + 1)); [ "$i" -gt 30 ] && { echo "workshop: the Docker guard didn't start in 30 s" >&2; exit 1; }
  sleep 1
done
su-exec workshop:workshop /usr/local/bin/workshop "$@" &
app_pid=$!
while kill -0 "$docker_pid" 2>/dev/null && kill -0 "$guard_pid" 2>/dev/null && kill -0 "$app_pid" 2>/dev/null; do sleep 2; done
kill -TERM "$docker_pid" "$guard_pid" "$app_pid" 2>/dev/null
wait
exit 1
