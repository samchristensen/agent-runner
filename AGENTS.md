# agent-runner: notes for agents

## Open a PR and merge it yourself; merging deploys

**Never push to `main`.** Work on the branch the hub gave you (`hub/t<id>`),
open a PR (`gh pr create`, with `GH_HOST=github.int.exe.xyz` on exe.dev VMs),
report it with `hub pr <url> "<title>"`, and turn on auto-merge
(`gh pr merge --auto --squash --delete-branch`). GitHub merges it when the
required checks pass: `test` (vet + tests) and `merge-gate`, which asks the
hub whether this task may merge on its own. Most tasks may. If the task
needs Sam's approval (he asked, or it touches a protected path like
`.github/`, `deploy/autodeploy.sh` or `cmd/hub/merge.go`), say the PR is
ready and wait: he approves in the hub and you'll be told how to re-run the
gate. Never try to get around `merge-gate`. Your task prompt has the details.

`main` is live. Within about a minute of a merge, the hub VM (`sam-agent-hub`)
fetches it, runs `go vet ./...` and `go test ./...`, builds, restarts the
hub, and checks `/healthz` (`deploy/autodeploy.sh`). If any step fails, the
previous binary stays or is put back, Sam gets a push notification, and that
commit is never retried: a new PR with a fix deploys again.

You are probably running *through* this hub, so:

- Before you open the PR: `go vet ./... && go test ./...` must pass locally.
  Add tests for what you change; the tests are the gate.
- After it merges, confirm the deploy (expect 1–3 minutes):
  ```
  curl -s https://hub.int.exe.xyz/healthz      # "ok <short sha of your commit>"
  hub version -v                               # full SHA, commit time, GitHub link
  ```
  It still shows the old sha after ~5 minutes? Then the deploy failed and was
  rolled back. Say so with `hub blocked`; you can't see the hub VM's logs.
- The hub restarts on every deploy. `hub` commands fail for a second or two
  while it does, so retry once. `hub agent` reconnects on its own and your
  pending messages aren't lost.
- Keep the database schema backward compatible (add columns/tables, don't
  drop or rename them). A rollback runs the old binary on the new database.
- Be careful with `deploy/autodeploy.sh`: it is the thing that recovers from a
  bad deploy. It updates itself only after a deploy has passed its health
  check, but a broken updater means nothing deploys until Sam fixes it by hand.
- Changes to the `hub.service` unit in `deploy/deploy.sh` are not applied
  automatically; ask Sam to run `deploy/deploy.sh sam-agent-hub`.

## Develop

```
go test ./...
go build -o bin/hub ./cmd/hub
HUB_BLOB_DIR=/tmp/hub-blobs ./bin/hub serve --addr 127.0.0.1:8899 --db /tmp/hub.db
```
