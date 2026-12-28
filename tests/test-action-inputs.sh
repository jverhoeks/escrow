#!/usr/bin/env bash
set -euo pipefail

validator=.github/actions/setup-escrow/validate.sh
export ESCROW_VERSION=v1.11.0 ESCROW_PORT=7888 ESCROW_MIN_DAYS=7 ESCROW_OSV=HIGH ESCROW_CACHE_SUFFIX=''
bash "$validator"
ESCROW_PORT=65535 ESCROW_MIN_DAYS=0 ESCROW_OSV=off bash "$validator"

reject() {
  if env "$1=$2" bash "$validator" 2>/dev/null; then
    echo "Expected validation to reject $1" >&2
    exit 1
  fi
}

reject ESCROW_VERSION 'v1.11.0/other'
reject ESCROW_PORT 0
reject ESCROW_PORT 65536
reject ESCROW_PORT $'7888\nOTHER=value'
reject ESCROW_MIN_DAYS $'7\n[other]'
reject ESCROW_OSV $'HIGH"\nother = "value'
reject ESCROW_CACHE_SUFFIX $'key\r\nother'
