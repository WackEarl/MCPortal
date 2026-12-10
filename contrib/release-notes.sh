#!/usr/bin/env bash
# Prints the CHANGELOG.md section of one version, for the release notes.
#   contrib/release-notes.sh v1.0.0-rc1 > notes.md
# Fails when the version has no section or the section is empty, so that a
# release cannot go out without notes.
set -euo pipefail

version="${1:?usage: release-notes.sh <version, e.g. v1.0.0>}"
version="${version#v}"
changelog="${2:-CHANGELOG.md}"

notes="$(awk -v ver="$version" '
  /^## \[/ {
    if (found) exit
    if (index($0, "## [" ver "]") == 1) { found = 1; next }
  }
  found { print }
' "$changelog")"

# Trim blank lines at both ends.
notes="$(printf '%s\n' "$notes" | sed -e :a -e '/^[[:space:]]*$/{$d;N;ba' -e '}' | sed -e '/./,$!d')"

if [ -z "$notes" ]; then
  echo "release-notes.sh: no notes for ${version} in ${changelog}" >&2
  exit 1
fi
printf '%s\n' "$notes"
