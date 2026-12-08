#!/bin/sh
# Installs, upgrades or removes refresher as a systemd service; see --help.
set -eu

PROG=refresher
REPO=${REFRESHER_REPO:-jfhack/refresher}
DOWNLOAD_URL=${REFRESHER_DOWNLOAD_URL:-https://github.com/$REPO/releases/download}

usage() {
	cat <<'EOF'
Usage:
  install.sh [--system | --user] [--binary <path> | --version <vX.Y.Z>]
             [--no-start] [--force] [--yes]
  install.sh --uninstall [--system | --user] [--purge] [--yes]

Modes (default: --system as root, --user otherwise):
  --system            system service, runs as root (needs root)
  --user              user service for the current user (systemctl --user)

Install:
  --binary <path>     install a local build instead of downloading
  --version <vX.Y.Z>  release to download (default: the latest)
  --no-start          enable the service but don't start it
  --force             install even if the other mode is already installed
  --yes               don't ask questions

Uninstall:
  --uninstall         stop, disable and remove the service and the binary
  --purge             also remove configuration and state (asks first unless --yes)

Environment:
  REFRESHER_REPO=<owner>/<repo>  GitHub repository to download from, maybe a fork (default: jfhack/refresher)
  REFRESHER_DOWNLOAD_URL=<url>   mirror of the release assets (<url>/<version>/...)
EOF
}

say() { printf '%s\n' "$*"; }
warn() { printf 'install.sh: warning: %s\n' "$*" >&2; }
die() {
	printf 'install.sh: error: %s\n' "$*" >&2
	exit 1
}

MODE=
BINARY=
VERSION=
NO_START=0
FORCE=0
YES=0
UNINSTALL=0
PURGE=0

while [ $# -gt 0 ]; do
	case $1 in
	--system) MODE=system ;;
	--user) MODE=user ;;
	--binary)
		[ $# -ge 2 ] || die "--binary needs a path"
		BINARY=$2
		shift
		;;
	--binary=*) BINARY=${1#--binary=} ;;
	--version)
		[ $# -ge 2 ] || die "--version needs a version (e.g. v1.2.3)"
		VERSION=$2
		shift
		;;
	--version=*) VERSION=${1#--version=} ;;
	--no-start) NO_START=1 ;;
	--force) FORCE=1 ;;
	--yes | -y) YES=1 ;;
	--uninstall) UNINSTALL=1 ;;
	--purge) PURGE=1 ;;
	-h | --help)
		usage
		exit 0
		;;
	*)
		usage >&2
		die "unknown argument: $1"
		;;
	esac
	shift
done

[ -z "$BINARY" ] || [ -z "$VERSION" ] || die "use either --binary or --version, not both"
[ "$PURGE" -eq 0 ] || [ "$UNINSTALL" -eq 1 ] || die "--purge only goes with --uninstall"
if [ "$UNINSTALL" -eq 1 ] && { [ -n "$BINARY" ] || [ -n "$VERSION" ] || [ "$NO_START" -eq 1 ]; }; then
	die "--uninstall doesn't take --binary, --version or --no-start"
fi

UID_NOW=$(id -u)
if [ -z "$MODE" ]; then
	if [ "$UID_NOW" -eq 0 ]; then MODE=system; else MODE=user; fi
fi
if [ "$MODE" = system ] && [ "$UID_NOW" -ne 0 ]; then
	die "--system needs root. Run: sudo sh $0 --system $*  (or use --user for a per-user service)"
fi
if [ "$MODE" = user ] && [ "$UID_NOW" -eq 0 ]; then
	die "--user as root would install a service for root's user manager; use --system"
fi

if [ "$MODE" = system ]; then
	BIN_DIR=/usr/local/bin
	CONF_DIR=/etc/refresher
	UNIT_DIR=/etc/systemd/system
	STATE_DIR=/var/lib/refresher
	OTHER_UNIT_GLOB='/home/*/.config/systemd/user/refresher.service'
