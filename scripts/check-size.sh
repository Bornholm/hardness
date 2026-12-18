#!/bin/sh
# Fails when web/hardness.wasm or web/hardness-tools.wasm is over its size
# budget. A page downloads hardness.wasm before the shell can run, and
# hardness-tools.wasm the first time a script runs one of its commands, so
# their sizes are part of what a release promises: raise a budget on purpose,
# in the commit that needs it.
set -eu

web=$(dirname "$0")/../web
status=0

# check NAME MAX_BYTES MAX_GZIP_BYTES
check() {
	size=$(wc -c <"$web/$1")
	gzipped=$(gzip -9 -c "$web/$1" | wc -c)
	echo "$1: $size bytes (budget $2), $gzipped gzipped (budget $3)"
	if [ "$size" -gt "$2" ] || [ "$gzipped" -gt "$3" ]; then
		status=1
	fi
}

check hardness.wasm 9700000 2560000
check hardness-tools.wasm 4900000 1360000
exit $status
