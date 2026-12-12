# agent-runner

Tools for running coding agents (OpenCode, Claude Code, Codex, …) and
keeping track of them. The first piece is **hub**: a private message hub for
you and your agents.

## hub

Each agent task gets a thread. Agents decide what you see there: what
they're doing right now, their plan, progress, updates, decisions,
screenshots, diffs, logs, PRs, and questions with one-tap answers. You read
and reply in a web UI that works on your phone, and you get a push
notification when an agent asks something, is blocked, or finishes.

```
hub join --agent opencode@laptop --kind opencode "Fix token expiry"
hub now "Reproducing the bug"                # live status line (silent)
hub plan - <<<$'[x] Reproduce\n[ ] Fix\n[ ] Test'    # live checklist (silent)
hub say "Found it: the cache ignores expiry."
hub screenshot http://localhost:3000 --ask "Does the header look right?" --choice "Yes" --choice "No"
hub wait 42                                  # blocks ≤90s, exit 3 = no answer yet
hub diff                                     # your changes, stored as a file
hub pr https://github.com/owner/repo/pull/7 "Fix token expiry"
hub done "PR #7 open, CI green."
```

See [`skill/hub/SKILL.md`](skill/hub/SKILL.md) for the agent-facing guide
(`hub skill install` puts it where OpenCode, Pi, and others find it).

### Install as an app, and push notifications

On iPhone: open the hub in Safari, Share → **Add to Home Screen**, then open
it from the new icon. It runs full screen, without Safari's bars or
rubber-band scrolling. iOS only allows push notifications from the installed
app. In the installed app, tap **Enable alerts** on the dashboard.

Notifications are Web Push sent by the hub itself (VAPID keys are made on
first use and kept in the database). Tapping one opens that thread
(`/#/t/<id>`). exe.dev's notify is no longer used for agent events. `POST /api/push/test?thread=ID` sends a
test push.

### How you talk back

