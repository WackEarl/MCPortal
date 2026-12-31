#!/usr/bin/env bash
# Takes the screenshots in docs/assets (unlock overview, unlock request and
# servers page, each light and dark).
#
# Like record-demo.sh it builds MCPortal, starts it on 127.0.0.1 with a
# temporary data directory, demo stdio servers (server.py), the demo bots
# atlas and nova and freshly generated credentials. Nothing outside the
# temporary directory is changed except the output files.
#
# Requirements: Go, Node.js 20+, Python 3, ffmpeg, Google Chrome or Chromium
# (or DEMO_CHROME=<path>) and playwright-core (DEMO_NODE_MODULES, see
# record-demo.sh).
#
#   contrib/demo/make-screenshots.sh [output-dir]      default: docs/assets
#
# Environment: DEMO_PORT (default 18098), DEMO_NODE_MODULES, DEMO_CHROME,
# DEMO_TZ (default Europe/Berlin), FFMPEG.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/../.." && pwd)"
out="${1:-$root/docs/assets}"
port="${DEMO_PORT:-18098}"
ffmpeg="${FFMPEG:-ffmpeg}"
playwright="${DEMO_NODE_MODULES:+$DEMO_NODE_MODULES/}playwright-core"

work="$(mktemp -d)"
server_pid=""
cleanup() {
  if [ -n "$server_pid" ]; then
    kill "$server_pid" >/dev/null 2>&1 || true
    wait "$server_pid" 2>/dev/null || true
  fi
  rm -rf "$work"
}
trap cleanup EXIT

(cd "$root" && go build -o "$work/mcportal" ./cmd/mcportal)

umask 077
printf 'demo-operator-password-%s\n' "$(openssl rand -hex 8)" > "$work/operator.pw"
for bot in atlas nova; do
  printf 'mcp_%s\n' "$(openssl rand -base64 32 | tr '+/' '-_' | tr -d '=\n')" > "$work/$bot.token"
done
openssl rand -hex 32 > "$work/secret"
umask 022
cat > "$work/mcp.json" <<JSON
{
  "mcpServers": {
    "notes": {"command": "$here/server.py", "args": ["notes"], "description": "Notes, open to every bot"},
    "mail": {"command": "$here/server.py", "args": ["mail"], "description": "Mailbox; locked until an operator approves", "unlock": {"maxMinutes": 60}},
    "calendar": {"command": "$here/server.py", "args": ["calendar"], "description": "Team calendar; adding events needs an unlock", "unlock": {"tools": ["add_*"], "maxMinutes": 30}}
  },
  "provision": {"bots": {
    "atlas": {"tokenFile": "$work/atlas.token"},
    "nova": {"tokenFile": "$work/nova.token"}
  }}
}
JSON

if curl -s -o /dev/null "http://127.0.0.1:$port/livez"; then
  echo "port $port is already in use (set DEMO_PORT)" >&2
  exit 1
fi
MCPORTAL_CONFIG="$work/mcp.json" \
MCPORTAL_DATA="$work/data" \
MCPORTAL_LISTEN="127.0.0.1:$port" \
MCPORTAL_PUBLIC_URL="http://127.0.0.1:$port" \
MCPORTAL_SECRET_KEY_FILE="$work/secret" \
MCPORTAL_OPERATOR_PASSWORD_FILE="$work/operator.pw" \
MCPORTAL_LOG_LEVEL=warn \
TZ="${DEMO_TZ:-Europe/Berlin}" \
  "$work/mcportal" serve > "$work/serve.log" 2>&1 &
server_pid=$!
for _ in $(seq 1 50); do
  if curl -fsS -o /dev/null "http://127.0.0.1:$port/livez" 2>/dev/null; then break; fi
  sleep 0.2
done
curl -fsS -o /dev/null "http://127.0.0.1:$port/livez" || { cat "$work/serve.log"; echo "MCPortal did not start" >&2; exit 1; }

mkdir -p "$out"
DEMO_URL="http://127.0.0.1:$port" \
DEMO_TOKEN_FILE="$work/atlas.token" \
DEMO_SECOND_TOKEN_FILE="$work/nova.token" \
DEMO_PASSWORD_FILE="$work/operator.pw" \
DEMO_PLAYWRIGHT="$playwright" \
  node "$here/screenshots.mjs" "$out"

# A palette of 256 colours keeps every screenshot small without a visible loss.
for name in unlock-overview unlock-request servers; do
  for f in "$out/$name.png" "$out/$name-dark.png"; do
    "$ffmpeg" -loglevel error -y -i "$f" \
      -vf "split[a][b];[a]palettegen=max_colors=256:stats_mode=full[p];[b][p]paletteuse=dither=none" "$work/quantized.png"
    cp "$work/quantized.png" "$f"
    ls -l "$f"
  done
done
