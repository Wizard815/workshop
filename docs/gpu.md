# GPUs

`WORKSHOP_GPUS` says how each GPU kind gets into a container:

```sh
WORKSHOP_GPUS=mi50=/dev/kfd+/dev/dri+seccomp,p4=nvidia
```

- AMD (ROCm): `/dev/kfd` and `/dev/dri`. On Workshop's own Docker the run
  joins the groups that own those files (read from the host, since the
  render group's number differs per machine). On a Forgejo runner, add
  `gid:<n>` (from `stat -c %g /dev/dri/renderD128` on that host).
  `seccomp` adds `seccomp=unconfined`, which HIP often needs.
  `HSA_OVERRIDE_GFX_VERSION` is not needed on gfx906.
  Pick cards with `HIP_VISIBLE_DEVICES` in `env`.
- NVIDIA: `nvidia` asks the NVIDIA runtime for the GPUs (needs the toolkit
  where the job runs). Never tested on real hardware.
- PyTorch wants `shm_mb` of 8192 or more.
- One card only: list its own files instead of all of `/dev/dri`, e.g.
  `mi50=/dev/kfd+/dev/dri/card3+/dev/dri/renderD130+seccomp` passes MI50 #2
  and nothing else (jobs and workspaces alike). Workshop adds no GPU env
  vars, so Vulkan sees just that card.

Where a kind runs: `WORKSHOP_LOCAL_GPUS` (Workshop's own Docker, with the
devices in compose) or `WORKSHOP_FORGE_RUNNERS` (a runner label).

## Places and nodes

A place is a GPU kind on a machine (a node): `mi50` is this machine (the
hub), `codebox/mi50` is codebox. `cpu` and `codebox/cpu` are CPU places.
Another machine is reached as a connected node ([nodes.md](nodes.md):
`"gpu": "codebox/mi50"` is `"node": "codebox", "gpu": "mi50"`), or else
through a runner label for it in `WORKSHOP_FORGE_RUNNERS`:
`codebox/mi50=codebox-gpu-1,codebox/cpu=codebox-cpu`. A connected node wins
over its label; the label is used while the node is away. A label with no
node in front counts as this machine. A named node that is neither is "not
connected" and is skipped. Workspaces run here or on a connected node, never
on a runner label; ports only here.

## gpu: "auto"

`"gpu": "auto"` (or `"gpu"`) takes the first free place in order: the
request's `gpu_order` (e.g. `["mi50", "p4"]`), else `WORKSHOP_GPU_ORDER`
(unset: this machine's kinds, then runner labels on other nodes, then
connected nodes' GPUs). With `"node"` set, only that node's places count.
Only places the caller's `gpus=` allow and that this run can reach count.
If none is free, the run goes on the CPU. It never waits and never fails for
that. The run's `gpu_reason` says what Workshop saw, for example:

- `auto: p4 busy: util 100%; mi50 free (util 0%, 31.9 GiB free, 30 C)`
- `auto: p4 busy: util 100%; mi50 busy: util 90%; codebox/mi50 free (node reports not busy) → running on codebox`
- `auto: no GPU free (mi50 busy: util 64%; p4 busy: util 100%), running on CPU`

When the free GPU is on another node, the whole run goes there.

A place is reachable when this run can get there: on a connected node that
is the node's rules (online, has that kind, fits its CPUs and memory, the
caller's `nodes=` allow it, no ports). It is free when all of these hold:

- A connected node is online and doesn't say it is busy. With no probe for
  it that is enough: "node reports not busy".
- Otherwise it has a probe in `WORKSHOP_GPU_PROBE`. No probe: never free for
  auto (naming it, `"gpu": "p4"`, still works).
- Util is at most `WORKSHOP_GPU_FREE_UTIL` (sysfs: the highest of 3 samples
  300 ms apart).
- Free VRAM is at least the run's `vram_mb` (or `WORKSHOP_GPU_NEED_MB`). A
  status probe has no totals, so there it is VRAM in use at most
  `WORKSHOP_GPU_STATUS_MAX_MIB`, and the service must not call it busy.
- It is cooler than `WORKSHOP_GPU_MAX_TEMP` (skipped if it can't be read).
- Only if `WORKSHOP_GPU_SLOTS` is above 0: fewer than that many of
  Workshop's own live runs are on the card (kinds sharing a card, like
  `mi50x2` and `mi50`, count together). The default is 0: cards are shared
  by runs and apps, and only util, VRAM, temperature and status decide.
- A status reading is at most 60 s old.

Probes:

- `sysfs:<pci address>`: an AMD card on this machine, read from
  `/sys/bus/pci/devices/<address>` (busy percent, VRAM, hwmon temperature).
- `status:<id>`: a GPU in the JSON at `WORKSHOP_GPU_STATUS_URL`
  (`{"time", "age_s", "gpus": [{"id", "util", "vram_mib", "busy"}]}`). No URL
  set: unknown, so not free.
- `status:<url>#<id>`: the same from another node's own service.

Each probe gives up after 2 s.

```sh
WORKSHOP_GPU_ORDER=p4,mi50
WORKSHOP_GPU_PROBE=mi50=sysfs:0000:b1:00.0,p4=status:nvidia
WORKSHOP_GPU_STATUS_URL=http://192.168.20.5:8071/gpu.json
```

Argos already steps around VRAM other apps hold, so Workshop only stays off
busy cards. MI50 #1 has no probe and isn't in the order, so auto never takes it.

`GET /api/gpus` (and MCP `list_gpus`) shows each place, connected nodes'
too, where it runs (`local`, `node:<name>`, `forge:<label>`), its probe, a
live reading, and whether it is free and why.

## CPU places

A CPU run goes to the request's `node`, else the first place in its
`cpu_order` (or `cpu_node`), else `WORKSHOP_CPU_ORDER`, that it can reach.
`WORKSHOP_CPU_ORDER` defaults to `local`, or with nodes to none: the place
with the most room ([nodes.md](nodes.md)). A run that needs a GPU goes where
its GPU is, whatever the CPU order says: if the CPU pick is here but the first
free GPU is on codebox, the whole run goes to codebox.

## MI50s belong to Argos

Argos owns the MI50s and their VRAM. A Workshop job on an MI50 would fight
Argos's models unless Argos frees the card first, and Wizard's rule is that
GPUs are freed only through Argos. Workshop does not do that yet. So:

- Give MI50 kinds only to the owner (and Overseer, if Wizard says so).
- Before a GPU job, free the card in Argos (unload, or a hold), and load the
  model again after.

Not built: Workshop asking Argos to free a card before a GPU job and give it
back after. L.A.B (the benchboard) and ComfyUI stay on Argos for their GPU work.

## Not tested

Local GPUs have not been tried on real hardware. Runs are user-namespaced
(userns-remap), so the device files must be readable by the run's mapped ids.

## The GPU worker

A request can name a GPU (`"gpu": "p4"`), say `"gpu": "none"`, or leave it out.
Left out, Workshop picks:

1. If the request looks like it needs a GPU (its image, command, setup or
   packages mention cuda, rocm, nvidia-smi, torch.cuda, `-ngl`, vllm, ...), it
   runs on the GPU worker: `WORKSHOP_GPU` with `WORKSHOP_GPU_CPUS`,
   `WORKSHOP_GPU_MEMORY_MB` and `WORKSHOP_GPU_SHM_MB` for whatever the request
   didn't size itself. The run's `gpu_reason` says why. `WORKSHOP_GPU=auto`
   takes the first free GPU instead, and the CPU worker if none is free.
2. Otherwise it runs on the CPU worker. If that job fails and its log shows a
   GPU error, it is started once more on the GPU worker (`retried_as` on the
   first run, `retry_of` on the second). Waiting on the first run waits for
   the retry.

   With `WORKSHOP_GPU=auto` (or a run that asked for `auto`), the retry takes
   the first free GPU; if none is free there is no retry, and the first
   run's note says why.

Both only happen for callers whose limits list that GPU, and the sizes are
cut down to the caller's limits. Turn the retry off with `WORKSHOP_GPU_RETRY=off`.