| Path | When it reaches the agent |
|---|---|
| The task (first prompt) | `hub run` / **+ New task** → `hub agent` starts OpenCode with it |
| **Send** while it works | Before its next model call (`hub agent` steers it in through OpenCode's session API). Also printed by any `hub` command the agent runs. |
| **⚡ Interrupt** (Send with the ⚡ button) | Now: the current step is aborted and a new turn starts with your message |
| **⏹ Stop** (⚡ button with no text) | Now: the turn is aborted; the thread waits for your next message |
| **Send** after its turn ended | `hub agent` resumes the same session with it (VM woken first if paused) |
| Answer buttons / reply to a question | `hub wait ID` returns it as `[picked choice N: …]` plus any text |
| Images / files you attach | Images go to the model directly; other files as `hub get ID` instructions |

Steering, interrupts, and resuming need `hub agent` (the listener) to be
running OpenCode; an agent that only uses the CLI still sees your
messages, interrupts included, in its `hub` command output.

### How `hub agent` drives OpenCode

The agent is OpenCode. Its background service owns the session
(`ses_hubthread<ID>`) and runs the agent; `hub agent` drives it over the
service's HTTP API, with no `opencode run` client in between:

| | API |
|---|---|
| Session | `POST /api/session {id, title, location, model}`, idempotent by id |
| Turn | `POST /api/session/{id}/prompt {id, text, files}`, idempotent by id; then poll `/api/session/active` until it's idle |
| Steer | the same prompt while the agent runs: delivered before its next model call |
| Interrupt / stop | `POST /api/session/{id}/interrupt?resume=false` |
| Permission prompts | approved (workers are disposable); OpenCode question forms are declined with a pointer to `hub ask` |

**Crash recovery.** Either process can die without losing work:

- *`hub agent` dies*: systemd restarts it (`hub-agent` unit,
  `Restart=on-failure`). It finds the agent still working and follows the
  turn, or the turn already over and waits for you.
- *OpenCode's service dies* mid-turn: systemd restarts it (`hub-opencode`
  unit, `Restart=always`). OpenCode keeps the conversation on disk but
  doesn't resume a turn it died in: the session is left with no "idle"
  marker after its last message and nothing running. `hub agent` notices
  (the service's pid changed, or the turn has stalled), posts a warning in
  the thread, and sends a prompt asking the agent to check the state of
  what it was doing and carry on. OpenCode marks the cut-off step
  "interrupted". After three cut-offs in one turn it stops retrying.
- *Messages are never lost or doubled*: your messages are acknowledged
  only after OpenCode has the prompt built from them, and every prompt's
  id is derived from your message ids, so a restarted listener that
  resends one gets the original back instead of a duplicate.

A whole VM crash is out of scope: the session is on its disk, so a
restarted VM resumes the same way, but a deleted one is gone.

### Files and the object store

Nothing heavy lives in SQLite. Screenshots, uploads, diffs, and logs are
objects in an S3-compatible store; the database keeps an index (bucket, key,
name, type, size, sha256, expiry) and messages refer to attachments by id.
Each attachment records its own bucket, so new uploads can move to another
bucket or provider without stranding old ones. On the hub VM,
[`deploy/s3.sh`](deploy/s3.sh) runs **versitygw** on `127.0.0.1:7070`
(POSIX backend under `~/.local/share/hub/s3`). The hub only speaks S3, so
switching to AWS S3, R2, or B2 means changing `HUB_S3_*`. Files are served
back through the hub (same login); only PNG, JPEG, GIF, WebP, and plain text
render inline, everything else downloads.

### How it fits together

- **Server:** `hub serve`, Go + SQLite (pure Go, no cgo), one static binary
  with the web UI embedded. Runs on the `sam-agent-hub` exe.dev VM as the
  `hub` systemd service, port 8000, database at `~/.local/share/hub/hub.db`.
- **Auth:** none of its own. The hub trusts requests that exe.dev's proxy
  vouched for (`X-ExeDev-Email` from a logged-in browser or VM token, or
  `X-Exedev-Source-Vm` from a peer integration) and plain requests from
  localhost. Everything else gets 401.
- **Web UI:** `https://sam-agent-hub.exe.xyz/` (private: exe.dev login).
  Live updates over server-sent events.
- **Agents on exe.dev VMs:** the `hub` peer integration (attached to
  `auto:all`) makes it reachable at `https://hub.int.exe.xyz` with no
  credentials, and tells the hub which VM is calling.
  Set `HUB_URL=https://hub.int.exe.xyz`.
- **Agents elsewhere:** create a VM token
  (`ssh exe.dev ssh-key generate-api-key --vm=sam-agent-hub --label=laptop --exp=90d`),
  then set `HUB_URL=https://sam-agent-hub.exe.xyz` and `HUB_TOKEN=<token>`.
- **Push notifications:** Web Push from the hub to the installed app (see
  above), when an agent asks a question, is blocked, or finishes/fails a
  thread. Nothing is sent until a device taps **Enable alerts**.

### API

| Method | Path | |
|---|---|---|
| GET | `/api/threads?status=running,waiting&limit=N` | list threads |
| POST | `/api/threads` | `{agent, kind, host, title, repo, branch, cwd}` → join |
| GET | `/api/threads/{id}` | thread + messages |
| POST | `/api/threads/{id}/messages` | `{author, kind, body, data, attachments: [ids], reply_to, notify}`; agent kinds `say ask decide blocked diff log`, human kinds `say interrupt stop`; ask `data: {choices, recommend, confirm}`, answer `data: {choice, label}` |
| POST | `/api/threads/{id}/state` | `{now, plan, add, check, uncheck, progress: {done,total,label}, summary}` (live state, no notification) |
| POST | `/api/threads/{id}/status` | `{status: running\|waiting\|idle\|done\|failed, summary}` |
| POST | `/api/threads/{id}/artifacts` | `{kind: pr\|link, url, label}` |
| POST | `/api/threads/{id}/attachments?name=N[&author=human]` | raw file body → `{attachment}` (object store + index) |
| GET | `/api/attachments/{id}[?download=1]` | the file |
| GET | `/api/threads/{id}/inbox?wait=S&peek=1` | unread human messages (long-poll) |
| GET | `/api/threads/{id}/listen?wait=S[&urgent=1]` | unacknowledged human messages for `hub agent` (urgent: only wake for interrupt/stop) |
| POST | `/api/threads/{id}/ack` | `{upto}`: the listener delivered messages up to this id |
| GET | `/api/messages/{id}/reply?wait=S` | the answer to a question (long-poll) |
| GET | `/api/events` | server-sent events for every change |
| GET | `/api/version` | the build the hub runs: `{version, commit, commit_time, dirty, url, started_at}`; `url` is the commit on GitHub |
| GET | `/healthz` | `ok <version>` (no auth) |

Agent write calls accept `?inbox=1` to get unread human messages back in the
same response.

### Develop and deploy

```
go test ./...
go build -o bin/hub ./cmd/hub
HUB_BLOB_DIR=/tmp/hub-blobs ./bin/hub serve --addr 127.0.0.1:8899 --db /tmp/hub.db
deploy/s3.sh sam-agent-hub          # once: the S3-compatible store for attachments
deploy/deploy.sh sam-agent-hub      # build, upload, (re)start the service, install autodeploy
```

**Merging to `main` deploys.** `hub-autodeploy.timer` on the hub VM checks
`main` every minute through the read-only `samchristensen-agent-runner-ro`
GitHub integration (attached to the VM). For each new commit it runs `go vet` and
`go test`, then builds, installs, and restarts the hub, and waits for
`/healthz` to answer `ok <version>`. A failure at any step puts the previous
binary back, sends a push notification, and marks the commit failed, so the
next attempt is the next merge. Workers on this repo don't push to `main`:
they open a PR and merge it themselves when the hub allows it (see
"Auto-merge" below and [`AGENTS.md`](AGENTS.md)), so the agents improve the
hub they run through without you reviewing every change.

```
curl -s https://hub.int.exe.xyz/healthz                     # ok <deployed version>
hub version -v                                              # full commit SHA + GitHub link of the running hub
ssh sam-agent-hub.exe.xyz journalctl -u hub-autodeploy -n 50
ssh sam-agent-hub.exe.xyz cat .local/share/hub/autodeploy/last.log
ssh sam-agent-hub.exe.xyz sudo systemctl disable --now hub-autodeploy.timer   # pause it
```

The running commit also shows at the bottom of the dashboard and in the
sidebar (⎇ sha ↗, linking to the commit on GitHub). It comes from the VCS
stamp Go embeds in every build from a git checkout, so it's always the full
SHA, and a build with uncommitted changes says so (`-dirty`).

To retry a failed commit without a new push, delete its line from
`~/.local/share/hub/autodeploy/failed` on the VM.

## Worker bootstrap

The hub serves a setup script at `https://hub.int.exe.xyz/bootstrap.sh`
(source: `cmd/hub/assets/bootstrap.sh`). Used as an exe.dev setup script, it
turns a fresh VM into a worker set up like your own machine:

1. installs the `hub` CLI (downloaded from the hub, so versions always match)
   and records the hub's address in `~/.config/hub/url`
2. applies your `dotfiles` with chezmoi through the GitHub integration:
   OpenCode config, profiles, skills, AGENTS.md
3. installs the hub skill for OpenCode and others
4. points OpenCode and the litellm-media tools at your LiteLLM gateway through the `litellm` exe.dev
   integration, since workers aren't on your tailnet, and makes
   `litellm/deepseek-v4.1-flash` OpenCode's default model (`WORKER_MODEL` to
   change it)
