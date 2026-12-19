/* A library that throws a C++ exception, its payload a pointer. */
static int payload = 42;

void throw_it(int really) {
  if (really) __builtin_wasm_throw(0, &payload);
}
