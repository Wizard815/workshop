# Stations

A station is an app built from a forge repo and run on Workshop: pick a repo
and a branch, Workshop builds the Dockerfile, runs the image, and removes it
when the run ends. Use the **Station** button, or send a run to `/api/runs`:

```json
{"repo": "wizard/myapp", "ref": "my-branch", "build": "Dockerfile",
 "keep": true, "hours": 4, "minutes": 30, "cpus": 2, "memory_mb": 4096,
 "ports": [8070], "preview": 8070, "settings": "myapp"}
```

- **What starts:** the image's `ENTRYPOINT` and `CMD`, or `command` if given.
  The image needs `/bin/sh`.
- **Ports:** leave `ports` out to use the image's `EXPOSE` (1024 and up,
  less Docker's own 2375 and 2376). The lowest gets the web page.
- **Keys:** give a station its own key for any app it calls. B.M.O, for one,
  ends every run under its Workshop key when it starts.
- **Mirrors:** a mirrored repo is synced before the build.
- **Limits:** the build and the run get the run's CPUs and memory; `minutes`
  is the build's time limit and then the setup's. The build gets the repo
  only, never keys or settings. It may use the network unless the caller has
  `network=off`.
- **Only here:** not on nodes or Forgejo runners.

## Web page

`preview` serves one port of the workspace on a port of Workshop's own, from
`WORKSHOP_PREVIEW_PORTS`, so the app's paths and login work. The run's
`preview_port` says which. Workshop asks for no key there: **anyone who can
reach the port reaches the app**, so give the app its own login. Workshop's
own login cookie is never passed to the app.

## Saved settings

Put `NAME=value` lines in `<data>/settings/<name>.env` and ask for
`"settings": "<name>"`. The variables are set in the run. They are not stored
with the run, but the app and anyone who may exec in the run can read them,
and an app that prints them puts them in the log.

## Other callers

The owner may do all of this. Other callers need it in their limits:
`build=on`, `preview=on`, `settings=myapp|other` (with `ports=on`,
`workspaces=1` or more).

## Limits of this

Builds use Docker's legacy builder (`version=1`), which Docker has deprecated.
It is used because its steps are plain containers with the run's limits.
