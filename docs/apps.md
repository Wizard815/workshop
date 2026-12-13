# How the apps use Workshop

Each app gets its own key and limits (docs/config.md). Names match the run
gateway's: `titan`, `auto`, `overseer`, `faith_<person>`, `hermes`, `bmo`.
This is what each app's own thread asked for on 2026-12-12.

Runs have no network unless the request says `network: true`, and only a
caller whose limits leave `network` on may ask. The Network column says when
each app turns it on.

| App | Uses it for | How it calls | Network | Suggested limits |
|---|---|---|---|---|
| A.U.T.O | install-test the agent on clean distros; try a plugin or update in a throwaway copy before offering the real fix | gateway, its own op (`sandbox`) | never | `cpus=2,memory_mb=2048,minutes=30,runs=2,network=off,backends=local` |
| T.I.T.A.N | owners only: "try it first" (pull a new image, run its health check), reproduce a triage | gateway | never (a pulled image is pulled by Workshop, not the run) | `cpus=1,memory_mb=1024,minutes=10,runs=1,network=off,backends=local` |
| Overseer | eval and training jobs, export checks, embedding benchmarks; reads every run | gateway + read key (`GET /api/runs?since=`) | only for a job that calls Argos or downloads a model; give that job `network: true` | `cpus=8,memory_mb=32768,minutes=360,runs=2,workspaces=1,hours=24,gpus=mi50\|p4` |
| FAITH | convert files people send, small scripts for a family question | MCP connector, through `Agent.wrap` | never | per person; family: `cpus=1,memory_mb=1024,minutes=5,runs=1,per_hour=6,network=off,images=<convert images>` |
| Hermes / Studio | agent workspaces; one more placement next to Studio's own sandboxes | MCP, `/api` | off unless a profile or agent turns it on (Studio's **Network** picker, `network: "internet"`); its limits must not say `network=off` | `cpus=4,memory_mb=8192,minutes=120,runs=3,workspaces=2,hours=48` |
| benchboard | render videos (`render.mode: workshop`, later) | `/api` | off; the board's New run form has a Network pick. Render jobs (later) need `network: true` to send videos back | `cpus=4,memory_mb=4096,minutes=60` with `shm_mb=1024` and network to the board  |
| B.M.O | its Godot test runs: each run is a workspace from the `bmo-runner` image with two ports (runner API, noVNC live view) that B.M.O reaches through the port proxy; B.M.O keeps its dashboard, steps, screenshots and frame rates | `/api` (workspaces, files, exec, ports) | never (ports work through exec) | `cpus=4,memory_mb=8192,minutes=20,runs=3,workspaces=3,hours=2,network=off,ports=on,images=bmo-runner:*,backends=local` (`hours` at least `BMO_MAX_LIFE`) |
| Radio Tower | posts a run's `summary` and `link`; starts nothing | none | none | no key |

## Rules the apps asked for

- **Network is off by default** for every run; a request turns it on with
  `network: true`, only if the caller's limits allow it.
- **Yes rules stay in the calling app.** A job with the network off and no
  GPU touches nothing in the house. With the network on, a GPU or a forge
  repo, the app asks its own Yes first. Workshop has no Yes of its own.
- **FAITH:** a key per person, never the household view, never the family or
  parents Mattermost chats, no workspaces for kids. No FAITH, family or
  household tokens or env in a job. Job output is untrusted (FAITH's media
  flag). A job never calls back into FAITH.
- **Studio** keeps its own sandboxes so one box still works alone.
- **Logs stay in Workshop.** Posts and Overseer get the summary, numbers and
  a link.

## Not built yet

- An egress filter: "network on" reaches the LAN (Studio's Squid allowlist is
  the model to copy).
- Saving a workspace's `/work` when it ends and restoring it next time.
- Asking Argos to free a GPU (docs/gpu.md).
- An sbx VM backend for real Docker inside a run.
- The callers' side: A.U.T.O's `sandbox` op, T.I.T.A.N's owner action, FAITH's
  connector, benchboard's render mode, an Overseer collector. Built: Studio's
  placement (Hermes Studio `docs/sandbox.md#on-workshop`), benchboard's
  Workshop page, B.M.O's runs.
