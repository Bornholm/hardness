/* libnest.so loads libbase.so from its constructor. */
#include <dlfcn.h>

static void *base;

__attribute__((constructor)) static void init(void) { base = dlopen("libbase.so", RTLD_NOW); }

int nest_value(void) { return base ? 42 : -1; }
