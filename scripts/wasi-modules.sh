#!/bin/sh
# Builds the WASI modules that a release of hardness carries next to its own:
#
#   sqlite3.wasm       the sqlite3 shell
#   jq.wasm            jq, with its regular expressions
#   python.wasm        CPython, which loads extension modules with dlopen
#   python-lib.tar.gz  the standard library of CPython, to give as a base at
#                      /usr/local/lib
#   python-lib-compiled.tar.gz  the same with each module compiled: larger and
#                      slower to load, faster for each run of Python
#   python-data.tar.gz numpy and pandas, their C++ runtime and what they
#                      need, compiled: a second base at /usr/local/lib
#   modules-licenses.txt   the licenses of all of them
#   modules-checksums.txt  their SHA-256
#
# Every source is downloaded at a pinned version and checked against its
# SHA-256. Runs on Linux x86_64 only, the platform of the WASI SDK and wasmtime
# it downloads, with curl, GNU tar and coreutils, xz, unzip, make, a C compiler,
# python3, cmake and ninja. Run by .github/workflows/modules.yml, and locally with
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
ZLIB=1.3.1
ZLIB_SHA256=9a93b2b7dfdac77ceba5a558a580e74667dd6fede4585b91eefb60f03b72df23
# The C++ runtime of the libraries comes from the sources of the LLVM that the
# WASI SDK is made of: keep LLVM in step with WASI_SDK.
LLVM=22.1.0
LLVM_SHA256=25d2e2adc4356d758405dd885fcfd6447bce82a90eb78b6b87ce0934bd077173
NUMPY=2.5.5
NUMPY_SHA256=5cddc243c75114ba845f01b1f87aca1572dbf7b6c2d88636ed3e1d2bccd7f1bf
PANDAS=3.1.2
PANDAS_SHA256=66c6613dbc2b5e47c1e716d8b74e78849e19ec8ef61b60d4752e725bf61e758b
# Pure Python wheels: Cython and versioneer build numpy and pandas, dateutil
# and tzdata go with pandas.
CYTHON=3.3.2
CYTHON_SHA256=93ebae3f7d1cd0ce5e49cdc8df2e83c54596fe2f1971767738efb78f43e4032b
VERSIONEER=0.30
VERSIONEER_SHA256=9397182f741c16a96a769a92ff2b814cb08398f9612c3d1ff652df223b7bd9e5
DATEUTIL=4.0.0
DATEUTIL_SHA256=a5e246f79eb80475e691bf93862cead98decd8a498cf53ba0516fcdc0f50dc1c
TZDATA=2026.6
TZDATA_SHA256=0a10eec6e13ef16b627fabed9a5f2ba61a62b1c67f327305f4e7e412a70b4aec

if [ "$(uname -s) $(uname -m)" != "Linux x86_64" ]; then
	echo "wasi-modules.sh: runs on Linux x86_64 only" >&2
	exit 1
fi

root=$(cd "$(dirname "$0")/.." && pwd)
out=$(mkdir -p "${1:-$root/dist/modules}" && cd "${1:-$root/dist/modules}" && pwd)
# Nothing else goes out with the modules: the files of an earlier run, even an
# unfinished one, are removed, and a directory holding any other is refused.
outputs="sqlite3.wasm jq.wasm python.wasm python-lib.tar.gz python-lib-compiled.tar.gz python-data.tar.gz modules-licenses.txt modules-checksums.txt"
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

# logged LOG COMMAND...: runs COMMAND with its output into LOG, and shows the
# end of LOG if it fails.
logged() {
	log=$1
	shift
	if ! "$@" >"$log" 2>&1; then
		tail -n 40 "$log" >&2
		echo "wasi-modules.sh: $1 failed, see $log" >&2
		exit 1
	fi
}

