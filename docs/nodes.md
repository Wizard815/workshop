# Nodes: runs on other PCs

A **node** is another PC (a hive child such as codebox) running the same
Workshop image in node mode. It dials out to the main Workshop (the hub) and
runs jobs and workspaces on its own rootless Docker. Nothing listens on the
node. The hub stays the one place that decides: keys, limits, schedules,
history and the dashboard are all on the hub.

```mermaid
flowchart LR
  apps[apps, MCP, dashboard] --> hub[Workshop hub: Unraid]
  node[workshop-node: codebox] -- long poll /node/sync, logs, /work/out --> hub
  hub -. "in.tar over the same link" .-> node
```

## Join a PC

1. Pick the PC's hive name (the one Argos, Overseer and A.U.T.O already use),
   for example `codebox`.
2. On the hub, add `WORKSHOP_NODEKEY_CODEBOX=$(openssl rand -hex 24)` to
   `.env` and restart Workshop.
3. On the PC: `cd deploy/node`, `cp .env.example .env`, then set
   `WORKSHOP_HUB_URL`, `WORKSHOP_NODE_NAME=codebox`, the same key as
   `WORKSHOP_NODE_KEY`, and how much it lends (`WORKSHOP_TOTAL_CPUS`,
   `WORKSHOP_TOTAL_MEMORY_MB`). If the PC uses systemd-resolved
   (`/etc/resolv.conf` says `127.0.0.53`), also set `WORKSHOP_DNS` to your DNS
   server, or runs with a network can't look up names. Then
   `docker compose up -d --build`.
4. The node shows on the dashboard under the budget bar, and in
   `GET /api/nodes`. `docker logs workshop-node` says when it connects.

## Where a run goes

`node` on a request picks the PC:

| `node` | Goes to |
|---|---|
| left out, `auto` | the place with the most CPUs free that fits it (size and GPU). Here wins a tie. Busy PCs go last |
| `here` | the hub's own Docker |
| `codebox` | that node. Refused if it isn't connected or is too small |

`backend: node` means "any node, not here". A caller's limits say where it
may run: `nodes=here|codebox` (default `*`, everywhere). Each node has its own
budget and busy check, so runs wait there in line like they do here.

A node's GPUs (its `WORKSHOP_GPUS` and `WORKSHOP_LOCAL_GPUS`) are offered once
it is connected: `"gpu": "t400"` lands on the PC that has one, and
`"gpu": "codebox/mi50"` (or `"node": "codebox", "gpu": "mi50"`) on codebox.
`"gpu": "auto"` tries connected nodes' GPUs too, after the hub's own
([gpu.md](gpu.md)): a node's GPU counts as free while the node is online and
not busy, or by its probe if `WORKSHOP_GPU_PROBE` names one
(`codebox/mi50=status:http://codebox:8071/gpu.json#amd0`). `GET /api/gpus`
lists node places with `where: node:<name>`. The GPU worker and the GPU retry
work across nodes too. An MI50 still belongs to Argos.

`cpu_order` and `WORKSHOP_CPU_ORDER` may name nodes (`codebox`,
`codebox/cpu`); with nodes and no CPU order set, a CPU run goes to the place
with the most room. `"models": true` runs only on the hub.

## What travels

- **To the node:** the checked spec without files or env, then `in.tar` (the
  repo, the files and the env), fetched with the node's key for that one run.
- **Back to the hub:** state, the log (in pieces, from where the hub has it),
  `/work/out`, peak memory and cores. Exec, file reads and writes for node
  workspaces go over the same link.

## What goes wrong

- **Not connected:** wrong key, wrong `WORKSHOP_HUB_URL`, or the PC can't reach
  the hub. The node logs `can't reach the hub` and keeps trying.
- **A node drops off:** after 45 s new runs skip it. Its runs keep their last
  state; when it comes back it reports them again. If it lost one (its data
  was wiped), the hub ends that run with an error.
- **The node restarts:** like the hub, its jobs end with an error and its
  workspaces carry on if their containers are still there.
- **Ports** for workspaces work only on the hub's own Docker for now.
- Not tested yet on real separate PCs: the tests run hub and node in one box
  on one Docker.
