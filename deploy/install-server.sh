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
#   - opens the UDP port, and lets the tunnel's forwarded packets through, in
#     every firewall that is in use: ufw and firewalld through their own
#     commands; iptables and nftables (each table with its own input or
#     forward chain, such as a provider's default-drop chain) through rules
#     of its own, marked "tsubasa", that the service adds when it starts,
#     takes away when it stops, and checks every five minutes. It saves no
#     other rule and changes no rule but its own. (With nftables tsubasa-tun
#     itself has some as well since 313, in tables named tsubasa_..., while it
#     runs.);
#   - writes the phone's profile to /etc/tsubasa/phone-profile.yaml, and
#     prints it with the password hidden (TSUBASA_SHOW=1 prints it whole).
#
# The phone's client (Clash Meta with tsubasa, branch feature/tsubasa-proxy of
# momooy/ClashMetaForAndroid) has tsubasa 313.43 inside it, the same as is
# installed here. Any two of 310, 312 and 313 work together: an older client
# goes on with this server, and this client with an older server.
#
# Run again on a server that has an older one, it puts the new one in its place
# and keeps the password, the port and the profile's address. To go back:
# TSUBASA_TAG=v310.30.
#
# Settings, from the environment: TSUBASA_PORT (UDP port, default 15300),
# TSUBASA_TAG (release to install, default v313.43), TSUBASA_UNINSTALL=1 (take
# it all away again), TSUBASA_SHOW=1 (print the password too),
# TSUBASA_CHECK=1 (only look: say what it finds and would do, change nothing).
set -euo pipefail

TAG=${TSUBASA_TAG:-v313.43}
PORT=${TSUBASA_PORT:-15300}
REPO=AFK-in-RL/tsubasa
GO_VERSION=1.27.5
ETC=/etc/tsubasa
UNIT=/etc/systemd/system/tsubasa-tun.service
FW=/usr/local/lib/tsubasa/firewall.sh
TUN=tsub0

say()  { printf '\033[1;32m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m!!\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[1;31mxx\033[0m %s\n' "$*" >&2; exit 1; }

[ "$(id -u)" -eq 0 ] || die "run it as root: curl ... | sudo bash"
command -v systemctl >/dev/null && [ -d /run/systemd/system ] || die "this system has no systemd; the script only knows systemd"