# distinfo NAME VERSION LICENSE: the metadata of a package meson installed,
# which writes none, for importlib.metadata.
distinfo() {
	d=$site/$1-$2.dist-info
	mkdir -p "$d/licenses"
	printf 'Metadata-Version: 2.1\nName: %s\nVersion: %s\n' "$1" "$2" >"$d/METADATA"
	printf 'wasi-modules.sh\n' >"$d/INSTALLER"
	command cp -f "$3" "$d/licenses/" </dev/null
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

echo "== zlib $ZLIB" >&2
# Into CPython, for its zlib module: gzip, zipfile and pandas need it.
src=$work/zlib
fresh "$src"
tar -xzf "$(fetch "https://github.com/madler/zlib/releases/download/v$ZLIB/zlib-$ZLIB.tar.gz" "$ZLIB_SHA256")" -C "$src" --strip-components=1
for f in adler32 compress crc32 deflate infback inffast inflate inftrees trees uncompr zutil; do
	# shellcheck disable=SC2086
	$cc -O2 -D_FILE_OFFSET_BITS=64 -DZ_HAVE_UNISTD_H -c -o "$src/$f.o" "$src/$f.c"
done
"$sdk/bin/llvm-ar" rcs "$src/libz.a" "$src"/*.o
zlib=$src
license "zlib $ZLIB" "$src/LICENSE"

echo "== CPython $PYTHON" >&2
wasmtime=$work/wasmtime-$WASMTIME-x86_64-linux
if [ ! -x "$wasmtime/wasmtime" ]; then
	tar -xJf "$(fetch "https://github.com/bytecodealliance/wasmtime/releases/download/$WASMTIME/wasmtime-$WASMTIME-x86_64-linux.tar.xz" "$WASMTIME_SHA256")" -C "$work"
fi
src=$work/Python-$PYTHON
# A build from WORK is kept only if it was made with the same tools.
stamp="$WASI_SDK_SHA256 $WASMTIME_SHA256 $PYTHON_SHA256 $SQLITE_SHA256 $ZLIB_SHA256 dynamic-linking"
if [ ! -x "$src/cross-build/wasm32-wasip1/python.wasm" ] || [ "$(cat "$src/.stamp" 2>/dev/null)" != "$stamp" ]; then
	fresh "$src"
	tar -xJf "$(fetch "https://www.python.org/ftp/python/$PYTHON/Python-$PYTHON.tar.xz" "$PYTHON_SHA256")" -C "$src" --strip-components=1
	mkdir -p "$work/python-logs"
	(
		cd "$src"
		export PATH="$wasmtime:$PATH" WASI_SDK_PATH="$sdk"
		python3 Platforms/WASI build-python --quiet --logdir "$work/python-logs" -- --config-cache
		# Only the WASI build gets SQLite: the build Python would not link it.
		# --enable-wasm-dynamic-linking: CPython loads extension modules
		# with dlopen, which scripts/dylink/dl.c provides below.
		python3 Platforms/WASI build-host --quiet --logdir "$work/python-logs" -- --config-cache \
			--enable-wasm-dynamic-linking \
			LIBSQLITE3_CFLAGS="-I$sqlite" LIBSQLITE3_LIBS="-L$sqlite -lsqlite3" \
			ZLIB_CFLAGS="-I$zlib" ZLIB_LIBS="-L$zlib -lz"
	)
	for module in _sqlite3 zlib; do
		if ! grep -q "^py_cv_module_$module=yes" "$src/cross-build/wasm32-wasip1/config.log"; then
			echo "wasi-modules.sh: CPython was built without its $module module" >&2
			exit 1
		fi
	done
	echo "$stamp" >"$src/.stamp"
fi
# python.wasm of the build runs under wasmtime for the build itself: the one
# that goes out is linked again with dlopen, which needs the host. The
# libraries call into it, and into the functions of libc it holds: wasi-libc
# hides them, so they are exported one by one, those its libc.so exports.
"$sdk/bin/llvm-nm" -g --defined-only "$sdk/share/wasi-sysroot/lib/wasm32-wasip1/libc.so" |
	awk '{print $NF}' | grep -v -x -e _initialize -e __wasm_apply_data_relocs -e __wasm_call_dtors |
	sort -u | sed 's/^/--export-if-defined=/' >"$work/libc-exports.txt"
# shellcheck disable=SC2086
$cc -O2 -c -o "$src/cross-build/wasm32-wasip1/dl.o" "$root/scripts/dylink/dl.c"
# long double: numpy reads and prints it.
make -s -C "$src/cross-build/wasm32-wasip1" BUILDPYTHON=python-dl.wasm \
	LINKFORSHARED="dl.o -Wl,--export-dynamic -Wl,--export-table -Wl,--growable-table -Wl,--export=__stack_pointer -Wl,@$work/libc-exports.txt -lc-printscan-long-double" \
	python-dl.wasm >&2
# The debug information is three quarters of the module.
"$sdk/bin/llvm-strip" --strip-debug -o "$out/python.wasm" "$src/cross-build/wasm32-wasip1/python-dl.wasm"
rm "$src/cross-build/wasm32-wasip1/python-dl.wasm"
python_src=$src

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

echo "== C++ runtime, LLVM $LLVM" >&2
# libc++, libc++abi and libunwind as libraries that numpy and pandas load,
# throwing wasm exceptions in their exnref format, which wazero runs: the WASI
# SDK has them with exceptions only as static archives, which a library
# cannot link, and in the legacy format.
src=$work/llvm-$LLVM
cxx=$work/cxx
stamp="$WASI_SDK_SHA256 $LLVM_SHA256"
if [ ! -f "$cxx/lib/libc++.so" ] || [ "$(cat "$cxx/.stamp" 2>/dev/null)" != "$stamp" ]; then
	fresh "$src"
	p=llvm-project-$LLVM.src
	tar -xJf "$(fetch "https://github.com/llvm/llvm-project/releases/download/llvmorg-$LLVM/$p.tar.xz" "$LLVM_SHA256")" \
		-C "$src" --strip-components=1 \
		"$p/cmake" "$p/libc" "$p/libcxx" "$p/libcxxabi" "$p/libunwind" "$p/llvm/cmake" "$p/llvm/utils/llvm-lit" \
		"$p/runtimes" "$p/third-party" "$p/LICENSE.TXT"
	# CMake knows no WASI that builds shared libraries: wasm-ld -shared does.
	mkdir -p "$src/wasi"
	cat >"$src/wasi/platform.cmake" <<'EOF'
set(UNIX 1)
set(CMAKE_EXECUTABLE_SUFFIX .wasm)
set(CMAKE_SHARED_LIBRARY_PREFIX lib)
set(CMAKE_SHARED_LIBRARY_SUFFIX .so)
set(CMAKE_SHARED_MODULE_SUFFIX .so)
set(CMAKE_STATIC_LIBRARY_PREFIX lib)
set(CMAKE_STATIC_LIBRARY_SUFFIX .a)
set(CMAKE_SHARED_LIBRARY_CREATE_C_FLAGS -shared)
set(CMAKE_SHARED_LIBRARY_CREATE_CXX_FLAGS -shared)
set(CMAKE_SHARED_LIBRARY_C_FLAGS -fPIC)
set(CMAKE_SHARED_LIBRARY_CXX_FLAGS -fPIC)
set_property(GLOBAL PROPERTY TARGET_SUPPORTS_SHARED_LIBS TRUE)
EOF
	cat >"$src/wasi/toolchain.cmake" <<EOF
set(CMAKE_SYSTEM_NAME WASI)
set(CMAKE_SYSTEM_PROCESSOR wasm32)
set(CMAKE_C_COMPILER $sdk/bin/clang)
set(CMAKE_CXX_COMPILER $sdk/bin/clang++)
set(CMAKE_AR $sdk/bin/llvm-ar)
set(CMAKE_RANLIB $sdk/bin/llvm-ranlib)
set(CMAKE_C_COMPILER_TARGET wasm32-wasip1)
set(CMAKE_CXX_COMPILER_TARGET wasm32-wasip1)
set(CMAKE_SYSROOT $sdk/share/wasi-sysroot)
set(CMAKE_TRY_COMPILE_TARGET_TYPE STATIC_LIBRARY)
set(CMAKE_USER_MAKE_RULES_OVERRIDE $src/wasi/platform.cmake)
EOF
	fresh "$cxx"
	# _LIBUNWIND_HIDE_SYMBOLS: libunwind otherwise marks its symbols for
	# Windows. compiler-rt: the WASI SDK has no libgcc.
	flags="-fPIC -fvisibility=default -fwasm-exceptions -mllvm -wasm-use-legacy-eh=false -D_LIBUNWIND_HIDE_SYMBOLS"
	logged "$work/cxx-cmake.log" cmake -G Ninja -S "$src/runtimes" -B "$cxx/build" --toolchain "$src/wasi/toolchain.cmake" \
		-DCMAKE_BUILD_TYPE=MinSizeRel -DCMAKE_C_FLAGS="$flags" -DCMAKE_CXX_FLAGS="$flags" \
		-DCMAKE_SHARED_LINKER_FLAGS=-Wl,--allow-undefined \
		-DLLVM_ENABLE_RUNTIMES="libcxx;libcxxabi;libunwind" \
		-DLIBCXX_INCLUDE_TESTS=OFF -DLIBCXXABI_INCLUDE_TESTS=OFF -DLIBUNWIND_INCLUDE_TESTS=OFF -DLIBCXX_INCLUDE_BENCHMARKS=OFF \
		-DLIBCXX_ENABLE_SHARED=ON -DLIBCXXABI_ENABLE_SHARED=ON -DLIBUNWIND_ENABLE_SHARED=ON \
		-DLIBCXX_ENABLE_STATIC=OFF -DLIBCXXABI_ENABLE_STATIC=OFF -DLIBUNWIND_ENABLE_STATIC=OFF \
		-DLIBCXX_ENABLE_EXCEPTIONS=ON -DLIBCXXABI_ENABLE_EXCEPTIONS=ON -DLIBCXXABI_USE_LLVM_UNWINDER=ON \
		-DLIBCXX_CXX_ABI=libcxxabi -DLIBCXX_ABI_VERSION=2 -DLIBCXXABI_SILENT_TERMINATE=ON \
		-DLIBCXX_USE_COMPILER_RT=ON -DLIBCXXABI_USE_COMPILER_RT=ON -DLIBUNWIND_USE_COMPILER_RT=ON \
		-DLIBCXX_ENABLE_THREADS=OFF -DLIBCXX_HAS_PTHREAD_API=OFF -DLIBCXXABI_ENABLE_THREADS=OFF \
		-DLIBCXXABI_HAS_PTHREAD_API=OFF -DLIBUNWIND_ENABLE_THREADS=OFF \
		-DLIBCXX_ENABLE_FILESYSTEM=ON -DLIBCXX_ENABLE_WIDE_CHARACTERS=ON -DLIBCXX_ENABLE_LOCALIZATION=ON \
		-DLIBCXX_HAS_MUSL_LIBC=OFF -DLIBCXX_HAS_ATOMIC_LIB=OFF -DLIBCXX_ENABLE_ABI_LINKER_SCRIPT=OFF
	logged "$work/cxx-ninja.log" ninja -C "$cxx/build"
	mkdir -p "$cxx/lib"
	for f in libc++.so libc++abi.so libunwind.so; do
		"$sdk/bin/llvm-strip" --strip-debug -o "$cxx/lib/$f" "$cxx/build/lib/$f"
	done
	echo "$stamp" >"$cxx/.stamp"
fi
license "libc++, libc++abi and libunwind of LLVM $LLVM" "$src/LICENSE.TXT"

echo "== numpy $NUMPY and pandas $PANDAS" >&2
data=$work/python-data
site=$data/$version/site-packages
fresh "$data"
mkdir -p "$site"
cp "$cxx"/lib/*.so "$data"

# The Python modules that build them, and those pandas needs at run time.
deps=$work/python-deps
fresh "$deps"
wheel() {
	"$build_python" -I -m zipfile -e "$(fetch "$1" "$2")" "$3"
}
wheel "https://files.pythonhosted.org/packages/27/c1/b51acd1bb1f807c6a8b7ac3b2f1cd9b65bdea8a54daa4423e4bd4060c66d/cython-$CYTHON-py3-none-any.whl" "$CYTHON_SHA256" "$deps"
wheel "https://files.pythonhosted.org/packages/be/37/7563b065fc1d092fa3bd9e0adc86c35f8430262289878f5864b1889dd8e9/versioneer-$VERSIONEER-py3-none-any.whl" "$VERSIONEER_SHA256" "$deps"
wheel "https://files.pythonhosted.org/packages/2f/a9/52b89563d154433d79b51ed1eb4842bf7334cb2696891a7fe135618853d7/python_dateutil-$DATEUTIL-py3-none-any.whl" "$DATEUTIL_SHA256" "$site"
wheel "https://files.pythonhosted.org/packages/0a/66/9a06c2227fedfd4919f0eaaa8b94377d9730882a7e4f95823c9a331ab5e1/tzdata-$TZDATA-py2.py3-none-any.whl" "$TZDATA_SHA256" "$site"
license "python-dateutil $DATEUTIL" "$(echo "$site"/python_dateutil-*.dist-info/licenses/LICENSE)"
license "tzdata $TZDATA" "$(echo "$site"/tzdata-*.dist-info/licenses/LICENSE)"

# What meson runs: the compilers of side modules, and the Python of the build
# machine answering for the WASI one.
tools=$work/python-tools
fresh "$tools"
mkdir -p "$tools/pyconfig" "$tools/bin"
cp "$python_src/cross-build/wasm32-wasip1/pyconfig.h" "$tools/pyconfig"
for tool in clang clang++; do
	cat >"$tools/$tool" <<EOF
#!/bin/sh
# $tool for libraries: position independent, symbols visible, wasm exceptions,
# and the pyconfig.h of WASI first.
shared=
for a in "\$@"; do [ "\$a" = -shared ] && shared=1; done
set -- -I$tools/pyconfig -fPIC -fvisibility=default -fwasm-exceptions -mllvm -wasm-use-legacy-eh=false \\
	$emulated_cflags -D_WASI_EMULATED_MMAN "\$@"
if [ $tool = clang++ ]; then
	set -- -nostdinc++ -isystem $cxx/build/include/c++/v1 "\$@"
	[ -n "\$shared" ] && set -- "\$@" -nostdlib++ -L$cxx/lib -lc++ -lc++abi -lunwind
fi
# A library leaves what it does not define to the module and the libraries
# loaded before it. wasm-ld has no --start-group.
[ -n "\$shared" ] && set -- "\$@" -Wl,--allow-undefined
for a in "\$@"; do
	shift
	case "\$a" in -Wl,--start-group | -Wl,--end-group) ;; *) set -- "\$@" "\$a" ;; esac
done
exec $sdk/bin/$tool --target=wasm32-wasip1 --sysroot=$sdk/share/wasi-sysroot "\$@"
EOF
done
host_lib=$(echo "$python_src"/cross-build/wasm32-wasip1/build/lib.*)
cat >"$tools/python" <<EOF
#!/bin/sh
exec env _PYTHON_HOST_PLATFORM=wasi-wasm32 _PYTHON_SYSCONFIGDATA_NAME=_sysconfigdata__wasi_wasm32-wasi \\
	PYTHONPATH=$host_lib:$deps\${PYTHONPATH:+:\$PYTHONPATH} $build_python "\$@"
EOF
# meson wants a cython for the build machine too, from PATH.
cat >"$tools/bin/cython" <<EOF
#!/bin/sh
exec env PYTHONPATH=$deps $build_python -m cython "\$@"
EOF
chmod +x "$tools"/clang "$tools"/clang++ "$tools/python" "$tools/bin/cython"
cat >"$tools/wasi.ini" <<EOF
[binaries]
c = '$tools/clang'
cpp = '$tools/clang++'
ar = '$sdk/bin/llvm-ar'
strip = '$sdk/bin/llvm-strip'
python = '$tools/python'
cython = '$tools/bin/cython'

[host_machine]
system = 'wasi'
cpu_family = 'wasm32'
cpu = 'wasm32'
endian = 'little'

[properties]
needs_exe_wrapper = true
skip_sanity_check = true
longdouble_format = 'IEEE_QUAD_LE'
EOF

# meson ARGS... and ninja ARGS...: the meson numpy carries, for numpy and
# pandas, and ninja, with the cython of the build.
meson() {
	PATH=$tools/bin:$PATH python3 "$work/numpy/vendored-meson/meson/meson.py" "$@"
}
ninja() {
	PATH=$tools/bin:$PATH command ninja "$@"
}

src=$work/numpy
fresh "$src"
tar -xzf "$(fetch "https://files.pythonhosted.org/packages/4e/3a/8770c288c47f0b5c2a786d3c20e79f66fd245f2d42cd232d7cd5e00e83e5/numpy-$NUMPY.tar.gz" "$NUMPY_SHA256")" -C "$src" --strip-components=1
# No BLAS, no threads, no SIMD: none of them for WASI.
logged "$work/numpy-setup.log" meson setup "$src/build" "$src" --cross-file "$tools/wasi.ini" --buildtype=release \
	-Dblas=none -Dlapack=none -Dallow-noblas=true -Ddisable-threading=true -Ddisable-optimization=true \
	-Dcpu-baseline=none -Dcpu-dispatch=none -Ddisable-svml=true -Ddisable-highway=true -Ddisable-intel-sort=true
logged "$work/numpy-build.log" ninja -C "$src/build"
rm -rf "$work/numpy-install"
logged "$work/numpy-install.log" meson install -C "$src/build" --no-rebuild --skip-subprojects --destdir "$work/numpy-install"
installed=$work/numpy-install/usr/local/lib/$version/site-packages
cp -R "$installed/numpy" "$site"
distinfo numpy "$NUMPY" "$src/LICENSE.txt"
license "numpy $NUMPY" "$src/LICENSE.txt"

# pandas builds against the numpy just built: a numpy package for the build
# Python that gives its headers and Cython declarations.
mkdir -p "$deps/numpy"
cp "$installed"/numpy/__init__*.pxd "$deps/numpy"
printf 'def get_include():\n    return %s\n' "'$installed/numpy/_core/include'" >"$deps/numpy/__init__.py"

src=$work/pandas
fresh "$src"
tar -xzf "$(fetch "https://files.pythonhosted.org/packages/8e/1c/c72c50f6da0283a55096f004c67ecf8f4523eae4dc97fe2b124332ba58f6/pandas-$PANDAS.tar.gz" "$PANDAS_SHA256")" -C "$src" --strip-components=1
# WASI has no _ctypes: pandas imports ctypes where it uses it, which WASI
# never reaches, rather than at the start.
"$build_python" -I - "$src" <<'EOF'
import sys

for path, (old, new) in {
    "pandas/errors/__init__.py": (
        "import abc\nimport ctypes\n",
        "import abc\n",
    ),
    "pandas/errors/__init__.py ": (
        '        message += f" ({ctypes.WinError()})"',
        '        import ctypes\n\n        message += f" ({ctypes.WinError()})"',
    ),
    "pandas/core/interchange/from_dataframe.py": (
        "import ctypes\nimport re\n",
        "import re\n",
    ),
    "pandas/core/interchange/from_dataframe.py ": (
        "    ctypes_type = np.ctypeslib.as_ctypes_type(column_dtype)",
        "    import ctypes\n\n    ctypes_type = np.ctypeslib.as_ctypes_type(column_dtype)",
    ),
}.items():
    path = f"{sys.argv[1]}/{path.strip()}"
    text = open(path).read()
    if text.count(old) != 1:
        sys.exit(f"wasi-modules.sh: {path} has changed, patch it again")
    open(path, "w").write(text.replace(old, new))
EOF
logged "$work/pandas-setup.log" meson setup "$src/build" "$src" --cross-file "$tools/wasi.ini" --buildtype=release
logged "$work/pandas-build.log" ninja -C "$src/build"
rm -rf "$work/pandas-install"
logged "$work/pandas-install.log" meson install -C "$src/build" --no-rebuild --skip-subprojects --destdir "$work/pandas-install"
installed=$work/pandas-install/usr/local/lib/$version/site-packages
cp -R "$installed/pandas" "$site"
distinfo pandas "$PANDAS" "$src/LICENSE"
license "pandas $PANDAS" "$src/LICENSE"

# WASI cannot map files: pandas imports mmap all the same.
cat >"$site/mmap.py" <<'EOF'
"""mmap for WASI, which cannot map files: the names exist, mapping fails."""

ACCESS_DEFAULT, ACCESS_READ, ACCESS_WRITE, ACCESS_COPY = 0, 1, 2, 3
PAGESIZE = ALLOCATIONGRANULARITY = 65536


class mmap:
    def __init__(self, *args, **kwargs):
        raise OSError(58, "mmap is not supported under WASI")
EOF

# Their tests and type stubs are half the size; Python compiles the rest
# ahead of time, as for python-lib-compiled.tar.gz.
find "$site" -type d \( -name tests -o -name __pycache__ \) -prune -exec rm -rf {} +
find "$site" \( -name '*.pyi' -o -name '*.pxd' -o -name '*.c' -o -name '*.h' \) -delete
"$build_python" -m compileall -q -j0 --invalidation-mode unchecked-hash \
	-s "$data/" -p /usr/local/lib/ "$data/$version" >/dev/null
tar --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner -cf - -C "$data" . |
	gzip -9n >"$out/python-data.tar.gz"

(
	cd "$out"
	# shellcheck disable=SC2086
	sha256sum ${outputs% modules-checksums.txt} >modules-checksums.txt
	ls -l
) >&2
