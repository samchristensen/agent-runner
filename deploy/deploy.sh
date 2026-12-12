#!/usr/bin/env bash
# Build hub and install it as a systemd service on an exe.dev VM.
#
#   deploy/deploy.sh <vm-name>
#
# Idempotent: rerun to upgrade. The database lives in the VM user's home
# (~/.local/share/hub/hub.db) and survives upgrades.
#
# Also installs hub-autodeploy (deploy/autodeploy.sh), which redeploys the
# hub on its own whenever main changes. A manual deploy counts as main's
# current commit, so it stays until the next push to main.
set -euo pipefail

VM="${1:?usage: deploy/deploy.sh <vm-name>}"
DEST="$VM.exe.xyz"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
VERSION="$(git -C "$ROOT" describe --always --dirty 2>/dev/null || echo dev)"
SSH=(ssh -o StrictHostKeyChecking=accept-new "$DEST")

echo "building hub $VERSION"
mkdir -p "$ROOT/bin"
(cd "$ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o bin/hub-linux-amd64 ./cmd/hub)

echo "uploading to $DEST"
scp -q -o StrictHostKeyChecking=accept-new "$ROOT/bin/hub-linux-amd64" "$DEST:/tmp/hub.new"
scp -q -o StrictHostKeyChecking=accept-new "$ROOT/deploy/autodeploy.sh" "$DEST:/tmp/autodeploy.sh"

"${SSH[@]}" "VM='$VM' bash -s" <<'EOF'
set -euo pipefail
sudo install -m 0755 /tmp/hub.new /usr/local/bin/hub
rm -f /tmp/hub.new
USER_NAME="$(id -un)"
sudo tee /etc/systemd/system/hub.service >/dev/null <<UNIT
[Unit]
Description=hub: message hub for coding agents
After=network-online.target
Wants=network-online.target

[Service]
User=$USER_NAME
Environment=HUB_ADDR=:8000
Environment=HUB_DB=/home/$USER_NAME/.local/share/hub/hub.db
Environment=HUB_PUBLIC_URL=https://$VM.exe.xyz
# Launcher settings (see deploy/hub.env.example); optional.
EnvironmentFile=-/etc/default/hub
ExecStart=/usr/local/bin/hub serve
Restart=always
RestartSec=2

[Install]
WantedBy=multi-user.target
UNIT
sudo systemctl daemon-reload
sudo systemctl enable --now hub.service
sudo systemctl restart hub.service
sleep 1
systemctl --no-pager --lines=3 status hub.service | head -8
curl -fsS http://127.0.0.1:8000/healthz

# Autodeploy: install/upgrade it, and mark main's current commit as handled.
HUB_PUBLIC_URL="https://$VM.exe.xyz" bash /tmp/autodeploy.sh install
rm -f /tmp/autodeploy.sh
mkdir -p ~/.local/share/hub/autodeploy
if MAIN="$(git ls-remote https://github.int.exe.xyz/samchristensen/agent-runner.git refs/heads/main 2>/dev/null | cut -f1)" && [ -n "$MAIN" ]; then
  echo "$MAIN" > ~/.local/share/hub/autodeploy/deployed
else
  echo "warning: can't read main from GitHub; attach the repo's read-only GitHub integration to this VM:"
  echo "  ssh exe.dev int attach samchristensen-agent-runner-ro vm:$VM"
fi
EOF

echo "deployed: https://$VM.exe.xyz/"
