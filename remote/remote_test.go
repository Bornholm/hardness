package remote_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bornholm/hardness/hostcmd"
	"github.com/bornholm/hardness/remote"
)

func newServer(t *testing.T) *httptest.Server {
	t.Helper()
	upper := remote.Command{
		Info: hostcmd.Info{Name: "upper", Description: "Upper-case the input", Stdin: true},
		Run: func(ctx context.Context, call hostcmd.Call) hostcmd.Result {
			return hostcmd.Result{Stdout: bytes.ToUpper(call.Stdin), Stderr: []byte(strings.Join(call.Args, ","))}
		},
	}
	server := httptest.NewServer(http.StripPrefix("/api/commands", remote.NewHandler(remote.Options{Commands: []remote.Command{upper}})))
	t.Cleanup(server.Close)
	return server
}

func TestListsCommands(t *testing.T) {
	server := newServer(t)
	res, err := http.Get(server.URL + "/api/commands/")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var infos []hostcmd.Info
	if err := json.NewDecoder(res.Body).Decode(&infos); err != nil {
		t.Fatal(err)
	}
	if len(infos) != 1 || infos[0].Name != "upper" || !infos[0].Stdin {
		t.Fatalf("unexpected list: %+v", infos)
	}
}

func post(t *testing.T, url, contentType, body string) (int, hostcmd.Result) {
	t.Helper()
	res, err := http.Post(url, contentType, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var result hostcmd.Result
	json.NewDecoder(res.Body).Decode(&result)
	return res.StatusCode, result
}

func TestRunsACommand(t *testing.T) {
	server := newServer(t)
	body, _ := json.Marshal(hostcmd.Call{Name: "ignored", Args: []string{"a", "b"}, Stdin: []byte("hello")})
	status, result := post(t, server.URL+"/api/commands/upper", "application/json", string(body))
	if status != http.StatusOK || string(result.Stdout) != "HELLO" || string(result.Stderr) != "a,b" {
		t.Fatalf("status %d, result %+v", status, result)
	}
}

func TestRefusesWhatItShould(t *testing.T) {
	server := newServer(t)
	cases := []struct {
		name, path, contentType, body string
		status                        int
	}{
		{"unknown command", "/api/commands/nope", "application/json", `{}`, http.StatusNotFound},
		{"form content type", "/api/commands/upper", "text/plain", `{}`, http.StatusUnsupportedMediaType},
		{"invalid body", "/api/commands/upper", "application/json", `not json`, http.StatusBadRequest},
	}
	for _, c := range cases {
		if status, _ := post(t, server.URL+c.path, c.contentType, c.body); status != c.status {
			t.Errorf("%s: status %d, want %d", c.name, status, c.status)
		}
	}
}
