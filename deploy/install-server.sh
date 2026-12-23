#!/usr/bin/env bash
# SPDX-License-Identifier: PolyForm-Noncommercial-1.0.0
#
# One command on a fresh Linux VPS: tsubasa-tun as an exit for yamabiko and
# for the Android client (Clash Meta with tsubasa), started now and at boot.
#
#   curl -fsSL https://raw.githubusercontent.com/momooy/tsubasa/feature/android-quickstart/deploy/install-server.sh | sudo bash
#
# What it does, and asks nothing:
#   - checks the system: systemd, the processor (amd64 or arm64), the kind of
#     virtual machine, and that a TUN device can be opened;
#   - installs what it needs (curl, tar, iptables) with the system's package
#     manager;
#   - puts tsubasa-tun in /usr/local/bin, from the release (its checksum
#     checked), or built from source where there is none for this machine;
#   - makes a random password, kept in /etc/tsubasa/tun.env (run again, it
#     keeps it), and a systemd service started with
#     -gateway -fec -obfs -streams;
#   - opens the UDP port in ufw, firewalld or iptables, whichever is in use;
#   - prints the block for the phone's profile, and keeps it in
#     /etc/tsubasa/phone-profile.yaml.
#
# Settings, from the environment: TSUBASA_PORT (UDP port, default 15300),
# TSUBASA_TAG (release to install, default v310.30), TSUBASA_UNINSTALL=1 (take
# it all away again).
set -euo pipefail

TAG=${TSUBASA_TAG:-v310.30}
PORT=${TSUBASA_PORT:-15300}
REPO=AFK-in-RL/tsubasa
GO_VERSION=1.27.5
ETC=/etc/tsubasa
UNIT=/etc/systemd/system/tsubasa-tun.service

say()  { printf '\033[1;32m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m!!\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[1;31mxx\033[0m %s\n' "$*" >&2; exit 1; }

[ "$(id -u)" -eq 0 ] || die "run it as root: curl ... | sudo bash"
command -v systemctl >/dev/null && [ -d /run/systemd/system ] || die "this system has no systemd; the script only knows systemd"

# ---------------------------------------------------------------- uninstall
if [ "${TSUBASA_UNINSTALL:-}" = 1 ]; then
	systemctl disable --now tsubasa-tun 2>/dev/null || true
	rm -f "$UNIT" /usr/local/bin/tsubasa-tun
	systemctl daemon-reload
	if [ -f "$ETC/port" ]; then
		p=$(cat "$ETC/port")
		command -v ufw >/dev/null && ufw delete allow "$p/udp" >/dev/null 2>&1 || true
		command -v firewall-cmd >/dev/null && firewall-cmd --permanent --remove-port="$p/udp" >/dev/null 2>&1 && firewall-cmd --reload >/dev/null 2>&1 || true
		iptables -D INPUT -p udp --dport "$p" -m comment --comment tsubasa -j ACCEPT 2>/dev/null || true
	fi
	rm -rf "$ETC"
	say "tsubasa-tun is gone"
	exit 0
fi

# ---------------------------------------------------------------- machine
case "$(uname -m)" in
	x86_64|amd64) ARCH=amd64 ;;
	aarch64|arm64) ARCH=arm64 ;;
	*) die "processor $(uname -m): only amd64 and arm64 are known" ;;
esac
. /etc/os-release 2>/dev/null || true
VIRT=$(systemd-detect-virt 2>/dev/null || echo unknown)
say "system: ${PRETTY_NAME:-unknown}, $ARCH, virtualisation: $VIRT"

# ---------------------------------------------------------------- packages
need=()
command -v curl >/dev/null || need+=(curl)
command -v tar >/dev/null || need+=(tar)
command -v iptables >/dev/null || command -v nft >/dev/null || need+=(iptables)
command -v ip >/dev/null || need+=(iproute2)
command -v sha256sum >/dev/null || need+=(coreutils)
if [ ${#need[@]} -gt 0 ]; then
	say "installing ${need[*]}"
	if command -v apt-get >/dev/null; then
		DEBIAN_FRONTEND=noninteractive apt-get update -qq
		DEBIAN_FRONTEND=noninteractive apt-get install -y -qq "${need[@]}" >/dev/null
	elif command -v dnf >/dev/null; then
		dnf install -y -q "${need[@]/iproute2/iproute}" >/dev/null
	elif command -v yum >/dev/null; then
		yum install -y -q "${need[@]/iproute2/iproute}" >/dev/null
	else
		die "no apt, dnf or yum: install ${need[*]} by hand and run it again"
	fi
fi

# ---------------------------------------------------------------- TUN
if [ ! -c /dev/net/tun ]; then
	modprobe tun 2>/dev/null || true
	mkdir -p /dev/net
	[ -c /dev/net/tun ] || mknod /dev/net/tun c 10 200 2>/dev/null || true
	chmod 0666 /dev/net/tun 2>/dev/null || true
fi
if ! ip tuntap add dev tsbcheck0 mode tun 2>/dev/null; then
	case "$VIRT" in
		openvz|lxc|lxc-libvirt|docker|podman|container-other)
			die "this VPS is a container ($VIRT) without TUN. Turn on TUN/TAP in the hosting panel (often under Settings or Features), reboot it, and run this again." ;;
		*)
			die "a TUN device cannot be opened here. If the hosting panel has a TUN/TAP switch, turn it on, reboot, and run this again." ;;
	esac