# ---------------------------------------------------------------- uninstall
if [ "${TSUBASA_UNINSTALL:-}" = 1 ]; then
	systemctl disable --now tsubasa-firewall.timer 2>/dev/null || true
	systemctl disable --now tsubasa-tun 2>/dev/null || true   # its stop takes its own firewall rules away
	if [ -f "$ETC/port" ]; then
		p=$(cat "$ETC/port")
		[ -x "$FW" ] && "$FW" close "$p" "$TUN" || true
		command -v ufw >/dev/null && ufw delete allow "$p/udp" >/dev/null 2>&1 || true
		command -v firewall-cmd >/dev/null && firewall-cmd --permanent --remove-port="$p/udp" >/dev/null 2>&1 && firewall-cmd --reload >/dev/null 2>&1 || true
	fi
	rm -f "$UNIT" /etc/systemd/system/tsubasa-firewall.service /etc/systemd/system/tsubasa-firewall.timer /usr/local/bin/tsubasa-tun "$FW"
	rmdir /usr/local/lib/tsubasa 2>/dev/null || true
	systemctl daemon-reload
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
CHECK=${TSUBASA_CHECK:-}
if [ ${#need[@]} -gt 0 ] && [ "$CHECK" = 1 ]; then
	say "would install: ${need[*]}"
elif [ ${#need[@]} -gt 0 ]; then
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
if [ ! -c /dev/net/tun ] && [ "$CHECK" != 1 ]; then
	modprobe tun 2>/dev/null || true
	mkdir -p /dev/net
	[ -c /dev/net/tun ] || mknod /dev/net/tun c 10 200 2>/dev/null || true
	chmod 0666 /dev/net/tun 2>/dev/null || true
fi
if [ "$CHECK" = 1 ] && ! command -v ip >/dev/null; then
	if [ -c /dev/net/tun ]; then say "/dev/net/tun is there (opening it is tried once ip is installed)"; else warn "/dev/net/tun is missing"; fi
elif ! ip tuntap add dev tsbcheck0 mode tun 2>/dev/null; then
	case "$VIRT" in
		openvz|lxc|lxc-libvirt|docker|podman|container-other)
			die "this VPS is a container ($VIRT) without TUN. Turn on TUN/TAP in the hosting panel (often under Settings or Features), reboot it, and run this again." ;;
		*)
			die "a TUN device cannot be opened here. If the hosting panel has a TUN/TAP switch, turn it on, reboot, and run this again." ;;
	esac
else
	ip link del tsbcheck0 2>/dev/null || true
	say "TUN works"
fi

if [ "$CHECK" = 1 ]; then
	if command -v ss >/dev/null && ss -Hlun "sport = :$PORT" | grep -q .; then
		warn "UDP $PORT is in use: run with TSUBASA_PORT=another number"
	else
		say "UDP $PORT is free"
	fi
	command -v ufw >/dev/null && ufw status 2>/dev/null | grep -q "Status: active" && say "ufw is active: would run ufw allow $PORT/udp"
	command -v firewall-cmd >/dev/null && firewall-cmd --state >/dev/null 2>&1 && say "firewalld is running: would add $PORT/udp to it"
	command -v iptables >/dev/null && say "iptables ($(iptables -V 2>/dev/null)): would insert, while the service runs, INPUT udp dport $PORT and FORWARD -i/-o $TUN accept rules marked tsubasa"
	if command -v nft >/dev/null; then
		nft list chains 2>/dev/null | awk '/^table /{t=$2" "$3} /^[ \t]*chain /{c=$2} /hook (input|forward)[ ;]/{print t, c, ($0 ~ /policy drop/ ? "(policy drop)" : "")}' |
			grep -v -E '^(ip|ip6) (filter|nat|mangle|raw|security) |firewalld ' |
			while read -r line; do say "nftables chain $line: would insert accept rules marked tsubasa while the service runs"; done
	fi
	systemctl is-active -q tsubasa-tun 2>/dev/null && say "tsubasa-tun is installed and running already"
	say "check only: nothing was changed"
	exit 0
fi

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
TSUBASA_PORT=$PORT
TSUBASA_FLAGS=-mode server -listen :$PORT -tun $TUN -tun-addr 10.9.0.1/24 -gateway -fec -obfs -streams
EOF
umask 022
cat > "$UNIT" <<'EOF'
[Unit]
Description=tsubasa TUN exit (for yamabiko and the Android client)
Documentation=https://github.com/AFK-in-RL/tsubasa
After=network-online.target nftables.service firewalld.service ufw.service netfilter-persistent.service
Wants=network-online.target

[Service]
Type=exec
EnvironmentFile=/etc/tsubasa/tun.env
# Its own firewall rules, and only those ("+": with full rights).
ExecStartPre=+/usr/local/lib/tsubasa/firewall.sh open ${TSUBASA_PORT} tsub0
ExecStart=/usr/local/bin/tsubasa-tun $TSUBASA_FLAGS
ExecReload=/bin/kill -HUP $MAINPID
ExecStopPost=+/usr/local/lib/tsubasa/firewall.sh close ${TSUBASA_PORT} tsub0
Restart=on-failure
RestartSec=5s
KillSignal=SIGTERM
TimeoutStopSec=20s
LimitNOFILE=1048576
AmbientCapabilities=CAP_NET_ADMIN CAP_NET_RAW CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_ADMIN CAP_NET_RAW CAP_NET_BIND_SERVICE CAP_CHOWN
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
mkdir -p "$(dirname "$FW")"
cat > "$FW" <<'EOF'
#!/bin/sh
# Made by tsubasa's install-server.sh. Opens (open) or closes (close) the
# exit's UDP port, and lets the tunnel's forwarded packets through, in
# iptables and in every nftables table that has a base chain of its own on
# the input or forward hook (in nftables a packet that one table accepts is
# still dropped by another's chain, so each needs the rule). Only rules
# marked "tsubasa" are added or taken away; nothing is saved.
#   firewall.sh open|close PORT [TUN]
set -u
act=${1:?open or close}; port=${2:?port}; tun=${3:-tsub0}
tag=tsubasa

ipt() { # ipt TOOL ARGS...: add or remove one rule in iptables / ip6tables
	tool=$1; shift
	command -v "$tool" >/dev/null || return 0
	if [ "$act" = open ]; then
		"$tool" -C "$@" -m comment --comment "$tag" -j ACCEPT 2>/dev/null ||
			"$tool" -I "$@" -m comment --comment "$tag" -j ACCEPT 2>/dev/null
	else
		while "$tool" -D "$@" -m comment --comment "$tag" -j ACCEPT 2>/dev/null; do :; done
	fi
}
for t in iptables ip6tables; do
	ipt "$t" INPUT -p udp --dport "$port"
	ipt "$t" FORWARD -i "$tun"
	ipt "$t" FORWARD -o "$tun"
done

command -v nft >/dev/null || exit 0
# Base chains on the input and forward hooks: "family table chain hook". The
# tables iptables and firewalld keep are left to them.
nft list chains 2>/dev/null | awk '
	/^table /            { fam = $2; tbl = $3 }
	/^[ \t]*chain /      { ch = $2 }
	/hook input[ ;]/     { print fam, tbl, ch, "input" }
	/hook forward[ ;]/   { print fam, tbl, ch, "forward" }' |
while read -r fam tbl ch hook; do
	case "$fam" in ip|ip6|inet) ;; *) continue ;; esac
	case "$tbl" in firewalld) continue ;; esac
	case "$fam:$tbl" in ip:filter|ip:nat|ip:mangle|ip:raw|ip:security|ip6:filter|ip6:nat|ip6:mangle|ip6:raw|ip6:security)
		command -v iptables >/dev/null && continue ;;   # iptables's own (iptables-nft): done above
	esac
	if [ "$act" = open ]; then
		nft list chain "$fam" "$tbl" "$ch" 2>/dev/null | grep -q "comment \"$tag\"" && continue
		if [ "$hook" = input ]; then
			nft insert rule "$fam" "$tbl" "$ch" udp dport "$port" accept comment "\"$tag\"" 2>/dev/null
		else
			nft insert rule "$fam" "$tbl" "$ch" iifname "$tun" accept comment "\"$tag\"" 2>/dev/null
			nft insert rule "$fam" "$tbl" "$ch" oifname "$tun" accept comment "\"$tag\"" 2>/dev/null
		fi
	else
		nft -a list chain "$fam" "$tbl" "$ch" 2>/dev/null | sed -n "s/.*comment \"$tag\".*# handle \([0-9]*\).*/\1/p" |
			while read -r h; do nft delete rule "$fam" "$tbl" "$ch" handle "$h" 2>/dev/null; done
	fi
