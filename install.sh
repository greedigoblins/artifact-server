#!/usr/bin/env bash
# Build and install artifact-server as a systemd *user* unit (no root needed).
#
#   ./install.sh                      # from a checkout: builds, installs, enables the unit
#   ./install.sh                      # from a release tarball: installs the prebuilt ./artifact-server
#   ARTIFACT_ROOT=~/artifacts ./install.sh
#   ARTIFACT_READ_ONLY=1 ./install.sh
set -euo pipefail
cd "$(dirname "$0")"

ROOT="${ARTIFACT_ROOT:-$HOME/artifacts}"
ADDR="${ARTIFACT_ADDR:-0.0.0.0:8089}"
READONLY="${ARTIFACT_READ_ONLY:-}"
FLAGS=""
case "${READONLY,,}" in 1|true|yes|on) FLAGS="-read-only" ;; esac
BIN="$HOME/.local/bin/artifact-server"
UNIT="$HOME/.config/systemd/user/artifact-server.service"

# The release tarball ships the unit flat; a checkout keeps it under packaging/.
SERVICE=""
for cand in packaging/artifact-server.service artifact-server.service; do
  if [ -f "$cand" ]; then SERVICE="$cand"; break; fi
done
[ -n "$SERVICE" ] || { echo "no artifact-server.service next to this script" >&2; exit 1; }

mkdir -p "$(dirname "$BIN")" "$(dirname "$UNIT")" "$ROOT"

# A prebuilt binary from a release tarball wins: there is nothing to build without a toolchain.
if [ -x "./artifact-server" ]; then
  echo "installing prebuilt ./artifact-server"
  install -m755 ./artifact-server "$BIN"
else
  # $GO, then PATH, then a rootless install in $HOME/opt/go
  GO="${GO:-}"
  for cand in "$GO" "$(command -v go || true)" "$HOME/opt/go/bin/go"; do
    if [ -n "$cand" ] && [ -x "$cand" ]; then GO="$cand"; break; fi
  done
  [ -n "$GO" ] && [ -x "$GO" ] || {
    echo "no go toolchain and no prebuilt binary: set GO=/path/to/go, or use a release tarball" >&2
    exit 1
  }
  echo "building with $("$GO" version)"
  "$GO" build -trimpath -ldflags "-s -w" -o "$BIN" .
fi

sed -e "s|@ROOT@|$ROOT|g" -e "s|@ADDR@|$ADDR|g" -e "s|@BIN@|$BIN|g" -e "s|@FLAGS@|$FLAGS|g" \
  "$SERVICE" | sed 's/[[:space:]]*$//' > "$UNIT"   # @FLAGS@ empty would leave a trailing space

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
