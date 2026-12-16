package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bornholm/hardness/api"
	"github.com/bornholm/hardness/mcp/server"
	"github.com/bornholm/hardness/mcp/wasmhost"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// testModule is the copy of the module that make build puts next to the
// server, which embeds it. Go caches a test result until a file the test
// opened changes, but only for files of the module of the test: a test that
// read web/hardness.wasm would keep its result after the module is rebuilt.
const testModule = "../cmd/hardness-mcp/hardness.wasm"

var (
	engineOnce sync.Once
	engine     *wasmhost.Engine
	engineErr  error
)

func newServer(t *testing.T, opts server.Options) *server.Server {
	t.Helper()
	engineOnce.Do(func() {
		module, err := os.ReadFile(testModule)
		if err != nil {
			engineErr = err
			return
		}
		engine, engineErr = wasmhost.NewEngine(context.Background(), module, wasmhost.EngineOptions{MemoryBytes: 64 << 20})
	})
	if engineErr != nil {
		t.Fatalf("%v: run make build first", engineErr)
	}
	opts.Engine = engine
	srv, err := server.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close(context.Background()) })
	return srv
}

// connect returns a client session on srv.
func connect(t *testing.T, srv *server.Server) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	serverSide, clientSide := mcp.NewInMemoryTransports()
	if _, err := srv.MCP().Connect(ctx, serverSide, nil); err != nil {
		t.Fatal(err)
	}
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, clientSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// run calls exec and returns the text and the structured result.
func run(t *testing.T, client *mcp.ClientSession, script string) (string, server.ExecOutput, bool) {
	t.Helper()
	res, err := client.CallTool(context.Background(), &mcp.CallToolParams{Name: "exec", Arguments: map[string]any{"script": script}})
	if err != nil {
		t.Fatalf("%s: %v", script, err)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	var out server.ExecOutput
	if !res.IsError {
		data, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("%s: %v", script, err)
		}
	}
	return text, out, res.IsError
}

