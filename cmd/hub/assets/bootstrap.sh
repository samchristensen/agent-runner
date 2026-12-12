#!/bin/bash
# Worker bootstrap, served by the hub at /bootstrap.sh. Prepares a fresh
# exe.dev VM so coding agents on it are set up like yours and can talk to
# the hub. Use it as an exe.dev setup script:
#
#   ssh exe.dev new --integration=dotfiles --setup-script \
#     '"curl -fsSL https://hub.int.exe.xyz/bootstrap.sh -o /tmp/b.sh && bash /tmp/b.sh"'
#
# Settings (environment variables, all optional):
#   HUB_URL           hub address               (default https://hub.int.exe.xyz)
#   DOTFILES_REPO     owner/repo applied with chezmoi through the GitHub
#                     integration, or "none"    (default samchristensen/dotfiles)
#   LLM_GATEWAY       replacement base URL for your LiteLLM gateway. Default:
#                     https://litellm.int.exe.xyz when the VM has the
#                     "litellm" integration attached (it injects the key).
#   LLM_GATEWAY_FROM  the gateway URL in your dotfiles to replace
#                     (default https://llm.tail0288b2.ts.net)
#   WORKER_MODEL      OpenCode default model when the gateway is in use
#                     (default litellm/claude-sonnet-5-5; "keep" leaves yours)
#   INSTALL_PI        install the Pi agent if missing (default yes)
#   INSTALL_CHROME    install a headless Chrome for "hub screenshot" (default yes)
#
# Safe to rerun. Logs to ~/hub-bootstrap.log.
set -uo pipefail

HUB_URL="${HUB_URL:-https://hub.int.exe.xyz}"
DOTFILES_REPO="${DOTFILES_REPO:-samchristensen/dotfiles}"
LLM_GATEWAY="${LLM_GATEWAY:-}"
LLM_GATEWAY_FROM="${LLM_GATEWAY_FROM:-https://llm.tail0288b2.ts.net}"
WORKER_MODEL="${WORKER_MODEL:-litellm/claude-sonnet-5-5}"
INSTALL_PI="${INSTALL_PI:-yes}"
INSTALL_CHROME="${INSTALL_CHROME:-yes}"

# Setup scripts may run as root; everything here belongs to the login user.
if [ "$(id -u)" = 0 ] && id exedev >/dev/null 2>&1; then
  exec sudo -u exedev -H env HUB_URL="$HUB_URL" DOTFILES_REPO="$DOTFILES_REPO" \
    LLM_GATEWAY="$LLM_GATEWAY" LLM_GATEWAY_FROM="$LLM_GATEWAY_FROM" WORKER_MODEL="$WORKER_MODEL" \
    INSTALL_PI="$INSTALL_PI" INSTALL_CHROME="$INSTALL_CHROME" bash "$0"
fi

cd "$HOME"
exec > >(tee -a "$HOME/hub-bootstrap.log") 2>&1
echo "== hub bootstrap $(date -u +%FT%TZ) on $(hostname)"
export PATH="$HOME/.local/bin:$PATH"
mkdir -p "$HOME/.local/bin" "$HOME/.config/hub"
failed=()

# Retry while the network and integrations come up at first boot.
fetch() { # url dest
  for i in $(seq 1 30); do
    curl -fsSL --max-time 60 "$1" -o "$2" && return 0
    sleep 2
  done
  return 1
}

step() { echo "-- $*"; }

step "hub CLI"
if fetch "$HUB_URL/dl/hub" "$HOME/.local/bin/hub.new"; then
  chmod +x "$HOME/.local/bin/hub.new" && mv "$HOME/.local/bin/hub.new" "$HOME/.local/bin/hub"
  echo "$HUB_URL" > "$HOME/.config/hub/url"   # read by hub when HUB_URL isn't set
  hub version
else
  failed+=("hub CLI")
fi

