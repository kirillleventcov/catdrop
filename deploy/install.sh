#!/usr/bin/env bash
#
# Puts a catdrop node (catnode) on a Linux server: relay, STUN, hop, short
# links and the browser app, under systemd, with a certificate from Let's
# Encrypt.
#
#   curl -fsSL https://github.com/kirillleventcov/catdrop/releases/latest/download/install.sh | sudo bash
#
# Run it again to upgrade; it keeps your settings. With options:
#
#   curl -fsSL .../install.sh | sudo bash -s -- --hostname=node.example.org
#
# Everything is in functions and the last line starts it, so that a download
# cut short runs nothing.
set -euo pipefail

REPO=https://github.com/kirillleventcov/catdrop
CONF=/etc/catnode/catnode.env
UNIT=/etc/systemd/system/catnode.service
BIN=/usr/local/bin/catnode
SHARE=/usr/local/share/catnode
STATE=/var/lib/catnode

usage() {
  cat <<EOF
Installs or upgrades a catdrop node on this server.

  --hostname=NAME    the DNS name that points at this server. Without one, the
                     node is named after its address, as 203-0-113-7.sslip.io
  --operator=NAME    who runs the node, shown to people who use it
  --country=CC       where it runs, as two letters, such as DE
  --registry=ADDR    a registry the node is listed in (https://...#regkey:...)
  --no-web           do not serve the browser app
  --version=TAG      a particular release instead of the newest
  --archive=FILE     install from a local catnode-linux-*.tar.gz (make dist-node)
  --yes              ask nothing
  --force            go on when DNS does not point here
  --uninstall        remove the node, keeping its settings and keys
  --purge            with --uninstall, remove those too
EOF
}

say()  { printf '\033[1m==>\033[0m %s\n' "$*"; }
warn() { printf 'WARNING: %s\n' "$*" >&2; }
die()  { printf 'error: %s\n' "$*" >&2; exit 1; }

# conf_get prints a setting from the settings file, or nothing.
conf_get() {
  [[ -f $CONF ]] || return 0
  sed -n "s/^$1=//p" "$CONF" | tail -n 1 | sed 's/^"\(.*\)"$/\1/'
}

# conf_set writes a setting, and leaves every other line as it is.
conf_set() {
  local tmp
  case $2 in *[\"\\]* | *$'\n'*) die "$1 cannot contain quotes, backslashes or line breaks" ;; esac
  tmp=$(mktemp "$CONF.XXXXXX")
  sed "/^$1=/d" "$CONF" > "$tmp"
  printf '%s="%s"\n' "$1" "$2" >> "$tmp"
  chmod 0644 "$tmp"
  mv "$tmp" "$CONF"
}

# ask puts a question to the person at the terminal, who is not on standard
# input when this script is piped into bash.
ask() {
  local answer=
  if [[ -z $YES ]] && { true < /dev/tty; } 2>/dev/null; then
    read -r -p "$1" answer < /dev/tty || true
  fi
  printf '%s' "$answer"
}

is_private() {
  [[ $1 =~ ^(0|10|127)\. || $1 =~ ^192\.168\. || $1 =~ ^169\.254\. ||
    $1 =~ ^172\.(1[6-9]|2[0-9]|3[01])\. || $1 =~ ^100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])\. ]]
}

