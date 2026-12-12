---
name: hub
description: Report progress, ask the human questions, and attach PRs and links through the `hub` CLI, the human's message hub for coding agents. Use it for any task longer than a few minutes, whenever you need a decision from the human, when you open a PR or produce something they should look at, and when you finish or fail.
---

# hub: talk to the human

The human watches a web hub that shows every agent, what it's doing, and what
it produced. You reach it with the `hub` CLI. Keep the human informed there
instead of only in your own transcript.

## Start of a task

Join once per task, from the task's working directory:

```
hub join --agent "<harness>@<host>" --kind <harness> "<short task title>"
```

- `<harness>` is what you are: `opencode`, `claude-code`, `codex`, `pi`, ...
- The thread is saved for this directory (the git root), so later commands
  find it automatically. If several agents share a directory, pass `-t ID`
  on every command instead.
- Repo, branch, and host are detected automatically.

## While working

```
hub say "Found the bug: the token cache ignores expiry. Fixing in auth/cache.go."
hub link https://<vm>.exe.xyz:3000/ "preview"
hub pr https://github.com/owner/repo/pull/123 "Fix token expiry"
```

Post at milestones (plan settled, PR opened, tests green or red), not on
every step. A good update says what changed and what's next.

Links must open on the human's phone: use public URLs such as
`https://github.com/owner/repo/commit/<sha>` or `.../pull/<n>`, never the
`github.int.exe.xyz` integration host (it only works from inside a VM).

## Asking the human

`hub ask` returns at once with a question id. Then wait for the answer:

```
hub ask "Migrate the users table now, or keep the compatibility shim for a release?"
# -> asked question #42. Get the answer with: hub wait 42
hub wait 42
```

- `hub wait` blocks for up to 90 seconds (`--timeout` changes it) and exits
  with status 3 if no answer came yet. Run it again; don't treat exit 3 as an
  error. Keep each wait under your shell tool's own timeout.
- If you can make progress on something else, do that and check back with
  `hub wait 42 --timeout 1s` later.
- Ask one clear question with the options and your recommendation. The human
  gets a push notification, often on a phone.

## Hearing from the human

The human can message you at any time. **Every hub command prints new
messages from the human** after its own output, marked
`>>> message from the human`. Read them and act on them: they override
your plan. You can also check explicitly with `hub inbox`, or block for the
next message with `hub wait` (no id).

## Finishing

```
hub done "Opened PR #123: token cache now honors expiry; added 4 tests. CI green."
hub fail "Blocked: staging DB credentials are missing; nothing was changed."
```

Always end with `done` or `fail` and a summary the human can read without
opening your transcript: what changed, where (PR or link), and anything
left for them to do.

## Reference

`hub help` lists every command. Message text may be `-` to read from stdin,
which is handy for long or multi-line updates:

```
hub say - <<'EOF'
Plan:
1. ...
EOF
```

Environment: `HUB_URL` (the hub's address; set for you on machines that use
it), `HUB_AGENT` (default for `--agent`), `HUB_THREAD` (thread to use).
