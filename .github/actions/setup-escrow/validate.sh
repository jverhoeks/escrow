#!/usr/bin/env bash
# Validate before restoring caches, downloading executables or writing runner files.
set -eu
export LC_ALL=C

invalid() {
  echo "::error::Invalid escrow input $1" >&2
  exit 1
}

[[ $ESCROW_VERSION =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || invalid version
[[ $ESCROW_PORT =~ ^[1-9][0-9]{0,4}$ ]] && (( ESCROW_PORT <= 65535 )) || invalid port
[[ $ESCROW_MIN_DAYS =~ ^(0|[1-9][0-9]*)$ ]] || invalid min-days
case "$ESCROW_OSV" in
  LOW|MEDIUM|HIGH|CRITICAL|off) ;;
  *) invalid osv-severity ;;
esac
[[ $ESCROW_CACHE_SUFFIX != *$'\n'* && $ESCROW_CACHE_SUFFIX != *$'\r'* ]] || invalid cache-key-suffix
