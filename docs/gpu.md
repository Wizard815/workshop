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
   didn't size itself. The run's `gpu_reason` says why.
2. Otherwise it runs on the CPU worker. If that job fails and its log shows a
   GPU error, it is started once more on the GPU worker (`retried_as` on the
   first run, `retry_of` on the second). Waiting on the first run waits for
   the retry.

Both only happen for callers whose limits list that GPU, and the sizes are
cut down to the caller's limits. Turn the retry off with `WORKSHOP_GPU_RETRY=off`.
