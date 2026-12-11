#!/bin/sh
# SPDX-License-Identifier: GPL-3.0-or-later
#
# One-command installer for qWDTT on OpenWrt.
#
#   sh <(wget -O - https://raw.githubusercontent.com/code2fingers/qwdtt-openwrt/main/install.sh)
#
# It adds the signed feed and its trust key, then installs the client and the
# LuCI page. Both package managers are served: 25.12
# and later read an apk index, 24.10 an opkg one, from separate paths under
# the same site.
#
# It configures nothing and starts nothing: the peer, password and call hashes
# are secrets the operator supplies afterwards, over LuCI or UCI.

set -eu

REPO_OWNER=code2fingers
REPO_NAME=qwdtt-openwrt
FEED_BASE="https://${REPO_OWNER}.github.io/${REPO_NAME}"
# The 25.12 and 24.10 in the feed URLs below are the release series
# .github/openwrt-targets.json builds for; a new one has to be added in both.

# A file of our own rather than a line appended to customfeeds: re-running is
# then a write instead of a duplicate, and removing us is a single rm.
APK_KEY_DEST=/etc/apk/keys/qwdtt.pem
APK_FEED_LIST=/etc/apk/repositories.d/qwdtt.list
OPKG_FEED_CONF=/etc/opkg/qwdtt.conf

CORE_PKGS="qwdtt-client luci-proto-qwdtt"
I18N_PKG="luci-i18n-qwdtt-ru"

WANT_I18N=1

msg()  { printf '\033[1;32m[qwdtt]\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m[qwdtt]\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[1;31m[qwdtt]\033[0m %s\n' "$*" >&2; exit 1; }

usage() {
	cat <<EOF
Usage: install.sh [-en] [-b URL] [-h]

  -en       do not install the Russian LuCI translation ($I18N_PKG)
  -b URL    override the feed base URL (for testing against a sandbox feed)
  -h        show this help

Run as root on the router:
  sh <(wget -O - https://raw.githubusercontent.com/$REPO_OWNER/$REPO_NAME/main/install.sh)

Flags go after it:
  sh <(wget -O - .../install.sh) -en
EOF
	exit 0
}

while [ $# -gt 0 ]; do
	case "$1" in
	# -e is the earlier spelling, still in older instructions.
	-en|-e) WANT_I18N=0 ;;
	-b) [ $# -ge 2 ] || die "-b needs a URL"; FEED_BASE=$2; shift ;;
	-h) usage ;;
	*) warn "unknown option $1"; usage ;;
	esac
	shift
done

[ "$(id -u)" = 0 ] || die "run this as root."

fetch() { # fetch URL DEST
	if command -v wget >/dev/null 2>&1; then
		wget -qO "$2" "$1"
	elif command -v curl >/dev/null 2>&1; then
		curl -fsSL -o "$2" "$1"
	else
		die "neither wget nor curl is available."
	fi
}

# The router's package architecture, e.g. aarch64_cortex-a53. Not from
# `apk --print-arch`: that prints apk's CPU family, e.g. mipsel for mipsel_24kc.
detect_pkgarch() {
	arch=$(sed -n "s/^DISTRIB_ARCH='\(.*\)'/\1/p" /etc/openwrt_release 2>/dev/null || true)
	if [ -z "$arch" ] && command -v opkg >/dev/null 2>&1; then
		arch=$(opkg print-architecture 2>/dev/null |
			awk 'BEGIN{m=0}{if($3>m){m=$3;a=$2}}END{print a}' || true)
	fi
	[ -n "$arch" ] || arch=$(uname -m)
	printf '%s\n' "$arch"
}

install_via_feed() {
	arch=$(detect_pkgarch)
	[ -n "$arch" ] || die "could not determine the package architecture."

	key_url="$FEED_BASE/qwdtt.pem"
	feed_url="$FEED_BASE/releases/25.12/$arch/packages.adb"

	msg "architecture: $arch"

	# The key has to be in place before `apk update`, so the feed's signed index
	# verifies and the packages install trusted (no --allow-untrusted).
	msg "trust key:    $key_url"
	mkdir -p /etc/apk/keys /etc/apk/repositories.d
	fetch "$key_url" "$APK_KEY_DEST" ||
		die "could not download the trust key from $key_url"
	grep -q "BEGIN PUBLIC KEY" "$APK_KEY_DEST" 2>/dev/null ||
		die "the downloaded trust key is not a PEM public key -- is the feed published?"

	msg "feed:         $feed_url"
	fetch "$feed_url" /dev/null ||
		die "no qwdtt packages for $arch: $feed_url is missing"
	printf '%s\n' "$feed_url" >"$APK_FEED_LIST"

	msg "apk update"
	# It fails if any feed does, and ours was checked just above.
	apk update || warn "apk update could not read every feed; carrying on"

	# --upgrade, because `apk add` is a no-op on a package that is already
	# installed: without it, re-running this to pick up a new release leaves
	# the old version in place and says nothing.
	msg "installing: $CORE_PKGS"
	# shellcheck disable=SC2086
	apk add --upgrade $CORE_PKGS

	if [ "$WANT_I18N" = 1 ]; then
		apk add --upgrade "$I18N_PKG" ||
			warn "could not install $I18N_PKG (translation only; skipping)"
	fi

	msg "done."
	post_install_hint
}

