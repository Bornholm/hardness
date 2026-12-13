package commands_test

import (
	"strings"
	"testing"
)

// cp -r copies a deep tree in time linear in its size: it took 24 s, past
// the timeout of the shell, for 1000 levels on WebAssembly. The second copy
// goes into c/d, which exists: like cp, it adds what is missing.
func TestCopyADeepTree(t *testing.T) {
	deep := strings.Repeat("d/", 500) + "e"
	out, code := run(t, "mkdir -p "+deep+" && echo hi > "+deep+"/f",
		"cp -r d c && cat c/"+strings.Repeat("d/", 499)+"e/f && find c | wc -l && cp -r d c && find c | wc -l")
	if code != 0 || out != "hi\n502\n505\n" {
		t.Errorf("cp -r of 500 levels: exit %d, %q", code, out)
	}
}
