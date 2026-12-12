---
name: hub
description: Keep the human informed and get decisions through the `hub` CLI, the human's live message hub for coding agents. Use it for any task longer than a few minutes, whenever you need a decision or visual sign-off from the human (screenshots, choices), when you produce something they should look at (PRs, diffs, logs, files), and when you finish or fail.
---

# hub: work in front of the human

The human watches a web hub, often from a phone. It shows every agent, what
it's doing right now, its plan, and what it produced. You decide what goes
there, using the `hub` CLI. Keep it current, and keep it useful: short,
specific, no noise.

## Start of a task

If you were started by `hub agent` (your prompt says you're in a hub thread),
you're already joined: skip this. Otherwise, join once per task, from the
task's working directory:

```
hub join --agent "<harness>@<host>" --kind <harness> "<short task title>"
```

The thread is saved for this directory, so later commands find it. If several
agents share a directory, pass `-t ID` on every command.

## Live status (cheap, silent, replaced in place)

These never notify the human. They update the thread's header, so use them
freely:

```
hub now "Running the test suite"          # what you're doing right now; update at each new step
hub plan - <<'EOF'                         # your checklist; one item per line, [x] = done
[x] Reproduce the bug
[ ] Fix the cache expiry
[ ] Add tests
EOF
hub plan "Reproduce" "Fix" "Test"         # or one item per argument
hub plan check 2                           # tick items (hub plan uncheck N, hub plan add TEXT)
hub progress 3/7 "tables migrated"         # for countable work; hub progress clear
hub summary "Fix is in; waiting on CI"     # one line under the title
```

Set `hub now` whenever you start something that takes more than a few
seconds. Set a plan for any multi-step task and tick items as you go.

## Messages (they stay in the timeline)

```
hub say "Found it: the token cache ignores expiry. Fixing in auth/cache.go."
hub decide "Kept the shim: removing it breaks the v1 mobile client."   # notable choices
hub blocked "Staging DB credentials are missing."                      # stuck; notifies the human
```

Post at milestones (plan settled, PR opened, tests green or red), not on every
step. A good update says what changed and what's next. `--notify` makes any
message push a notification; `--quiet` suppresses one.

## Showing your work

Files go to the hub's object store; the thread shows them (images inline):

```
hub screenshot http://localhost:3000/settings "New settings page"      # headless Chrome
hub attach out/report.pdf "Coverage report"                           # any file
hub say --file before.png --file after.png "Before and after"         # files on any message
hub diff                                  # your uncommitted changes vs HEAD (or: hub diff --staged, hub diff main...)
hub log --title "go test ./..." test.log  # long output; or pipe: go test ./... 2>&1 | hub log -
hub pr https://github.com/owner/repo/pull/123 "Fix token expiry"
hub link https://<vm>.exe.xyz:3000/ "preview"
```

Never paste long output, logs or diffs into `hub say`; message text is capped
at 32 KB. Use `hub log`, `hub diff`, or `hub attach`.

Links must open on the human's phone: use public URLs such as
`https://github.com/owner/repo/pull/<n>`, never `github.int.exe.xyz`.
`hub screenshot` options: `--width 1280 --height 800`, `--delay 2000` (ms to
let the page render), `-o FILE` to keep the image.

## Asking the human

`hub ask` returns at once with a question id; then wait for the answer.
Offer choices whenever the answer is one of a few options: the human gets
one-tap buttons on their phone.

```
hub ask "Migrate the users table now, or keep the shim?" --choice "Migrate now" --choice "Keep the shim" --recommend 2
hub confirm "OK to force-push feature/x?"                  # Yes/No buttons
hub screenshot http://localhost:3000 --ask "Does the new header look right?" --choice "Looks good" --choice "Needs changes"
hub ask --file mock.png "Like this?"                       # any question can carry files
# -> asked question #42. Get the answer with: hub wait 42
hub wait 42
```

- The answer arrives as text; a tapped choice shows as
  `[picked choice 2: Keep the shim]`. The human may add an image or a note.
- `hub wait` blocks for up to 90 seconds (`--timeout` changes it) and exits
  with status 3 if no answer came yet. Run it again; don't treat exit 3 as an
  error. Keep each wait under your shell tool's own timeout.
- If you can make progress on something else, do that and check back later
  with `hub wait 42 --timeout 1s`.
- Ask one clear question, with your recommendation.

## Hearing from the human

The human can message you at any time, and attach images or files.

- If you were started by `hub agent`, their messages arrive as user messages
  in your conversation, even mid-task, and images come attached. They may
  **interrupt** you: your current step is cut off and you get their message.
  Check the state of whatever you were changing, then follow the new
  instructions.
- Every hub command also prints new messages after its own output, marked
  `>>> message from the human` (or `>>> INTERRUPT` / `>>> STOP`). They
  override your plan.
- `hub inbox` checks explicitly; `hub wait` (no id) blocks for the next message.
- Attachments show as `📎 attachment #12: mock.png`. `hub get 12` downloads it
  and prints the path, so you can open it.

## Finishing

```
hub done "Opened PR #123: token cache now honors expiry; added 4 tests. CI green."
hub fail "Blocked: staging DB credentials are missing; nothing was changed."
```

Always end with `done` or `fail` and a summary the human can read without
opening your transcript: what changed, where (PR or link), and anything left
for them to do.

## Reference

`hub help` lists every command. Message text may be `-` to read from stdin:

```
hub say - <<'EOF'
Plan:
1. ...
EOF
```

Environment: `HUB_URL` (the hub's address; set for you on machines that use
it), `HUB_AGENT` (default for `--agent`), `HUB_THREAD` (thread to use).
