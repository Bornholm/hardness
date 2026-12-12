package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bornholm/hardness/hostcmd"
)

func TestSha256sum(t *testing.T) {
	result := demoCommands(false)[0].Run(context.Background(), hostcmd.Call{Stdin: []byte("abc")})
	want := "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad  -\n"
	if string(result.Stdout) != want || result.ExitCode != 0 {
		t.Fatalf("unexpected result: %q, code %d", result.Stdout, result.ExitCode)
	}
}

func TestFetch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/big":
			w.Write([]byte(strings.Repeat("x", maxFetchBytes+10)))
		case "/missing":
			http.NotFound(w, r)
		default:
			w.Write([]byte("hello from " + r.Header.Get("User-Agent")))
		}
	}))
	defer server.Close()

	run := func(command func(context.Context, hostcmd.Call) hostcmd.Result, args ...string) hostcmd.Result {
		return command(context.Background(), hostcmd.Call{Args: args})
	}
	open := fetchCommand(nil).Run

	if result := run(open, server.URL); string(result.Stdout) != "hello from hardness-demo" || result.ExitCode != 0 {
		t.Errorf("fetch: %q %q code %d", result.Stdout, result.Stderr, result.ExitCode)
	}
	if result := run(open, server.URL+"/big"); len(result.Stdout) != maxFetchBytes || result.ExitCode != 1 {
		t.Errorf("big: %d bytes, code %d", len(result.Stdout), result.ExitCode)
	}
	if result := run(open, server.URL+"/missing"); result.ExitCode != 1 || !strings.Contains(string(result.Stderr), "HTTP 404") {
		t.Errorf("missing: %q code %d", result.Stderr, result.ExitCode)
	}
	for _, target := range []string{"file:///etc/passwd", "ftp://example.com/x", "no-scheme", ""} {
		if result := run(open, target); result.ExitCode == 0 || len(result.Stdout) != 0 {
			t.Errorf("%q should be refused: %+v", target, result)
		}
	}

	// The command of the demo refuses this machine, the test server included.
	restricted := fetchCommand(publicOnly).Run
	for _, target := range []string{server.URL, "http://localhost:1/", "http://[::1]:1/", "http://10.0.0.1/", "http://169.254.169.254/", "http://0.0.0.0/", "http://100.64.0.1/"} {
		result := run(restricted, target)
		if result.ExitCode == 0 || !strings.Contains(string(result.Stderr), errNotPublic.Error()) {
			t.Errorf("%s should be refused as not public: %q code %d", target, result.Stderr, result.ExitCode)
		}
	}
}
