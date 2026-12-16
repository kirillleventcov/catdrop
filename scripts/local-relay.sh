#!/usr/bin/env bash
#
# Run a bare DERP relay on this machine so catdrop can be tested end to end
# without a VPS, a hostname or a Let's Encrypt certificate.
#
# 'make dev-node' (catnode --dev) is the easier way now: the same relay with a
# broker for short links and a hop added, and no openssl or derper needed.
# This script remains for testing against derper itself.
#
# It builds the pinned derper, mints a self-signed certificate, starts the
# relay on 127.0.0.1:3340 (DERP over HTTPS) and 127.0.0.1:3478 (STUN), and
# writes a region file whose node entry pins the certificate by hash. Native
# peers (catdrop send, catdrop get) trust that pin; a browser does not read it, so for
# the browser client you must accept the certificate once by opening
# https://127.0.0.1:3340 in that browser first.
#
# Usage:
#   scripts/local-relay.sh            # starts the relay in the foreground
#   scripts/local-relay.sh --dir=DIR  # where to keep the cert and region file
#                                     # (default .local-relay)
#
# Then, in other terminals:
#   catdrop send --relay-region=@.local-relay/region.json --broker=none <file>
#   catdrop get '<invitation printed by catdrop send>'
#
set -euo pipefail

DIR=.local-relay
for arg in "$@"; do
  case "$arg" in
    --dir=*) DIR="${arg#--dir=}" ;;
    -h|--help) sed -n '2,24p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "unknown argument: $arg" >&2; exit 2 ;;
  esac
done

# The same tailscale.com commit go.mod pins, so the relay speaks the DERP
# revision the peers were tested with.
DERPER_VERSION=$(cd "$(dirname "$0")/.." && go list -m -f '{{.Version}}' tailscale.com)
GOBIN="$(go env GOPATH)/bin"
if [[ ! -x "$GOBIN/derper" ]]; then
  echo "==> Installing derper@$DERPER_VERSION into $GOBIN" >&2
  GOBIN="$GOBIN" go install "tailscale.com/cmd/derper@${DERPER_VERSION}"
fi

mkdir -p "$DIR/certs"
if [[ ! -f "$DIR/certs/127.0.0.1.crt" ]]; then
  echo "==> Minting a self-signed certificate for 127.0.0.1" >&2
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 365 \
    -subj '/CN=127.0.0.1' -addext 'subjectAltName=IP:127.0.0.1' \
    -keyout "$DIR/certs/127.0.0.1.key" -out "$DIR/certs/127.0.0.1.crt" 2>/dev/null
fi

# derper prints the node entry with the certificate's hash pin on startup;
# the region file is assembled from that so nothing is copied by hand.
pin=$(openssl x509 -in "$DIR/certs/127.0.0.1.crt" -outform DER 2>/dev/null | openssl dgst -sha256 | awk '{print $NF}')
cat > "$DIR/region.json" <<JSON
{"RegionID":900,"RegionCode":"local","RegionName":"local test relay",
 "Nodes":[{"Name":"local","RegionID":900,"HostName":"127.0.0.1","DERPPort":3340,"STUNPort":3478,
           "CertName":"sha256-raw:${pin}"}]}
JSON

cat >&2 <<MSG
==> Relay region written to $DIR/region.json

    catdrop send --relay-region=@$DIR/region.json --broker=none <file>
    catdrop get '<the catdrop1_... invitation it prints>'

(catnode --dev, or 'make dev-node', is the easier way: it adds short links and a hop.)

Starting derper on https://127.0.0.1:3340 (DERP) and 127.0.0.1:3478/udp (STUN). Ctrl-C stops it.
MSG

# Not --dev: that listens on every interface, which would offer an open relay
# to the local network. -a pins both DERP and STUN to loopback, and -c is the
# relay's own key, which --dev would otherwise have generated in memory.
exec "$GOBIN/derper" -a 127.0.0.1:3340 -c "$DIR/derper.key" \
  --certmode=manual --certdir="$DIR/certs" --hostname=127.0.0.1 \
  --http-port=-1 --stun-port=3478
