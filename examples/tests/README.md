# Workshop tests repo

Make a repo on the forge (e.g. `wizard/workshop-tests`) with:

- `.forgejo/workflows/workshop-run.yml`: copy `forgejo/workshop-run.yml`.
- `tests/<name>.yaml`: one named test each (see `smoke.yaml`).
- `tests/<name>/`: that test's files and data. The job runs in this folder.

Set `WORKSHOP_TESTS_REPO` to it. Workshop's `FORGE_TOKEN` needs read on the
repo and write to start workflows. Big data: keep repos small (Workshop
sends at most `WORKSHOP_MAX_IN_MB`, 512 MB by default, into a run).
