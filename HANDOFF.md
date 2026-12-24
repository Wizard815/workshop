# Handoff: workshop

For any model or person picking this repo up without the earlier chats. Written 2026-12-24. Code and docs in this repo win over this page when they differ.

Throwaway containers for apps and agents.

## Read first
- `AGENTS.md`: layout and rules.
- `docs/apps.md`, `docs/nodes.md`, `docs/gpu.md`.
- Handoff share: `memory/infra.md`.

## Where things stand
- Work on `main`. GitHub's default branch is still an old `claude/` branch; Wizard has to switch it in the repo settings.
- API keys are made on the dashboard (PR 1, merged).

## Next steps
- Try a node on a second real PC.
- Check that the live copy has PR 1.

## Build and check
- `gofmt -w . && go vet ./... && go test ./...`.

## Don't
- Don't change routes Hermes Studio, B.M.O or L.A.B use without changing them there too.
- Don't turn a run's network on by default.
- Don't put addresses, hostnames, logins, people's names or keys in this repo. Secrets live in environment files on the servers; docs name the variable only.
- Don't deploy, restart or change live settings without Wizard's OK. Tag the running image first so there is a way back.

## The rest of the notes
The full handoff (all systems, live paths, per-topic notes, project memory) is on the homelab NAS share: `HomeLab/handoff/START-HERE.md`. It isn't in this repo because it holds private details.
