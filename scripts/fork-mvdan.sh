#!/bin/sh
# third_party/mvdan-sh is mvdan.cc/sh at the version below, with its import
# paths rewritten to this module and third_party/mvdan-sh.patch applied.
#
#   scripts/fork-mvdan.sh check          fails unless the tree is exactly that
#   scripts/fork-mvdan.sh patch          rewrites the patch from the tree, after an edit
#   scripts/fork-mvdan.sh apply [VERSION]  rebuilds the tree from upstream and the patch,
#                                        to move to another version: fix what the
#                                        patch no longer applies to, then run "patch"
#
# Needs go, diff and patch.
set -eu

VERSION=v3.13.0
UPSTREAM=mvdan.cc/sh/v3
OURS=github.com/bornholm/hardness/third_party/mvdan-sh
PACKAGES="syntax expand pattern fileutil interp internal"

root=$(cd "$(dirname "$0")/.." && pwd)
tree=$root/third_party/mvdan-sh
patchfile=$root/third_party/mvdan-sh.patch
mode=${1:-check}
version=${2:-$VERSION}

work=$(mktemp -d)
trap 'chmod -R u+w "$work" 2>/dev/null; rm -rf "$work"' EXIT

# pristine copies the packages of upstream that the fork keeps, without their
# tests, with the import paths of this module.
pristine() {
	mkdir -p "$work/mod" "$1"
	(cd "$work/mod" && [ -f go.mod ] || go mod init fork >/dev/null 2>&1)
	src=$(cd "$work/mod" && go mod download -json "$UPSTREAM@$version" | sed -n 's/^[[:space:]]*"Dir": "\(.*\)",\{0,1\}$/\1/p')
	[ -d "$src" ] || { echo "could not download $UPSTREAM@$version" >&2; exit 1; }
	for package in $PACKAGES; do
		cp -R "$src/$package" "$1/$package"
	done
	cp "$src/LICENSE" "$1/LICENSE"
	chmod -R u+w "$1"
	find "$1" -name '*_test.go' -delete
	find "$1" -name testdata -type d -prune -exec rm -rf {} +
	# A subpackage nothing here imports.
	rm -rf "$1/syntax/typedjson"
	find "$1" -name '*.go' -exec sed -i "s|\"$UPSTREAM/|\"$OURS/|g" {} +
}

case $mode in
check)
	pristine "$work/a/mvdan-sh"
	(cd "$work/a" && patch -s -E -p1 <"$patchfile")
	if ! diff -r "$work/a/mvdan-sh" "$tree"; then
		echo "third_party/mvdan-sh is not $UPSTREAM@$version with third_party/mvdan-sh.patch:" >&2
		echo "run scripts/fork-mvdan.sh patch after an edit of the tree" >&2
		exit 1
	fi
	;;
patch)
	pristine "$work/a/mvdan-sh"
	mkdir "$work/b" && cp -R "$tree" "$work/b/mvdan-sh"
	# diff exits with 1 when the trees differ, which is the point.
	(cd "$work" && diff -ruN a/mvdan-sh b/mvdan-sh | sed -E 's/^(---|\+\+\+) ([^\t]*)\t.*/\1 \2/' >"$patchfile") || true
	echo "wrote third_party/mvdan-sh.patch: $(grep -c '^diff ' "$patchfile") files differ from $UPSTREAM@$version"
	;;
apply)
	pristine "$work/a/mvdan-sh"
	(cd "$work/a" && patch -E -p1 <"$patchfile") || echo "fix the rejected hunks in third_party/mvdan-sh, then run: scripts/fork-mvdan.sh patch" >&2
	rm -rf "$tree"
	cp -R "$work/a/mvdan-sh" "$tree"
	[ "$version" = "$VERSION" ] || echo "now set VERSION=$version in scripts/fork-mvdan.sh" >&2
	;;
*)
	echo "usage: scripts/fork-mvdan.sh check|patch|apply [VERSION]" >&2
	exit 2
	;;
esac
