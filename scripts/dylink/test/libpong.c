/* libpong.so and libping.so need each other. */
int ping(int n);
int pong(int n) { return n <= 0 ? 0 : 10 + ping(n - 1); }
