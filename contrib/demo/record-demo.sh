#!/usr/bin/env bash
# Records the animated demo in docs/assets/demo.gif (and demo-dark.gif).
#
# It builds MCPortal, starts it on 127.0.0.1 with a temporary data directory,
# two demo stdio servers (server.py) and freshly generated demo credentials,
# plays the unlock flow in Chrome with Playwright (record.mjs) and turns the
# recording into optimized GIFs. Nothing outside the temporary directory is
# changed except the output files.
#
# Requirements: Go, Node.js 20+, Python 3, ffmpeg, Google Chrome or Chromium
# (or DEMO_CHROME=<path>), and playwright-core (npm install playwright-core
# in any directory, then DEMO_NODE_MODULES=<that directory>/node_modules).
# gifski (optional, cargo install gifski) gives smaller files than ffmpeg.
#
#   contrib/demo/record-demo.sh [output-dir]      default: docs/assets
#
# Environment:
#   DEMO_THEMES         themes to record, default "light dark"
#   DEMO_PORT           port on 127.0.0.1, default 18099
#   DEMO_WIDTH          GIF width in pixels, default 1200
#   DEMO_FPS            GIF frames per second, default 10
#   DEMO_NODE_MODULES   directory with playwright-core
#   DEMO_CHROME         browser executable
#   DEMO_KEEP           if set, keep the temporary directory (videos, frames)
#   DEMO_TZ             time zone of the timestamps in the web UI, default Europe/Berlin
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/../.." && pwd)"
out="${1:-$root/docs/assets}"
themes="${DEMO_THEMES:-light dark}"
port="${DEMO_PORT:-18099}"
width="${DEMO_WIDTH:-1200}"
fps="${DEMO_FPS:-10}"

need() { command -v "$1" >/dev/null 2>&1 || { echo "missing: $1" >&2; exit 1; }; }
need go; need node; need python3; need ffmpeg; need curl; need openssl

if [ -z "${DEMO_CHROME:-}" ]; then
  for c in google-chrome google-chrome-stable chromium chromium-browser; do
    if command -v "$c" >/dev/null 2>&1; then DEMO_CHROME="$(command -v "$c")"; break; fi
  done
fi
[ -n "${DEMO_CHROME:-}" ] || { echo "missing: Google Chrome or Chromium (set DEMO_CHROME)" >&2; exit 1; }

playwright=""
if [ -n "${DEMO_NODE_MODULES:-}" ]; then
  playwright="$DEMO_NODE_MODULES/playwright-core"
elif node -e "require.resolve('playwright-core')" >/dev/null 2>&1; then
  playwright="playwright-core"
else
  echo "missing: playwright-core (npm install playwright-core, set DEMO_NODE_MODULES)" >&2
  exit 1
fi

start_server() {
  # A fresh data directory per theme, so every recording starts with
  # sleeping servers, no requests and an empty audit log.
  rm -rf "$work/data"
  mkdir -p "$work/data"
  echo "== start MCPortal on 127.0.0.1:$port"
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
}

stop_server() {
  if [ -n "$server_pid" ]; then
    kill "$server_pid" >/dev/null 2>&1 || true
    wait "$server_pid" 2>/dev/null || true
    server_pid=""
  fi
}

work="$(mktemp -d)"
server_pid=""
cleanup() {
  stop_server
  if [ -n "${DEMO_KEEP:-}" ]; then echo "kept $work"; else rm -rf "$work"; fi
}
trap cleanup EXIT

echo "== build"
(cd "$root" && go build -o "$work/mcportal" ./cmd/mcportal)
[ -x "$here/server.py" ] || { echo "$here/server.py is not executable" >&2; exit 1; }

echo "== demo setup in $work"
umask 077
printf 'demo-operator-password-%s\n' "$(openssl rand -hex 8)" > "$work/operator.pw"
printf 'mcp_%s\n' "$(openssl rand -base64 32 | tr '+/' '-_' | tr -d '=\n')" > "$work/bot.token"
openssl rand -hex 32 > "$work/secret"
umask 022
cat > "$work/mcp.json" <<JSON
{
  "mcpServers": {
    "notes": {
      "command": "$here/server.py",
      "args": ["notes"],
      "description": "Notes, open to every bot"
    },
    "mail": {
      "command": "$here/server.py",
      "args": ["mail"],
      "description": "Mailbox; locked until an operator approves",
      "unlock": {"maxMinutes": 60}
    }
  },
  "provision": {"bots": {"assistant": {"tokenFile": "$work/bot.token"}}}
}
JSON

if curl -s -o /dev/null "http://127.0.0.1:$port/livez"; then
  echo "port $port is already in use (set DEMO_PORT)" >&2
  exit 1
fi


mkdir -p "$out"
for theme in $themes; do
  start_server
  echo "== record ($theme)"
  mkdir -p "$work/video-$theme" "$work/frames-$theme"
  DEMO_URL="http://127.0.0.1:$port" \
  DEMO_TOKEN_FILE="$work/bot.token" \
  DEMO_PASSWORD_FILE="$work/operator.pw" \
  DEMO_VIDEO_DIR="$work/video-$theme" \
  DEMO_THEME="$theme" \
  DEMO_CHROME="$DEMO_CHROME" \
  DEMO_PLAYWRIGHT="$playwright" \
    node "$here/record.mjs"

  read -r video start end < <(node -e '
    const t = JSON.parse(require("fs").readFileSync(process.argv[1], "utf8"));
    console.log(t.file, t.storyStart.toFixed(2), (t.storyEnd - t.storyStart).toFixed(2));
  ' "$work/video-$theme/timing.json")

  stop_server

  echo "== encode ($theme)"
  ffmpeg -loglevel error -y -ss "$start" -t "$end" -i "$video" \
    -vf "fps=$fps,scale=$width:-1:flags=lanczos" "$work/frames-$theme/f%04d.png"
  if [ "$theme" = dark ]; then gif="$out/demo-dark.gif"; else gif="$out/demo.gif"; fi
  if command -v gifski >/dev/null 2>&1; then
    gifski --quiet --fps "$fps" --quality 90 --output "$gif" "$work/frames-$theme"/f*.png
  else
    ffmpeg -loglevel error -y -framerate "$fps" -i "$work/frames-$theme/f%04d.png" \
      -vf "split[a][b];[a]palettegen=max_colors=128:stats_mode=diff[p];[b][p]paletteuse=dither=bayer:bayer_scale=4:diff_mode=rectangle" \
      -loop 0 "$gif"
  fi
  ls -l "$gif"
done