if [ "$DOTFILES_REPO" != "none" ]; then
  step "dotfiles ($DOTFILES_REPO) with chezmoi"
  if ! command -v chezmoi >/dev/null; then
    sh -c "$(curl -fsSL https://get.chezmoi.io)" -- -b "$HOME/.local/bin" >/dev/null || failed+=("chezmoi install")
  fi
  src="https://github.int.exe.xyz/$DOTFILES_REPO.git"
  if git ls-remote "$src" >/dev/null 2>&1; then
    if [ -d "$HOME/.local/share/chezmoi/.git" ]; then
      chezmoi update --no-tty --force || failed+=("chezmoi update")
    else
      chezmoi init --apply --no-tty --force "$src" || failed+=("chezmoi apply")
    fi
  else
    echo "cannot read $src: attach the GitHub integration for $DOTFILES_REPO to this VM"
    failed+=("dotfiles access")
  fi
fi

# Pi is the other supported agent (hub run --harness pi). Its LiteLLM
# provider comes with the dotfiles (~/.pi/agent/models.json).
if [ "$INSTALL_PI" = yes ] && ! command -v pi >/dev/null; then
  step "Pi agent"
  curl -fsSL https://pi.dev/install.sh | sh </dev/null || echo "warning: Pi install failed (only needed for --harness pi)"
  export PATH="$HOME/.local/bin:$PATH"
  command -v pi >/dev/null && pi --version
fi
mkdir -p "$HOME/.pi/agent"

# After dotfiles, so the skill lands next to your other skills.
step "hub skill"
hub skill install || failed+=("hub skill")

if [ -z "$LLM_GATEWAY" ] && curl -fsS --max-time 10 https://reflection.int.exe.xyz/integrations 2>/dev/null |
    grep -q '"name": *"litellm"'; then
  LLM_GATEWAY=https://litellm.int.exe.xyz
fi

if [ -n "$LLM_GATEWAY" ]; then
  step "LLM gateway: $LLM_GATEWAY_FROM -> $LLM_GATEWAY"
  pimodels="$HOME/.pi/agent/models.json"
  [ -f "$pimodels" ] && sed -i "s#${LLM_GATEWAY_FROM%/}#${LLM_GATEWAY%/}#g" "$pimodels"
  cfg="$HOME/.config/opencode/opencode.jsonc"
  if [ -f "$cfg" ]; then
    sed -i "s#${LLM_GATEWAY_FROM%/}#${LLM_GATEWAY%/}#g" "$cfg"
    # Your default model may need a login workers don't have (claude-agent);
    # point the first top-level "model" at the gateway instead.
    if [ "$WORKER_MODEL" != "keep" ]; then
      sed -i -E "0,/^  \"model\": *\"[^\"]*\"/s##  \"model\": \"$WORKER_MODEL\"#" "$cfg"
      echo "default model: $(grep -m1 -E '^  "model"' "$cfg")"
    fi
  fi
  mkdir -p "$HOME/.config/litellm-media"
  echo "${LLM_GATEWAY%/}" > "$HOME/.config/litellm-media/base_url"
  # The integration injects the real key at the network edge; clients just
  # need a non-empty value.
  (umask 077; echo "injected-by-exe" > "$HOME/.config/litellm-media/api_key")
  echo 'export LITELLM_API_KEY=injected-by-exe' | sudo tee /etc/profile.d/litellm.sh >/dev/null
  grep -q LITELLM_API_KEY "$HOME/.bashrc" 2>/dev/null || sed -i '1i export LITELLM_API_KEY=injected-by-exe' "$HOME/.bashrc"
fi

# A headless Chrome for "hub screenshot". It's large and only needed later,
# so it installs in the background and never holds up the worker.
if [ "$INSTALL_CHROME" = yes ] && command -v npx >/dev/null && ! ls -d "$HOME"/.cache/ms-playwright/chromium_headless_shell-* >/dev/null 2>&1; then
  step "headless Chrome (background, log: ~/hub-chrome-install.log)"
  nohup npx -y playwright@latest install chromium-headless-shell >"$HOME/hub-chrome-install.log" 2>&1 &
fi

if [ ${#failed[@]} -eq 0 ]; then
  echo "== bootstrap ok"
  touch "$HOME/.hub-bootstrap-ok"
else
  echo "== bootstrap finished with problems: ${failed[*]}"
  exit 1
fi
