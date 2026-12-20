#!/bin/sh
# Assembles the demo site in DIR: scripts/pages.sh DIR
#
# Takes the page and the module from web/, built by make build, and the
# WebAssembly modules of the release TAG, downloaded with gh, or copied from
# MODULES when it names a directory that holds them. WEBMCP_ORIGIN_TRIAL, when
# set, is the origin trial token of WebMCP for the origin of the site.
set -eu

out=${1:?usage: scripts/pages.sh DIR}
root=$(cd "$(dirname "$0")/.." && pwd)
web=$root/web

# The files of the release the page fetches on first use, and their licenses.
modules="python.wasm python-lib-compiled.tar.gz python-data.tar.gz jq.wasm sqlite3.wasm modules-licenses.txt"

for f in hardness.wasm hardness-tools.wasm; do
	[ -f "$web/$f" ] || { echo "web/$f is missing: run make build" >&2; exit 1; }
done

rm -rf "$out"
mkdir -p "$out/modules" "$out/vendor"
for f in index.html style.css app.js terminal.js agent-tools.js zip.js examples.js \
	hardness.js hardness-async.js hardness-worker.js stores.js opfs.js remote-commands.js \
	hardness.wasm hardness-tools.wasm; do
	cp "$web/$f" "$out/$f"
done
cp -R "$web/vendor/xterm" "$out/vendor/xterm"
cp -R "$web/examples" "$out/examples"

if [ -n "${MODULES:-}" ]; then
	for f in $modules; do cp "$MODULES/$f" "$out/modules/$f"; done
else
	gh release download "${TAG:?set TAG to the release, or MODULES to a directory}" \
		--repo "${GITHUB_REPOSITORY:-bornholm/hardness}" --dir "$out/modules" \
		$(for f in $modules; do printf -- '--pattern %s ' "$f"; done)
fi

if [ -n "${WEBMCP_ORIGIN_TRIAL:-}" ]; then
	# The token is base64: no character of it needs escaping for sed.
	sed -i "s|<!-- webmcp-origin-trial -->|<meta http-equiv=\"origin-trial\" content=\"$WEBMCP_ORIGIN_TRIAL\" />|" "$out/index.html"
fi

# GitHub Pages would run Jekyll on the files otherwise.
touch "$out/.nojekyll"
du -sh "$out"
