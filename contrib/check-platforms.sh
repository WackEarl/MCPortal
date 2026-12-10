#!/usr/bin/env bash
# Checks that a multi-platform image has a manifest for every required
# platform (default: linux/amd64 and linux/arm64), so that an image for only
# one architecture is never published or signed.
#   contrib/check-platforms.sh ghcr.io/wackearl/mcportal:1.0.0   # a tag or digest in a registry
#   contrib/check-platforms.sh -                                 # the image index as JSON on stdin
# PLATFORMS overrides the required platforms (space separated, os/arch).
set -euo pipefail

ref="${1:?usage: check-platforms.sh <image reference | ->}"
required="${PLATFORMS:-linux/amd64 linux/arm64}"

if [ "$ref" = "-" ]; then
  index="$(cat)"
else
  index="$(docker buildx imagetools inspect --raw "$ref")"
fi

if ! jq -e '(.manifests | type) == "array"' >/dev/null 2>&1 <<<"$index"; then
  echo "check-platforms.sh: ${ref} is not an image index (a single-platform image?)" >&2
  exit 1
fi

found="$(jq -r '.manifests[] | select(.platform != null) | "\(.platform.os)/\(.platform.architecture)"' <<<"$index" | sort -u)"
echo "platforms of ${ref}:"
while read -r platform; do
  echo "  ${platform}"
done <<<"$found"

missing=0
for platform in $required; do
  if ! grep -qxF "$platform" <<<"$found"; then
    echo "check-platforms.sh: missing platform ${platform}" >&2
    missing=1
  fi
done
exit "$missing"