done
exit 0
EOF
chmod 0755 "$FW"

# A provider's rules may be loaded again after the service has started:
# put its own back every five minutes (it adds nothing that is there).
cat > /etc/systemd/system/tsubasa-firewall.service <<'EOF'
[Unit]
Description=tsubasa: keep the exit's own firewall rules in place
Requisite=tsubasa-tun.service
After=tsubasa-tun.service

[Service]
Type=oneshot
EnvironmentFile=/etc/tsubasa/tun.env
ExecStart=/usr/local/lib/tsubasa/firewall.sh open ${TSUBASA_PORT} tsub0
EOF
cat > /etc/systemd/system/tsubasa-firewall.timer <<'EOF'
[Unit]
Description=tsubasa: check the exit's own firewall rules every five minutes

[Timer]
OnActiveSec=5min
OnUnitActiveSec=5min

[Install]
WantedBy=timers.target
EOF

opened=""
if command -v ufw >/dev/null && ufw status 2>/dev/null | grep -q "Status: active"; then
	ufw allow "$PORT/udp" comment tsubasa >/dev/null
	opened="ufw, "
fi
if command -v firewall-cmd >/dev/null && firewall-cmd --state >/dev/null 2>&1; then
	firewall-cmd --permanent --add-port="$PORT/udp" >/dev/null
	firewall-cmd --reload >/dev/null
	opened="${opened}firewalld, "
fi
command -v iptables >/dev/null && opened="${opened}iptables, "
if command -v nft >/dev/null; then
	others=$(nft list chains 2>/dev/null | awk '/^table /{t=$2" "$3} /hook (input|forward)[ ;]/{print t}' | sort -u |
		grep -v -E '^(ip|ip6) (filter|nat|mangle|raw|security)$|firewalld$' | tr '\n' ',' | sed 's/,$//; s/,/, /g' || true)
	[ -n "$others" ] && opened="${opened}nftables ($others), "
fi
opened=${opened%, }

# ---------------------------------------------------------------- start
systemctl daemon-reload
systemctl enable -q tsubasa-tun
systemctl restart tsubasa-tun
systemctl enable -q --now tsubasa-firewall.timer
sleep 3
if ! systemctl is-active -q tsubasa-tun; then
	journalctl -u tsubasa-tun -n 30 --no-pager >&2 || true
	die "tsubasa-tun did not stay up; its log is above"
fi
say "tsubasa-tun is running"
[ -n "$opened" ] && say "UDP $PORT opened, and the tunnel let through, in: $opened"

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
say "done. The phone's profile is in $ETC/phone-profile.yaml (readable by root only):"
echo "--------------------------------------------------------------------"
if [ "${TSUBASA_SHOW:-}" = 1 ]; then
	cat "$ETC/phone-profile.yaml"
else
	sed 's/^\(  password: \).*/\1"(hidden: sudo cat '"$ETC"'\/phone-profile.yaml)"/' "$ETC/phone-profile.yaml"
fi
echo "--------------------------------------------------------------------"
echo "It holds the tunnel's password: copy it to the phone yourself, and to nobody else."
echo "If the hosting company has its own firewall (a security group in the"
echo "web panel: AWS, Google Cloud, Oracle, Alibaba, Tencent, Vultr...), allow UDP $PORT there too:"
echo "this script cannot reach it."
