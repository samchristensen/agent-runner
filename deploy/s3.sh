#!/usr/bin/env bash
# Run an S3-compatible object store on the hub's VM, for attachments.
#
#   deploy/s3.sh <vm-name>
#
# The hub stores files (screenshots, diffs, logs, uploads) as S3 objects and
# keeps only an index in SQLite. This sets up versitygw (Apache-2.0, a
# single Go binary) with its POSIX backend: objects are plain files under
# ~/.local/share/hub/s3/<bucket>/, served at 127.0.0.1:7070 only. The hub
# speaks plain S3 to it, so moving to AWS S3, R2, B2, ... later is a matter
# of changing HUB_S3_* in /etc/default/hub (and copying the objects).
#
# Idempotent: rerun to upgrade versitygw. Keys are generated once.
set -euo pipefail

VM="${1:?usage: deploy/s3.sh <vm-name>}"
VERSION="${VGW_VERSION:-1.12.0}"

ssh -o StrictHostKeyChecking=accept-new "$VM.exe.xyz" "VERSION='$VERSION' bash -s" <<'EOF'
set -euo pipefail
USER_NAME="$(id -un)"
DATA="$HOME/.local/share/hub/s3"

if [ "$(versitygw --version 2>/dev/null | awk '/Version/ {print $3}')" != "$VERSION" ]; then
  echo "installing versitygw $VERSION"
  curl -fsSL -o /tmp/versitygw.deb "https://github.com/versity/versitygw/releases/download/v$VERSION/versitygw_${VERSION}_linux_amd64.deb"
  sudo apt-get install -y -q /tmp/versitygw.deb >/dev/null
  rm -f /tmp/versitygw.deb
fi
mkdir -p "$DATA"

# Root credentials for the gateway, generated once, readable by root only
# (systemd reads them).
if ! sudo test -f /etc/default/hub-s3; then
  echo "generating S3 credentials"
  ACCESS="hub$(openssl rand -hex 8)"
  SECRET="$(openssl rand -base64 30 | tr -d '/+=' | head -c 40)"
  printf 'ROOT_ACCESS_KEY=%s\nROOT_SECRET_KEY=%s\n' "$ACCESS" "$SECRET" | sudo tee /etc/default/hub-s3 >/dev/null
  sudo chmod 600 /etc/default/hub-s3
fi

sudo tee /etc/systemd/system/hub-s3.service >/dev/null <<UNIT
[Unit]
Description=hub-s3: S3-compatible object store for hub attachments (versitygw)
After=network-online.target
Wants=network-online.target
Before=hub.service

[Service]
User=$USER_NAME
EnvironmentFile=/etc/default/hub-s3
ExecStart=/usr/bin/versitygw --port 127.0.0.1:7070 posix $DATA
Restart=always
RestartSec=2

[Install]
WantedBy=multi-user.target
UNIT
sudo systemctl daemon-reload
sudo systemctl enable --now hub-s3.service
sudo systemctl restart hub-s3.service

# Point the hub at it (once; edit /etc/default/hub to change).
if ! sudo grep -q '^HUB_S3_BUCKET=' /etc/default/hub 2>/dev/null; then
  echo "configuring the hub to use it"
  . <(sudo cat /etc/default/hub-s3)
  sudo tee -a /etc/default/hub >/dev/null <<CONF

# Attachments: S3-compatible object store (deploy/s3.sh runs versitygw here).
HUB_S3_ENDPOINT=http://127.0.0.1:7070
HUB_S3_BUCKET=hub-attachments
HUB_S3_ACCESS_KEY=$ROOT_ACCESS_KEY
HUB_S3_SECRET_KEY=$ROOT_SECRET_KEY
CONF
  sudo chmod 600 /etc/default/hub
fi

for i in $(seq 1 20); do
  curl -s -o /dev/null http://127.0.0.1:7070/ && break
  sleep 0.5
done
systemctl --no-pager --lines=3 status hub-s3.service | head -6
EOF
echo "hub-s3 running on $VM (127.0.0.1:7070). Restart the hub to pick it up: deploy/deploy.sh $VM"
