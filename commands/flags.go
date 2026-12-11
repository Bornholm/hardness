package commands

import (
	"fmt"
	"strings"
)

// flags holds the options parsed from a command line.
type flags struct {
	set    map[byte]bool
	values map[byte]string
	rest   []string
}

func (f *flags) has(c byte) bool { return f.set[c] }

// parseFlags parses getopt-style short options. In spec, a letter followed by
// a colon takes a value: "n:rf" accepts -n 3, -n3, -rf and -r -f. Parsing
// stops at "--" or at the first argument that is not an option.
func parseFlags(args []string, spec string) (*flags, error) {
	takesValue := map[byte]bool{}
	known := map[byte]bool{}
	for i := 0; i < len(spec); i++ {
		if spec[i] == ':' {
			continue
		}
		known[spec[i]] = true
		if i+1 < len(spec) && spec[i+1] == ':' {
			takesValue[spec[i]] = true
		}
	}
	f := &flags{set: map[byte]bool{}, values: map[byte]string{}}
	i := 0
	for ; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			i++
			break
		}
		if len(arg) < 2 || arg[0] != '-' {
			break
		}
		// "-5" style numeric shorthand is left to the caller.
		if !known[arg[1]] && strings.Trim(arg[1:], "0123456789") == "" {
			break
		}
		for j := 1; j < len(arg); j++ {
			c := arg[j]
			if !known[c] {
				return nil, fmt.Errorf("invalid option -- '%c'", c)
			}
			f.set[c] = true
			if !takesValue[c] {
				continue
			}
			if j+1 < len(arg) {
				f.values[c] = arg[j+1:]
			} else if i+1 < len(args) {
				i++
				f.values[c] = args[i]
			} else {
				return nil, fmt.Errorf("option requires an argument -- '%c'", c)
			}
			break
		}
	}
	f.rest = args[i:]
	return f, nil
}
