#!/usr/bin/env bash
# Starts the stack of the end-to-end tests with Docker Compose and waits until
# it answers: the dummy MCP server, approk, then MCPortal. The order matters:
# approk generates the signing secret of its callbacks only when the callback
# URL is set, and MCPortal reads that secret at its start.
#
# Needs Go (the dummy server is built here), MCPORTAL_IMAGE and APPROK_IMAGE (pin both by digest). E2E_SECRETS names
# the secrets directory (default: e2e/secrets, created here).
set -euo pipefail

cd "$(dirname "$0")/.."
: "${MCPORTAL_IMAGE:?set MCPORTAL_IMAGE, for example ghcr.io/wackearl/mcportal@sha256:...}"
: "${APPROK_IMAGE:?set APPROK_IMAGE, for example ghcr.io/wackearl/approk@sha256:...}"
export MCPORTAL_IMAGE APPROK_IMAGE
export E2E_SECRETS="${E2E_SECRETS:-$PWD/secrets}"

scripts/prepare.sh "$E2E_SECRETS"

wait_for() { # wait_for NAME URL
	for _ in $(seq 1 90); do
		if curl -fsS -o /dev/null --max-time 3 "$2" 2>/dev/null; then
			echo "$1 is up"
			return 0
		fi
		sleep 2
	done
	echo "$1 did not come up" >&2
	docker compose logs --no-color --tail 80 >&2 || true
	return 1
}

CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o build/dummymcp ./cmd/dummymcp

docker compose up -d --build dummy approk
wait_for approk http://127.0.0.1:8081/readyz
wait_for dummy http://127.0.0.1:8082/ctl/stats

# The signing secret goes to stdout, the notice to stderr. It is written to a
# file and never to the log.
(umask 022; docker compose exec -T approk approk client callback mcportal http://mcportal:8080/approk/callback >"$E2E_SECRETS/approk_callback_secret")
chmod 644 "$E2E_SECRETS/approk_callback_secret"

docker compose up -d mcportal
wait_for mcportal http://127.0.0.1:8080/readyz

docker compose ps
