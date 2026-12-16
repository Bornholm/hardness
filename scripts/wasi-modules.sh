#!/bin/sh
# Builds the WASI modules that a release of hardness carries next to its own:
#
#   sqlite3.wasm       the sqlite3 shell
#   jq.wasm            jq, with its regular expressions
#   python.wasm        CPython
#   python-lib.tar.gz  the standard library of CPython, to give as a base at
#                      /usr/local/lib
#   python-lib-compiled.tar.gz  the same with each module compiled: larger and
#                      slower to load, faster for each run of Python
#   modules-licenses.txt   the licenses of all of them
#   modules-checksums.txt  their SHA-256
#
# Every source is downloaded at a pinned version and checked against its
# SHA-256. Runs on Linux x86_64 only, the platform of the WASI SDK and wasmtime
# it downloads, with curl, GNU tar and coreutils, xz, unzip, make, a C compiler
# and python3. Run by .github/workflows/modules.yml, and locally with
#   scripts/wasi-modules.sh [output dir, default dist/modules]
# The output dir must be empty or come from an earlier run: its files are
# replaced. WORK=dir keeps the downloads and the builds there between runs;
# without it they go to a temporary directory, removed at the end.
set -eu

# CPython names the WASI SDK it builds with in Platforms/WASI/config.toml: keep
# WASI_SDK in step with it when PYTHON changes.
WASI_SDK=33
WASI_SDK_SHA256=0ba8b5bfaeb2adf3f29bab5841d76cf5318ab8e1642ea195f88baba1abd47bce
# CPython runs its configure checks for WASI in wasmtime.
WASMTIME=v48.0.11
WASMTIME_SHA256=662d75719d9619feb70f4b365592c195dc9f62adf9707d4c7f10b0feac938192
SQLITE=3550000
SQLITE_YEAR=2026
SQLITE_SHA256=c3408626159420e3096ff78825648787eb92e3e1250ecbae1ea096cfeb1fd782
JQ=1.8.2
JQ_SHA256=71b8d6e8f5fe81f6c6d0d110e3892251f6ce76ed095abd315e26e6e1193af3af
PYTHON=3.15.2
PYTHON_SHA256=8b5536d280142ecf6cdfe15d12a21ba1c65e300bbf7b28a8d0cdb849575797de

if [ "$(uname -s) $(uname -m)" != "Linux x86_64" ]; then
	echo "wasi-modules.sh: runs on Linux x86_64 only" >&2
	exit 1
fi

