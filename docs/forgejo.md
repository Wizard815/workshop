# Forgejo runners and the tests repo

Forgejo has no plugins, so Workshop sits next to it and drives it through the
API. Nothing in Forgejo is changed.

1. Make a private repo, e.g. `wizard/workshop-tests` (layout:
   [examples/tests](../examples/tests)).
2. Copy [`forgejo/workshop-run.yml`](../forgejo/workshop-run.yml) into it as
   `.forgejo/workflows/workshop-run.yml`.
3. Make a token for Workshop that can read the repo and start its workflows
   (`write:repository`), and set `FORGE_URL`, `FORGE_TOKEN`,
   `WORKSHOP_TESTS_REPO`.
4. Map runner labels: `WORKSHOP_FORGE_RUNNERS=cpu=ubuntu-latest,p4=gpu`.

## How a job goes

1. Workshop builds the run's files (scripts, the repo archive, your files)
   and dispatches `workshop-run.yml` with the image, container options
   (`--cpus`, `--memory`, `--shm-size`, devices) and a one-off `job_url`.
2. A runner with that label takes it. The job fetches `run.sh` and `in.tar`
   from Workshop, runs, and posts back the log, `/work/out` and the exit code.
   The link stops working once it has reported done.
3. Workshop follows the Forgejo run. If it ends without reporting, the run
   fails with a link to it. If no runner takes it within
   `WORKSHOP_QUEUE_WAIT`, it times out.
4. With Forgejo v16 or newer, Workshop also keeps the runner's own log
   (`/api/runs/{id}/log?forge=1`) and can cancel the job.

The job needs no secrets and no checkout; Workshop fetches repos with its
own token and sends them in.

## What goes wrong

- **404 on dispatch:** the workflow file isn't on `WORKSHOP_TESTS_REF` of the
  tests repo, or the token can't see it.
- **The runner can't reach Workshop:** `WORKSHOP_PUBLIC_URL` must be an
  address the job containers can open (on `ai_net`: `http://workshop:8175`).
- **Runner config:** keep `privileged: false` and `valid_volumes: []` in the
  runner's config, so a job can't mount host folders. Only Workshop should
  hold a token that starts this workflow; anyone who can start it picks the
  container options.
- **forgebot-2 uses the host Docker.** A GPU job there runs on Unraid's
  Docker, not Workshop's. Only give GPU kinds to callers you trust.
- Images without `curl` or `wget` need the network to install `curl` first.
