#!/usr/bin/env bash
#
# Puts a catdrop node on Fly.io, or upgrades the one there.
#
#   ./deploy.sh <app name> [region] [hostname]
#
# The app name is yours to choose, and becomes <app name>.fly.dev. The region
# is a Fly.io code such as fra; it counts only the first time. Give a hostname
# to use a name of your own; point it at the address 'fly ips list' shows.
#
# It needs flyctl (https://fly.io/docs/flyctl/install/), signed in, and it
# allocates a dedicated IPv4 address, which Fly.io bills monthly: without one
# there is no UDP and no raw TCP, so no relay.
set -euo pipefail
cd "$(dirname "$0")"

app=${1:-}
region=${2:-fra}
host=${3:-$app.fly.dev}
if [[ ! $app =~ ^[a-z0-9][a-z0-9-]*$ ]]; then
  echo "usage: $0 <app name, of a-z, 0-9 and '-'> [region] [hostname]" >&2
  exit 1
fi
command -v fly >/dev/null || { echo "flyctl is missing: https://fly.io/docs/flyctl/install/" >&2; exit 1; }
fly auth whoami >/dev/null || { echo "sign in first: fly auth login" >&2; exit 1; }

if ! fly status --app "$app" >/dev/null 2>&1; then
  echo "==> Creating $app"
  fly apps create "$app"
fi
if ! fly ips list --app "$app" --json | grep -q '"Type": *"v4"'; then
  echo "==> Allocating a dedicated IPv4 address (billed monthly by Fly.io)"
  fly ips allocate-v4 --app "$app" --yes
fi
if ! fly ips list --app "$app" --json | grep -q '"Type": *"v6"'; then
  fly ips allocate-v6 --app "$app"
fi
if ! fly volumes list --app "$app" --json | grep -q '"catnode_data"'; then
  echo "==> Creating its volume in $region"
  fly volumes create catnode_data --app "$app" --region "$region" --size 1 --yes
fi

# One machine only: two relays would each hold half of the clients. And
# without the build cache, which would keep an old catnode:latest.
fly deploy --app "$app" --primary-region "$region" --ha=false --no-cache \
  --env "CATNODE_HOSTNAME=$host"

cat <<EOF

Your node is at https://$host (its first visit waits a few seconds, for the
certificate). On your own computer, once:

    catdrop config set relay $host
    catdrop config set broker https://$host
EOF