install_via_opkg() {
	arch=$(detect_pkgarch)
	[ -n "$arch" ] || die "could not determine the package architecture."

	key_url="$FEED_BASE/qwdtt-usign.pub"
	feed_url="$FEED_BASE/releases/24.10/$arch"

	msg "architecture: $arch"

	command -v usign >/dev/null 2>&1 ||
		die "usign is missing, so opkg cannot verify a signed feed. Install it first."

	msg "trust key:    $key_url"
	mkdir -p /etc/opkg/keys
	# mktemp, not a fixed /tmp name: the installer runs as root, and a
	# predictable path a local user can pre-create lets them swap the key
	# before usign reads it and it is moved into the trusted directory.
	keyfile=$(mktemp) || die "could not create a temporary file for the trust key"
	fetch "$key_url" "$keyfile" ||
		die "could not download the trust key from $key_url"

	# The file name under /etc/opkg/keys has to be the key's own id: opkg reads
	# the signer id out of the signature and looks for a file of that name.
	keyid=$(usign -F -p "$keyfile" 2>/dev/null) ||
		die "the downloaded trust key is not a usign public key -- is the feed published?"
	echo "$keyid" | grep -qx '[0-9a-f]\{16\}' ||
		die "the downloaded trust key is not a usign public key -- is the feed published?"
	mv "$keyfile" "/etc/opkg/keys/$keyid"
	msg "key id:       $keyid"

	msg "feed:         $feed_url"
	fetch "$feed_url/Packages.gz" /dev/null ||
		die "no qwdtt packages for $arch: $feed_url/Packages.gz is missing"
	printf 'src/gz qwdtt %s\n' "$feed_url" >"$OPKG_FEED_CONF"

	msg "opkg update"
	# It fails if any feed does, and ours was checked just above.
	opkg update || warn "opkg update could not read every feed; carrying on"

	msg "installing: $CORE_PKGS"
	# shellcheck disable=SC2086
	opkg install $CORE_PKGS
	# `opkg install` is a no-op on a package that is already installed, so
	# without this a re-run to pick up a new release leaves the old version
	# in place. It runs second because `opkg upgrade` needs them installed.
	# shellcheck disable=SC2086
	opkg upgrade $CORE_PKGS ||
		warn "opkg upgrade reported a problem; see its output above"

	if [ "$WANT_I18N" = 1 ]; then
		opkg install "$I18N_PKG" ||
			warn "could not install $I18N_PKG (translation only; skipping)"
		opkg upgrade "$I18N_PKG" ||
			warn "could not upgrade $I18N_PKG (translation only; skipping)"
	fi

	msg "done."
	post_install_hint
}

post_install_hint() {
	cat <<'EOF'

Next steps
  1. Add the tunnel. It is an interface now, so in LuCI it is
     Network -> Interfaces -> Add new interface, protocol qWDTT. Over UCI:

       uci set network.qwdtt0=interface
       uci set network.qwdtt0.proto='qwdtt'
       uci set network.qwdtt0.ip4table='51820'
       uci set network.qwdtt0.peer_host='SERVER_IP'
       uci set network.qwdtt0.peer_port='56003'
       uci set network.qwdtt0.device_id='DEVICE_ID'
       uci set network.qwdtt0.password='CONNECTION_PASSWORD'
       uci add_list network.qwdtt0.hash='VK_CALL_HASH'

  2. Send the LAN into it:

       uci set network.qwdtt0_rule=rule
       uci set network.qwdtt0_rule.in='lan'
       uci set network.qwdtt0_rule.lookup='51820'
       uci set network.qwdtt0_rule.priority='9999'
       uci commit network
       ifup qwdtt0

  A second tunnel is another interface, with its own ip4table and its own
  rule saying which traffic it carries.

  The password and hashes are secrets -- do not publish or share them.
EOF
}

if command -v apk >/dev/null 2>&1; then
	install_via_feed
elif command -v opkg >/dev/null 2>&1; then
	install_via_opkg
else
	die "no supported package manager (apk/opkg) found."
fi