# public_ip prints this server's public IPv4 address. Where the provider
# translates addresses (AWS, Google Cloud), only the outside can tell.
public_ip() {
  local ip
  ip=$(ip -4 route get 1.1.1.1 2>/dev/null | sed -n 's/.* src \([0-9.]*\).*/\1/p' | head -n 1)
  if [[ -z $ip ]] || is_private "$ip"; then
    ip=$(curl -4fsS --max-time 10 https://icanhazip.com 2>/dev/null | tr -d '[:space:]' || true)
  fi
  [[ $ip =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] && printf '%s' "$ip"
  return 0
}

# check_dns stops before Let's Encrypt is asked for a certificate it would
# refuse: failures count against a limit.
check_dns() {
  local host=$1 ip=$2 found addr wrong=
  found=$(getent ahosts "$host" | awk '{print $1}' | sort -u || true)
  if [[ -z $found ]]; then
    dns_problem "$host does not resolve. Create an A record for it pointing at ${ip:-this server}, then run this again."
    return 0
  fi
  for addr in $found; do
    if [[ $addr == *:* ]]; then
      ip -6 addr show 2>/dev/null | grep -qiF " $addr/" || wrong+=" $addr"
    elif [[ -n $ip && $addr != "$ip" ]]; then
      wrong+=" $addr"
    fi
  done
  [[ -z $wrong ]] || dns_problem "$host resolves to$wrong, which is not this server (${ip:-address unknown}).
Correct its A or AAAA record. If it is on Cloudflare, set it to \"DNS only\":
their proxy does not pass the relay's traffic on."
}

dns_problem() {
  [[ -n $FORCE ]] || die "$1
(--force goes on regardless.)"
  warn "$1"
}

# check_ports finds a web server that is in the way.
check_ports() {
  local port who
  command -v ss >/dev/null || return 0
  for port in 443 80 8443; do
    who=$(ss -Hltnp "sport = :$port" 2>/dev/null | grep -v '"catnode"' | sed -n 's/.*users:((\"\([^\"]*\)\".*/\1/p' | head -n 1 || true)
    [[ -z $who ]] || die "port $port is taken by $who. A node needs 443, 80 and 8443 to itself;
stop $who, or use another server."
  done
}

fetch() {
  local arch base name
  if [[ -n $ARCHIVE ]]; then
    cp "$ARCHIVE" "$TMP/node.tar.gz"
  else
    case $(uname -m) in
      x86_64 | amd64) arch=amd64 ;;
      aarch64 | arm64) arch=arm64 ;;
      *) die "there is no build for $(uname -m); build catnode from source, see $REPO" ;;
    esac
    name=catnode-linux-$arch.tar.gz
    base=$REPO/releases/latest/download
    [[ -z $VERSION ]] || base=$REPO/releases/download/$VERSION
    say "Downloading $name"
    curl -fL --retry 3 --progress-bar -o "$TMP/node.tar.gz" "$base/$name" ||
      die "could not download $base/$name"
    curl -fsSL --retry 3 -o "$TMP/sums" "$base/SHA256SUMS-node" ||
      die "could not download $base/SHA256SUMS-node"
    (cd "$TMP" && awk -v n="$name" '$2 == n {print $1 "  node.tar.gz"}' sums > want &&
      [[ -s want ]] && sha256sum -c --quiet want) || die "the download does not match its checksum"
  fi
  mkdir "$TMP/node"
  tar -xzf "$TMP/node.tar.gz" -C "$TMP/node" --strip-components=1 --no-same-owner
  # Not -x: /tmp may be mounted noexec, where nothing passes for executable.
  [[ -f $TMP/node/catnode && -f $TMP/node/catnode.service ]] || die "that archive is not a catnode release"
}

