/* A library that needs libbase.so: it calls libc in the module, reads data
   of libbase.so through its GOT, and keeps a pointer to one of its functions. */
#include <stdio.h>

extern int counter;
int bump(void);

const char greeting[] = "hello";
static int (*bumper)(void) = bump;
static int started;

__attribute__((constructor)) static void start(void) { started = 1; }

int greet_hook(int n) { return n * 10; }

int greet(const char *name) {
  int hooked = bumper();
  printf("%s %s, counter %d, hook %d, started %d\n", greeting, name, counter, hooked, started);
  return counter;
}
