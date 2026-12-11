#!/bin/sh
# A throw route ends the lookup in the tunnel's table, so the main table and
# its WAN default carry the listed networks instead.
#   qwdtt-bypass.sh <table> [file]    no file: only remove the old routes

TABLE="$1"
FILE="${2:-}"
# Tags the routes as ours, so the flush takes nothing netifd put in the table.
PROTO=223
ADDR='^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+(/[0-9]+)?$'

[ -n "$TABLE" ] || exit 0
ip route flush table "$TABLE" proto "$PROTO" 2>/dev/null
[ -n "$FILE" ] || exit 0
[ -r "$FILE" ] || {
	logger -t qwdtt "bypass_file $FILE cannot be read, no network bypasses table $TABLE"
	exit 0
}

list=$(mktemp)
batch=$(mktemp)
sed 's/#.*//' "$FILE" | awk 'NF { print $1 }' > "$list"
grep -E "$ADDR" "$list" |
	sed "s|.*|route replace throw & table $TABLE proto $PROTO|" > "$batch"
skipped=$(grep -cvE "$ADDR" "$list")
# -force: one bad line must not leave the rest of the list unrouted.
ip -force -batch "$batch" 2>&1 | head -5 | while read -r line; do
	logger -t qwdtt "bypass: $line"
done
rm -f "$list" "$batch"

logger -t qwdtt "bypass: $(ip route show table "$TABLE" proto "$PROTO" | grep -c .)" \
	"networks from $FILE go around table $TABLE, $skipped line(s) skipped (only IPv4 addresses and CIDRs)"
exit 0
