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
	"path/filepath"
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
	// Modules are WebAssembly modules built for WASI preview 1, added to
	// every shell as commands. They see the files of the session and
	// nothing of the machine.
	Modules []PolicyModule `json:"modules,omitempty"`
	// ModuleMemoryBytes bounds the memory of a module a script runs.
	ModuleMemoryBytes int64 `json:"module_memory_bytes,omitempty"`
	// Base lists tar archives, gzipped or not, unpacked below their path in
	// the base of every shell: files it reads and cannot change, outside
	// the quotas of the session.
	Base []PolicyBase `json:"base,omitempty"`
}

// PolicyBase names a tar archive and the directory it goes into. A relative
// archive path is read from the directory of the policy file.
type PolicyBase struct {
	Path    string `json:"path"`
	Archive string `json:"archive"`
}

// readBase reads the archives a policy names.
func readBase(policyPath string, base []PolicyBase) ([]wasmhost.BaseArchive, error) {
	out := make([]wasmhost.BaseArchive, 0, len(base))
	for _, b := range base {
		p := b.Archive
		if !filepath.IsAbs(p) {
			p = filepath.Join(filepath.Dir(policyPath), p)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("base %s: %w", b.Path, err)
		}
		out = append(out, wasmhost.BaseArchive{Path: b.Path, Archive: data})
	}
	return out, nil
}

// PolicyModule names the file of a module. A relative path is read from the
// directory of the policy file.
type PolicyModule struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Path        string `json:"path"`
}

// readModules reads the modules a policy names.
func readModules(policyPath string, modules []PolicyModule) ([]wasmhost.Module, error) {
	out := make([]wasmhost.Module, 0, len(modules))
	// Several names may run one file, as with hardness-tools.wasm: it is read
	// once.
	read := map[string][]byte{}
	for _, m := range modules {
		p := m.Path
		if !filepath.IsAbs(p) {
			p = filepath.Join(filepath.Dir(policyPath), p)
		}
		code, ok := read[p]
		if !ok {
			var err error
			if code, err = os.ReadFile(p); err != nil {
				return nil, fmt.Errorf("module %s: %w", m.Name, err)
			}
			read[p] = code
		}
		out = append(out, wasmhost.Module{Name: m.Name, Description: m.Description, Code: code})
	}
	return out, nil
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
	cacheDir := flag.String("cache-dir", defaultCacheDir(), `directory that keeps the module compiled between starts, "" to compile at each start`)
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
	// The port opens before the module is compiled, which takes seconds
	// without a cache: a client that connects meanwhile waits instead of
	// being refused.
	var listener net.Listener
	token := os.Getenv(tokenEnv)
	if *httpAddr != "" {
		if listener, err = listen(*httpAddr, token); err != nil {
			return err
		}
		defer func() { _ = listener.Close() }()
	}
	modules, err := readModules(*policyPath, policy.Modules)
	if err != nil {
		return err
	}
	base, err := readBase(*policyPath, policy.Base)
	if err != nil {
		return err
	}
	engineOptions := wasmhost.EngineOptions{
		MemoryBytes:       policy.MemoryBytes,
		CacheDir:          *cacheDir,
		Modules:           modules,
		ModuleMemoryBytes: policy.ModuleMemoryBytes,
		Base:              base,
	}
	engine, err := wasmhost.NewEngine(ctx, module, engineOptions)
	if err != nil && *cacheDir != "" {
		// A cache is a saving, not a requirement.
		logger.Warn("starting without a compilation cache", "error", err)
		engineOptions.CacheDir = ""
		engine, err = wasmhost.NewEngine(ctx, module, engineOptions)
	}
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
	return serveHTTP(ctx, logger, srv, listener, token, sessionTimeout)
}

// defaultCacheDir is hardness-mcp in the cache directory of the user, or ""
// when there is none, as in a container without HOME.
func defaultCacheDir() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "hardness-mcp")
}

// listen opens addr, which must be a loopback address unless a token is set.
func listen(addr, token string) (net.Listener, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("-http %s: %w", addr, err)
	}
	if token == "" && !loopback(host) {
		return nil, fmt.Errorf("-http %s is reachable from other machines: set %s to the token clients must send, or listen on 127.0.0.1", addr, tokenEnv)
	}
	return net.Listen("tcp", addr)
}

func serveHTTP(ctx context.Context, logger *slog.Logger, srv *server.Server, listener net.Listener, token string, sessionTimeout time.Duration) error {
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
