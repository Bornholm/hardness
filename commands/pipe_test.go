package commands_test

import (
	"testing"
	"time"
)

// A pipe holds 64 KiB: what goes beyond comes through whole, and a writer
// stops once its reader is gone instead of waiting for it.
func TestPipesCarryMoreThanTheirBuffer(t *testing.T) {
	for script, want := range map[string]string{
		`seq 1 200000 | wc -l`:                       "200000\n",
		`seq 1 200000 | tail -n 1`:                   "200000\n",
		`seq 1 100000000 | head -n 2`:                "1\n2\n",
		`seq 1 50000 | sort -rn | head -n 1 | wc -c`: "6\n",
	} {
		start := time.Now()
		if out, code := run(t, "", script); out != want || code != 0 {
			t.Errorf("%s: %q exit %d, want %q", script, out, code, want)
		}
		if took := time.Since(start); took > 10*time.Second {
			t.Errorf("%s took %s", script, took)
		}
	}
}
