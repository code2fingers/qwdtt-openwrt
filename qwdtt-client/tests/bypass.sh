#!/bin/sh
# Exercises qwdtt-client/files/qwdtt-bypass.sh away from a router: what it asks
# ip to do with a bypass list, with ip and logger stubbed. The stub keeps the
# batch in a file, because the script logs whatever ip prints as an error.
#
# Run from the repository root: sh qwdtt-client/tests/bypass.sh
set -u

SCRIPT="$PWD/qwdtt-client/files/qwdtt-bypass.sh"
T=$(mktemp -d)
trap 'rm -rf "$T"' EXIT
mkdir "$T/bin"

cat > "$T/bin/ip" <<STUB
#!/bin/sh
case "\$*" in
"-force -batch "*) cp "\$3" "$T/batch" ;;
"route show"*) printf 'throw 1.0.0.0/24\nthrow 2.2.2.2\n' ;;
*) echo "ip \$*" ;;
esac
STUB
cat > "$T/bin/logger" <<'STUB'
#!/bin/sh
shift 2
echo "log: $*"
STUB
chmod 755 "$T/bin/ip" "$T/bin/logger"

fail=0
check() {
	if [ "$2" = "$3" ]; then
		echo "ok: $1"
	else
		echo "FAIL: $1"
		echo "--- got"; echo "$2"
		echo "--- want"; echo "$3"
		fail=1
	fi
}

run() { PATH="$T/bin:$PATH" sh "$SCRIPT" "$@" 2>&1; }

cat > "$T/list" <<'LIST'
# comment line
1.0.0.0/24   # a CIDR with a comment
2.2.2.2
example.com
111.222.*.*

LIST

got=$(run 51820 "$T/list"; sed 's/^/batch: /' "$T/batch")
want="ip route flush table 51820 proto 223
log: bypass: 2 networks from $T/list go around table 51820, 2 line(s) skipped (only IPv4 addresses and CIDRs)
batch: route replace throw 1.0.0.0/24 table 51820 proto 223
batch: route replace throw 2.2.2.2 table 51820 proto 223"
check "CIDRs and addresses become throw routes, the rest is counted as skipped" "$got" "$want"

rm -f "$T/batch"
got=$(run 51820)
check "no file: the old routes are removed and nothing is added" "$got" \
	"ip route flush table 51820 proto 223"

got=$(run 51820 "$T/missing")
check "an unreadable file is reported, not fatal" "$got" \
	"ip route flush table 51820 proto 223
log: bypass_file $T/missing cannot be read, no network bypasses table 51820"

got=$(run "" "$T/list")
check "no table: nothing is touched" "$got" ""

[ $fail = 0 ] && echo "qwdtt-bypass.sh: ok"
exit $fail
