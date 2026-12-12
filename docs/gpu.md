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

Where a kind runs: `WORKSHOP_LOCAL_GPUS` (Workshop's own Docker, with the
devices in compose) or `WORKSHOP_FORGE_RUNNERS` (a runner label).

## MI50s belong to Argos

Argos owns the MI50s and their VRAM. A Workshop job on an MI50 would fight
Argos's models unless Argos frees the card first, and Wizard's rule is that
GPUs are freed only through Argos. Workshop does not do that yet. So:

- Give MI50 kinds only to the owner (and Overseer, if Wizard says so).
- Before a GPU job, free the card in Argos (unload, or a hold), and load the
  model again after.

Not built: Workshop asking Argos to free a card before a GPU job and give it
back after. Benchboard and ComfyUI stay on Argos for their GPU work.

## Not tested

GPUs inside rootless Docker have not been tried on real hardware. The
device files must be readable by the rootless user's mapped groups.
