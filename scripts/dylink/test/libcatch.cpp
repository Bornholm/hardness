// A library that catches the exceptions of libthrow.so.
extern "C" void throw_it(int really);

extern "C" int catch_it(int really) {
  try {
    throw_it(really);
  } catch (...) {
    return -1;
  }
  return 0;
}
