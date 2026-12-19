/* Loads the libraries of testdata/dylink as its argument says. */
#include <dlfcn.h>
#include <stdio.h>
#include <string.h>

/* What libcatch.so needs of a C++ runtime to catch (...). */
void *__cxa_begin_catch(void *exception) { return exception; }
void __cxa_end_catch(void) {}

static void *open_or_say(const char *path) {
  void *h = dlopen(path, RTLD_NOW);
  if (!h) printf("dlopen: %s\n", dlerror());
  return h;
}

int main(int argc, char **argv) {
  const char *what = argc > 1 ? argv[1] : "";
  if (strcmp(what, "greet") == 0) {
    void *h = open_or_say("/usr/local/lib/libgreet.so");
    if (!h) return 1;
    int (*greet)(const char *) = (int (*)(const char *))dlsym(h, "greet");
    const char *greeting = dlsym(h, "greeting");
    if (!greet || !greeting) return 1;
    greet("hardness");
    greet("again");
    printf("greeting %s, same handle %d\n", greeting, dlopen("/usr/local/lib/libgreet.so", 0) == h);
    if (!dlsym(h, "absent")) printf("dlsym: %s\n", dlerror());
    return 0;
  }
  if (strcmp(what, "throw") == 0) {
    void *h = open_or_say("/usr/local/lib/libcatch.so");
    if (!h) return 1;
    int (*catch_it)(int) = (int (*)(int))dlsym(h, "catch_it");
    printf("caught %d, not thrown %d\n", catch_it(1), catch_it(0));
    return 0;
  }
  if (strcmp(what, "uncaught") == 0) {
    void *h = open_or_say("/usr/local/lib/libthrow.so");
    if (!h) return 1;
    void (*throw_it)(int) = (void (*)(int))dlsym(h, "throw_it");
    throw_it(1);
    printf("not reached\n");
    return 0;
  }
  if (strcmp(what, "nest") == 0) {
    void *h = open_or_say("/usr/local/lib/libnest.so");
    if (!h) return 1;
    int (*nest_value)(void) = (int (*)(void))dlsym(h, "nest_value");
    if (!nest_value) printf("dlsym: %s\n", dlerror());
    else printf("nest %d, own handle %d\n", nest_value(), h != dlopen("libbase.so", 0));
    return 0;
  }
  if (strcmp(what, "loads") == 0) {
    /* A load that fails counts too: the 4097th fails whatever it loads. */
    int failed = 0;
    for (int i = 0; i < 4096; i++) failed += dlopen("/usr/local/lib/libundefined.so", 0) == 0;
    void *h = dlopen("/usr/local/lib/libbase.so", 0);
    printf("failed %d, then %s\n", failed, h ? "loaded" : dlerror());
    return 0;
  }
  if (strcmp(what, "cycle") == 0) {
    void *h = open_or_say("/usr/local/lib/libping.so");
    if (!h) return 1;
    int (*ping)(int) = (int (*)(int))dlsym(h, "ping");
    void *pong = dlopen("libpong.so", 0);
    printf("ping %d, pong loaded %d\n", ping(4), pong != 0);
    return 0;
  }
  return open_or_say(what) ? 0 : 1;
}
