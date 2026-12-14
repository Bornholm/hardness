#!/bin/sh
# Fails when web/hardness.wasm is over its size budget. A page downloads the
# module before the shell can run, so its size is part of what a release
# promises: raise a budget on purpose, in the commit that needs it.
set -eu

MAX_BYTES=9700000
MAX_GZIP_BYTES=2560000

wasm=$(dirname "$0")/../web/hardness.wasm
size=$(wc -c <"$wasm")
gzipped=$(gzip -9 -c "$wasm" | wc -c)
echo "hardness.wasm: $size bytes (budget $MAX_BYTES), $gzipped gzipped (budget $MAX_GZIP_BYTES)"
[ "$size" -le "$MAX_BYTES" ] && [ "$gzipped" -le "$MAX_GZIP_BYTES" ]
