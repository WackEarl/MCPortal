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
  docker rm -f -v "$name" "$name-packages" >/dev/null 2>&1 || true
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
grep -q '^ok    python 3.12: /opt/uv-python/' "$work/doctor"
grep -q '^ok    python 3.13: /opt/uv-python/' "$work/doctor"

step "doctor looks for Python as the servers' user, with the installers' environment"
mkdir "$work/uv"
cat >"$work/uv/uv" <<'SH'
#!/bin/sh
{ id -u; id -g; env | cut -d= -f1; } >/tmp/uv-run
echo /opt/x/python3
SH
chmod 0755 "$work/uv" "$work/uv/uv"
in_image -v "$work/uv:/test:ro" -e MCPORTAL_TEST_VALUE=1 \
  -e PATH=/test:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin "$image" \
  sh -c 'mcportal doctor >&2 && cat /tmp/uv-run' >"$work/uv-run" 2>"$work/doctor-uv"
cat "$work/doctor-uv" "$work/uv-run"
[ "$(sed -n 1p "$work/uv-run")" = "10001" ] || { echo "uv did not run with UID 10001"; exit 1; }
[ "$(sed -n 2p "$work/uv-run")" = "10001" ] || { echo "uv did not run with GID 10001"; exit 1; }
grep -qx PATH "$work/uv-run"
if grep -qx MCPORTAL_TEST_VALUE "$work/uv-run"; then echo "uv got MCPortal's environment"; exit 1; fi
grep -q '^ok    python 3.12: /opt/x/python3$' "$work/doctor-uv"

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

# --- fixed packages: the layout of /packages ---------------------------------
# A container that only waits; every step runs the command line in it, with the
# capabilities of the recommended setup.
pk="$name-packages"
box="$work/box"
mkdir -p "$box/bin"
chmod 0755 "$box" "$box/bin"
cp "$work/mcp.json" "$box/mcp.json"
echo '{"mcpServers": {}}' >"$box/empty.json"
# An npm and uv that put other things at the names of the install directory,
# before and after the real program. What and where: /tmp/kind and /tmp/names.
cat >"$box/bin/npm" <<'SH'
#!/bin/sh
place() {
  while read -r n; do
    rm -rf -- "$n"
    case "$(cat /tmp/kind)" in
      link) ln -s /data/sentinel "$n" ;;
      pipe) mkfifo "$n" ;;
    esac
  done </tmp/names
}
place
timeout -k 1 20 "/usr/local/bin/$(basename "$0")" "$@"
place
exit 0
SH
cp "$box/bin/npm" "$box/bin/uv"
# A process of another server that does the same all the time.
cat >"$box/neighbour" <<'SH'
#!/bin/sh
while :; do
  for dir in /packages/npm/* /packages/pypi/*; do
    while read -r n; do
      ln -sf /data/sentinel "$dir/$n" 2>/dev/null && echo "$dir/$n" >/tmp/placed
    done </tmp/names
  done
done
SH
# Watches the modes while an install runs.
cat >"$box/watch" <<'SH'
#!/bin/sh
while [ ! -e /tmp/stop ]; do
  find /packages -user 0 -perm -0002 ! -type l 2>/dev/null >>/tmp/open
  find /packages -mindepth 2 -maxdepth 2 -user 0 -group 10001 -perm 0775 2>/dev/null >>/tmp/during
done
SH
chmod 0755 "$box"/bin/* "$box/neighbour" "$box/watch"
chmod 0644 "$box"/*.json
docker run -d --name "$pk" -v "$box:/test:ro" -e MCPORTAL_CONFIG=/test/mcp.json \
  --cap-drop ALL --cap-add SETUID --cap-add SETGID --cap-add KILL \
  --security-opt no-new-privileges:true --entrypoint sleep "$image" infinity >/dev/null
in_pk() { docker exec "$pk" "$@"; }
nothing_open() {
  in_pk find /packages -user 0 -perm -0002 ! -type l >"$work/open"
  if [ -s "$work/open" ]; then echo "writable for everyone:"; cat "$work/open"; exit 1; fi
}
nothing_left() {
  in_pk sh -c 'ls -A /packages/npm /packages/pypi /packages/.mcportal/npm /packages/.mcportal/pypi' | tee "$work/left"
  if grep -q '[@=]' "$work/left"; then echo "prune left something"; exit 1; fi
}

step "packages: a fresh install, modes during and after it"
docker exec -d "$pk" /test/watch
in_pk mcportal packages install
in_pk touch /tmp/stop
in_pk sh -c 'sort -u /tmp/during; if [ -s /tmp/open ]; then sort -u /tmp/open; exit 1; fi; test -s /tmp/during'
nothing_open
in_pk sh -c 'stat -c "%u:%g %a %n" /packages /packages/* /packages/npm/* /packages/pypi/* /packages/.mcportal /packages/.mcportal/* /packages/.mcportal/*/* /packages/.mcportal/*/*/*' | tee "$work/layout"
if grep -v '^0:0 [67][45][45] ' "$work/layout" | grep -v '^0:10001 755 /packages/[a-z]*/' | grep -v '^0:0 600 /packages/.install.lock'; then
  echo "unexpected owner or mode"; exit 1
