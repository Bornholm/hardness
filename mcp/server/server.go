// Package server exposes the shell to MCP clients. Each client session gets a
// WebAssembly instance of its own, see package wasmhost: its files, its
// variables and its memory are not shared with any other session.
//
// The server has two tools. exec runs a script and returns what it printed;
// list_commands tells what a script may run.
package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/bornholm/hardness/api"
	"github.com/bornholm/hardness/mcp/wasmhost"
	"github.com/bornholm/hardness/shell"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// DefaultMaxSessions bounds the sessions that have a shell at one time.
	// Each may take the memory of one instance.
	DefaultMaxSessions = 16
	// DefaultMaxScriptBytes bounds a script when the configuration does not.
	DefaultMaxScriptBytes = 1 << 20
	// auditTextBytes bounds each text copied to the audit log.
	auditTextBytes = 4096
)

// Options configures a Server.
type Options struct {
	// Engine makes the instances. Required.
	Engine *wasmhost.Engine
	// Config holds the limits and the policy of every session.
	Config api.Config
	// Commands are added to the shell of every session.
	Commands []wasmhost.Command
	// ForgetFiles tells not to keep the copy of the files that lets a
	// session that crashed start again with them.
	ForgetFiles bool
	// MaxSessions bounds the sessions that have a shell at one time. Zero
	// means DefaultMaxSessions.
	MaxSessions int
	// ExecPerMinute bounds the calls of one session to exec and
	// list_commands, with bursts of up to that many. Zero means no limit.
	ExecPerMinute int
	// Audit receives one record for each exec call. Nil keeps none.
	Audit *slog.Logger
	// Version is reported to clients.
	Version string
}

// Server is an MCP server whose sessions each have a shell.
type Server struct {
	opts Options
	mcp  *mcp.Server

	mu       sync.Mutex
	sessions map[*mcp.ServerSession]*session
	closed   bool
}

type session struct {
	// ready is closed once instance or err is set.
	ready    chan struct{}
	instance *wasmhost.Instance
	err      error

	mu sync.Mutex
	// tokens is what is left of the exec allowance, refilled since last.
	tokens float64
	last   time.Time
}

// ExecInput is the input of the exec tool.
type ExecInput struct {
	Script string `json:"script" jsonschema:"the shell script to run"`
}

