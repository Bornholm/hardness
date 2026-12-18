/* dlopen, dlsym, dlerror and dlclose for a WASI module that hardness runs.

   The module reads a library and the libraries it needs from the files of
   the shell, with WASI, and hands each to the host through the imports of
   hardness_dl: the host links it into the running module and returns a
   handle. A library is a side module of the WebAssembly dynamic linking
   convention, as clang -shared -fPIC builds it:
   https://github.com/WebAssembly/tool-conventions/blob/main/DynamicLinking.md

   Link it into a module built with
     -Wl,--export-dynamic -Wl,--export-table -Wl,--growable-table
     -Wl,--export=__stack_pointer
   and with the functions of libc the libraries call exported: see
   scripts/wasi-modules.sh. */
#include <dlfcn.h>
#include <errno.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

/* needed writes the names of the libraries that the library code needs, each
   ended by a 0, and returns their length, or -1. */
__attribute__((import_module("hardness_dl"), import_name("needed")))
int hdl_needed(const void *code, int len, char *buf, int cap);
/* load links the library code, read from path, and returns its handle, or 0. */
__attribute__((import_module("hardness_dl"), import_name("load")))
int hdl_load(const void *code, int len, const char *path, int path_len);
/* sym returns the address of a symbol of a library, or 0: the index of a
   function in the table, or the address of data. */
__attribute__((import_module("hardness_dl"), import_name("sym")))
void *hdl_sym(int handle, const char *name, int len);
/* error writes the last error into buf and returns its length. */
__attribute__((import_module("hardness_dl"), import_name("error")))
int hdl_error(char *buf, int cap);

static char err[512];
static int has_err;

/* The libraries loaded, by path and by file name: a library is loaded once. */
struct loaded {
  char *path;
  const char *base;
  int handle;
  struct loaded *next;
};
static struct loaded *loaded;

/* The libraries being opened, innermost first: a library that needs one of
   them does not open it again. */
struct opening {
  const char *path;
  struct opening *up;
};
static struct opening *opening;
static int depth;

/* The room for the names of the libraries a library needs. */
#define NEEDED_BYTES 65536

/* The most libraries opened one inside another. */
#define MAX_DEPTH 64

static void *fail_errno(const char *path) {
  snprintf(err, sizeof err, "%s: %s", path, strerror(errno));
  has_err = 1;
  return 0;
}

static void *fail_host(const char *path) {
  char text[sizeof err];
  int n = hdl_error(text, sizeof text - 1);
  text[n < 0 ? 0 : n] = 0;
  snprintf(err, sizeof err, "%s: %s", path, text);
  has_err = 1;
  return 0;
}

static const char *base_name(const char *p) {
  const char *s = strrchr(p, '/');
  return s ? s + 1 : p;
}

static struct loaded *find(const char *name, int by_base) {
  for (struct loaded *l = loaded; l; l = l->next)
    if (strcmp(by_base ? l->base : l->path, name) == 0) return l;
  return 0;
}

static int is_opening(const char *name, int by_base) {
  for (struct opening *o = opening; o; o = o->up)
    if (strcmp(by_base ? base_name(o->path) : o->path, name) == 0) return 1;
  return 0;
}

static unsigned char *read_file(const char *path, size_t *out) {
  FILE *f = fopen(path, "rb");
  if (!f) return 0;
  size_t cap = 1 << 16, len = 0;
  unsigned char *buf = malloc(cap);
  for (;;) {
    if (!buf) {
      fclose(f);
      errno = ENOMEM;
      return 0;
    }
    len += fread(buf + len, 1, cap - len, f);
    if (len < cap) break;
    cap *= 2;
    unsigned char *more = realloc(buf, cap);
    if (!more) free(buf);
    buf = more;
  }
  int bad = ferror(f);
  fclose(f);
  if (bad) {
    free(buf);
    errno = EIO;
    return 0;
  }
  *out = len;
  return buf;
}

