# Workshop

Workshop starts throwaway containers for your apps and AI agents. An app
(T.I.T.A.N, A.U.T.O, Overseer, FAITH, Hermes) asks for an image, CPUs,
memory, a GPU, packages, files or a forge repo, and a command. Workshop runs
it and gives back pass or fail, the exit code, the log, and whatever the job
wrote to `/work/out`.

![Runs](docs/images/runs.png)

- **Jobs** run once. The container is deleted afterwards.
- **Workspaces** stay up for hours, so an agent can run many commands, put
  and get files. They pause when quiet, and they end when their time is up.
  Give one a `session` name to get the same one back later.
- **Two backends.** Workshop's own rootless Docker (one container, like
  B.M.O; capped so tests never slow the server), or a **Forgejo runner** (for
  the GPU box, with the run also in Forgejo's Actions tab).
- **Nodes:** other PCs in the hive (codebox, say) run the same image in node
  mode. They dial out to this Workshop and take jobs and workspaces when
  they have more room or the GPU a run needs ([docs/nodes.md](docs/nodes.md)).
- **Named tests** live in a forge repo as `tests/<name>.yaml`, with their
  files and data in `tests/<name>/`.
- **One key per caller, with limits** (CPUs, memory, GPU, minutes, images,
  network, runs at once, per hour, workspaces). A caller only sees its own
  runs.
- **Four doors, one set of keys:** the dashboard, `/api`, `/mcp` (chat
  models) and `/v1/runs` (the run gateway that A.U.T.O, T.I.T.A.N and
  Overseer already speak).

## Start

```sh
cp .env.example .env     # set WORKSHOP_TOKEN at least (openssl rand -hex 24)
docker compose up -d --build
```

Open `http://<server>:8175` and log in with `WORKSHOP_TOKEN`.

```sh
curl -H "Authorization: Bearer $KEY" http://workshop:8175/api/runs -d '{
  "image": "python:3.12-slim", "cpus": 2, "memory_mb": 2048,
  "files": {"t.py": "print(2+2)"}, "command": "python t.py", "wait": 120}'
```

## Read more

- [docs/config.md](docs/config.md): every setting, callers and limits
- [docs/api.md](docs/api.md): `/api`, `/mcp` tools, the run gateway op, what comes back
- [docs/forgejo.md](docs/forgejo.md): Forgejo runners and the tests repo
- [docs/apps.md](docs/apps.md): how T.I.T.A.N, A.U.T.O, Overseer, FAITH, Studio and L.A.B (the labs Live Argos Board) use it
- [docs/nodes.md](docs/nodes.md): other PCs as nodes (the hive)
- [docs/gpu.md](docs/gpu.md): GPUs, and why MI50s go through Argos
- [docs/gateway.md](docs/gateway.md): the shared run gateway contract

## What goes wrong

- **Runs have no network unless they ask** (`network: true`). "Network on"
  can reach your LAN: there is no egress filter yet, so give apps that never
  need the internet `network=off` in their limits.
- **Images without curl or wget** need the network on a Forgejo runner, to
  install curl before the job can fetch its files.
- **Rootless Docker limits** need cgroup v2 delegation on the host. Check
  the dashboard's peak CPU and memory once after you deploy.
- **Workshop restarted:** jobs that were running on its Docker are marked
  `error` (start them again). Workspaces and Forgejo jobs carry on.

License: [PolyForm Shield 1.0.0](LICENSE) ([plain English](docs/LICENSING.md)).
