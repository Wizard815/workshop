# API

Every call takes `Authorization: Bearer <key>`. A caller sees only its own
runs (the owner and the read key see all).

## A request

Same fields everywhere (`POST /api/runs`, MCP `run_job`, gateway `job`'s `spec`):

```json
{"test": "smoke", "title": "…", "image": "debian:bookworm-slim", "cpus": 2, "memory_mb": 2048,
 "shm_mb": 1024, "gpu": "", "gpu_order": [], "vram_mb": 0, "cpu_order": [], "packages": ["curl"], "setup": "pip install -r req.txt",
 "command": "make test", "env": {"MODE": "fast"}, "repo": "wizard/app", "ref": "main", "dir": "",
 "files": {"in.txt": "text"}, "files_b64": {"pic.heic": "…"}, "minutes": 15, "network": false (the default; true turns it on),
 "backend": "auto", "node": "", "keep": false, "hours": 8, "session": "", "wait": 120,
 "hold": false, "start_at": 0}
```

`hold: true` puts the run in the queue as `held`: it isn't sent until
`POST /api/runs/{id}/release`. `start_at` (unix seconds, at most 31 days
ahead) holds it until that time, then sends it; a time already past sends it
now. Both at once: it waits for the release. A held run counts toward the
caller's `runs` limit, and can be cancelled. The gateway's `job` refuses
both (it runs jobs now).

`"models": true` (owner only, Workshop's own Docker only, never a node) mounts `WORKSHOP_MODELS` read-only at `/models`. A GPU kind that shares a card with another (`mi50x2` holds `mi50`'s card) counts toward that kind's `WORKSHOP_GPU_SLOTS` while it runs (no cap by default).

**Network is off unless the request says `network: true`** (and the caller's
limits allow it). A run with no network has only loopback inside. Packages
and Forgejo jobs need the network, so they need `network: true`; a request
that leaves it out runs on Workshop's own Docker.

`ports: [7070, 6080]` (workspaces only, at most 4, 1024 to 65535, and
`ports=on` in the caller's limits): the caller reaches those ports through
Workshop at `/api/runs/{id}/port/{port}/<path>` (HTTP and websockets) with
its own key. Workshop gets there through an exec stream into the workspace
(its own static binary, copied in as `/work/.workshop/relay`), not over a
network, so ports work with `network: false` and nothing is published on
Docker. It is no more than exec already allows. Workshop drops the key and
cookies before passing a request on, so the workspace never sees them. Use
through the proxy keeps a workspace from being paused, and wakes a paused
one. B.M.O runs its Godot tests this way, with the network off.

Inside the container: `/work` (`/work/repo` with the repo), the command runs in
the repo folder (or `/work`), `$WORKSHOP_OUT` = `/work/out` comes back as a
`.tar.gz`. `keep: true` makes a workspace; `session` names it.

Leave out `cpus`, `memory_mb` or `gpu` and Workshop picks a worker size: the
CPU worker, or the GPU worker when the request looks like it needs a GPU, and
once more on the GPU worker if a CPU job fails with a GPU error (see
[gpu.md](gpu.md)). `"gpu": "none"` keeps it on the CPU worker.

`"gpu": "auto"` takes the first free GPU in `gpu_order` (else
`WORKSHOP_GPU_ORDER`) that has `vram_mb` free (else `WORKSHOP_GPU_NEED_MB`),
or the CPU when none is free. `"gpu": "codebox/mi50"` names a GPU on another
node (the same as `"node": "codebox", "gpu": "mi50"`); `auto` with a `node`
tries only that node's places. `cpu_order` (or `cpu_node`) says which nodes a
CPU run may go to; `node` wins over it ([nodes.md](nodes.md)).
Unknown kinds or nodes are refused. The run says what was chosen:
`run.spec.gpu` (the kind, empty for the CPU), `run.node` (`local` or a node
name) and `run.gpu_reason` (why). Listings and the history carry `gpu`,
`node` and `gpu_reason` too.
`GET /api/info` shows your `workers`.

## /api

| Call | What |
|---|---|
| `POST /api/runs` | start; `wait` seconds waits for the end (or a ready workspace) |
| `GET /api/runs?since=<unix>&caller=` | runs, newest first, no logs (Overseer) |
| `GET /api/runs/{id}?wait=` | one run, its summary, the log's end, an `out_url` (1 h) |
| `GET /api/runs/{id}/log?offset=&max=` | the log (`X-Log-Size`); `?forge=1` the runner's own log |
| `GET /api/runs/{id}/out` | `/work/out` as `.tar.gz` |
| `POST /api/runs/{id}/cancel` | stop a job, close a workspace |
| `POST /api/runs/{id}/release` | send a held run now (409 if it isn't held) |
| `POST /api/runs/{id}/hold` | take a local run still waiting for room out of line until released (409 once it started or went to Forgejo) |
| `POST /api/runs/{id}/exec` | `{"command", "timeout_seconds"}` → `{exit_code, output}` (workspaces) |
| `PUT /api/runs/{id}/files?path=` / `GET …` | write or read a file under `/work` (workspaces, 64 MB a file) |
| `/api/runs/{id}/port/{port}/<path>` | any method, websockets too: one of the workspace's `ports` (the caller that started it and the owner; not the read key). 409 if the workspace isn't up or didn't ask for that port, 502 if nothing answers there yet |
| `GET /api/nodes` | other PCs that run jobs ([nodes.md](nodes.md)): connected, CPUs used, runs, GPUs. A request's `node` picks one: `auto`, `here` or a name |
| `GET /api/schedules` / `POST /api/schedules` | repeating jobs: a request plus `"at": "03:00"` (Workshop's time zone, `TZ`), with `"days": "mon,fri"` for some days only, or `"every": "6h"` (5m or more). Checked like a job when made; each run is checked again against the caller's limits when it starts; a turn is skipped while the last run still goes. `schedules=N` in a caller's limits (default 2) |
| `POST /api/schedules/{id}/pause`, `/resume`, `/run`, `DELETE /api/schedules/{id}` | pause, resume (next time from now), run now (next time stays), delete (its runs stay in the history) |
| `GET /api/history?q=&log=&state=&kind=&gpu=&caller=&since=&until=&limit=&before=` | the history database: every run ever, newest first, kept after its folder is cleaned up. `log` searches the kept end of logs (not for the read key). Page with `before=<next_before>` |
| `GET /api/history/{id}` | one run from the history, with the end of its log (not for the read key) |
| `GET /api/stats?since=&caller=` | per caller: runs, states, GPU runs, GPU retries, CPU-minutes, average time |
| `GET /api/gpus` | each GPU place: `place`, `node`, `kind`, `where` (`local`, `node:<name>`, `forge:<label>`, or empty with `reach` saying why), `probe`, `reading` (`util`, `vram_used_mib`, `vram_total_mib`, `temp_c`, `age_s`, `busy`), `error`, `free`, `why`, `workshop_runs`, `yours`; plus `order`, `cpu_order` and the free rules. Reads the GPUs now (up to 2 s). The read key may call it |
| `GET /api/callers` | owner only: every caller (`from`: `settings` or `page`; limits, note, `off`, `last_used`, `runs_now`, `problem`), the presets and the apps `waiting` to pair. Never a key |
| `POST /api/callers` | owner only: `{"name", "limits", "defaults", "note"}` → `{caller, key}`; the key is shown this once |
| `PATCH /api/callers/{name}` | owner only: `{"limits"}`, `{"note"}`, `{"off": true\|false}` (dashboard callers only) |
| `POST /api/callers/{name}/rotate`, `DELETE /api/callers/{name}` | owner only: a new key (the old one stops now), or remove the caller |
| `POST /api/pair` | **no key**: an app asks for one, `{"name", "app", "limits"}` → `{code, poll, expires}`. 400 when 5 already wait |
| `GET /api/pair/{poll}` | **no key**: `waiting`, `denied`, `gone`, or once `approved` with `caller`, `key`, `url`, `mcp_url` |
| `POST /api/pairs/{code}/yes` or `/no` | owner only; Yes may carry `{"name", "limits"}` to change them first |
| `GET /api/tests`, `/api/info`, `/api/limits` | named tests, what's offered (the owner also gets every caller's limits and default sizes), your limits |

A local run has `cores_now` and `memory_mb_now` (read every 3 s while it
goes, workspaces included) next to its peaks.

A run has `summary` (one plain line, no hosts or paths) and `link`
(`/runs/<id>`) for posting elsewhere.

## /mcp

Streamable HTTP, JSON answers. Tools: `run_job`, `get_run`, `read_log`,
`list_runs`, `search_history`, `list_gpus`, `schedule_job`, `list_schedules`, `change_schedule`, `cancel_run`, `list_tests`, `workshop_info`, `start_workspace`,
`workspace_exec`, `workspace_write_file`, `workspace_read_file`. The read key
can't use MCP.

## Run gateway (`/v1`)

`run-gateway/1` ([gateway.md](gateway.md)), with the same keys. Ops: `job`
(changes: needs the run scope), `tests`, `limits`. `job` args are strings:
`test`, `command`, `image`, `cpus`, `memory_mb`, `shm_mb`, `gpu`, `packages`
(space-separated), `setup`, `repo`, `ref`, `dir`, `minutes`, `network`
(on/off), `backend`, `title`, `env`/`files`/`files_b64` (JSON objects), or
`spec` (the whole request as JSON). The run's `note` becomes the title.
Limits are checked before the run exists.

The output (JSON) is the result: `workshop_run`, `link`, `summary`, `state`,
`passed`, `exit_code`, `seconds`, `peak_cores`, `peak_memory_mb`,
`image_digest`, `backend`, `runner`, `forge_url`, `out_url` (expires in an
hour) and `log_tail` (the last 64 KB). A job that didn't pass ends `failed`
with the same output. Workspaces aren't on the gateway: use `/api`.

## What goes wrong

- Logs can hold secrets the job printed. `token=`, `key=`, `jt=`, `sig=`,
  `password=` and the like (in links or on their own) and job links are
  blanked before they're stored; anything else isn't.
- `wait` answers early if the client gives up; the run carries on.
