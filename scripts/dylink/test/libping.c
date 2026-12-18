/* libping.so and libpong.so need each other. */
int pong(int n);
int ping(int n) { return n <= 0 ? 0 : 1 + pong(n - 1); }
