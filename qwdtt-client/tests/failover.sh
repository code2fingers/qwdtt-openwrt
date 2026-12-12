#!/bin/sh
# Exercises qwdtt-client/files/qwdtt-failover away from a router. Every
# command it reaches for is stubbed, and sleep is what moves the scenario on:
# each call is one check, and the checks are numbered.
#
#   checks 0-2  no internet, VK answers      -> the proxy is stopped, ifup
#   check 10    something takes the tunnel down (a network restart from cron)
#   check 15    six checks without it         -> ifup again
#   check 25    the internet is back
#   check 27    three good checks             -> ifdown, the proxy starts again
#
# Run from the repository root: sh qwdtt-client/tests/failover.sh
set -u

SCRIPT="$PWD/qwdtt-client/files/qwdtt-failover"
T=$(mktemp -d)
trap 'rm -rf "$T"' EXIT
mkdir "$T/bin" "$T/init.d"
echo 0 > "$T/tick"
: > "$T/actions"

cat > "$T/bin/uci" <<STUB
#!/bin/sh
case "\$3" in
qwdtt-failover.main.interface) echo tun1 ;;
qwdtt-failover.main.pause_service) echo "proxy absent" ;;
qwdtt-failover.main.log_file) echo "$T/events" ;;
*) exit 1 ;;
esac
STUB
cat > "$T/bin/wget" <<STUB
#!/bin/sh
case "\$*" in *api.vk.com*) exit 0 ;; esac
[ -e "$T/inet" ] || exit 4
case "\$*" in *trace*) echo h=1.1.1.1 ;; esac
STUB
cat > "$T/bin/ifup" <<STUB
#!/bin/sh
echo "\$(cat "$T/tick") ifup \$1" >> "$T/actions"; touch "$T/up"
STUB
cat > "$T/bin/ifdown" <<STUB
#!/bin/sh
echo "\$(cat "$T/tick") ifdown \$1" >> "$T/actions"; rm -f "$T/up"
STUB
cat > "$T/bin/ifstatus" <<STUB
#!/bin/sh
[ -e "$T/up" ] && echo '"up": true' || echo '"up": false'
STUB
cat > "$T/bin/sleep" <<STUB
#!/bin/sh
n=\$((\$(cat "$T/tick") + 1)); echo \$n > "$T/tick"
[ \$n = 10 ] && { echo "10 down by someone else" >> "$T/actions"; rm -f "$T/up"; }
[ \$n = 25 ] && touch "$T/inet"
[ \$n -ge 30 ] && kill \$PPID
exit 0
STUB
printf '#!/bin/sh\nexit 0\n' > "$T/bin/logger"
cat > "$T/init.d/proxy" <<STUB
#!/bin/sh
[ "\$1" = enabled ] && exit 0
echo "\$(cat "$T/tick") proxy \$1" >> "$T/actions"
STUB
chmod 755 "$T"/bin/* "$T"/init.d/*

PATH="$T/bin:$PATH" QWDTT_FAILOVER_DIR="$T" QWDTT_FAILOVER_INITD="$T/init.d" \
	timeout 20 sh "$SCRIPT" >/dev/null 2>&1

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

check "the tunnel follows the internet, and comes back after something else took it down" \
	"$(cat "$T/actions")" \
"0 ifdown tun1
2 proxy stop
2 ifup tun1
10 down by someone else
15 ifup tun1
27 ifdown tun1
27 proxy start"

check "events reach the log file, with the absent service skipped" \
	"$(cut -d' ' -f3- "$T/events")" \
"start: normal mode, tun1 down
no internet for 3 checks, VK answers: ifup tun1
stopping proxy while tun1 carries the LAN
tun1 has been down for 6 checks in tunnel mode: ifup tun1
internet back for 3 checks: ifdown tun1
starting proxy again"

[ $fail = 0 ] && echo "qwdtt-failover: ok"
exit $fail