func TestToolsRunScriptsAndListCommands(t *testing.T) {
	client := connect(t, newServer(t, server.Options{Config: api.Config{Deny: []string{"rm"}}}))
	tools, err := client.ListTools(context.Background(), nil)
	if err != nil || len(tools.Tools) != 2 {
		t.Fatalf("tools=%+v err=%v", tools, err)
	}

	run(t, client, "mkdir work && cd work && x=kept && echo data > f")
	text, out, _ := run(t, client, `echo "$x"; cat f; cat missing; rm f; nope`)
	if out.Stdout != "kept\ndata\n" || out.ExitCode != 127 || out.Dir != "/home/user/work" || strings.Join(out.Blocked, ",") != "rm,nope" {
		t.Errorf("out=%+v", out)
	}
	want := "kept\ndata\n[stderr]\ncat: missing: No such file or directory\nhardness: rm: blocked by policy\nhardness: nope: command not found\n[exit code 127]\n[unknown or refused: rm, nope]"
	if text != want {
		t.Errorf("text=%q\nwant %q", text, want)
	}

	res, err := client.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_commands"})
	if err != nil || res.IsError {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if list := res.Content[0].(*mcp.TextContent).Text; !strings.Contains(list, " cat ") || strings.Contains(list, " rm ") {
		t.Errorf("list=%q", list)
	}
}

func TestSessionsAreIsolatedAndEndWithTheirClient(t *testing.T) {
	srv := newServer(t, server.Options{MaxSessions: 2})
	a, b := connect(t, srv), connect(t, srv)
	run(t, a, "echo secret > f; x=1")
	if _, out, _ := run(t, b, `ls; echo "[$x]"`); out.Stdout != "[]\n" {
		t.Errorf("the second session sees the first: %+v", out)
	}
	c := connect(t, srv)
	if text, _, failed := run(t, c, "echo hi"); !failed || !strings.Contains(text, "already runs its 2 sessions") {
		t.Errorf("a third session: %q", text)
	}
	_ = a.Close()
	deadline := time.Now().Add(5 * time.Second)
	for srv.Sessions() != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if srv.Sessions() != 1 {
		t.Fatalf("sessions = %d after a client left", srv.Sessions())
	}
	if _, out, failed := run(t, c, "echo hi"); failed || out.Stdout != "hi\n" {
		t.Errorf("the place was not freed: %+v", out)
	}
}

func TestCrashIsAToolErrorAndTheSessionGoesOn(t *testing.T) {
	client := connect(t, newServer(t, server.Options{}))
	run(t, client, "echo kept > f")
	grow := `x=aaaaaaaa; while [ ${#x} -lt 4000000 ]; do x="$x$x"; done; i=0; while [ $i -lt 200 ]; do declare "v$i=$x$i"; i=$((i+1)); done`
	text, _, failed := run(t, client, grow)
	if !failed || !strings.Contains(text, "out of memory") || !strings.Contains(text, "started again with the files") {
		t.Fatalf("text=%q", text)
	}
	if _, out, _ := run(t, client, "cat f"); out.Stdout != "kept\n" {
		t.Errorf("after the crash: %+v", out)
	}
}

func TestRateLimitAndAudit(t *testing.T) {
	var log bytes.Buffer
	client := connect(t, newServer(t, server.Options{
		ExecPerMinute: 2,
		Config:        api.Config{MaxScriptBytes: 100},
		Audit:         slog.New(slog.NewJSONHandler(&log, nil)),
	}))
	run(t, client, "echo one; nope")
	if text, _, _ := run(t, client, "echo "+strings.Repeat("a", 100)); !strings.Contains(text, "longer than 100 bytes") {
		t.Errorf("a long script: %q", text)
	}
	text, _, failed := run(t, client, "echo three")
	if !failed || !strings.Contains(text, "rate limit") {
		t.Errorf("a third script in the minute: %q", text)
	}
	// Listing the commands runs a script too.
	if res, err := client.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_commands"}); err != nil || !res.IsError {
		t.Errorf("list_commands over the limit: %+v %v", res, err)
	}

	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(log.String()), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("%v: %s", err, line)
		}
		records = append(records, record)
	}
	if len(records) != 3 {
		t.Fatalf("%d records: %s", len(records), log.String())
	}
	first := records[0]
	commands, _ := first["commands"].([]any)
	if first["msg"] != "exec" || first["script"] != "echo one; nope" || first["level"] != "WARN" || first["exit_code"] != float64(127) ||
		len(commands) != 1 || commands[0].(map[string]any)["blocked"] != true || commands[0].(map[string]any)["duration_ms"] == nil || first["session"] == "" {
		t.Errorf("first record: %v", first)
	}
	if records[2]["error"] != "rate limited" {
		t.Errorf("third record: %v", records[2])
	}
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func TestHTTPNeedsItsTokenAndGivesEachSessionAShell(t *testing.T) {
	srv := newServer(t, server.Options{})
	web := httptest.NewServer(srv.HTTPHandler(server.HTTPOptions{Token: "s3cret"}))
	// Closed after the clients, whose open streams it would wait for.
	t.Cleanup(web.Close)
	ctx := context.Background()

	for _, token := range []string{"", "wrong", "s3cre", "s3cret2"} {
		client := &http.Client{Transport: bearer{token}}
		_, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).
			Connect(ctx, &mcp.StreamableClientTransport{Endpoint: web.URL, HTTPClient: client}, nil)
		if err == nil {
			t.Fatalf("connected with the token %q", token)
		}
	}
	if srv.Sessions() != 0 {
		t.Fatalf("a refused client got a shell")
	}

	connectHTTP := func() *mcp.ClientSession {
		client, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).
			Connect(ctx, &mcp.StreamableClientTransport{Endpoint: web.URL, HTTPClient: &http.Client{Transport: bearer{"s3cret"}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client
	}
	a, b := connectHTTP(), connectHTTP()
	run(t, a, "echo mine > f")
	if _, out, _ := run(t, a, "cat f"); out.Stdout != "mine\n" {
		t.Errorf("the session lost its files: %+v", out)
	}
	if _, out, _ := run(t, b, "ls"); out.Stdout != "" {
		t.Errorf("another session sees them: %+v", out)
	}
	_ = a.Close()
	deadline := time.Now().Add(5 * time.Second)
	for srv.Sessions() != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if srv.Sessions() != 1 {
		t.Fatalf("sessions = %d after a client ended its session", srv.Sessions())
	}
}