else
	[ -n "${HOME:-}" ] || die "HOME is not set"
	CONFIG_HOME=${XDG_CONFIG_HOME:-$HOME/.config}
	STATE_HOME=${XDG_STATE_HOME:-$HOME/.local/state}
	BIN_DIR=$HOME/.local/bin
	CONF_DIR=$CONFIG_HOME/refresher
	UNIT_DIR=$CONFIG_HOME/systemd/user
	STATE_DIR=$STATE_HOME/refresher
	OTHER_UNIT_GLOB=/etc/systemd/system/refresher.service
fi
UNIT=$UNIT_DIR/$PROG.service

systemctl_m() {
	if [ "$MODE" = system ]; then systemctl "$@"; else systemctl --user "$@"; fi
}

confirm() {
	[ "$YES" -eq 1 ] && return 0
	if [ -r /dev/tty ] && [ -w /dev/tty ]; then
		printf '%s [y/N] ' "$1" >/dev/tty
		read -r answer </dev/tty || answer=
		case $answer in y | Y | yes | YES) return 0 ;; esac
		return 1
	fi
	die "$1 Can't ask without a terminal; re-run with --yes"
}

need_systemd() {
	command -v systemctl >/dev/null 2>&1 || die "systemctl not found: refresher runs as a systemd service"
	if [ "$MODE" = user ] && ! systemctl --user show-environment >/dev/null 2>&1; then
		die "no systemd user manager is reachable (systemctl --user). Log in through a normal session (ssh or console, not 'su'/'sudo -u'), or export XDG_RUNTIME_DIR=/run/user/$UID_NOW"
	fi
}

if [ "$UNINSTALL" -eq 1 ]; then
	need_systemd
	if [ -f "$UNIT" ]; then
		systemctl_m disable --now "$PROG" >/dev/null 2>&1 || warn "could not stop/disable $PROG (continuing)"
		rm -f "$UNIT"
		systemctl_m daemon-reload
		say "Removed $UNIT"
	else
		say "No unit at $UNIT"
	fi
	if [ -f "$BIN_DIR/$PROG" ]; then
		rm -f "$BIN_DIR/$PROG"
		say "Removed $BIN_DIR/$PROG"
	fi
	if [ "$PURGE" -eq 1 ]; then
		if confirm "Delete configuration $CONF_DIR and state $STATE_DIR?"; then
			rm -rf "$CONF_DIR" "$STATE_DIR"
			say "Removed $CONF_DIR and $STATE_DIR"
		else
			say "Kept $CONF_DIR and $STATE_DIR"
		fi
	else
		say "Kept configuration ($CONF_DIR) and state ($STATE_DIR); use --purge to remove them"
	fi
	exit 0
fi

need_systemd
command -v docker >/dev/null 2>&1 || die "docker CLI not found"
docker compose version >/dev/null 2>&1 || die "'docker compose version' failed: install the Docker Compose plugin"

ROOTLESS=0
if [ "$MODE" = user ]; then
	if [ -n "${XDG_RUNTIME_DIR:-}" ] && [ -S "$XDG_RUNTIME_DIR/docker.sock" ]; then
		ROOTLESS=1
	else
		ctx_host=$(docker context inspect --format '{{.Endpoints.docker.Host}}' 2>/dev/null || true)
		case $ctx_host in
		*/run/user/"$UID_NOW"/docker.sock) ROOTLESS=1 ;;
		esac
	fi
fi
if [ "$ROOTLESS" -eq 1 ]; then
	if ! DOCKER_HOST="unix://${XDG_RUNTIME_DIR:-/run/user/$UID_NOW}/docker.sock" docker info >/dev/null 2>&1; then
		die "rootless Docker was detected but 'docker info' fails on unix://${XDG_RUNTIME_DIR:-/run/user/$UID_NOW}/docker.sock; is it running (systemctl --user status docker)?"
	fi
elif ! docker info >/dev/null 2>&1; then
	if [ "$MODE" = user ]; then
		die "'docker info' fails as $(id -un). Add the user to the 'docker' group (sudo usermod -aG docker $(id -un), then log in again) or set up rootless Docker; or install system-wide with sudo --system"
	fi
	die "'docker info' fails as root: is Docker running?"
fi

other=
for f in $OTHER_UNIT_GLOB; do
	[ -e "$f" ] && other="$other $f"
