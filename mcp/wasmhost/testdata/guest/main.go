// Command guest is a WASI module for the tests of wasmhost, built with
// GOOS=wasip1 GOARCH=wasm. Its first argument says what it does.
package main

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: guest cat|upper|files|env|exit N|spin|sleep|panic")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "cat":
		_, _ = io.Copy(os.Stdout, os.Stdin)
	case "upper":
		data, _ := io.ReadAll(os.Stdin)
		os.Stdout.Write([]byte(strings.ToUpper(string(data))))
	case "files":
		wd, err := os.Getwd()
		check(err)
		fmt.Println("cwd", wd)
		check(os.WriteFile("made.txt", []byte("made by a module\n"), 0o644))
		data, err := os.ReadFile("input.txt")
		check(err)
		fmt.Print("input ", string(data))
		check(os.MkdirAll("/tmp/sub/dir", 0o755))
		check(os.Rename("made.txt", "/tmp/sub/moved.txt"))
		entries, err := os.ReadDir("/tmp/sub")
		check(err)
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		sort.Strings(names)
		fmt.Println("list", strings.Join(names, " "))
		f, err := os.OpenFile("/tmp/sub/moved.txt", os.O_APPEND|os.O_WRONLY, 0)
		check(err)
		_, err = f.WriteString("appended\n")
		check(err)
		check(f.Close())
		_, err = os.Stat("/etc/passwd")
		fmt.Println("host file", os.IsNotExist(err))
	case "env":
		fmt.Println(os.Getenv("GREETING"), len(os.Args), os.Args[len(os.Args)-1])
	case "exit":
		code, _ := strconv.Atoi(os.Args[2])
		os.Exit(code)
	case "spin":
		for i := 0; ; i++ {
			if i < 0 {
				fmt.Println(i)
			}
		}
	case "sleep":
		time.Sleep(time.Hour)
	case "panic":
		panic("on purpose")
	case "flood":
		line := strings.Repeat("x", 99) + "\n"
		for range 20000 {
			fmt.Print(line)
		}
	}
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
