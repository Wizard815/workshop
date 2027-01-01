# Workshop agent guide

Workshop starts throwaway containers for apps and AI agents: **jobs** (run
once, give back the log, exit code and `/work/out`) and **workspaces** (stay
up, exec, files, paused when quiet). They run on Workshop's own
Docker (root inside the container so it can enforce cgroups; runs are user-namespaced) or on Forgejo runners. Go 1.24, one module, no build step for the page
(`internal/shop/page.html` is embedded).

| Path | What |
|---|---|
| `cmd/workshop` | startup and shutdown |
| `internal/shop` | runs, limits per caller, both backends, `/api`, `/mcp`, the gateway backend, the page |
| `internal/shop/node.go`, `nodeagent.go` | nodes: the hub's side (`/node/*`, placement) and a node's side (dials the hub, runs on its own Docker) |
| `internal/shop/script.go` | the run script inside every container, and the Forgejo job script |
| `internal/guard` | the filter between the app and its Docker (`workshop guard`): an allowlist of calls, every create and exec checked |
| `internal/docker` | minimal Docker Engine API client (from B.M.O, plus pull, logs, exec, archive out, pause) |
| `internal/forge` | the Forgejo API calls Workshop uses |
| `internal/gateway` | the run gateway (`docs/gateway.md`), **identical** to A.U.T.O, T.I.T.A.N and Overseer |
| `forgejo/workshop-run.yml` | the workflow the tests repo needs |
| `examples/tests` | a tests repo layout: `tests/<name>.yaml` plus its folder |

## Rules

- **Never the host's Docker.** Local runs go only to Workshop's own Docker inside its container (userns-remap: root in a run is an unprivileged id). The app reaches that Docker only through `internal/guard`, which passes the calls Workshop makes and checks every create and exec (no privileged, mounts, host namespaces or extra caps; limits always). A new Docker call or HostConfig field needs a guard change and a guard test. Image builds (stations) are the legacy builder only, tagged `localhost/station/…`, with CPU and memory limits and no keys in the context. No host socket, no host folders in runs.
- **Limits are Workshop's, per key.** Every caller has its own key and limits (`WORKSHOP_KEY_<NAME>`, `WORKSHOP_LIMITS_<NAME>`); Workshop never trusts a caller to say who the person is. Keys are kept as hashes.
- **A caller sees only its own runs.** The owner and the read key see all. Listings carry no logs (they can hold secrets).
- **Runs stay locked down:** all capabilities dropped except what package managers need, `no-new-privileges`, CPU, memory, pids and shm limits, low CPU weight and high OOM score. Files are copied in, never mounted.
- **Tests never bog down the machine:** the total budget and the busy-load check stay.
- **GPUs:** MI50s belong to Argos. Don't give a caller a GPU kind unless Wizard says so (docs/gpu.md).
- **One-off links only for runners.** A job link works for that run until it reports done. Keys never go into logs (`Redact`).
- Keep `internal/gateway` identical across the four apps.
- Secrets in env vars only. Dependencies pinned, at least two weeks old.
- New behaviour gets a test (`go test ./...`), security rules especially. Real Docker: `WORKSHOP_TEST_DOCKER=unix:///var/run/docker.sock WORKSHOP_TEST_IMAGE=alpine:3.20 go test ./...`. Test names: `TestShop_*`, `TestRunner_*`, `TestHTTP_*`, `TestGateway_*`, `TestConfig_*`, `TestDocker_*`.
- Run `gofmt -w .` and `go vet ./...` before committing.

Where the work stands and what is next (2026-12-24): [HANDOFF.md](HANDOFF.md).
