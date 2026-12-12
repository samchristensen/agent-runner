# agent-runner

Tools for running coding agents (OpenCode, Pi, Claude Code, Codex, …) and
keeping track of them. The first piece is **hub**: a private message hub for
you and your agents.

## hub

Each agent task gets a thread. Agents post updates, ask you questions, and
attach PRs and links with the `hub` CLI. You read and reply in a web UI that
works on your phone, and you get a push notification when an agent asks
something or finishes.

```
hub join --agent opencode@laptop --kind opencode "Fix token expiry"
hub say "Found it: the cache ignores expiry."
hub ask "Migrate now or keep the shim?"     # -> question #42
hub wait 42                                  # blocks ≤90s, exit 3 = no answer yet
hub pr https://github.com/owner/repo/pull/7 "Fix token expiry"
hub done "PR #7 open, CI green."
```

Your replies reach the agent in the output of its next `hub` command (or
through `hub wait` / `hub inbox`). See [`skill/hub/SKILL.md`](skill/hub/SKILL.md)
for the agent-facing guide; install it as a skill in your agent of choice.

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
- **Push notifications:** through exe.dev's `notify` integration, when an
  agent asks a question or finishes/fails a thread.

### API

| Method | Path | |
|---|---|---|
| GET | `/api/threads?status=running,waiting&limit=N` | list threads |
| POST | `/api/threads` | `{agent, kind, host, title, repo, branch, cwd}` → join |
| GET | `/api/threads/{id}` | thread + messages |
| POST | `/api/threads/{id}/messages` | `{author: agent\|human, kind: say\|ask, body, reply_to}` |
| POST | `/api/threads/{id}/status` | `{status: running\|waiting\|done\|failed, summary}` |
| POST | `/api/threads/{id}/artifacts` | `{kind: pr\|link, url, label}` |
| GET | `/api/threads/{id}/inbox?wait=S&peek=1` | unread human messages (long-poll) |
| GET | `/api/messages/{id}/reply?wait=S` | the answer to a question (long-poll) |
| GET | `/api/events` | server-sent events for every change |

Agent write calls accept `?inbox=1` to get unread human messages back in the
same response.

### Develop and deploy

```
go test ./...
go build -o bin/hub ./cmd/hub
./bin/hub serve --addr 127.0.0.1:8899 --db /tmp/hub.db --notify-url off
deploy/deploy.sh sam-agent-hub      # build, upload, (re)start the service
```

## Worker bootstrap

The hub serves a setup script at `https://hub.int.exe.xyz/bootstrap.sh`
(source: `cmd/hub/assets/bootstrap.sh`). Used as an exe.dev setup script, it
turns a fresh VM into a worker set up like your own machine:

1. installs the `hub` CLI (downloaded from the hub, so versions always match)
   and records the hub's address in `~/.config/hub/url`
2. applies your `dotfiles` with chezmoi through the GitHub integration:
   OpenCode config, profiles, skills, AGENTS.md
3. installs the hub skill for OpenCode, Claude Code, Codex and Pi
4. points OpenCode (and the litellm-media tools) at your LiteLLM gateway
   through the `litellm` exe.dev integration, since workers aren't on your
   tailnet, and makes `litellm/claude-sonnet-5-5` the default model
   (`WORKER_MODEL` to change it)

```
printf '#!/bin/bash\ncurl -fsSL --retry 10 --retry-all-errors https://hub.int.exe.xyz/bootstrap.sh -o /tmp/b.sh && bash /tmp/b.sh\n' |
  ssh exe.dev new --tag=worker --integration=dotfiles --setup-script=/dev/stdin
# the worker tag brings the litellm integration; dotfiles must be attached for chezmoi
```

The VM exists in about a second and the bootstrap finishes about 20 seconds
later. Its log is `~/hub-bootstrap.log`; `~/.hub-bootstrap-ok` marks success.

**OpenCode is the default worker agent**, and workers use your LiteLLM models.

How workers reach LiteLLM without holding a key:

- LiteLLM has a virtual key **"exe.dev Workers"** (with the same pass-through
  grants as your machine keys in `litellm-customizations/access.json`).
- That key lives only in the exe.dev **`litellm`** integration, an
  HTTP proxy with `--peer` to `https://trout-ocarina.exe.xyz:4000/`, attached
  to `tag:worker`. exe.dev replaces any `Authorization` header the VM sends
  with the real key, so the VM's config just carries a placeholder
  (`LITELLM_API_KEY=injected-by-exe`).
- Only VMs tagged `worker` get it. Workers' spend shows up under that key
  in LiteLLM; give it a `max_budget` there to cap it.

exe.dev's own model gateway is also available on every VM (`exe-p-…` model
IDs in OpenCode, billed to exe.dev credits) as a fallback.

## Tasks and worker VMs

Start a task from the hub UI (**+ New task**) or from any of your machines:

```
hub run --repo samchristensen/bigtuna-blog "Add tags under each post; push to main."
```

The hub creates a fresh VM for it, the worker bootstrap sets it up, the repo
is cloned to `~/work`, and `hub agent` runs OpenCode on the task. The thread
exists from the moment you submit, owned by the new VM.

**Talking to it.** `hub agent` stays alive after OpenCode's turn: your next
message resumes the same OpenCode session (`ses_hubthread<ID>`), with all its
context. Delivery is at-least-once (`/listen` + `/ack`), so a reply sent
while the VM is paused or a connection drops is never lost.

**Lifecycle** (configurable in `/etc/default/hub`, see `deploy/hub.env.example`):

| When | What happens |
|---|---|
| The agent isn't working (waiting on you, listening, done, failed) and the thread has been quiet for `HUB_PAUSE_AFTER` (10m) | VM paused: RAM snapshot to disk, no CPU or memory used |
| You reply in a paused thread | VM resumed and its listener restarted; the agent picks up your message in seconds |
| No activity for `HUB_DELETE_AFTER` (72h) | VM deleted; the thread stays |

You can also pause, resume (restart the listener), or delete a worker from
the thread header.

**Permissions.** The hub manages VMs with an exe.dev API token limited to
`new, ls, ssh, rm, pause, resume` on VMs tagged `hub-worker`, the tag every
VM it creates gets, so it can't touch your other VMs. Such a token can't
attach integrations, so workers get theirs through the `hub-worker` tag:
`litellm`, `dotfiles`, and the GitHub integrations for the repos in
`HUB_REPOS`. Any hub worker can therefore reach any of those repos. Workers
can't start other workers.

## Roadmap

1. ~~Hub core: threads, CLI, web UI, push notifications~~
2. MCP server with the same verbs, for agents that prefer tools
3. GitHub events: PRs, CI, and reviews flow into threads automatically
4. ~~Task dispatch: a worker VM per task, conversation via `hub agent`, pause/wake/delete~~
5. Self-deploy: the hub updates itself when `main` changes