fi
ip link del tsbcheck0 2>/dev/null || true
say "TUN works"

# ---------------------------------------------------------------- binary
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
installed=""
if [ -x /usr/local/bin/tsubasa-tun ] && /usr/local/bin/tsubasa-tun -version 2>&1 | grep -q "${TAG#v}"; then
	installed=yes
	say "tsubasa-tun ${TAG} is installed already"
fi
if [ -z "$installed" ]; then
	say "fetching tsubasa-tun ${TAG}"
	api=$(curl -fsSL "https://api.github.com/repos/$REPO/releases/tags/$TAG" 2>/dev/null || true)
	url=$(printf '%s' "$api" | grep -o '"browser_download_url": *"[^"]*-linux-'"$ARCH"'\.tar\.gz"' | head -1 | sed 's/.*"\(https[^"]*\)"/\1/' || true)
	sums=$(printf '%s' "$api" | grep -o '"browser_download_url": *"[^"]*SHA256SUMS[^"]*"' | head -1 | sed 's/.*"\(https[^"]*\)"/\1/' || true)
	if [ -n "$url" ]; then
		curl -fsSL -o "$WORK/${url##*/}" "$url"
		if [ -n "$sums" ]; then
			curl -fsSL -o "$WORK/SUMS" "$sums"
			(cd "$WORK" && grep " ${url##*/}\$" SUMS | sha256sum -c - >/dev/null) || die "the release archive does not match its checksum"
			say "checksum checked"
		else
			warn "the release has no checksum file; going on without"
		fi
		tar -xzf "$WORK/${url##*/}" -C "$WORK"
		bin=$(find "$WORK" -type f -name tsubasa-tun | head -1)
		[ -n "$bin" ] || die "the release archive holds no tsubasa-tun"
	else
		say "no release archive for linux/$ARCH: building from source (a few minutes)"
		command -v git >/dev/null || { command -v apt-get >/dev/null && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq git >/dev/null; } || { command -v dnf >/dev/null && dnf install -y -q git >/dev/null; } || { command -v yum >/dev/null && yum install -y -q git >/dev/null; }
		command -v git >/dev/null || die "git is needed to build from source"
		curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${ARCH}.tar.gz" | tar -xz -C "$WORK"
		git clone -q --depth 1 --branch "$TAG" "https://github.com/$REPO" "$WORK/src"
		(cd "$WORK/src" && CGO_ENABLED=0 GOFLAGS=-trimpath GOPATH="$WORK/gopath" GOCACHE="$WORK/gocache" \
			"$WORK/go/bin/go" build -ldflags "-s -w -X github.com/AFK-in-RL/tsubasa/version.Version=${TAG#v}" -o "$WORK/tsubasa-tun" ./cmd/tsubasa-tun)
		bin="$WORK/tsubasa-tun"
	fi
	install -m 0755 "$bin" /usr/local/bin/tsubasa-tun
	say "installed $(/usr/local/bin/tsubasa-tun -version 2>&1 | head -1)"
fi

# ---------------------------------------------------------------- port
mkdir -p "$ETC"
chmod 700 "$ETC"
if [ -f "$ETC/port" ] && [ -z "${TSUBASA_PORT:-}" ]; then
	PORT=$(cat "$ETC/port")
fi
if ! systemctl is-active -q tsubasa-tun 2>/dev/null && command -v ss >/dev/null && ss -Hlun "sport = :$PORT" | grep -q .; then
	die "UDP port $PORT is in use by another program; run again with TSUBASA_PORT=another number"
fi
echo "$PORT" > "$ETC/port"

# ---------------------------------------------------------------- password and service
if [ -f "$ETC/tun.env" ] && grep -q '^TSUBASA_PASSWORD=' "$ETC/tun.env"; then
	PASSWORD=$(grep '^TSUBASA_PASSWORD=' "$ETC/tun.env" | head -1 | cut -d= -f2-)
	say "keeping the password made before"
else
	PASSWORD=$(head -c 24 /dev/urandom | base64 | tr '+/' '-_' | tr -d '=\n')