// ExecOutput is the structured result of the exec tool.
type ExecOutput struct {
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	ExitCode  int    `json:"exit_code"`
	TimedOut  bool   `json:"timed_out,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	Dir       string `json:"cwd"`
	// Blocked lists the commands that were unknown or refused by the policy.
	Blocked []string `json:"blocked,omitempty"`
}

// ListInput is the input of the list_commands tool.
type ListInput struct{}

// ListOutput is the structured result of the list_commands tool.
type ListOutput struct {
	Commands string `json:"commands"`
}

const instructions = `A shell in a sandbox: a POSIX-like interpreter with its own in-memory files, without network and without access to the machine it runs on. Files, variables and the working directory last for the session. Call list_commands to see which commands exist: it is a subset of the usual ones, with their common options only.`

// New creates a server.
func New(opts Options) (*Server, error) {
	if opts.Engine == nil {
		return nil, errors.New("server: Options.Engine is required")
	}
	if opts.MaxSessions <= 0 {
		opts.MaxSessions = DefaultMaxSessions
	}
	if opts.Config.MaxScriptBytes <= 0 {
		opts.Config.MaxScriptBytes = DefaultMaxScriptBytes
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	s := &Server{opts: opts, sessions: map[*mcp.ServerSession]*session{}}
	s.mcp = mcp.NewServer(&mcp.Implementation{Name: "hardness", Version: opts.Version}, &mcp.ServerOptions{
		Instructions: instructions,
		Capabilities: &mcp.ServerCapabilities{},
	})
	no := false
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "exec",
		Description: "Run a shell script in the sandbox of this session and return what it printed, its exit code and the commands that were refused. Pipes, redirections, variables, functions and loops work; background jobs do not. A script is stopped at its time limit, with exit code 124.",
		Annotations: &mcp.ToolAnnotations{Title: "Run a script", OpenWorldHint: &no},
	}, s.exec)
	mcp.AddTool(s.mcp, &mcp.Tool{
		Name:        "list_commands",
		Description: "List the commands a script may run in this sandbox.",
		Annotations: &mcp.ToolAnnotations{Title: "List the commands", ReadOnlyHint: true, OpenWorldHint: &no},
	}, s.list)
	return s, nil
}

// MCP returns the MCP server, to run it on a transport.
func (s *Server) MCP() *mcp.Server { return s.mcp }

// Close stops the shell of every session.
func (s *Server) Close(ctx context.Context) {
	s.mu.Lock()
	s.closed = true
	sessions := s.sessions
	s.sessions = map[*mcp.ServerSession]*session{}
	s.mu.Unlock()
	for _, sess := range sessions {
		<-sess.ready
		if sess.instance != nil {
			_ = sess.instance.Close(ctx)
		}
	}
}

// Sessions returns how many sessions have a shell.
func (s *Server) Sessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

// session returns the shell of a client session, which it starts at the
// first call and stops when the client goes.
func (s *Server) session(ctx context.Context, client *mcp.ServerSession) (*session, error) {
	s.mu.Lock()
	sess, ok := s.sessions[client]
	switch {
	case ok:
	case s.closed:
		s.mu.Unlock()
		return nil, errors.New("the server is stopping")
	case len(s.sessions) >= s.opts.MaxSessions:
		s.mu.Unlock()
		return nil, fmt.Errorf("the server already runs its %d sessions: try again later", s.opts.MaxSessions)
	default:
		sess = &session{ready: make(chan struct{}), tokens: float64(s.opts.ExecPerMinute), last: time.Now()}
		s.sessions[client] = sess
		go s.start(client, sess)
	}
	s.mu.Unlock()
	select {
	case <-sess.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if sess.err != nil {
		return nil, fmt.Errorf("the shell could not start: %w", sess.err)
	}
	return sess, nil
}

// start runs for as long as the client session: it makes the instance, waits
// for the client to go, and closes the instance.
func (s *Server) start(client *mcp.ServerSession, sess *session) {
	ctx := context.Background()
	sess.instance, sess.err = s.opts.Engine.NewInstance(ctx, wasmhost.InstanceOptions{
		Config:      s.opts.Config,
		Commands:    s.opts.Commands,
		ForgetFiles: s.opts.ForgetFiles,
	})
	close(sess.ready)
	if sess.err == nil {
		_ = client.Wait()
	}
	s.mu.Lock()
	// Close may have taken the sessions over.
	owned := s.sessions[client] == sess
	if owned {
		delete(s.sessions, client)
	}
	s.mu.Unlock()
	if owned && sess.instance != nil {
		_ = sess.instance.Close(ctx)
	}
}

// allow takes one exec call from the allowance of the session, or tells how
// long to wait for the next.
func (s *Server) allow(sess *session) (bool, time.Duration) {
	perMinute := float64(s.opts.ExecPerMinute)
	if perMinute <= 0 {
		return true, 0
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	now := time.Now()
	sess.tokens = min(perMinute, sess.tokens+now.Sub(sess.last).Minutes()*perMinute)
	sess.last = now
	if sess.tokens < 1 {
		return false, time.Duration((1 - sess.tokens) / perMinute * float64(time.Minute))
	}
	sess.tokens--
	return true, 0
}

func (s *Server) exec(ctx context.Context, req *mcp.CallToolRequest, in ExecInput) (*mcp.CallToolResult, ExecOutput, error) {
	sess, err := s.session(ctx, req.Session)
	if err != nil {
		return nil, ExecOutput{}, err
	}
	if ok, wait := s.allow(sess); !ok {
		s.audit(ctx, req, in.Script, 0, nil, "rate limited")
		return nil, ExecOutput{}, s.limited(wait)
	}
	start := time.Now()
	res, err := sess.instance.Do(ctx, api.Request{Op: "exec", Script: in.Script})
	if err == nil && !res.OK {
		err = errors.New(res.Error)
	}
	if err != nil {
		s.audit(ctx, req, in.Script, time.Since(start), nil, err.Error())
		return nil, ExecOutput{}, err
	}
	s.audit(ctx, req, in.Script, time.Since(start), res.Result, "")
	out := ExecOutput{
		Stdout:    res.Result.Stdout,
		Stderr:    res.Result.Stderr,
		ExitCode:  res.Result.ExitCode,
		TimedOut:  res.Result.TimedOut,
		Truncated: res.Result.Truncated,
		Dir:       res.Result.Dir,
	}
	for _, command := range res.Result.Commands {
		if command.Blocked && len(command.Args) > 0 {
			out.Blocked = append(out.Blocked, command.Args[0])
		}
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: render(out)}}}, out, nil
}

func (s *Server) limited(wait time.Duration) error {
	return fmt.Errorf("rate limit: this session may make %d calls per minute, try again in %s", s.opts.ExecPerMinute, wait.Round(time.Second)+time.Second)
}

// render is the result as a model reads it: the output first, then what the
// output does not say.
func render(out ExecOutput) string {
	var b strings.Builder
	b.WriteString(out.Stdout)
	if out.Stderr != "" {
		if b.Len() > 0 && !strings.HasSuffix(out.Stdout, "\n") {
			b.WriteString("\n")
		}
		b.WriteString("[stderr]\n" + out.Stderr)
	}
	if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "[exit code %d]", out.ExitCode)
	if out.TimedOut {
		b.WriteString("\n[stopped at the time limit]")
	}
	if out.Truncated {
		b.WriteString("\n[output cut at the size limit]")
	}
	if len(out.Blocked) > 0 {
		b.WriteString("\n[unknown or refused: " + strings.Join(out.Blocked, ", ") + "]")
	}
	return b.String()
}

func (s *Server) list(ctx context.Context, req *mcp.CallToolRequest, _ ListInput) (*mcp.CallToolResult, ListOutput, error) {
	sess, err := s.session(ctx, req.Session)
	if err != nil {
		return nil, ListOutput{}, err
	}
	// Listing runs help in the shell: it counts as a script.
	if ok, wait := s.allow(sess); !ok {
		return nil, ListOutput{}, s.limited(wait)
	}
	res, err := sess.instance.Do(ctx, api.Request{Op: "exec", Script: "help"})
	switch {
	case err != nil:
		return nil, ListOutput{}, err
	case !res.OK:
		return nil, ListOutput{}, errors.New(res.Error)
	case res.Result.ExitCode != 0:
		return nil, ListOutput{}, errors.New("the policy of this server does not let scripts list the commands")
	}
	text := strings.TrimRight(res.Result.Stdout, "\n")
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, ListOutput{Commands: text}, nil
}

// audit writes the record of one exec call.
func (s *Server) audit(ctx context.Context, req *mcp.CallToolRequest, script string, took time.Duration, result *shell.Result, failure string) {
	if s.opts.Audit == nil {
		return
	}
	sum := sha256.Sum256([]byte(script))
	attrs := []slog.Attr{
		slog.String("session", sessionID(req.Session)),
		slog.String("script", clip(script)),
		slog.Int("script_bytes", len(script)),
		slog.String("script_sha256", hex.EncodeToString(sum[:])),
		slog.Int64("duration_ms", took.Milliseconds()),
	}
	level := slog.LevelInfo
	if failure != "" {
		level = slog.LevelWarn
		attrs = append(attrs, slog.String("error", failure))
	}
	if result != nil {
		commands := make([]any, 0, len(result.Commands))
		for _, command := range result.Commands {
			if command.Blocked {
				level = slog.LevelWarn
			}
			commands = append(commands, map[string]any{
				"args":        clip(strings.Join(command.Args, " ")),
				"exit_code":   command.ExitCode,
				"blocked":     command.Blocked,
				"duration_ms": command.DurationMs,
			})
		}
		attrs = append(attrs,
			slog.Int("exit_code", result.ExitCode),
			slog.Bool("timed_out", result.TimedOut),
			slog.Bool("truncated", result.Truncated),
			slog.Int("stdout_bytes", len(result.Stdout)),
			slog.Int("stderr_bytes", len(result.Stderr)),
			slog.Any("commands", commands),
		)
	}
	s.opts.Audit.LogAttrs(ctx, level, "exec", attrs...)
}

// sessionID names a client session in the audit log. A transport without
// session ids, such as stdio, has one session.
func sessionID(client *mcp.ServerSession) string {
	if id := client.ID(); id != "" {
		return id
	}
	return "stdio"
}

func clip(text string) string {
	if len(text) <= auditTextBytes {
		return text
	}
	return strings.ToValidUTF8(text[:auditTextBytes], "") + "…"
}