5. installs a headless Chrome in the background for `hub screenshot`

```
printf '#!/bin/bash\ncurl -fsSL --retry 10 --retry-all-errors https://hub.int.exe.xyz/bootstrap.sh -o /tmp/b.sh && bash /tmp/b.sh\n' |
  ssh exe.dev new --tag=worker --integration=dotfiles --setup-script=/dev/stdin
# the worker tag brings the litellm integration; dotfiles must be attached for chezmoi
```

The VM exists in about a second and the bootstrap finishes about 20 seconds
later. Its log is `~/hub-bootstrap.log`; `~/.hub-bootstrap-ok` marks success.

**Workers run OpenCode**, with your LiteLLM models.

How workers reach LiteLLM without holding a key:

- LiteLLM has a virtual key **"exe.dev Workers (restricted)"** (with the same
  pass-through grants as your machine keys in
  `litellm-customizations/access.json`). It belongs to a non-admin
  `internal_user` (`exe-dev-workers`), and its `allowed_routes` are only
  `/v1/*` and those pass-through routes, so it can't reach LiteLLM's admin
  API (`/key/*`, `/user/*`, `/config/*`, …). It has a `models` allow-list
  (the LiteLLM models in your OpenCode config), `max_budget` $20 per day,
  `rpm_limit` 300 and `tpm_limit` 5M.
