package tools

import "testing"

// magic reads no byte past the end of its input, whatever its capacity.
func TestMagicStaysWithinItsInput(t *testing.T) {
	for n := 0; n <= 300; n++ {
		b := make([]byte, n)
		for i := range b {
			b[i] = 'a'
		}
		if n > 262 {
			copy(b[257:], "ustar\x00")
		}
		_, _ = magic(b)
		_ = classify(b)
	}
}
