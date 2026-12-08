#!/bin/sh
# End-to-end test of install.sh, as root in the systemd test container (see docker-compose.yml).
set -eu

BIN=${1:-/src/refresher}
DIST=${2:-}
VER=${3:-}
TESTER=tester
TUID=$(id -u "$TESTER")

pass() { printf 'ok    %s\n' "$*"; }
fail() {
	printf 'FAIL  %s\n' "$*" >&2
	exit 1
}

as_tester() {
	su "$TESTER" -s /bin/sh -c "export XDG_RUNTIME_DIR=/run/user/$TUID DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/$TUID/bus PATH=/usr/local/bin:/usr/bin:/bin; cd /src && $1"
}

wait_for() {
	n=$1
	shift
	while [ "$n" -gt 0 ]; do
		"$@" >/dev/null 2>&1 && return 0
		sleep 1
		n=$((n - 1))
	done
	return 1
}

journal_has() { journalctl --no-pager "$@" 2>/dev/null | grep -q "$JOURNAL_PATTERN"; }

[ -x "$BIN" ] || fail "binary $BIN not found; build it first (docker compose run --rm dev make build)"
wait_for 60 sh -c 'systemctl is-system-running | grep -Eq "running|degraded"' || fail "systemd did not boot"
cd /src

mkdir -p /etc/refresher/conf.d
printf 'select = "labeled"\ncheck_interval = "5s"\n' >/etc/refresher/conf.d/zz-test.toml

sh ./install.sh --system --binary "$BIN" --yes >/tmp/out 2>&1 || { cat /tmp/out; fail "system install"; }
[ -x /usr/local/bin/refresher ] || fail "binary not installed"
[ -f /etc/refresher/config.toml ] || fail "config not created"
grep -qx 'ExecStart=/usr/local/bin/refresher daemon' /etc/systemd/system/refresher.service || fail "unit not rendered"
wait_for 30 systemctl is-active --quiet refresher || { journalctl -u refresher --no-pager | tail -30; fail "system service not active"; }
JOURNAL_PATTERN='refresher started'
wait_for 30 journal_has -u refresher || { journalctl -u refresher --no-pager | tail -30; fail "daemon did not start"; }
/usr/local/bin/refresher status >/dev/null || fail "status as root"
pass "system install: binary, config, unit, service running"

echo '# local edit' >>/etc/refresher/config.toml
sh ./install.sh --system --binary "$BIN" --yes >/tmp/out 2>&1 || { cat /tmp/out; fail "system upgrade"; }
grep -q 'refresher upgraded' /tmp/out || fail "re-run was not reported as an upgrade"
grep -q '# local edit' /etc/refresher/config.toml || fail "upgrade overwrote config.toml"
wait_for 30 systemctl is-active --quiet refresher || fail "service not active after upgrade"
pass "re-run upgrades and keeps config.toml"

systemctl reload refresher
JOURNAL_PATTERN='configuration reloaded'
wait_for 15 journal_has -u refresher || fail "SIGHUP reload not logged"
pass "systemctl reload re-reads the configuration"

systemctl stop refresher
JOURNAL_PATTERN='refresher stopped'
journal_has -u refresher || fail "graceful stop not logged"
[ "$(systemctl show -p ExecMainStatus --value refresher)" = 0 ] || fail "daemon exit status after SIGTERM is not 0"
systemctl start refresher
pass "SIGTERM: clean stop, exit 0"

out=$(as_tester "sh ./install.sh --user --binary $BIN --yes" 2>&1) && fail "user install allowed next to a system install"
printf '%s' "$out" | grep -q 'already installed in the other mode' || fail "duplicate guard message missing: $out"
pass "duplicate guard refuses --user while the system service exists"

sh ./install.sh --uninstall --system --purge --yes >/tmp/out 2>&1 || { cat /tmp/out; fail "uninstall"; }
for p in /etc/systemd/system/refresher.service /usr/local/bin/refresher /etc/refresher /var/lib/refresher; do
	[ ! -e "$p" ] || fail "$p still exists after --uninstall --purge"
done
systemctl is-active --quiet refresher && fail "service still running after uninstall"
pass "uninstall --purge removes unit, binary, config and state"

loginctl enable-linger "$TESTER"
wait_for 30 test -S "/run/user/$TUID/bus" || fail "user manager for $TESTER did not start"
as_tester 'mkdir -p ~/.config/refresher/conf.d && printf "select = \"labeled\"\n" > ~/.config/refresher/conf.d/zz-test.toml'
as_tester "sh ./install.sh --user --binary $BIN --yes" >/tmp/out 2>&1 || { cat /tmp/out; fail "user install"; }
H=$(getent passwd "$TESTER" | cut -d: -f6)
[ -x "$H/.local/bin/refresher" ] || fail "user binary not installed"
[ -f "$H/.config/refresher/config.toml" ] || fail "user config not created"
grep -qx "ExecStart=$H/.local/bin/refresher daemon" "$H/.config/systemd/user/refresher.service" || fail "user unit not rendered"
grep -q DOCKER_CONFIG "$H/.config/systemd/user/refresher.service" && fail "user unit must not set DOCKER_CONFIG"
wait_for 30 as_tester 'systemctl --user is-active --quiet refresher' || { as_tester 'systemctl --user status refresher --no-pager' || true; fail "user service not active"; }
JOURNAL_PATTERN='refresher started'
wait_for 30 journal_has "_SYSTEMD_USER_UNIT=refresher.service" || fail "user daemon did not start"
as_tester "$H/.local/bin/refresher status >/dev/null" || fail "status as user"
grep -q 'PATH' /tmp/out || fail "missing PATH warning for ~/.local/bin"
pass "user install: binary, config, unit, service running, PATH warning"