static void *open_path(const char *path);

/* search opens the library name, a file name: from the directory of the
   library from when there is one, then from LD_LIBRARY_PATH, then from the
   usual directories. A library being opened, that the library from needs
   back, is skipped: its functions resolve at their first call. */
static void *search(const char *name, const char *from) {
  struct loaded *l = find(name, 1);
  if (l) return (void *)(long)l->handle;
  if (from && is_opening(name, 1)) return (void *)-1;
  char path[1024];
  const char *slash = from ? strrchr(from, '/') : 0;
  if (slash) {
    snprintf(path, sizeof path, "%.*s/%s", (int)(slash - from), from, name);
    if (is_opening(path, 0)) return (void *)-1;
    if (access(path, F_OK) == 0) return open_path(path);
  }
  const char *env = getenv("LD_LIBRARY_PATH");
  char dirs[1024];
  snprintf(dirs, sizeof dirs, "%s%s/usr/local/lib:/usr/lib:/lib", env ? env : "", env && *env ? ":" : "");
  char *save;
  for (char *dir = strtok_r(dirs, ":", &save); dir; dir = strtok_r(0, ":", &save)) {
    snprintf(path, sizeof path, "%s/%s", dir, name);
    if (from && is_opening(path, 0)) return (void *)-1;
    if (access(path, F_OK) == 0) return open_path(path);
  }
  if (from)
    snprintf(err, sizeof err, "%s: needed by %s, not found", name, from);
  else
    snprintf(err, sizeof err, "%s: not found", name);
  has_err = 1;
  return 0;
}

static void *open_path(const char *path) {
  struct loaded *l = find(path, 0);
  if (l) return (void *)(long)l->handle;
  if (is_opening(path, 0)) {
    /* A constructor opens a library that is not loaded yet. */
    snprintf(err, sizeof err, "%s: still loading", path);
    has_err = 1;
    return 0;
  }
  if (depth >= MAX_DEPTH) {
    snprintf(err, sizeof err, "%s: too many libraries needed one by another", path);
    has_err = 1;
    return 0;
  }
  size_t len;
  unsigned char *code = read_file(path, &len);
  if (!code) return fail_errno(path);
  char *needed = malloc(NEEDED_BYTES);
  int n = needed ? hdl_needed(code, (int)len, needed, NEEDED_BYTES) : -1;
  if (n < 0) {
    free(code);
    if (!needed) return fail_errno(path);
    free(needed);
    return fail_host(path);
  }
  struct opening self = {path, opening};
  opening = &self;
  depth++;
  int ok = 1;
  for (int i = 0; ok && i < n; i += strlen(needed + i) + 1) ok = search(needed + i, path) != 0;
  free(needed);
  int h = ok ? hdl_load(code, (int)len, path, (int)strlen(path)) : 0;
  opening = self.up;
  depth--;
  free(code);
  if (!ok) return 0;
  if (h <= 0) return fail_host(path);
  l = malloc(sizeof *l);
  if (l && (l->path = strdup(path))) {
    l->base = base_name(l->path);
    l->handle = h;
    l->next = loaded;
    loaded = l;
  } else {
    free(l);
  }
  return (void *)(long)h;
}

void *dlopen(const char *path, int flags) {
  (void)flags;
  if (!path) {
    snprintf(err, sizeof err, "dlopen(NULL) is not supported");
    has_err = 1;
    return 0;
  }
  /* A file name, without a directory, is searched for. */
  return strchr(path, '/') ? open_path(path) : search(path, 0);
}

void *dlsym(void *restrict handle, const char *restrict name) {
  void *p = hdl_sym((int)(long)handle, name, (int)strlen(name));
  if (!p) return fail_host(name);
  return p;
}

char *dlerror(void) {
  if (!has_err) return 0;
  has_err = 0;
  return err;
}

/* Libraries stay loaded until the module ends. */
int dlclose(void *handle) {
  (void)handle;
  return 0;
}