settings() {
  local host ip operator
  ip=$(public_ip)
  host=${HOSTNAME_ARG:-$(conf_get CATNODE_HOSTNAME)}
  if [[ -z $host ]]; then
    host=$(ask "DNS name of this server (leave empty to use its address, ${ip:-unknown}): ")
  fi
  if [[ -z $host ]]; then
    [[ -n $ip ]] || die "could not work out this server's public address; give a name with --hostname"
    host=${ip//./-}.sslip.io
  fi
  host=${host,,}
  [[ $host =~ ^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$ && $host == *.* ]] || die "\"$host\" is not a DNS name"
  check_dns "$host" "$ip"

  operator=${OPERATOR:-$(conf_get CATNODE_OPERATOR)}
  if [[ -z $operator && ! -f $CONF ]]; then
    operator=$(ask "Who runs this node, as people will see it (optional): ")
  fi

  install -d -m 0755 /etc/catnode
  if [[ ! -f $CONF ]]; then
    cat > "$CONF" <<EOF
# Settings of this catdrop node. Every flag of catnode can be set here:
# --hop-allow as CATNODE_HOP_ALLOW, and so on ('catnode --help' lists them).
# After a change: systemctl restart catnode
EOF
  fi
  conf_set CATNODE_HOSTNAME "$host"
  [[ -z $operator ]] || conf_set CATNODE_OPERATOR "$operator"
  [[ -z $COUNTRY ]] || conf_set CATNODE_COUNTRY "$COUNTRY"
  [[ -z $REGISTRY ]] || conf_set CATNODE_REGISTRY "$REGISTRY"
  # A certificate managed elsewhere stays in charge.
  if [[ -z $(conf_get CATNODE_CERT)$(conf_get CATNODE_ACME)$(conf_get CATNODE_ACME_EMAIL) ]]; then
    conf_set CATNODE_ACME true
  fi
  if [[ -n $NO_WEB ]]; then
    conf_set CATNODE_WEB_DIR ""
  elif ! grep -q '^CATNODE_WEB_DIR=' "$CONF"; then
    conf_set CATNODE_WEB_DIR "$SHARE/web"
  fi
  NODE=$host
}

place() {
  local nologin
  nologin=$(command -v nologin || echo /bin/false)
  id -u catnode >/dev/null 2>&1 ||
    useradd --system --user-group --home-dir "$STATE" --shell "$nologin" catnode
  install -m 0755 "$TMP/node/catnode" "$BIN.new"
  mv "$BIN.new" "$BIN"
  rm -rf "$SHARE.new"
  install -d -m 0755 "$SHARE.new"
  cp -R "$TMP/node/web" "$TMP/node/LICENSE" "$TMP/node/VERSION" "$SHARE.new/"
  chmod -R u=rwX,go=rX "$SHARE.new"
  rm -rf "$SHARE"
  mv "$SHARE.new" "$SHARE"
  install -m 0644 "$TMP/node/catnode.service" "$UNIT"
}

# open_firewall adds rules to a firewall that is already on. It never turns
# one on, which could cut off the session running this.
open_firewall() {
  local p
  if command -v ufw >/dev/null && ufw status 2>/dev/null | grep -q '^Status: active'; then
    say "Opening ports in ufw"
    for p in 443/tcp 80/tcp 3478/udp 8443/tcp; do ufw allow "$p" >/dev/null; done
  elif command -v firewall-cmd >/dev/null && firewall-cmd --state >/dev/null 2>&1; then
    say "Opening ports in firewalld"
    for p in 443/tcp 80/tcp 3478/udp 8443/tcp; do
      firewall-cmd -q --permanent --add-port="$p"
      firewall-cmd -q --add-port="$p"
    done
  fi
}

# wait_ready asks the node for its certificate, which is what makes it get
# one, until it has it.
wait_ready() {
  local started=$SECONDS
  while ((SECONDS - started < 120)); do
    if curl -fsS --max-time 30 --resolve "$NODE:443:127.0.0.1" -o /dev/null "https://$NODE/generate_204" 2>/dev/null; then
      return 0
    fi
    if ((SECONDS - started > 15)) && ! systemctl is-active --quiet catnode; then return 1; fi
    sleep 3
  done
  return 1
}

uninstall() {
  systemctl disable --now catnode 2>/dev/null || true
  rm -f "$UNIT" "$BIN"
  rm -rf "$SHARE"
  systemctl daemon-reload
  if [[ -n $PURGE ]]; then
    rm -rf /etc/catnode "$STATE"
    userdel catnode 2>/dev/null || true
    say "Removed catnode, its settings and its keys."
  else
    say "Removed catnode. Its settings are still in /etc/catnode and its keys in $STATE."
  fi
}

main() {
  HOSTNAME_ARG='' OPERATOR='' COUNTRY='' REGISTRY='' VERSION='' ARCHIVE=''
  YES='' FORCE='' NO_WEB='' UNINSTALL='' PURGE=''
  local arg
  for arg in "$@"; do
    case $arg in
      --hostname=*) HOSTNAME_ARG=${arg#*=} ;;
      --operator=*) OPERATOR=${arg#*=} ;;
      --country=*) COUNTRY=${arg#*=} ;;
      --registry=*) REGISTRY=${arg#*=} ;;
      --version=*) VERSION=${arg#*=} ;;
      --archive=*) ARCHIVE=${arg#*=} ;;
      --yes | -y) YES=1 ;;
      --force) FORCE=1 ;;
      --no-web) NO_WEB=1 ;;
      --uninstall) UNINSTALL=1 ;;
      --purge) PURGE=1 ;;
      --help | -h) usage; exit 0 ;;
      *) usage >&2; die "unknown option $arg" ;;
    esac
  done
  [[ $(uname -s) == Linux ]] || die "this installs a node on a Linux server; to try catdrop on this machine, see $REPO#first-use"
  [[ $EUID -eq 0 ]] || die "run this as root (with sudo)"
  [[ -d /run/systemd/system ]] || die "this server does not run systemd; use Docker instead, see $REPO/tree/main/deploy"
  if [[ -n $UNINSTALL ]]; then uninstall; exit 0; fi
  local tool
  for tool in curl tar sha256sum getent useradd; do
    command -v "$tool" >/dev/null || die "$tool is missing; install it first"
  done

  TMP=$(mktemp -d)
  trap 'rm -rf "$TMP"' EXIT
  check_ports
  fetch
  settings
  say "Installing catnode $(cat "$TMP/node/VERSION") as $NODE"
  place
  open_firewall
  systemctl daemon-reload
  systemctl enable --quiet catnode
  systemctl restart catnode

  say "Waiting for its certificate (up to two minutes)"
  if ! wait_ready; then
    journalctl -u catnode -n 15 --no-pager -o cat >&2 || true
    die "the node is installed but not answering at https://$NODE yet.
The lines above say why. Most often the hosting provider has a firewall of its
own: allow 443/tcp, 80/tcp, 8443/tcp and 3478/udp in its control panel. Then
run this again."
  fi

  local entry
  entry=$(journalctl -u catnode -n 50 --no-pager -o cat | grep '^{"name"' | tail -n 1 || true)
  cat <<EOF

Your node is up at https://$NODE

On your own computer, tell catdrop to use it, once:

    catdrop config set relay $NODE
    catdrop config set broker https://$NODE

Then 'catdrop send <file>' prints a link anyone can open in a browser.

  Settings   $CONF
  Log        journalctl -u catnode
  Upgrade    run this installer again
EOF
  # Registries refuse a node that does not say who runs it.
  if [[ -n $entry && $entry != *'"operator":""'* ]]; then
    printf '\nTo have it listed in a registry, send its maintainer this line:\n\n%s\n' "$entry"
  fi
}

main "$@"
