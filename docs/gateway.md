# Run gateway (run-gateway/1)

A.U.T.O, T.I.T.A.N and Overseer speak the same small HTTP contract for
"start something and follow it". A caller (another app, Hermes, a script)
starts a run, streams its events, polls it and stops it, with its own key.
It is modelled on the `/v1/runs` API of the Hermes gateway that
[Paperclip](https://github.com/paperclipai/paperclip)'s adapters use (MIT);
only the idea and the shape are taken, no code.

The code is `internal/gateway` (server and Go client), copied unchanged into
each app. Keep the copies identical. Only the backend (what the ops are and
how they run) is the app's own.

## What stays the app's

The gateway adds no powers. Every op is an entry on the app's own list, and
every run still goes through the app's own allowlist and Yes rules:

| App | Ops | What waits for a Yes |
|---|---|---|
| A.U.T.O | `fleet`, `problems`, `machine`, `history`, `look`, `fix` | `fix` is a proposal; it runs after Wizard's Yes (on A.U.T.O's page, or from a caller with the `approve` scope) |
| T.I.T.A.N | `board`, `service`, `fix` | `fix` runs a named action from `services:` and titan-hands' allowlist, after the Yes of an owner (owner page, or a caller with `approve`) |
| Overseer | `status`, `readiness`, `search`, `embed` | nothing changes outside Overseer, so nothing waits; search and embed run as a lookup caller (house sources only, never raw records) |

## Keys

One bearer key per caller, from env vars only (`<APP>` is `AUTO`, `TITAN`
or `OVERSEER`):

```sh
AUTO_GATEWAY_KEY_TITAN=$(openssl rand -hex 24)   # the caller is "titan"
AUTO_GATEWAY_SCOPES_TITAN=read,run,approve       # default: read,run
```

| Scope | Lets the key |
|---|---|
| `read` | list ops and its own runs, follow them, start ops that change nothing |
| `run` | start ops that change something (they still wait for a Yes) |
| `approve` | answer the Yes or No of its own waiting runs |

With no keys set the app has no gateway: every `/v1/` path answers 404.
Keys under 24 characters stop the app at start. Only a hash is kept. A
caller only ever sees its own runs; another caller's run is a 404.

## Endpoints

All take `Authorization: Bearer <key>`.

| Method and path | What |
|---|---|
| `GET /v1/ops` | `{contract, app, caller, ops: [{name, title, changes, args}]}` |
| `POST /v1/runs` | start: `{op, args, note, by}` → `202` run. `Idempotency-Key` header optional |
| `GET /v1/runs?status=active` | this caller's last 100 runs (`status` optional) |
| `GET /v1/runs/{id}` | poll one run |
| `GET /v1/runs/{id}/events` | SSE stream; replays from `Last-Event-ID` (or `?after=`), ends after the last event |
| `POST /v1/runs/{id}/stop` | stop it; the answer shows the end state |
| `POST /v1/runs/{id}/approval` | `{choice: "yes"\|"no", by}`, needs `approve` |

`note` is why, in a sentence, for whoever says Yes. `by` is the person on
the caller's side (T.I.T.A.N sends the signed-in owner's name). Args are
strings; an arg the op doesn't list is refused.

A run:

```json
{"object": "run", "run_id": "run_…", "app": "auto", "caller": "titan",
 "op": "fix", "args": {"machine": "nas", "action": "restart_service", "target": "plex", "why": "…"},
 "changes": true, "status": "waiting_for_approval",
 "approval": {"id": "p_…", "text": "Run restart_service plex on nas. Why: …", "where": "http://…/"},
 "created_at": 1764892800000, "updated_at": 1764892801000, "last_event": "approval.request"}
```

Statuses: `queued`, `running`, `waiting_for_approval`, `stopping`, then one
of `completed`, `failed`, `cancelled`, `interrupted`. A finished run has
`output`, and `error: {code, message}` if it didn't complete.

## Events

```
id: 3
event: approval.request
data: {"seq":3,"event":"approval.request","run_id":"run_…","at":1764892801000,"data":{"approval":{…}}}
```

`run.queued`, `run.started`, `run.progress` (`text`), `approval.request`
(`approval`), `approval.resolved` (`yes`, `by`), `run.stopping`, then one of
`run.completed` (`output`), `run.failed`, `run.cancelled`,
`run.interrupted` (`error`). A comment line goes out every 15 s to keep the
connection open. A run keeps its last 500 events.

## Errors

`{"error": {"code": "…", "message": "…"}}`.

| HTTP | Code | When |
|---|---|---|
| 401 | `unauthorized` | no key or an unknown key |
| 403 | `forbidden` | the key lacks the scope |
| 404 | `unknown_op`, `run_not_found` | not on the list, or not this caller's run |
| 400 | `bad_args` | missing or unknown arg, unknown machine or service |
| 403 | `not_allowed` | the app's allowlist says no |
| 409 | `idempotency_key_conflict` | same key, different request |
| 409 | `run_not_waiting` | a Yes for a run that isn't waiting |
| 429 | `too_many_runs` | 8 unfinished runs for this caller |

Run errors: `refused` (someone said No, or nobody answered in time;
status `cancelled`), `stopped` (`cancelled`), `timeout` (24 h, `failed`),
`shutdown` (`interrupted`), `not_allowed`, `failed`.

## What goes wrong

- **Runs live in memory.** After the app restarts, old run ids are 404 and
  unfinished runs were `interrupted`. The app's own records (A.U.T.O
  proposals and jobs, T.I.T.A.N's action log) stay.
- **Stopping a waiting fix takes the offer back.** Stopping after the Yes
  doesn't undo a fix that already ran.
- **`approve` is the person's Yes.** Give it only to a caller that asks a
  person first and sends their name in `by` (T.I.T.A.N's A.U.T.O section,
  owners only). Without it, the Yes happens on the app's own page.
- **Behind a proxy**, turn off response buffering for
  `/v1/runs/*/events` or events arrive in bursts.