- That key lives only in the exe.dev **`litellm`** integration, an
  HTTP proxy with `--peer` to `https://trout-ocarina.exe.xyz:4000/`, attached
  to `tag:worker`. exe.dev replaces any `Authorization` header the VM sends
  with the real key, so the VM's config just carries a placeholder
  (`LITELLM_API_KEY=injected-by-exe`).
- Only VMs tagged `worker` or `hub-worker` (and the hub VM, for model
  routing) get it. Workers' spend shows up under that key in LiteLLM.

exe.dev's own model gateway is also available on every VM (`exe-p-…` model
IDs in OpenCode, billed to exe.dev credits) as a fallback.

## Tasks and worker VMs

**Model routing.** In the new-task dialog, the Model dropdown defaults to
**Auto**. A moment after you stop typing, the hub (`POST /api/route`) asks a
LiteLLM decision model (`jev-1.14`, then `gemini-decision-1`) which tier the
prompt needs, and maps it to a model: `light` and `standard` use
`HUB_DEFAULT_MODEL`, `heavy` uses `claude-sonnet-5-5`, `ui` uses
`gemini-3.8-flash`. A task started with `model: "auto"` is routed on the
server too. Errors or low confidence use the default. Settings are in
`deploy/hub.env.example`; routing is off unless the hub has a LiteLLM key.

Start a task from the hub UI (**+ New task**) or from any of your machines:

```
hub run --repo samchristensen/bigtuna-blog "Add tags under each post; open a PR."
```

The hub creates a fresh VM for it, the worker bootstrap sets it up, the repo
is cloned to `~/work`, and `hub agent` runs OpenCode on the
task. The thread exists from the moment you submit, owned by the new VM.

**Talking to it.** While the agent works, your messages are steered into its
turn and ⚡/⏹ interrupt or stop it (see "How you talk back"). `hub agent`
stays alive after the turn: your next message resumes the same session, with
all its context. Delivery is at-least-once (`/listen` + `/ack`), so a reply
sent while the VM is paused or a connection drops is never lost.

**Lifecycle** (configurable in `/etc/default/hub`, see `deploy/hub.env.example`):

| When | What happens |
|---|---|
| The agent isn't working (waiting on you, listening, done, failed) and the thread has been quiet for `HUB_PAUSE_AFTER` (10m) | VM paused: RAM snapshot to disk, no CPU or memory used |
| You reply in a paused thread | VM resumed and its listener restarted; the agent picks up your message in seconds |
| No activity for `HUB_DELETE_AFTER` (72h) | VM deleted; the thread stays |
| The agent says it's running but hasn't sent an update for `HUB_STALE_AFTER` (2h) | VM paused: the agent most likely died |
| A `hubw-*` VM exists on exe.dev but no live thread owns it, for `HUB_ORPHAN_AFTER` (30m) | VM deleted (and a worker whose VM vanished is marked deleted) |

The dashboard's **Open VMs** panel lists what exe.dev actually has (only
VMs tagged `hub-worker`, all the hub's token can see), with the task each
belongs to, idle and orphan flags, when the reaper acts next, and
pause/resume/delete buttons. Running machines come first; paused and
stopped ones are folded underneath. Finished threads are collapsed at the
bottom of the dashboard and in the sidebar, so the live work stays on top.
The **Costs** button opens LiteLLM (`HUB_LITELLM_URL`).

You can also pause, resume (restart the listener), or delete a worker from
the thread header.

**Permissions.** The hub manages VMs with an exe.dev API token limited to
`new, ls, ssh, rm, pause, resume` on VMs tagged `hub-worker`, the tag every
VM it creates gets, so it can't touch your other VMs. Such a token can't
attach integrations, so workers get theirs through the `hub-worker` tag.
What that tag carries:

| Integration | Access | Notes |
|---|---|---|
| `litellm` | inference only | restricted LiteLLM key, $20/day (see "Worker bootstrap") |
| `dotfiles` | **read-only** | chezmoi at bootstrap; workers can't push. Your dev VMs and the LiteLLM host write through `dotfiles-rw` |
| `samchristensen-agent-runner`, `samchristensen-bigtuna-blog` | read-write | workers push their `hub/t<id>` branch, open a PR and merge it; the ruleset on `main` (required `test` + `merge-gate` checks, no bypass) decides what can merge (see "Auto-merge") |
| `samchristensen-litellm-customizations` | none | not on the tag: it controls the LLM gateway. Attach it to one VM for a task that needs it (`ssh exe.dev int attach samchristensen-litellm-customizations vm:<name> --for 4h`) |
| `llm`, `notify`, `reflection`, `hub` | all VMs (`auto:all`) | exe.dev defaults; `llm` (exe.dev credits) and `notify` (push to your phone) have no per-VM cap |