done
if [ -n "$other" ]; then
	msg="refresher is already installed in the other mode:$other. Two instances on one Docker daemon would redeploy the same projects twice."
	if [ "$FORCE" -eq 1 ]; then
		warn "$msg Continuing because of --force."
	else
		die "$msg Uninstall it first, or re-run with --force if they use different Docker daemons."
	fi
fi

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT INT TERM

has_assets() { [ -f "$1/packaging/systemd/refresher.service" ] && [ -f "$1/config.example.toml" ]; }

fetch() {
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL --retry 3 -o "$2" "$1"
	elif command -v wget >/dev/null 2>&1; then
		wget -q -O "$2" "$1"
	else
		die "neither curl nor wget is installed"
	fi
}

sha256_of() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | cut -d' ' -f1
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$1" | cut -d' ' -f1
	else
		die "neither sha256sum nor shasum is installed; can't verify the download"
	fi
}

if [ -n "$BINARY" ]; then
	[ -f "$BINARY" ] || die "--binary $BINARY: no such file"
	SRC_BIN=$BINARY
	script_dir=$(cd "$(dirname "$0")" && pwd)
	bin_dir=$(cd "$(dirname "$BINARY")" && pwd)
	if has_assets "$bin_dir"; then
		ASSETS=$bin_dir
	elif has_assets "$script_dir"; then
		ASSETS=$script_dir
	else
		die "packaging/systemd/ and config.example.toml not found next to $BINARY or install.sh; run install.sh from the repository or an extracted release archive"
	fi
	VERSION_LABEL="local build $BINARY"
