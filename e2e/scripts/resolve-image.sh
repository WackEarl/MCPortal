#!/usr/bin/env bash
# resolve-image.sh NAME [VERSION]
#
# Prints "VERSION DIGEST" for ghcr.io/wackearl/NAME (mcportal or approk): the
# digest of the image index that the tag VERSION points to now. Without VERSION
# it takes the newest version tag, release candidates included (1.1.0 is newer
# than 1.1.0-rc2, which is newer than 1.1.0-rc1). Use the digest, not the tag:
# the test must run the image that was looked at here.
#
# E2E_WAIT_MINUTES (default 0): while the tag does not exist yet, ask again once
# a minute for that long. A release candidate is tagged first and its image is
# published by the release workflow a few minutes later.
#
# The registry is asked anonymously (the images are public). The token it hands
# out is kept in a variable and never printed.
set -euo pipefail

name=${1:?usage: resolve-image.sh NAME [VERSION]}
want=${2:-}
version_re='^[0-9]+\.[0-9]+\.[0-9]+(-rc[0-9]+)?$'

case $name in
mcportal | approk) ;;
*)
	echo "unknown image name: $name" >&2
	exit 2
	;;
esac
want=${want#v}
if [ -n "$want" ] && ! [[ $want =~ $version_re ]]; then
	echo "not a version like 1.2.3 or 1.2.3-rc1: $want" >&2
	exit 2
fi
wait_minutes=${E2E_WAIT_MINUTES:-0}
[[ $wait_minutes =~ ^[0-9]+$ ]] || {
	echo "E2E_WAIT_MINUTES is not a number" >&2
	exit 2
}

registry=https://ghcr.io
token=$(curl -fsS --retry 3 "$registry/token?service=ghcr.io&scope=repository:wackearl/$name:pull" | jq -r .token)
if [ -z "$token" ] || [ "$token" = null ]; then
	echo "no registry token for $name" >&2
	exit 1
fi

if [ -z "$want" ]; then
	# sort -V puts "1.1.0" before "1.1.0-rc1"; "~" sorts before everything, so
	# the release candidate comes first and the release last.
	want=$(curl -fsS --retry 3 -H "Authorization: Bearer $token" "$registry/v2/wackearl/$name/tags/list?n=1000" |
		jq -r '.tags[]' | grep -E "$version_re" | sed 's/-/~/' | sort -V | tail -n 1 | sed 's/~/-/')
	[ -n "$want" ] || {
		echo "no version tag of $name found" >&2
		exit 1
	}
fi

accept='application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json'
deadline=$((SECONDS + wait_minutes * 60))
while :; do
	status=$(curl -sS -o /dev/null -D /tmp/resolve-image.$$ -w '%{http_code}' -I -H "Authorization: Bearer $token" -H "Accept: $accept" "$registry/v2/wackearl/$name/manifests/$want" || true)
	if [ "$status" = 200 ]; then
		break
	fi
	if [ "$status" != 404 ] || [ "$SECONDS" -ge "$deadline" ]; then
		rm -f "/tmp/resolve-image.$$"
		echo "ghcr.io/wackearl/$name:$want: HTTP $status" >&2
		exit 1
	fi
	echo "ghcr.io/wackearl/$name:$want is not published yet, waiting" >&2
	sleep 60
done
digest=$(tr -d '\r' </tmp/resolve-image.$$ | awk 'tolower($1) == "docker-content-digest:" {print $2}')
rm -f "/tmp/resolve-image.$$"
[[ $digest =~ ^sha256:[0-9a-f]{64}$ ]] || {
	echo "the registry sent no digest for $name:$want" >&2
	exit 1
}
echo "$want $digest"
