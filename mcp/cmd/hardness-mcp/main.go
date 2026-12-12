// Command hardness-mcp is an MCP server that gives each client a shell in a
// sandbox: the WebAssembly build of hardness, one instance per session.
//
//	hardness-mcp                         serves one session on stdin and stdout
//	hardness-mcp -http 127.0.0.1:8080    serves sessions over streamable HTTP
//
// Build it with make build-mcp, which puts hardness.wasm next to this file.
package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/bornholm/hardness/api"
	"github.com/bornholm/hardness/mcp/server"
	"github.com/bornholm/hardness/mcp/wasmhost"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

//go:embed hardness.wasm
var module []byte

// version is set by the build.
var version = "dev"

// tokenEnv names the variable that holds the bearer token of the HTTP
// transport: a flag would show it to every user of the machine.
const tokenEnv = "HARDNESS_MCP_TOKEN"

// Policy is the content of the file given with -policy.
type Policy struct {
	// Shell holds the limits and the policy of every session: see api.Config.
	Shell api.Config `json:"shell"`
	// MemoryBytes bounds the memory of one session.
	MemoryBytes int64 `json:"memory_bytes,omitempty"`
	// MaxSessions bounds the sessions that have a shell at one time.
	MaxSessions int `json:"max_sessions,omitempty"`
	// ExecPerMinute bounds the scripts one session runs.
	ExecPerMinute int `json:"exec_per_minute,omitempty"`
	// SessionTimeout stops the shell of an HTTP session that sent nothing
	// for that long, as a duration such as "30m".
	SessionTimeout string `json:"session_timeout,omitempty"`
	// ForgetFiles tells not to keep the copy of the files that lets a
	// session that ran out of memory start again with them.
	ForgetFiles bool `json:"forget_files,omitempty"`
}

func loadPolicy(path string) (Policy, time.Duration, error) {
	var policy Policy
	if path == "" {
		return policy, 0, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return policy, 0, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	// A misspelt limit must not pass for a limit that is set.
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&policy); err != nil {
		return policy, 0, fmt.Errorf("%s: %w", path, err)
	}
	var timeout time.Duration
	if policy.SessionTimeout != "" {
		if timeout, err = time.ParseDuration(policy.SessionTimeout); err != nil || timeout <= 0 {
			return policy, 0, fmt.Errorf("%s: session_timeout %q is not a duration such as 30m", path, policy.SessionTimeout)
		}
	}
	return policy, timeout, nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "hardness-mcp:", err)
		os.Exit(1)
	}
}

func run() error {
	httpAddr := flag.String("http", "", "serve streamable HTTP on this address, such as 127.0.0.1:8080, instead of stdin and stdout")
	policyPath := flag.String("policy", "", "JSON file with the limits and the policy of the sessions")
	auditPath := flag.String("audit", "", `file that receives one JSON line for each script, or "-" for stderr`)
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return nil
	}
	if flag.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flag.Arg(0))
	}
	policy, sessionTimeout, err := loadPolicy(*policyPath)
	if err != nil {
		return err
	}
	// Stdout belongs to the protocol in stdio mode: everything else goes to stderr.
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	var audit *slog.Logger
	switch *auditPath {
	case "":
	case "-":
		audit = slog.New(slog.NewJSONHandler(os.Stderr, nil))
	default:
		file, err := os.OpenFile(*auditPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer func() { _ = file.Close() }()
		audit = slog.New(slog.NewJSONHandler(file, nil))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	engine, err := wasmhost.NewEngine(ctx, module, wasmhost.EngineOptions{MemoryBytes: policy.MemoryBytes})
	if err != nil {
		return err
	}
	defer func() { _ = engine.Close(context.Background()) }()
	srv, err := server.New(server.Options{
		Engine:        engine,
		Config:        policy.Shell,
		ForgetFiles:   policy.ForgetFiles,
		MaxSessions:   policy.MaxSessions,
		ExecPerMinute: policy.ExecPerMinute,
		Audit:         audit,
		Version:       version,
	})
	if err != nil {
		return err
	}
	defer srv.Close(context.Background())

	if *httpAddr == "" {
		err := srv.MCP().Run(ctx, &mcp.StdioTransport{})
		if errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	return serveHTTP(ctx, logger, srv, *httpAddr, os.Getenv(tokenEnv), sessionTimeout)
}

func serveHTTP(ctx context.Context, logger *slog.Logger, srv *server.Server, addr, token string, sessionTimeout time.Duration) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("-http %s: %w", addr, err)
	}
	if token == "" && !loopback(host) {
		return fmt.Errorf("-http %s is reachable from other machines: set %s to the token clients must send, or listen on 127.0.0.1", addr, tokenEnv)
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	web := &http.Server{
		Handler:           srv.HTTPHandler(server.HTTPOptions{Token: token, SessionTimeout: sessionTimeout}),
		ReadHeaderTimeout: 10 * time.Second,
	}
	logger.Info("serving MCP over HTTP", "address", listener.Addr().String(), "token", token != "")
	failed := make(chan error, 1)
	go func() { failed <- web.Serve(listener) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := web.Shutdown(shutdown); err != nil {
		// Clients keep streams open: closing is what ends them.
		_ = web.Close()
	}
	return nil
}

// loopback reports whether host is an address only this machine reaches.
func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
