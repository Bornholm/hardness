/* libctorfail.so loads libbase.so from its constructor, then traps. */
#include <dlfcn.h>

__attribute__((constructor)) static void init(void) {
  dlopen("libbase.so", RTLD_NOW);
  __builtin_trap();
}

int ctorfail_value(void) { return 1; }