out=$(sh ./install.sh --system --binary "$BIN" --yes 2>&1) && fail "system install allowed next to a user install"
printf '%s' "$out" | grep -q 'already installed in the other mode' || fail "duplicate guard message missing: $out"
pass "duplicate guard refuses --system while a user service exists"

as_tester "sh ./install.sh --uninstall --user --yes" >/tmp/out 2>&1 || { cat /tmp/out; fail "user uninstall"; }
[ ! -e "$H/.config/systemd/user/refresher.service" ] || fail "user unit still there"
[ -f "$H/.config/refresher/config.toml" ] || fail "uninstall without --purge must keep the config"
pass "user uninstall keeps config without --purge"

if [ -n "$DIST" ]; then
	[ -n "$VER" ] || fail "usage: $0 <binary> [<dist dir> <version>]"
	case $(uname -m) in
	x86_64) A=amd64 ;;
	aarch64) A=arm64 ;;
	armv7l) A=armv7 ;;
	armv6l) A=armv6 ;;
	*) fail "no release archive for $(uname -m)" ;;
	esac
	NAME=refresher_${VER}_linux_$A
	if [ ! -f "$DIST/$NAME.tar.gz" ] || [ ! -f "$DIST/checksums.txt" ]; then fail "$DIST has no $NAME.tar.gz or checksums.txt; run make dist VERSION=$VER"; fi

	MIRROR=/tmp/mirror
	rm -rf "$MIRROR" && mkdir -p "$MIRROR/$VER"
	cp "$DIST"/*.tar.gz "$DIST/checksums.txt" "$MIRROR/$VER/"
	chmod -R a+rX "$MIRROR"
	as_tester "REFRESHER_DOWNLOAD_URL=file://$MIRROR sh ./install.sh --user --version $VER --yes" >/tmp/out 2>&1 || { cat /tmp/out; fail "install from the release archive"; }
	as_tester "$H/.local/bin/refresher version" | grep -q "$VER" || fail "the installed binary is not $VER"
	wait_for 30 as_tester 'systemctl --user is-active --quiet refresher' || fail "service from the release archive not active"
	pass "download path: $NAME.tar.gz, checksums.txt, archive layout"

	OTHER=arm64
	[ "$A" != arm64 ] || OTHER=amd64
	FX=/tmp/foreign
	rm -rf "$FX" && mkdir -p "$FX"
	tar -xzf "$DIST/refresher_${VER}_linux_$OTHER.tar.gz" -C "$FX"
	chmod -R a+rX "$FX"
	if "$FX/refresher_${VER}_linux_$OTHER/refresher" version >/dev/null 2>&1; then
		printf 'skip  %s\n' "wrong-architecture check: $OTHER binaries run here (binfmt/qemu)"
	else
		out=$(as_tester "sh ./install.sh --user --binary $FX/refresher_${VER}_linux_$OTHER/refresher --yes" 2>&1) && fail "installed a $OTHER binary on $A"
		printf '%s' "$out" | grep -q "doesn't run on this machine" || fail "no wrong-architecture message: $out"
		as_tester "$H/.local/bin/refresher version" | grep -q "$VER" || fail "a failed install replaced the working binary"
		[ ! -e "$H/.local/bin/.refresher.new" ] || fail "staged binary left behind"
		pass "a binary for another architecture is refused and the installed one kept"
	fi

	BAD=/tmp/mirror-bad
	rm -rf "$BAD" && cp -r "$MIRROR" "$BAD"
	sed -i "s/^[0-9a-f]\{64\}\(  $NAME.tar.gz\)$/0000000000000000000000000000000000000000000000000000000000000000\1/" "$BAD/$VER/checksums.txt"
	out=$(as_tester "REFRESHER_DOWNLOAD_URL=file://$BAD sh ./install.sh --user --version $VER --yes" 2>&1) && fail "install accepted a checksum mismatch"
	printf '%s' "$out" | grep -q 'checksum mismatch' || fail "no checksum mismatch message: $out"
	pass "download path refuses an archive that doesn't match checksums.txt"

	X=/tmp/extracted
	rm -rf "$X" && mkdir -p "$X"
	tar -xzf "$DIST/$NAME.tar.gz" -C "$X"
	chmod -R a+rX "$X"
	as_tester "sh $X/$NAME/install.sh --user --binary $X/$NAME/refresher --yes" >/tmp/out 2>&1 || { cat /tmp/out; fail "install from an extracted archive"; }
	grep -q 'refresher upgraded' /tmp/out || fail "re-install from the archive was not reported as an upgrade"
	as_tester "sh ./install.sh --uninstall --user --purge --yes" >/tmp/out 2>&1 || { cat /tmp/out; fail "user uninstall --purge"; }
	if [ -e "$H/.config/refresher" ] || [ -e "$H/.local/state/refresher" ]; then fail "user --purge left config or state"; fi
	pass "extracted archive installs with its own install.sh; user --purge"
fi

out=$(as_tester "sh ./install.sh --system --binary $BIN" 2>&1) && fail "--system without root accepted"
printf '%s' "$out" | grep -q 'sudo' || fail "--system without root: no sudo hint"
pass "--system without root is refused with a sudo hint"

echo "all install.sh tests passed"