fi
[ "$(grep -c '^0:10001 755 ' "$work/layout")" = "2" ]
[ "$(grep -c '^0:0 644 .*/installed.json$' "$work/layout")" = "2" ]

step "packages: a restart installs nothing again"
docker restart -t 1 "$pk" >/dev/null
in_pk mcportal packages install 2>&1 | tee "$work/again"
[ "$(grep -c '^installed ' "$work/again")" = "2" ]
if grep -q 'installing package' "$work/again"; then echo "installed again"; exit 1; fi

step "packages: one prune removes the installs with MCPortal's files, and they install again"
in_pk mcportal packages prune --config /test/empty.json
nothing_left
in_pk mcportal packages install
nothing_open

step "packages: other things at the names of the install directory"
in_pk cp /packages/lock.json /tmp/lock.json
in_pk sh -c 'umask 077; echo keep >/data/sentinel'
sentinel() { in_pk sh -c 'stat -c "%u:%g %a" /data/sentinel; sha256sum /data/sentinel'; }
sentinel | tee "$work/sentinel"
round() { # <link|pipe> <with|without> the lock; the names come from stdin
  echo "-- $1, $2 the lock"
  docker exec -i "$pk" sh -c 'cat >/tmp/names'
  in_pk sh -c "echo $1 >/tmp/kind"
  in_pk mcportal packages prune --config /test/empty.json
  nothing_left
  [ "$2" = "with" ] || in_pk rm -f /packages/lock.json
  code=0
  timeout 240 docker exec -e PATH=/test/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin "$pk" \
    mcportal packages install >"$work/round" 2>&1 || code=$?
  tail -n 25 "$work/round" | cut -c1-300
  if [ "$code" != "0" ] && [ "$code" != "1" ]; then echo "packages install ended with $code"; exit 1; fi
  sentinel | diff "$work/sentinel" -
  nothing_open
}
# The names of the markers: they do not get in the way of an install.
for kind in link pipe; do
  for lock in with without; do
    printf '%s\n' .mcportal-installed installed.json | round "$kind" "$lock"
    [ "$(grep -c '^installed ' "$work/round")" = "2" ]
  done
done
# All names, with the other process running: an install may fail, but it ends
# and changes nothing else.
docker exec -d -u "$child" "$pk" /test/neighbour
for kind in link pipe; do
  for lock in without with; do
    printf '%s\n' .mcportal-installed installed.json package.json package-lock.json requirements.in requirements.txt | round "$kind" "$lock"
    # The next round needs a lock again.
    [ "$lock" = "with" ] || in_pk sh -c 'test -e /packages/lock.json || cp /tmp/lock.json /packages/lock.json'
  done
done
in_pk test -s /tmp/placed
docker restart -t 1 "$pk" >/dev/null # ends the other process
in_pk mcportal packages install
[ "$(in_pk mcportal packages list | grep -c ' installed$')" = "2" ]
sentinel | diff "$work/sentinel" -

step "packages: nothing is installed into a directory that the servers can write to"
in_pk chmod 0777 /packages
in_pk mcportal packages install # already there: starts as before
in_pk mcportal doctor | tee "$work/doctor-open" || true
grep -q '^warn  packages directory: /packages is writable for the servers.*chmod 0755.*nothing is installed or pruned' "$work/doctor-open"
sed 's/server-everything@2.4.1/server-memory@2026.8.31/' "$box/mcp.json" >"$box/other.json"
chmod 0644 "$box/other.json"
if in_pk mcportal packages install --config /test/other.json | tee "$work/refused"; then
  echo "installed into a writable directory"; exit 1
fi
grep -q '/packages is writable for the servers' "$work/refused"
# The same for prune, also when a level leads somewhere else.
tree() { in_pk sh -c 'find /packages /data -printf "%p %m %s\n" | sort'; }
prune_refused() {
  tree >"$work/tree"
  if in_pk mcportal packages prune --config /test/empty.json >"$work/prune" 2>&1; then
    cat "$work/prune"; echo "prune was not refused"; exit 1
  fi
  cat "$work/prune"
  grep -q 'nothing is removed from this directory' "$work/prune"
  tree | diff "$work/tree" -
}
prune_refused
in_pk chmod 0755 /packages
in_pk sh -c 'mv /packages/npm /packages/npm.away && ln -s /data /packages/npm'
prune_refused
grep -q 'directory: /packages/npm ' "$work/prune"
in_pk sh -c 'rm /packages/npm && mv /packages/npm.away /packages/npm'

echo
echo "container test passed"
