#!/usr/bin/env bash
# Build and install artifact-server as a systemd *user* unit (no root needed).
set -euo pipefail
cd "$(dirname "$0")"

GO="${GO:-/usr/local/go/bin/go}"
[ -x "$GO" ] || GO="$(command -v go || true)"
[ -n "$GO" ] || { echo "no go toolchain: set GO=/path/to/go or install one" >&2; exit 1; }

ROOT="${ARTIFACT_ROOT:-$HOME/artifacts}"
ADDR="${ARTIFACT_ADDR:-0.0.0.0:8089}"
BIN="$HOME/.local/bin/artifact-server"
UNIT="$HOME/.config/systemd/user/artifact-server.service"

echo "building with $("$GO" version)"
"$GO" build -trimpath -ldflags "-s -w" -o "$BIN" .
mkdir -p "$(dirname "$UNIT")" "$ROOT"

sed -e "s|@ROOT@|$ROOT|g" -e "s|@ADDR@|$ADDR|g" -e "s|@BIN@|$BIN|g" \
  packaging/artifact-server.service > "$UNIT"

systemctl --user daemon-reload
systemctl --user enable --now artifact-server.service
sleep 1
systemctl --user --no-pager --lines=0 status artifact-server.service | head -4

echo
echo "serving $ROOT"
for ip in $(hostname -I); do echo "  http://$ip:8089"; done
echo "  http://localhost:8089"
