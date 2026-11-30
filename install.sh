#!/usr/bin/env bash
# Build and install artifact-server as a systemd *user* unit (no root needed).
set -euo pipefail
cd "$(dirname "$0")"

GO="${GO:-/usr/local/go/bin/go}"
[ -x "$GO" ] || GO="$(command -v go || true)"
[ -n "$GO" ] || { echo "no go toolchain: set GO=/path/to/go or install one" >&2; exit 1; }

ROOT="${ARTIFACT_ROOT:-$HOME/artifacts}"
ADDR="${ARTIFACT_ADDR:-0.0.0.0:8089}"
READONLY="${ARTIFACT_READ_ONLY:-}"
FLAGS=""
case "${READONLY,,}" in 1|true|yes|on) FLAGS="-read-only" ;; esac
BIN="$HOME/.local/bin/artifact-server"
UNIT="$HOME/.config/systemd/user/artifact-server.service"

echo "building with $("$GO" version)"
"$GO" build -trimpath -ldflags "-s -w" -o "$BIN" .
mkdir -p "$(dirname "$UNIT")" "$ROOT"

sed -e "s|@ROOT@|$ROOT|g" -e "s|@ADDR@|$ADDR|g" -e "s|@BIN@|$BIN|g" -e "s|@FLAGS@|$FLAGS|g" \
  packaging/artifact-server.service > "$UNIT"

systemctl --user daemon-reload
# enable --now is a no-op on an already-running unit, so enable then *restart*: a rebuild
# that leaves the old binary running is the classic "my fix did nothing" moment.
systemctl --user enable artifact-server.service
systemctl --user restart artifact-server.service
sleep 1
systemctl --user --no-pager --lines=0 status artifact-server.service | head -4

echo
echo "serving $ROOT$([ -n "$FLAGS" ] && echo " (read-only)")"
for ip in $(hostname -I); do echo "  http://$ip:8089"; done
echo "  http://localhost:8089"
