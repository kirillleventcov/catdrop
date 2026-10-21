#!/usr/bin/env bash
#
# Provisions a DERP relay for catdrop on a fresh Debian or Ubuntu VPS.
#
# A self-hosted relay is a requirement, not a hardening step. Browser peers
# have no UDP and no WebRTC, so they cannot hole punch and every byte of a
# browser transfer crosses a relay. Tailscale's public relays keep metadata
# logs and are rate limited, and access to them can be withdrawn at any time.
#
# Usage:
#   sudo ./setup.sh derp.example.com you@example.com
#
set -euo pipefail

HOSTNAME="${1:-}"
CERT_EMAIL="${2:-}"

if [[ -z "$HOSTNAME" ]]; then
  echo "usage: $0 <hostname> [letsencrypt-email]" >&2
  echo >&2
  echo "The hostname must already resolve to this machine: derper obtains its" >&2
  echo "own certificate over HTTP-01, which fails if DNS does not point here." >&2
  exit 1
fi

if [[ $EUID -ne 0 ]]; then
  echo "run this as root (sudo $0 ...)" >&2
  exit 1
fi

echo "==> Checking that $HOSTNAME resolves to this machine"
resolved="$(getent hosts "$HOSTNAME" | awk '{print $1}' | head -1 || true)"
if [[ -z "$resolved" ]]; then
  echo "WARNING: $HOSTNAME does not resolve. Certificate issuance will fail." >&2
  echo "Set the DNS A/AAAA record first, then re-run." >&2
  read -r -p "Continue anyway? [y/N] " answer
  [[ "$answer" == "y" || "$answer" == "Y" ]] || exit 1
fi

echo "==> Installing Go and build dependencies"
apt-get update -qq
apt-get install -y -qq curl ca-certificates git ufw

GO_VERSION=1.27.3
if ! command -v go >/dev/null 2>&1; then
  curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-amd64.tar.gz" -o /tmp/go.tar.gz
  rm -rf /usr/local/go
  tar -C /usr/local -xzf /tmp/go.tar.gz
  rm /tmp/go.tar.gz
fi
export PATH=/usr/local/go/bin:$PATH

echo "==> Building derper"
# Pinned to the same tailscale.com commit that go.mod pins, so the relay
# and the peers speak exactly the DERP revision that was tested together.
# Bump both together, then re-run the end-to-end tests.
DERPER_VERSION=v1.101.0-pre.0.20260720143344-246c82a658b3
GOBIN=/usr/local/bin go install "tailscale.com/cmd/derper@${DERPER_VERSION}"

echo "==> Creating the derper user and state directory"
id -u derper >/dev/null 2>&1 || useradd --system --home /var/lib/derper --shell /usr/sbin/nologin derper
install -d -o derper -g derper -m 0700 /var/lib/derper

echo "==> Installing the systemd unit"
sed -e "s|@HOSTNAME@|${HOSTNAME}|g" \
    -e "s|@CERT_EMAIL@|${CERT_EMAIL}|g" \
    "$(dirname "$0")/derper.service" > /etc/systemd/system/derper.service

echo "==> Opening the firewall"
# 443/tcp carries DERP itself (and WebSockets, which is how browsers reach it).
# 3478/udp is STUN, which native peers use to discover their public address so
# they can attempt a direct path and skip the relay entirely.
ufw allow 22/tcp   >/dev/null
ufw allow 443/tcp  >/dev/null
ufw allow 3478/udp >/dev/null
ufw --force enable >/dev/null

echo "==> Starting derper"
systemctl daemon-reload
systemctl enable --now derper

sleep 3
systemctl --no-pager --lines=15 status derper || true

cat <<EOF

Relay is up on ${HOSTNAME}.

Next, on your own machine, mint a key pinned to it:

    tailcat genkey --region=${HOSTNAME}

Do NOT pass --fixed-region: it is mutually exclusive with --region and the
command exits non-zero. --fixed-region means "probe for the nearest region
now and bake that in", which only makes sense for the default --region=auto.
A hostname region is already baked into both the saved key and the token.

Then confirm the token really points at your relay and carries no reference
to Tailscale's DERP map:

    tailcat parse <token>

Region[0].Nodes[0].HostName must be ${HOSTNAME}, and there must be no
RegionID reference. If a RegionID appears instead, the token will send
clients to Tailscale to fetch a DERP map.
EOF
