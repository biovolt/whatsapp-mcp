#!/usr/bin/env bash
# Update a systemd-managed bridge host (e.g. a Proxmox LXC set up by install.sh):
# pull the latest code, rebuild the bridge binary, refresh the MCP server's
# Python environment, restart the services, and wait until the bridge is either
# connected to WhatsApp or showing a QR code to link a phone.
#
# A git pull alone is not enough: the service runs the compiled binary, so a
# whatsmeow upgrade only takes effect after a rebuild.
#
# Usage (as root, from anywhere):  /opt/whatsapp/whatsapp-mcp/update.sh
# Override with SERVICE= / MCP_SERVICE= / STATUS_URL= if you changed them.
set -euo pipefail
cd "$(dirname "$0")"

SERVICE="${SERVICE:-whatsapp-bridge}"
MCP_SERVICE="${MCP_SERVICE:-whatsapp-mcp}"
STATUS_URL="${STATUS_URL:-http://127.0.0.1:8080/api/status}"

if [ "$(id -u)" -ne 0 ]; then
  echo "update: run this as root (it restarts systemd services)" >&2
  exit 1
fi

# Run git, go and uv as the user that owns the checkout. Running git as root on
# a checkout owned by another user fails with "dubious ownership", and building
# as root would leave root-owned files the service user cannot update.
OWNER="$(stat -c %U .)"
as_owner() {
  if [ "$OWNER" = root ]; then "$@"; else runuser -u "$OWNER" -- "$@"; fi
}

GO="$(command -v go || true)"
[ -x /usr/local/go/bin/go ] && GO=/usr/local/go/bin/go
if [ -z "$GO" ]; then
  echo "update: go not found; run install.sh first" >&2
  exit 1
fi

echo "update: pulling latest code"
as_owner git pull --ff-only
echo "update: now at $(as_owner git log -1 --oneline)"

echo "update: building whatsapp-bridge with $("$GO" version)"
cd whatsapp-bridge
# Build to a temp file and swap it in, so the running binary is never
# half-written. -buildvcs=false: the binary does not need git metadata, and
# stamping it fails if any part of the checkout has a different owner.
as_owner env CGO_ENABLED=1 "$GO" build -buildvcs=false -o whatsapp-bridge.new .
mv whatsapp-bridge.new whatsapp-bridge
cd ..

# An otp-gateway failure must not stop the bridge update below; it is reported
# at the end (see the EXIT trap) and makes the script exit non-zero.
otp_failed=false
trap 'rc=$?; if [ "$rc" -eq 0 ] && $otp_failed; then echo "update: FAILED, otp-gateway was not updated (see above)" >&2; exit 1; fi' EXIT
has_otp=false
if systemctl cat otp-gateway >/dev/null 2>&1; then
  has_otp=true
  echo "update: building otp-gateway"
  if ! (cd otp-gateway && as_owner env CGO_ENABLED=0 "$GO" build -buildvcs=false -o otp-gateway.new . && mv otp-gateway.new otp-gateway); then
    echo "update: FAILED, otp-gateway build failed; keeping the old binary" >&2
    otp_failed=true
    has_otp=false
  fi
fi

has_mcp=false
if systemctl cat "$MCP_SERVICE" >/dev/null 2>&1; then
  has_mcp=true
  UV="$(command -v uv || true)"
  # install.sh puts uv in /usr/local/bin, which a `pct exec` PATH may lack (like go above).
  [ -x /usr/local/bin/uv ] && UV=/usr/local/bin/uv
  if [ -n "$UV" ]; then
    echo "update: syncing the MCP server's Python environment"
    (cd whatsapp-mcp-server && as_owner "$UV" sync --frozen)
  else
    echo "update: WARNING: uv not on PATH, skipping the Python sync" \
      "(uv run syncs it when the service starts)"
  fi
fi

echo "update: restarting $SERVICE"
systemctl restart "$SERVICE"
if $has_mcp; then
  echo "update: restarting $MCP_SERVICE"
  systemctl restart "$MCP_SERVICE"
fi
if $has_otp; then
  echo "update: restarting otp-gateway"
  systemctl restart otp-gateway
  otp_ok=false
  for _ in $(seq 1 10); do
    if [ "$(curl -s -m 2 -o /dev/null -w '%{http_code}' http://127.0.0.1:8090/healthz || true)" = 200 ]; then
      otp_ok=true
      break
    fi
    sleep 1
  done
  if ! $otp_ok; then
    echo "update: FAILED, otp-gateway did not answer /healthz. Recent log:" >&2
    journalctl -u otp-gateway -n 30 --no-pager
    otp_failed=true
  else
    echo "update: OK, otp-gateway is healthy"
  fi
fi

echo "update: waiting for the bridge to connect to WhatsApp"
for _ in $(seq 1 30); do
  status="$(curl -s -m 2 "$STATUS_URL" || true)"
  if grep -q '"connected":true' <<<"$status"; then
    echo "update: OK, bridge is connected"
    exit 0
  fi
  if grep -q '"has_qr_code":true' <<<"$status"; then
    qr_url="$(sed -n 's/.*"qr_url":"\([^"]*\)".*/\1/p' <<<"$status")"
    echo "update: OK, bridge is running but no phone is linked yet."
    echo "update: open $qr_url and scan it in WhatsApp > Settings > Linked devices > Link a device"
    exit 0
  fi
  sleep 2
done

echo "update: FAILED, bridge not connected after 60s. Recent log:"
journalctl -u "$SERVICE" -n 30 --no-pager
exit 1