else
	case $(uname -m) in
	x86_64 | amd64) ARCH=amd64 ;;
	aarch64 | arm64) ARCH=arm64 ;;
	armv7l) ARCH=armv7 ;;
	armv6l) ARCH=armv6 ;;
	*) die "unsupported architecture: $(uname -m) (supported: x86_64, aarch64/arm64, armv7l, armv6l)" ;;
	esac
	if [ -z "$VERSION" ]; then
		fetch "https://api.github.com/repos/$REPO/releases/latest" "$TMP/latest.json" || die "can't query the latest release of $REPO"
		VERSION=$(sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$TMP/latest.json" | head -n 1)
		[ -n "$VERSION" ] || die "can't find the latest release of $REPO"
	fi
	ASSET=${PROG}_${VERSION}_linux_${ARCH}.tar.gz
	BASE=$DOWNLOAD_URL/$VERSION
	say "Downloading $ASSET from $BASE..."
	fetch "$BASE/$ASSET" "$TMP/$ASSET" || die "download failed: $BASE/$ASSET"
	fetch "$BASE/checksums.txt" "$TMP/checksums.txt" || die "download failed: $BASE/checksums.txt"
	want=$(awk -v f="$ASSET" '$2 == f || $2 == "*" f { print $1 }' "$TMP/checksums.txt" | head -n 1)
	[ -n "$want" ] || die "$ASSET is not listed in checksums.txt"
	got=$(sha256_of "$TMP/$ASSET")
	[ "$want" = "$got" ] || die "checksum mismatch for $ASSET (expected $want, got $got)"
	mkdir "$TMP/x"
	tar -xzf "$TMP/$ASSET" -C "$TMP/x"
	ASSETS=$TMP/x/${PROG}_${VERSION}_linux_${ARCH}
	SRC_BIN=$ASSETS/$PROG
	if [ ! -f "$SRC_BIN" ] || ! has_assets "$ASSETS"; then die "unexpected archive layout in $ASSET"; fi
	VERSION_LABEL=$VERSION
fi

UPGRADE=0
[ -f "$UNIT" ] && UPGRADE=1

mkdir -p "$BIN_DIR" "$CONF_DIR/conf.d" "$UNIT_DIR"
# Try it in BIN_DIR ($TMP may be noexec); a broken binary never replaces the installed one.
cp "$SRC_BIN" "$BIN_DIR/.$PROG.new"
chmod 0755 "$BIN_DIR/.$PROG.new"
if ! "$BIN_DIR/.$PROG.new" version >/dev/null 2>&1; then
	rm -f "$BIN_DIR/.$PROG.new"
	die "the $PROG binary from $VERSION_LABEL doesn't run on this machine (wrong architecture?)"
fi
mv -f "$BIN_DIR/.$PROG.new" "$BIN_DIR/$PROG"

if [ -f "$CONF_DIR/config.toml" ]; then
	say "Keeping existing $CONF_DIR/config.toml"
else
	cp "$ASSETS/config.example.toml" "$CONF_DIR/config.toml"
	chmod 0644 "$CONF_DIR/config.toml"
	say "Created $CONF_DIR/config.toml (every key commented: built-in defaults apply)"
fi

sed_escape() { printf '%s' "$1" | sed -e 's/[\\|&]/\\&/g'; }

if [ "$MODE" = system ]; then
	sed -e "s|@BINARY@|$(sed_escape "$BIN_DIR/$PROG")|g" \
		"$ASSETS/packaging/systemd/refresher.service" >"$TMP/unit"
else
	# The service doesn't inherit XDG_*; pass non-default paths explicitly.
	ARGS=
	[ -z "${XDG_CONFIG_HOME:-}" ] || ARGS="$ARGS --config $CONF_DIR/config.toml"
	[ -z "${XDG_STATE_HOME:-}" ] || ARGS="$ARGS --state-dir $STATE_DIR"
	if [ "$ROOTLESS" -eq 1 ]; then rootless_sed='s|^@ROOTLESS@||'; else rootless_sed='/^@ROOTLESS@/d'; fi
	sed -e "s|@BINARY@|$(sed_escape "$BIN_DIR/$PROG")|g" \
		-e "s|@ARGS@|$(sed_escape "$ARGS")|g" \
		-e "$rootless_sed" \
		"$ASSETS/packaging/systemd/refresher-user.service" >"$TMP/unit"
fi
cp "$TMP/unit" "$UNIT.new"
chmod 0644 "$UNIT.new"
mv -f "$UNIT.new" "$UNIT"

systemctl_m daemon-reload
if [ "$NO_START" -eq 1 ]; then
	systemctl_m enable "$PROG" >/dev/null 2>&1
	STARTED="enabled, not started (--no-start)"
elif [ "$UPGRADE" -eq 1 ] && systemctl_m is-active --quiet "$PROG"; then
	systemctl_m enable "$PROG" >/dev/null 2>&1
	systemctl_m restart "$PROG"
	STARTED="restarted"
else
	systemctl_m enable --now "$PROG" >/dev/null 2>&1
	STARTED="enabled and started"
fi

LINGER=
if [ "$MODE" = user ]; then
	user=$(id -un)
	if loginctl enable-linger "$user" >/dev/null 2>&1; then
		LINGER="lingering enabled (runs without a login session)"
	else
		LINGER="could not enable lingering; run: sudo loginctl enable-linger $user  (otherwise it stops when you log out)"
		warn "$LINGER"
	fi
	case ":$PATH:" in
	*":$BIN_DIR:"*) ;;
	*) warn "$BIN_DIR is not in your PATH; add it to run 'refresher status' directly" ;;
	esac
fi

if [ "$MODE" = system ]; then JFLAG=; SFLAG=; SUDO="sudo "; else JFLAG=" --user"; SFLAG=" --user"; SUDO=; fi
say ""
if [ "$UPGRADE" -eq 1 ]; then say "refresher upgraded ($VERSION_LABEL)"; else say "refresher installed ($VERSION_LABEL)"; fi
say "  mode:     $MODE$([ "$ROOTLESS" -eq 1 ] && printf ' (rootless Docker)')"
say "  binary:   $BIN_DIR/$PROG"
say "  config:   $CONF_DIR/config.toml (+ $CONF_DIR/conf.d/*.toml)"
say "  state:    $STATE_DIR"
say "  unit:     $UNIT ($STARTED)"
[ -z "$LINGER" ] || say "  linger:   $LINGER"
say ""
say "Logs:     journalctl$JFLAG -u $PROG -f"
say "Status:   $SUDO$BIN_DIR/$PROG status"
say "Reload:   ${SUDO}systemctl$SFLAG reload $PROG   (after editing the config)"