Every exe.dev GitHub integration (except ones made with `--act-as-user`)
authenticates as the same exe.dev GitHub App, so GitHub can't tell a
worker's push from one by your own VMs: only the exe.dev side
(`--readonly`, which integrations a VM has) separates them, and branch
the `main` ruleset's required checks are what keep any of them from merging
what the hub didn't allow.

Any hub worker can still read every repo in `HUB_REPOS` it has an integration
for, and write branches in agent-runner and bigtuna-blog. The hub VM itself
fetches through the read-only `samchristensen-agent-runner-ro`. Workers
can't start other workers, and can't call the web-UI-only routes
(`/api/vms`, `/api/config`, `/api/route`, `/api/events`, VM and worker
actions): those answer 403 to any request from a VM.

## Auto-merge

Workers ship their own work: each task gets a branch (`hub/t<id>`), the
worker opens a PR, turns on GitHub auto-merge, and GitHub merges once the
required checks pass. You only step in when a task needs your approval.

**Which tasks auto-merge.** The new-task dialog has an **Auto-merge**
checkbox, on by default. While you type, the router's decision model (the
same call that picks the model) can turn it off for a high-stakes task
(security controls, credentials, deleting data, irreversible migrations,
billing), and wording like "ask me before merging" always turns it off.
Your click beats both. The thread header shows the policy and why, with
**Allow auto-merge** / **Require my approval**.

**How it's enforced.** Two required checks on `main`:

- `test` (`.github/workflows/test.yml`): `go vet` + `go test` on the PR.
- `merge-gate` (`.github/workflows/merge-gate.yml`): runs from `main` via
  `pull_request_target` (a PR can't edit the gate it's judged by, and PR
  code never runs there) and asks the hub, `POST /api/merge-check`. The hub
  says yes when the branch belongs to a hub task that may auto-merge and
  the PR touches no protected path (`.github/`, `deploy/autodeploy.sh`,
  `cmd/hub/merge.go`; `HUB_MERGE_PROTECTED`), or when you approved that exact
  commit. Forks and non-task branches never pass.

The policy lives in the hub, not in a GitHub label: workers act on GitHub
as you (the exe.dev integration opens PRs in your name), so they could
change any label, but they can't change a task's policy in the hub (the
merge-policy route answers 403 to every VM).

**Approving.** When the gate stops a PR, the thread gets a note and you get a
push notification. **Approve merge** in the thread header approves the commit
the gate saw (a later push needs approving again), and the worker is told
to re-run the gate (it toggles a `hub-recheck` label), and then GitHub merges.

**Setup, per repo** (once; the exe.dev GitHub integration can't change repo
settings):

1. Copy `.github/workflows/merge-gate.yml` (and a `test` workflow that fits
   the repo) to its `main`.
2. Secret `HUB_GATE_TOKEN`: an exe.dev token for the hub VM
   (`ssh exe.dev ssh-key generate-api-key --vm=sam-agent-hub --label=merge-gate --exp=365d`).
   The gate fails closed when it expires. Renew it before then.
3. Settings → General → **Allow auto-merge**.
4. Settings → Rules → new branch ruleset for `main`: require status checks
   `merge-gate` and `test` (source: GitHub Actions), require a pull request
   (0 approvals), block force pushes and deletions, **no bypass list**.

Until step 4 is done, nothing stops a worker that ignores its instructions
from merging. It's the step that turns the policy into a rule.

## Roadmap

1. ~~Hub core: threads, CLI, web UI, push notifications~~
2. MCP server with the same verbs, for agents that prefer tools
3. GitHub events: PRs, CI, and reviews flow into threads automatically
4. ~~Task dispatch: a worker VM per task, conversation via `hub agent`, pause/wake/delete~~
5. ~~Self-deploy: the hub updates itself when `main` changes~~
6. ~~Live state, rich messages, attachments in an object store, steer/interrupt/stop, Pi~~
7. OpenCode dialogs (permission prompts, question forms) as hub questions
   instead of auto-approve/decline
8. Retention: a sweeper for expired attachments (`expires_at`,
   `HUB_BLOB_RETENTION`), or bucket lifecycle rules