root=$(cd "$(dirname "$0")/.." && pwd)
out=$(mkdir -p "${1:-$root/dist/modules}" && cd "${1:-$root/dist/modules}" && pwd)
# Nothing else goes out with the modules: the files of an earlier run, even an
# unfinished one, are removed, and a directory holding any other is refused.
outputs="sqlite3.wasm jq.wasm python.wasm python-lib.tar.gz python-lib-compiled.tar.gz modules-licenses.txt modules-checksums.txt"
for f in "$out"/* "$out"/.[!.]*; do
	[ -e "$f" ] || continue
	case " $outputs " in
	*" $(basename "$f") "*) ;;
	*)
		echo "wasi-modules.sh: $f is not a file it makes, in $out" >&2
		exit 1
		;;
	esac
done
for f in $outputs; do
	rm -f "$out/$f"
done
if [ -n "${WORK:-}" ]; then
	mkdir -p "$WORK"
	work=$(cd "$WORK" && pwd)
else
	work=$(mktemp -d)
	trap 'rm -rf "$work"' EXIT
fi
mkdir -p "$work/dl"

# fetch URL SHA256: downloads URL into $work/dl once, and prints its path.
fetch() {
	file=$work/dl/$(basename "$1")
	if ! { [ -f "$file" ] && echo "$2  $file" | sha256sum -c --quiet - >/dev/null 2>&1; }; then
		curl -fsSL --retry 3 -o "$file.part" "$1"
		echo "$2  $file.part" | sha256sum -c --quiet - >&2
		mv "$file.part" "$file"
	fi
	echo "$file"
}

# fresh DIR: an empty directory.
fresh() {
	rm -rf "$1"
	mkdir -p "$1"
}

sdk=$work/wasi-sdk-$WASI_SDK.0-x86_64-linux
if [ ! -x "$sdk/bin/clang" ]; then
	tar -xzf "$(fetch "https://github.com/WebAssembly/wasi-sdk/releases/download/wasi-sdk-$WASI_SDK/wasi-sdk-$WASI_SDK.0-x86_64-linux.tar.gz" "$WASI_SDK_SHA256")" -C "$work"
fi
cc="$sdk/bin/clang --target=wasm32-wasip1 --sysroot=$sdk/share/wasi-sysroot"
# WASI has no signals, process clocks or getpid: wasi-libc emulates them.
emulated_cflags="-D_WASI_EMULATED_SIGNAL -D_WASI_EMULATED_PROCESS_CLOCKS -D_WASI_EMULATED_GETPID"
emulated_libs="-lwasi-emulated-signal -lwasi-emulated-process-clocks -lwasi-emulated-getpid"
: >"$out/modules-licenses.txt"

# license NAME FILE: appends FILE to the licenses under NAME.
license() {
	printf '%s\n%s\n\n' "$1" "$(echo "$1" | sed 's/./=/g')" >>"$out/modules-licenses.txt"
	cat "$2" >>"$out/modules-licenses.txt"
	printf '\n\n' >>"$out/modules-licenses.txt"
}

echo "== sqlite3 $SQLITE" >&2
src=$work/sqlite
fresh "$src"
unzip -q -j "$(fetch "https://www.sqlite.org/$SQLITE_YEAR/sqlite-amalgamation-$SQLITE.zip" "$SQLITE_SHA256")" -d "$src"
# WASI has no popen: .once -e and the like fail instead of failing to link.
cat >"$src/nopopen.h" <<'EOF'
#include <errno.h>
#include <stdio.h>
static inline FILE *popen(const char *cmd, const char *mode) {
  (void)cmd;
  (void)mode;
  errno = ENOSYS;
  return NULL;
}
static inline int pclose(FILE *f) {
  (void)f;
  return -1;
}
EOF
# The library goes into the shell and into the sqlite3 module of CPython.
# shellcheck disable=SC2086
$cc -O2 -c -o "$src/sqlite3.o" "$src/sqlite3.c" \
	-DSQLITE_THREADSAFE=0 -DSQLITE_OMIT_LOAD_EXTENSION -DSQLITE_OMIT_WAL $emulated_cflags
"$sdk/bin/llvm-ar" rcs "$src/libsqlite3.a" "$src/sqlite3.o"
# shellcheck disable=SC2086
$cc -O2 -include "$src/nopopen.h" -o "$out/sqlite3.wasm" "$src/shell.c" "$src/libsqlite3.a" \
	-DSQLITE_THREADSAFE=0 -DSQLITE_OMIT_LOAD_EXTENSION -DSQLITE_OMIT_WAL -DSQLITE_NOHAVE_SYSTEM \
	$emulated_cflags $emulated_libs
sqlite=$src
printf 'SQLite is in the public domain: https://www.sqlite.org/copyright.html\n' >"$src/LICENSE"
license "SQLite $SQLITE" "$src/LICENSE"

echo "== jq $JQ" >&2
src=$work/jq
fresh "$src"
tar -xzf "$(fetch "https://github.com/jqlang/jq/releases/download/jq-$JQ/jq-$JQ.tar.gz" "$JQ_SHA256")" -C "$src" --strip-components=1
(
	cd "$src"
	./configure --host=wasm32-wasip1 --with-oniguruma=builtin --disable-docs \
		--disable-shared --enable-static --enable-all-static \
		CC="$cc" AR="$sdk/bin/llvm-ar" RANLIB="$sdk/bin/llvm-ranlib" \
		CFLAGS="-O2 $emulated_cflags" LDFLAGS="$emulated_libs" >"$work/jq-configure.log"
	make -j"$(nproc)" >"$work/jq-make.log"
)
cp "$src/jq" "$out/jq.wasm"
license "jq $JQ" "$src/COPYING"
license "Oniguruma, in jq" "$src/vendor/oniguruma/COPYING"

echo "== CPython $PYTHON" >&2
wasmtime=$work/wasmtime-$WASMTIME-x86_64-linux
if [ ! -x "$wasmtime/wasmtime" ]; then
	tar -xJf "$(fetch "https://github.com/bytecodealliance/wasmtime/releases/download/$WASMTIME/wasmtime-$WASMTIME-x86_64-linux.tar.xz" "$WASMTIME_SHA256")" -C "$work"
fi
src=$work/Python-$PYTHON
# A build from WORK is kept only if it was made with the same tools.
stamp="$WASI_SDK_SHA256 $WASMTIME_SHA256 $PYTHON_SHA256 $SQLITE_SHA256"
if [ ! -x "$src/cross-build/wasm32-wasip1/python.wasm" ] || [ "$(cat "$src/.stamp" 2>/dev/null)" != "$stamp" ]; then
	fresh "$src"
	tar -xJf "$(fetch "https://www.python.org/ftp/python/$PYTHON/Python-$PYTHON.tar.xz" "$PYTHON_SHA256")" -C "$src" --strip-components=1
	mkdir -p "$work/python-logs"
	(
		cd "$src"
		export PATH="$wasmtime:$PATH" WASI_SDK_PATH="$sdk"
		python3 Platforms/WASI build-python --quiet --logdir "$work/python-logs" -- --config-cache
		# Only the WASI build gets SQLite: the build Python would not link it.
		python3 Platforms/WASI build-host --quiet --logdir "$work/python-logs" -- --config-cache \
			LIBSQLITE3_CFLAGS="-I$sqlite" LIBSQLITE3_LIBS="-L$sqlite -lsqlite3"
	)
	if ! grep -q '^py_cv_module__sqlite3=yes' "$src/cross-build/wasm32-wasip1/config.log"; then
		echo "wasi-modules.sh: CPython was built without its sqlite3 module" >&2
		exit 1
	fi
	echo "$stamp" >"$src/.stamp"
fi
# The debug information is three quarters of the module.
"$sdk/bin/llvm-strip" --strip-debug -o "$out/python.wasm" "$src/cross-build/wasm32-wasip1/python.wasm"

# The Python of the build machine, of the same version, compiles the library.
set -- "$src"/cross-build/*-linux-*/python
if [ $# -ne 1 ] || [ ! -x "$1" ]; then
	echo "wasi-modules.sh: no single build Python in $src/cross-build" >&2
	exit 1
fi
build_python=$1
version=$("$build_python" -c 'import sys; print(f"python{sys.version_info[0]}.{sys.version_info[1]}")')
lib=$work/python-lib/$version
fresh "$lib"
cp -R "$src/Lib/." "$lib"
# What cannot run under WASI, and the tests: about half the files.
(
	cd "$lib"
	rm -rf ensurepip idlelib test tkinter turtledemo venv
	find . -name __pycache__ -prune -exec rm -rf {} +
)
mkdir -p "$lib/lib-dynload"
# What sysconfig reads, built for WASI rather than for the build machine.
cp "$src"/cross-build/wasm32-wasip1/build/lib.*/_sysconfig* "$lib"

# archive NAME: the library as it stands, in a tar archive that does not
# depend on the time of the build or on who ran it.
archive() {
	tar --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner -cf - -C "$work/python-lib" "$version" |
		gzip -9n >"$out/$1"
}
archive python-lib.tar.gz
# Compiled ahead of time, Python starts faster and writes nothing below the
# base. unchecked-hash: the .pyc files hold whatever the times in the archive.
"$build_python" -m compileall -q -j0 --invalidation-mode unchecked-hash \
	-s "$work/python-lib/" -p /usr/local/lib/ "$lib" >/dev/null
archive python-lib-compiled.tar.gz
license "CPython $PYTHON" "$src/LICENSE"

(
	cd "$out"
	# shellcheck disable=SC2086
	sha256sum ${outputs% modules-checksums.txt} >modules-checksums.txt
	ls -l
) >&2
