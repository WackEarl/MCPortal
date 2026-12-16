#!/usr/bin/env bash
# Writes the secrets of one end-to-end run into the directory given as the
# argument: keys, passwords and tokens for approk, MCPortal and the bots. All
# values are random and live only for this run; they are test data, never
# production secrets.
#
# The files are readable by everyone (0644): the containers run as different
# users (approk 65532, MCPortal root without DAC_OVERRIDE) and the test runner
# reads them too. Do not run this on a machine other people use.
#
# Nothing here prints a secret.
set -euo pipefail

out=${1:?usage: prepare.sh <secrets directory>}
umask 022
mkdir -p "$out"
chmod 755 "$out"

# put NAME VALUE: writes a new file, never overwrites one.
put() {
	local f="$out/$1"
	if [ -e "$f" ]; then
		return
	fi
	printf '%s\n' "$2" >"$f"
	chmod 644 "$f"
}

# The tests keep the second-factor secret of the admin here once they have set
# it up; a new stack knows nothing of an old one.
rm -f "$out/approk_admin_totp"

hex() { openssl rand -hex "$1"; }

put mcportal_secret_key "$(hex 32)"
put approk_secret_key "$(hex 32)"

# Passwords: 12 to 1024 characters.
for name in approk_bootstrap_password approk_approver_password approk_loginuser_password mcportal_operator_password; do
	put "$name" "e2e-$(hex 16)"
done

# approk API client tokens: apk_ + 8 + _ + 48 lowercase hex characters.
for name in approk_client_token approk_saver_token; do
	put "$name" "apk_$(hex 4)_$(hex 24)"
done

# Bot tokens: mcp_ + 43 URL-safe base64 characters (32 random bytes).
for i in $(seq -w 1 24); do
	put "bot_e2e-$i" "mcp_$(openssl rand -base64 32 | tr '+/' '-_' | tr -d '=\n')"
done

echo "secrets are in $out ($(find "$out" -type f | wc -l) files)"
