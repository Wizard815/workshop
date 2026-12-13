# Settings

All settings are env vars (put them in `.env`). Keys: `openssl rand -hex 24`
(24 characters or more, or Workshop won't start).

| Variable | Default | What |
|---|---|---|
| `WORKSHOP_TOKEN` | (required) | your key: everything, and the dashboard login |
| `WORKSHOP_READ_TOKEN` | | read-only key (Overseer): all runs, no starting |
| `WORKSHOP_PUBLIC_URL` | `http://localhost:8175` | how runners and links reach Workshop |
| `WORKSHOP_ADDR` | `:8175` | listen address |
| `WORKSHOP_DATA` | `/data` | runs, logs, `/work/out` files |
| `WORKSHOP_DOCKER_HOST` | set in the image | Workshop's own Docker; empty = Forgejo only |
| `WORKSHOP_TOTAL_CPUS`, `WORKSHOP_TOTAL_MEMORY_MB` | `4`, `8192` | room for all local runs together; more waits in a queue. The memory is also the hard ceiling of the runs' cgroup |
| `WORKSHOP_MAX_CPUS`, `WORKSHOP_MAX_MEMORY_MB` | none | the most one run may ask for, the owner included |
| `WORKSHOP_DOCKER_CPUS`, `WORKSHOP_DOCKER_MEMORY` (compose) | `WORKSHOP_TOTAL_CPUS`, `10g` | the whole container's cap: runs plus Workshop itself |
| `WORKSHOP_CPUSET` (compose), `WORKSHOP_SELF_CPUS` | any, `1` | host CPUs Workshop may use. At boot it keeps the first `WORKSHOP_SELF_CPUS` for the app and its Docker and pins every run to the rest |
| `WORKSHOP_BUSY_LOAD` | `0.8` | load per core above which local runs wait; `0` = off |
| `WORKSHOP_IMAGE`, `WORKSHOP_CPUS`, `WORKSHOP_MEMORY_MB`, `WORKSHOP_MINUTES`, `WORKSHOP_HOURS` | `debian:bookworm-slim`, 1, 1024, 15, 8 | the CPU worker: defaults for what a request leaves out (kept within a caller's limits) |
| `WORKSHOP_GPU`, `WORKSHOP_GPU_CPUS`, `WORKSHOP_GPU_MEMORY_MB`, `WORKSHOP_GPU_SHM_MB` | none, 4, 8192, 2048 | the GPU worker: what a request gets when it names no GPU but looks like it needs one (cuda, rocm, torch.cuda, `-ngl`, ...). Only for callers whose limits list that GPU |
| `WORKSHOP_GPU_RETRY` | `on` | a job that named no GPU, ran on the CPU worker and failed with a GPU error ("No CUDA GPUs are available", `hipErrorNoDevice`, ...) is started once more on the GPU worker; waiting on the first run gives the retry's answer (`retried_as`, `retry_of`) |
| `TZ` | container's | the time zone for schedules' `at` times, e.g. `America/Detroit` |
| `WORKSHOP_DEFAULTS_<NAME>` | | a caller's own worker size: `cpus=0.5,memory_mb=512,image=...,minutes=5,gpu=p4\|none`. Must fit its limits |
| `WORKSHOP_DATA` (files) | | `runs/<id>/` per run (run.json, output.log, out.tar.gz; the newest `WORKSHOP_KEEP_RUNS`) and `history.db` (SQLite: every run, plus the last 400 log lines; rebuilt from the folders if lost) |
| `WORKSHOP_MAX_MINUTES` | `360` | longest job for anyone |
| `WORKSHOP_IDLE_PAUSE` | `10m` | a quiet workspace is paused after this (use through the port proxy counts as use) |
| `WORKSHOP_RELAY_BIN` | Workshop itself | the static binary copied into a workspace with `ports` as `/work/.workshop/relay`. A cgo build won't start in most images; the run then fails and says so |
| `WORKSHOP_QUEUE_WAIT` | `2h` | how long a Forgejo job may wait for a runner |
| `WORKSHOP_MAX_IN_MB`, `WORKSHOP_MAX_OUT_MB` | `512`, `1024` | files into a run (repo + files), and `/work/out` back |
| `WORKSHOP_KEEP_RUNS` | `500` | finished runs kept on disk |
| `WORKSHOP_GPUS` | | how each GPU kind is passed in: `mi50=/dev/kfd+/dev/dri+seccomp+gid:44,p4=nvidia` |
| `WORKSHOP_LOCAL_GPUS` | | kinds Workshop's own Docker has (needs the devices in compose) |
| `FORGE_URL`, `FORGE_TOKEN` | | Forgejo, and a token that reads the tests repo and starts workflows |
| `WORKSHOP_TESTS_REPO`, `WORKSHOP_TESTS_REF` | , `main` | the tests repo (`owner/name`) |
| `WORKSHOP_WORKFLOW` | `workshop-run.yml` | the workflow file in it |
| `WORKSHOP_FORGE_RUNNERS` | `cpu=ubuntu-latest` | runs-on label for CPU jobs and for each GPU kind |
| `WORKSHOP_OPEN` | | `1` = no login (local demo only) |

## Callers

One key per app or person. The name is the part after `WORKSHOP_KEY_`, in
lower case, and it is what the dashboard, Overseer and Radio Tower show.

```sh
WORKSHOP_KEY_TITAN=…
WORKSHOP_LIMITS_TITAN=cpus=1,memory_mb=1024,minutes=10,runs=1,network=off,backends=local
```

| Limit | Default | What |
|---|---|---|
| `cpus`, `memory_mb` | 1, 1024 | the most one run may ask for |
| `gpus` | none | GPU kinds it may use, `mi50\|p4` |
| `runs` | 1 | runs going at once (jobs and workspaces) |
| `per_hour` | no limit | runs started in any hour |
| `minutes` | 15 | longest job |
| `workspaces` | 0 | workspaces at once (0 = jobs only) |
| `hours` | 8 if workspaces | longest workspace |
| `images` | `*` | image globs, `\|`-separated; `*` matches slashes too |
| `network` | on | whether its requests may turn the network on (`network: true`). Runs have no network unless the request asks; `off` means it never may |
| `backends` | `local\|forge` | where its runs may go |
| `ports` | off | `on` lets its workspaces serve `ports` (reached only through the port proxy, with its own key). Works with `network=off` |

What goes wrong: a limit with a typo stops Workshop at start, and says which.
Two callers with the same key stop it too.
