package commands

import (
	"strings"
	"testing"
	"time"
)

// A line of the largest size allowed is read in time proportional to its
// length: appending each piece to a string made it quadratic.
func TestLongLineIsReadInLinearTime(t *testing.T) {
	line := strings.Repeat("a", MaxLineBytes-1) + "\n"
	start := time.Now()
	size := 0
	if err := eachLine(strings.NewReader(line), func(l string) error { size = len(l); return nil }); err != nil {
		t.Fatal(err)
	}
	if size != MaxLineBytes-1 {
		t.Fatalf("read %d bytes", size)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("took %s", took)
	}
}
