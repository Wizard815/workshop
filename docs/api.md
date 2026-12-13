# API

Every call takes `Authorization: Bearer <key>`. A caller sees only its own
runs (the owner and the read key see all).

## A request

Same fields everywhere (`POST /api/runs`, MCP `run_job`, gateway `job`'s `spec`):

```json
{"test": "smoke", "title": "…", "image": "debian:bookworm-slim", "cpus": 2, "memory_mb": 2048,
 "shm_mb": 1024, "gpu": "", "packages": ["curl"], "setup": "pip install -r req.txt",
 "command": "make test", "env": {"MODE": "fast"}, "repo": "wizard/app", "ref": "main", "dir": "",
 "files": {"in.txt": "text"}, "files_b64": {"pic.heic": "…"}, "minutes": 15, "network": false,
 "backend": "auto", "keep": false, "hours": 8, "session": "", "wait": 120,
 "hold": false, "start_at": 0}
```

`ports` (workspaces only, up to 4): ports inside the workspace its caller
can reach at `/api/runs/{id}/port/{port}/…`, HTTP and websockets. Workshop
gets there through an exec stream (its own static binary, copied in as
`/work/.workshop/relay`), not a network, so it works with `network: false`.
It is no more than exec already allows. Workshop's key and cookies are
taken off before the request goes in. B.M.O uses it for its runner API and
the noVNC live view.

`hold: true` puts the run in the queue as `held`: it isn't sent until
`POST /api/runs/{id}/release`. `start_at` (unix seconds, at most 31 days
ahead) holds it until that time, then sends it; a time already past sends it
now. Both at once: it waits for the release. A held run counts toward the
caller's `runs` limit, and can be cancelled. The gateway's `job` refuses
both (it runs jobs now).

Inside the container: `/work` (`/work/repo` with the repo), the command runs in
the repo folder (or `/work`), `$WORKSHOP_OUT` = `/work/out` comes back as a
`.tar.gz`. `keep: true` makes a workspace; `session` names it.

Leave out `cpus`, `memory_mb` or `gpu` and Workshop picks a worker size: the
CPU worker, or the GPU worker when the request looks like it needs a GPU, and
once more on the GPU worker if a CPU job fails with a GPU error (see
[gpu.md](gpu.md)). `"gpu": "none"` keeps it on the CPU worker.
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
| `ANY /api/runs/{id}/port/{port}/{path}` | a workspace's listed port (owner of the run or the owner key; not the read key); wakes a paused workspace |
| `PUT /api/runs/{id}/files?path=` / `GET …` | write or read a file under `/work` (workspaces) |
| `GET /api/schedules` / `POST /api/schedules` | repeating jobs: a request plus `"at": "03:00"` (Workshop's time zone, `TZ`), with `"days": "mon,fri"` for some days only, or `"every": "6h"` (5m or more). Checked like a job when made; each run is checked again against the caller's limits when it starts; a turn is skipped while the last run still goes. `schedules=N` in a caller's limits (default 2) |
| `POST /api/schedules/{id}/pause`, `/resume`, `/run`, `DELETE /api/schedules/{id}` | pause, resume (next time from now), run now (next time stays), delete (its runs stay in the history) |
| `GET /api/history?q=&log=&state=&kind=&gpu=&caller=&since=&until=&limit=&before=` | the history database: every run ever, newest first, kept after its folder is cleaned up. `log` searches the kept end of logs (not for the read key). Page with `before=<next_before>` |
| `GET /api/history/{id}` | one run from the history, with the end of its log (not for the read key) |
| `GET /api/stats?since=&caller=` | per caller: runs, states, GPU runs, GPU retries, CPU-minutes, average time |
| `GET /api/tests`, `/api/info`, `/api/limits` | named tests, what's offered (the owner also gets every caller's limits and default sizes), your limits |

Live runs carry `now_cores` and `now_memory_mb` (read every 3 s, workspaces
too) next to `peak_cores` and `peak_memory_mb`. Listings also carry
`session` and `ports`.

A run has `summary` (one plain line, no hosts or paths) and `link`
(`/runs/<id>`) for posting elsewhere.

## /mcp

Streamable HTTP, JSON answers. Tools: `run_job`, `get_run`, `read_log`,
`list_runs`, `search_history`, `schedule_job`, `list_schedules`, `change_schedule`, `cancel_run`, `list_tests`, `workshop_info`, `start_workspace`,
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
- A port only answers once the app inside listens on `127.0.0.1` or all
  addresses; until then you get a 502 that says nothing answered.
- If Workshop was built with cgo, the relay needs shared libraries and a
  workspace with ports fails to start with a message saying so. The image
  builds it static.
- `wait` answers early if the client gives up; the run carries on.
