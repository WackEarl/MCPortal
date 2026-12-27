#!/usr/bin/env bash
# Checks a built MCPortal image: the runtimes of the stdio servers, the
# separation of the servers' user from MCPortal's data, doctor and the
# health check of a running container.
#   contrib/container-test.sh mcportal:test
set -euo pipefail

image="${1:?usage: container-test.sh <image>}"
child=10001:10001
name="mcportal-container-test-$$"
work="$(mktemp -d)"

cleanup() {
  status=$?
  if [ "$status" -ne 0 ]; then
    echo "== container log (the test failed)"
    docker logs "$name" 2>&1 | tail -n 80 || true
  fi
  docker rm -f "$name" >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

step() { printf '\n== %s\n' "$*"; }
in_image() { docker run --rm --entrypoint "" "$@"; }

step "runtimes"
in_image "$image" node --version
in_image "$image" npm --version
in_image "$image" npx --version
in_image "$image" uv --version
in_image "$image" uvx --version
in_image "$image" git --version
in_image "$image" tini --version

step "Python 3.12 (default) and 3.13 are in the image"
in_image --user "$child" "$image" uv python find --no-project 3.12
in_image --user "$child" "$image" uv python find --no-project 3.13
default="$(in_image --user "$child" "$image" sh -c 'uv run --no-project python -c "import sys; print(\"%d.%d\" % sys.version_info[:2])"')"
[ "$default" = "3.12" ] || { echo "default Python is $default, want 3.12"; exit 1; }

step "a uvx --python 3.13 start as the servers' user"
out="$(in_image --user "$child" "$image" uvx --python 3.13 --from 'pycowsay==0.0.0.2' python -c 'import sys; print("%d.%d" % sys.version_info[:2])')"
echo "$out"
[ "$(printf '%s\n' "$out" | tail -n1)" = "3.13" ] || { echo "uvx did not run Python 3.13"; exit 1; }

step "an npx start as the servers' user"
in_image --user "$child" "$image" npx --yes cowsay@1.6.0 ok

step "doctor"
in_image "$image" mcportal doctor | tee "$work/doctor"
grep -q '^ok    child separation: stdio servers run as 10001:10001' "$work/doctor"
grep -q '^ok    data directory: /data is private' "$work/doctor"

step "a directory for the servers' group, with the recommended capabilities only"
# MCPortal has no CAP_CHOWN: a helper with MCPortal's UID and the servers' GID
# creates the directory, so that it belongs to MCPortal and to that group.
# shellcheck disable=SC2016 # expanded by the shell in the container
in_image --cap-drop ALL --cap-add SETUID --cap-add SETGID --cap-add KILL \
  --security-opt no-new-privileges:true "$image" sh -euc '
  grep ^CapEff: /proc/self/status
  setpriv --reuid 0 --regid 10001 --clear-groups mkdir -m 0775 /packages/probe
  stat -c "%u:%g %a %F" /packages/probe
  [ "$(stat -c "%u:%g %a %F" /packages/probe)" = "0:10001 775 directory" ]
  setpriv --reuid 10001 --regid 10001 --clear-groups touch /packages/probe/file
  chmod 0755 /packages/probe
  if setpriv --reuid 10001 --regid 10001 --clear-groups touch /packages/probe/late; then exit 1; fi
  echo "group directory ok"'

step "serve with the recommended hardening and the health check"
cat >"$work/mcp.json" <<'JSON'
{"mcpServers": {
  "time": {"command": "uvx", "args": ["--python", "3.13", "mcp-server-time==2026.12.5", "--local-timezone", "UTC"]},
  "time-pkg": {"package": "pypi:mcp-server-time==2026.12.5", "python": "3.13", "args": ["--local-timezone", "UTC"]},
  "everything-pkg": {"package": "npm:@modelcontextprotocol/server-everything@2.4.1"}
}}
JSON
chmod 0644 "$work/mcp.json"
docker run -d --name "$name" -p 127.0.0.1::8080 -v "$work/mcp.json:/config/mcp.json:ro" \
  --cap-drop ALL --cap-add SETUID --cap-add SETGID --cap-add KILL \
  --security-opt no-new-privileges:true \
  --health-interval=1s --health-start-period=1s "$image" >/dev/null
status=starting
for _ in $(seq 1 30); do
  status="$(docker inspect -f '{{.State.Health.Status}}' "$name")"
  [ "$status" = "healthy" ] && break
  sleep 1
done
[ "$status" = "healthy" ] || { docker logs "$name"; echo "health status: $status"; exit 1; }
docker exec "$name" mcportal doctor

step "a bot starts the uvx --python 3.13 server and calls it"
token="$(docker exec "$name" mcportal token create container-test)"
port="$(docker port "$name" 8080/tcp | head -n1 | sed 's/.*://')"
call() {
  curl -fsS -X POST "http://127.0.0.1:${port}/hub" -H "Authorization: Bearer ${token}" \
    -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' -d "$1"
}
call '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wake_server","arguments":{"server":"time"}}}' | tee "$work/wake"
echo
grep -q '"status":"up"' "$work/wake"
call '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"call_tool","arguments":{"server":"time","tool":"get_current_time","arguments":{"timezone":"UTC"}}}}' | tee "$work/call"
echo
grep -q '"day_of_week"' "$work/call"

step "servers from fixed packages: installed once, started without npx and uvx"
call '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"call_tool","arguments":{"server":"time-pkg","tool":"get_current_time","arguments":{"timezone":"UTC"}}}}' | tee "$work/call-pkg"
echo
grep -q '"day_of_week"' "$work/call-pkg"
call '{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"call_tool","arguments":{"server":"everything-pkg","tool":"echo","arguments":{"message":"hi"}}}}' | tee "$work/call-npm"
echo
grep -q 'hi' "$work/call-npm"
docker exec "$name" mcportal packages list | tee "$work/packages"
[ "$(grep -c ' installed$' "$work/packages")" = "2" ]
if grep -q 'not installed' "$work/packages"; then
  echo "a package is not installed"; exit 1
fi
docker exec "$name" test -f /packages/lock.json
# The servers' processes are the executables of the packages themselves.
for exe in '/packages/pypi/.*/venv/bin/[m]cp-server-time' '/packages/npm/.*[s]erver-everything.*/dist/index.js'; do
  # Output goes to a file first: with pipefail, grep -q can close the pipe
  # early and make the writer fail with SIGPIPE (exit 141).
  docker exec "$name" sh -c "grep -la '${exe}' /proc/[0-9]*/cmdline" > "$work/procs" || true
  grep -q . "$work/procs" || { echo "no process runs ${exe}"; exit 1; }
done
if docker exec -u "$child" "$name" touch /packages/changed; then
  echo "the servers' user can write to /packages"; exit 1
fi
docker exec "$name" mcportal doctor > "$work/doctor-packages"
grep -q '^ok    packages directory:' "$work/doctor-packages"

step "the server runs as the servers' user"
uids="$(for pid in $(docker exec "$name" sh -c 'grep -la "[m]cp-server-time" /proc/[0-9]*/cmdline' | cut -d/ -f3); do
  docker exec "$name" awk '/^Uid:/ {print $2}' "/proc/$pid/status" 2>/dev/null || true
done | sort -u)"
echo "UIDs of the server's processes: ${uids}"
[ "$uids" = "10001" ] || { echo "the server does not run (only) as 10001"; exit 1; }

step "the servers' user cannot reach MCPortal's data or environment"
if docker exec -u "$child" "$name" ls /data; then
  echo "the servers' user can list /data"; exit 1
fi
comm="$(docker exec "$name" sh -c 'grep -lx mcportal /proc/[0-9]*/comm')"
pid="$(basename "$(dirname "$comm")")"
echo "mcportal runs as PID $pid"
if docker exec -u "$child" "$name" cat "/proc/$pid/environ" >/dev/null; then
  echo "the servers' user can read MCPortal's environment"; exit 1
fi
if docker exec -u "$child" "$name" cat /data/mcportal.db >/dev/null; then
  echo "the servers' user can read the database"; exit 1
fi

step "stop: exit code 0 within Docker's timeout"
start=$(date +%s)
docker stop "$name" >/dev/null
code="$(docker inspect -f '{{.State.ExitCode}}' "$name")"
echo "exit code $code after $(( $(date +%s) - start ))s"
[ "$code" = "0" ]

echo
echo "container test passed"
