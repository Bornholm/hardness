#!/bin/sh
# Builds the module and the libraries of the tests of dynamic linking into
# testdata/dylink, with the WASI SDK of scripts/wasi-modules.sh:
#   WASI_SDK_PATH=dir scripts/dylink/test/build.sh
set -eu
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)
out=$root/testdata/dylink
sdk=${WASI_SDK_PATH:?the directory of the WASI SDK}
cc="$sdk/bin/clang --target=wasm32-wasip1"
mkdir -p "$out"
# The functions of libc that the libraries call, their start included, are
# exported one by one:
# python.wasm exports all those of libc.so.
# shellcheck disable=SC2086
$cc -O2 -fvisibility=default -o "$out/main.wasm" "$here/main.c" "$root/scripts/dylink/dl.c" \
	-Wl,--export-dynamic -Wl,--export-table -Wl,--growable-table -Wl,--export=__stack_pointer \
	-Wl,--export=malloc -Wl,--export=printf -Wl,--export=__wasi_init_tp
lib="-O2 -fPIC -fvisibility=default -fwasm-exceptions -mllvm -wasm-use-legacy-eh=false -shared -Wl,--allow-undefined"
# shellcheck disable=SC2086
$cc $lib -o "$out/libbase.so" "$here/libbase.c"
# shellcheck disable=SC2086
$cc $lib -o "$out/libgreet.so" "$here/libgreet.c" -L"$out" -lbase
# shellcheck disable=SC2086
$cc $lib -o "$out/libundefined.so" "$here/libundefined.c"
# shellcheck disable=SC2086
$cc $lib -o "$out/libthrow.so" "$here/libthrow.c"
# shellcheck disable=SC2086
"$sdk/bin/clang++" --target=wasm32-wasip1 $lib -nostdlib++ -o "$out/libcatch.so" "$here/libcatch.cpp" -L"$out" -lthrow
# shellcheck disable=SC2086
$cc $lib -o "$out/libnest.so" "$here/libnest.c"
# shellcheck disable=SC2086
$cc $lib -o "$out/libctorfail.so" "$here/libctorfail.c"
# libping.so and libpong.so need each other: libpong.so is built twice.
# shellcheck disable=SC2086
$cc $lib -o "$out/libpong.so" "$here/libpong.c"
# shellcheck disable=SC2086
$cc $lib -o "$out/libping.so" "$here/libping.c" -L"$out" -lpong
# shellcheck disable=SC2086
$cc $lib -o "$out/libpong.so" "$here/libpong.c" -L"$out" -lping
for f in "$out"/*.so "$out/main.wasm"; do
	"$sdk/bin/llvm-strip" --strip-debug "$f"
done