fi
umask 077
cat > "$ETC/tun.env" <<EOF
# Read by tsubasa-tun.service. Made by install-server.sh.
TSUBASA_PASSWORD=$PASSWORD
TSUBASA_FLAGS=-mode server -listen :$PORT -tun-addr 10.9.0.1/24 -gateway -fec -obfs -streams
EOF
umask 022
cat > "$UNIT" <<'EOF'
[Unit]
Description=tsubasa TUN exit (for yamabiko and the Android client)
Documentation=https://github.com/AFK-in-RL/tsubasa
After=network-online.target
Wants=network-online.target

[Service]
Type=exec
EnvironmentFile=/etc/tsubasa/tun.env
ExecStart=/usr/local/bin/tsubasa-tun $TSUBASA_FLAGS
Restart=on-failure
RestartSec=5s
KillSignal=SIGTERM
TimeoutStopSec=20s
LimitNOFILE=1048576
AmbientCapabilities=CAP_NET_ADMIN CAP_NET_RAW
CapabilityBoundingSet=CAP_NET_ADMIN CAP_NET_RAW
DeviceAllow=/dev/net/tun rw
NoNewPrivileges=yes
ProtectHome=yes
ProtectControlGroups=yes
RestrictNamespaces=yes
LockPersonality=yes

[Install]
WantedBy=multi-user.target
EOF

# ---------------------------------------------------------------- firewall
opened=""
if command -v ufw >/dev/null && ufw status 2>/dev/null | grep -q "Status: active"; then
	ufw allow "$PORT/udp" comment tsubasa >/dev/null
	opened="ufw"
elif command -v firewall-cmd >/dev/null && firewall-cmd --state >/dev/null 2>&1; then
	firewall-cmd --permanent --add-port="$PORT/udp" >/dev/null
	firewall-cmd --reload >/dev/null
	opened="firewalld"
elif command -v iptables >/dev/null; then
	if ! iptables -C INPUT -p udp --dport "$PORT" -m comment --comment tsubasa -j ACCEPT 2>/dev/null; then
		iptables -I INPUT 1 -p udp --dport "$PORT" -m comment --comment tsubasa -j ACCEPT 2>/dev/null ||
			iptables -I INPUT 1 -p udp --dport "$PORT" -j ACCEPT
	fi
	opened="iptables"
	# Keep the rule across reboots where the system keeps iptables rules.
	if command -v netfilter-persistent >/dev/null; then
		netfilter-persistent save >/dev/null 2>&1 || true
	elif [ -d /etc/iptables ]; then
		iptables-save > /etc/iptables/rules.v4 2>/dev/null || true
	elif [ -f /etc/sysconfig/iptables ]; then
		iptables-save > /etc/sysconfig/iptables 2>/dev/null || true
	fi
fi
[ -n "$opened" ] && say "UDP $PORT opened in $opened"

# ---------------------------------------------------------------- start
systemctl daemon-reload
systemctl enable -q tsubasa-tun
systemctl restart tsubasa-tun
sleep 3
if ! systemctl is-active -q tsubasa-tun; then
	journalctl -u tsubasa-tun -n 30 --no-pager >&2 || true
	die "tsubasa-tun did not stay up; its log is above"
fi
say "tsubasa-tun is running"

# ---------------------------------------------------------------- the phone's profile
IP=$(curl -4 -fsS --max-time 5 https://api.ipify.org 2>/dev/null || curl -4 -fsS --max-time 5 https://ifconfig.me 2>/dev/null || true)
[ -n "$IP" ] || IP=$(ip -4 route get 1.1.1.1 2>/dev/null | sed -n 's/.* src \([0-9.]*\).*/\1/p')
[ -n "$IP" ] || IP="THIS-VPS-ADDRESS"
umask 077
cat > "$ETC/phone-profile.yaml" <<EOF
# Clash Meta profile for the Android client with tsubasa.
# Import it in the app as a profile from a file.
mode: rule
log-level: info

tsubasa:
  server: "$IP:$PORT"
  password: "$PASSWORD"
  config: |
    [obfs]
    enabled = true
    prefix = "tls"
    [fec]
    enabled = true

proxy-groups:
  - name: PROXY
    type: select
    proxies: [tsubasa, DIRECT]

rules:
  - GEOIP,LAN,DIRECT,no-resolve
  # - GEOIP,CN,DIRECT        # keep sites of a country off the tunnel
  - MATCH,PROXY
EOF
umask 022

echo
say "done. The phone's profile (also in $ETC/phone-profile.yaml):"
echo "--------------------------------------------------------------------"
cat "$ETC/phone-profile.yaml"
echo "--------------------------------------------------------------------"
echo "Keep it to yourself: it holds the tunnel's password."
echo "If the hosting company has its own firewall (a security group in the"
echo "web panel: AWS, Google Cloud, Oracle, Alibaba, Tencent...), allow UDP $PORT there too."
