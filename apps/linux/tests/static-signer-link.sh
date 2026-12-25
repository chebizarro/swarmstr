#!/bin/sh
set -eu
dynamic=$(readelf -d "$1")
if printf '%s\n' "$dynamic" | grep -E 'NEEDED.*(libnostr|libnip|libgrotto)'; then
    echo 'Unexpected dynamic nostrc or Grotto dependency' >&2
    exit 1
fi
symbols=$(nm --defined-only "$1")
for symbol in nostr_event_new nostr_nip46_request_build grotto_identity_panel_get_type     grotto_panels_resources_get_resource; do
    printf '%s\n' "$symbols" | grep -Eq "[[:space:]]${symbol}$" || {
        echo "Missing static symbol: $symbol" >&2
        exit 1
    }
done
