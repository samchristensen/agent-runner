#!/usr/bin/env bash
# autodeploy: the hub redeploys itself when main changes.
#
# Runs on the hub VM from a systemd timer (hub-autodeploy.timer, every
# minute). Each run:
#
#   1. fetches main from GitHub through the exe.dev GitHub integration
#      (attached to this VM), into ~/.local/share/hub/src
#   2. stops if that commit is already deployed or already failed once
#   3. go vet + go test, then builds the hub with the commit as its version
#   4. installs it, restarts hub.service, and waits until /healthz reports
#      "ok <version>" and stays healthy
#   5. on any failure: puts the previous binary back, restarts, remembers the
#      commit as failed (no retry loop), and sends a push notification.
#      Push a fix to deploy again.
#   6. on success: updates this script and its units from the new commit,
#      and sends a push notification
#
# State lives in ~/.local/share/hub/autodeploy/: `deployed` (commit sha),
# `failed` (sha per line), `last.log` (output of the last attempt),
# `hub.prev` (the binary before the last deploy).
#
#   autodeploy.sh            one check-and-deploy pass (what the timer runs)
#   autodeploy.sh install    install this script + systemd units (needs sudo)
#
# The script runs from /usr/local/lib/hub, outside the hub binary, so a
# broken hub can't stop it from rolling back or deploying the fix.
set -euo pipefail

REPO_URL="${HUB_AUTODEPLOY_REPO:-https://github.int.exe.xyz/samchristensen/agent-runner.git}"
BRANCH="${HUB_AUTODEPLOY_BRANCH:-main}"
DATA="$HOME/.local/share/hub"
SRC="$DATA/src"
STATE="$DATA/autodeploy"
BIN=/usr/local/bin/hub
HEALTH=http://127.0.0.1:8000/healthz
NOTIFY="${HUB_NOTIFY_URL:-https://notify.int.exe.xyz/}"
export PATH="/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin:$PATH"

install_units() {
  local self user public
  self="$(readlink -f "$0")"
  user="$(id -un)"
  public="${HUB_PUBLIC_URL:-https://$(hostname).exe.xyz}"
  bash -n "$self"
  sudo mkdir -p /usr/local/lib/hub
  # Write a new file and rename it: the running copy of this script must
  # not change under bash while it is still reading it.
  sudo install -m 0755 "$self" /usr/local/lib/hub/autodeploy.sh.new
  sudo mv -f /usr/local/lib/hub/autodeploy.sh.new /usr/local/lib/hub/autodeploy.sh
  sudo tee /etc/systemd/system/hub-autodeploy.service >/dev/null <<UNIT
[Unit]
Description=hub-autodeploy: deploy the hub when main changes
After=network-online.target hub.service
Wants=network-online.target

[Service]
Type=oneshot
User=$user
Environment=HUB_PUBLIC_URL=$public
EnvironmentFile=-/etc/default/hub
ExecStart=/usr/local/lib/hub/autodeploy.sh
TimeoutStartSec=20min
UNIT
  sudo tee /etc/systemd/system/hub-autodeploy.timer >/dev/null <<UNIT
[Unit]
Description=hub-autodeploy: check main every minute

[Timer]
OnBootSec=1min
OnUnitInactiveSec=60s
AccuracySec=5s

[Install]
WantedBy=timers.target
UNIT
  sudo systemctl daemon-reload
  sudo systemctl enable --now hub-autodeploy.timer >/dev/null
}

if [ "${1:-}" = install ]; then
  install_units
  echo "hub-autodeploy installed: $(systemctl is-active hub-autodeploy.timer) (logs: journalctl -u hub-autodeploy)"
  exit 0
fi

mkdir -p "$STATE"
exec 9>"$STATE/lock"
flock -n 9 || exit 0

notify() { # title body
  local body="$2"
  [ -n "${HUB_PUBLIC_URL:-}" ] && body="$body"$'\n\n'"$HUB_PUBLIC_URL/"
  jq -n --arg t "$1" --arg b "$body" '{title: $t, body: $b}' |
    curl -fsS --max-time 10 -H 'Content-Type: application/json' --data-binary @- "$NOTIFY" >/dev/null ||
    echo "notify failed"
}

health_is() { # version ("" = any): /healthz answers ok [version]
  local got
  got="$(curl -fsS --max-time 2 "$HEALTH" 2>/dev/null)" || return 1
  if [ -n "$1" ]; then [ "$got" = "ok $1" ]; else [[ "$got" == ok* ]]; fi
}

healthy() { # version ("" = any): healthy within 30s, and still healthy 5s later
  local i
  for i in $(seq 1 30); do
    if health_is "$1"; then
      sleep 5
      systemctl is-active -q hub.service && health_is "$1"
      return
    fi
    sleep 1
  done
  return 1
}

if [ ! -d "$SRC/.git" ]; then
  git clone -q "$REPO_URL" "$SRC"
fi
git -C "$SRC" fetch -q origin "$BRANCH"
SHA="$(git -C "$SRC" rev-parse FETCH_HEAD)"
[ "$SHA" = "$(cat "$STATE/deployed" 2>/dev/null)" ] && exit 0
grep -qx "$SHA" "$STATE/failed" 2>/dev/null && exit 0

git -C "$SRC" checkout -q --force --detach "$SHA"
git -C "$SRC" clean -qfdx
VERSION="$(git -C "$SRC" describe --always)"
SUBJECT="$(git -C "$SRC" log -1 --format='%s (%an)')"
LOG="$STATE/last.log"
echo "deploying $VERSION: $SUBJECT"

fail() { # stage
  echo "$SHA" >>"$STATE/failed"
  echo "deploy of $VERSION failed at $1; see $LOG"
  cat "$LOG"
  notify "❌ hub deploy $VERSION failed: $1" "$SUBJECT"$'\n\n'"$(tail -c 1200 "$LOG")"
  exit 1
}

{
  echo "== $(date -Is) $VERSION $SUBJECT"
  cd "$SRC"
  echo "== go vet" && go vet ./... &&
    echo "== go test" && go test ./... &&
    echo "== go build" &&
    CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o "$STATE/hub.new" ./cmd/hub &&
    [ "$("$STATE/hub.new" version)" = "hub $VERSION" ]
} >"$LOG" 2>&1 || fail "vet/test/build"

[ -x "$BIN" ] && cp -p "$BIN" "$STATE/hub.prev"
sudo install -m 0755 "$STATE/hub.new" "$BIN"
sudo systemctl restart hub.service
if ! healthy "$VERSION"; then
  {
    echo "== health check failed for $VERSION"
    journalctl -u hub.service -n 30 --no-pager 2>&1 || true
  } >>"$LOG"
  if [ -f "$STATE/hub.prev" ]; then
    sudo install -m 0755 "$STATE/hub.prev" "$BIN"
    sudo systemctl restart hub.service
    healthy "" ||
      notify "🚨 hub is down" "Deploy of $VERSION failed and the rollback isn't healthy either. ssh $(hostname).exe.xyz; journalctl -u hub"
    echo "== rolled back to $("$BIN" version)" >>"$LOG"
  fi
  fail "health check (rolled back)"
fi

echo "$SHA" >"$STATE/deployed"
echo "deployed $VERSION"
# Pick up changes to this script and its units, now that the commit is proven.
bash "$SRC/deploy/autodeploy.sh" install >/dev/null 2>&1 || echo "autodeploy self-update failed"
notify "🚀 hub $VERSION deployed" "$SUBJECT"
