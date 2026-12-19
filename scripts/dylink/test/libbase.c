/* A library that libgreet.so needs: data, and a call into libgreet.so, which
   is loaded after it. */
int counter;

int greet_hook(int n);

int bump(void) {
  counter++;
  return greet_hook(counter);
}
