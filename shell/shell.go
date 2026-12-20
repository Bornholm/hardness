// Package shell runs POSIX shell scripts against a virtual filesystem.
//
// The shell never touches the host: files live in a vfs.FileSystem, and a
// command is a shell builtin, a Go function registered with Register, or a
// shell script of that filesystem, run with sh or by its path. Anything else
// is refused with exit code 127.
package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bornholm/hardness/third_party/mvdan-sh/expand"
	"github.com/bornholm/hardness/third_party/mvdan-sh/interp"
	"github.com/bornholm/hardness/third_party/mvdan-sh/syntax"
	"github.com/bornholm/hardness/vfs"
)

// Defaults applied when the matching Options field is zero.
const (
	DefaultHome      = "/home/user"
	DefaultTimeout   = 10 * time.Second
	DefaultMaxOutput = 256 << 10
	// A script can hold several values of that size, so this is not a bound
	// on its memory: it stops the values that grow without end.
	DefaultMaxValueBytes = 16 << 20
	DefaultMaxWords      = 200_000
	// The WebAssembly build has a fixed stack, see the Makefile: raise both
	// together.
	DefaultMaxDepth = 64
)

// Command is a program the shell can run. It returns its exit code.
type Command func(ctx context.Context, c *Call) int

// Call carries the arguments and streams of one command invocation.
type Call struct {
	// Args holds the command name followed by its arguments.
	Args   []string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// Dir is the working directory of the shell.
	Dir string
	FS  vfs.FileSystem
	// Getenv returns the value of a shell variable.
	Getenv func(name string) string
	// Environ returns the exported variables, as NAME=value.
	Environ func() []string
	// Exec runs another command, as xargs does: a registered command or a
	// script by its path, under the same policy as the commands of the
	// script and counted with them, in the working directory of this call.
	// It returns the exit code. Shell builtins and functions are not
	// commands: as with xargs, they do not run this way.
	Exec func(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int
}

// Path resolves p against the working directory.
func (c *Call) Path(p string) string {
	if path.IsAbs(p) {
		return vfs.Clean(p)
	}
	return vfs.Clean(path.Join(c.Dir, p))
}

// Errorf writes a "name: message" line to stderr.
func (c *Call) Errorf(format string, args ...any) {
	fmt.Fprintf(c.Stderr, "%s: %s\n", c.Args[0], fmt.Sprintf(format, args...))
}

// Options configures a shell.
type Options struct {
	// FS is the filesystem to work on. Nil creates an empty in-memory one.
	FS vfs.FileSystem
	// Home is the initial working directory and $HOME.
	Home string
	// Env lists extra NAME=value variables.
	Env []string
	// Timeout bounds one Run call.
	Timeout time.Duration
	// MaxOutput bounds the bytes kept for each of stdout and stderr.
	MaxOutput int
	// MaxValueBytes bounds the size of one variable and the output of one
	// command substitution. MaxWords bounds the words of one brace expansion
	// and the length of one array. MaxDepth bounds how deep calls of
	// functions, eval, source and scripts nest. A script that goes over one of them stops with an error.
	MaxValueBytes int
	MaxWords      int
	MaxDepth      int
	// Allow decides whether a registered command may run. Nil allows all.
	Allow func(name string) bool
	// MaxScriptBytes bounds the size of a script given to Run. Zero means
	// no limit.
	MaxScriptBytes int
	// MaxCommands bounds the commands one Run call may start, the scripts
	// it runs with sh included. The builtins of the interpreter, such as
	// echo and test, are not counted: the timeout bounds them. Zero means
	// no limit.
	MaxCommands int
	// RunWasm runs a WebAssembly module whose content is code, as the
	// command c, when a script runs an executable file that holds one. Nil
	// refuses such files. Running one is running the command "wasm", as far
	// as Allow goes.
	RunWasm func(ctx context.Context, c *Call, code []byte) int
	// Blocked lists texts a script must not contain. It is a filter on the
	// text, before parsing: quoting or building a name from pieces gets
	// around it, so use Allow to forbid a command. It and MaxScriptBytes
	// apply to the scripts given to Run and to those run with sh, not to
	// what eval and source read.
	Blocked []string
}

// CommandRecord describes one command the shell was asked to run.
type CommandRecord struct {
	Args     []string `json:"args"`
	ExitCode int      `json:"exit_code"`
	// Blocked is true when the command was unknown or refused by the policy.
	Blocked bool `json:"blocked"`
	// DurationMs is how long the command ran, in milliseconds. The commands
	// of a pipeline run at the same time, so their durations overlap.
	DurationMs int64 `json:"duration_ms"`
}

// Result is the outcome of one Run call.
type Result struct {
	Stdout    string          `json:"stdout"`
	Stderr    string          `json:"stderr"`
	ExitCode  int             `json:"exit_code"`
	TimedOut  bool            `json:"timed_out"`
	Truncated bool            `json:"truncated"`
	Dir       string          `json:"cwd"`
	Commands  []CommandRecord `json:"commands"`
	// DurationMs is how long the shell spent on the script, in milliseconds:
	// a caller that waited much longer lost the time outside the shell.
	DurationMs int64 `json:"duration_ms"`
}

// Shell is a persistent shell session: the working directory, variables and
// functions survive from one Run call to the next.
type Shell struct {
	fs       vfs.FileSystem
	opts     Options
	commands map[string]Command
	// descriptions holds the help line of the commands that have one.
	descriptions map[string]string
	runner       *interp.Runner

	mu      sync.Mutex // guards records and writeErr: pipeline stages run concurrently
	records []CommandRecord
	// writeErr is the first failed write to a redirection target. Shell
	// builtins such as echo ignore write errors, so Run reports it itself.
	writeErr error
	// scriptTimedOut tells that a script run with sh hit the deadline.
	scriptTimedOut bool
	// started counts the commands of the current Run call.
	started int
	// began is when the current Run call started.
	began time.Time
}

// errTooManyCommands ends a script that went over Options.MaxCommands.
var errTooManyCommands = errors.New("too many commands")

// New creates a shell. Its home directory is created if missing.
func New(opts Options) (*Shell, error) {
	if opts.FS == nil {
		opts.FS = vfs.NewMemory(vfs.MemoryOptions{})
	}
	if opts.Home == "" {
		opts.Home = DefaultHome
	}
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultTimeout
	}
	if opts.MaxOutput <= 0 {
		opts.MaxOutput = DefaultMaxOutput
	}
	if opts.MaxValueBytes <= 0 {
		opts.MaxValueBytes = DefaultMaxValueBytes
	}
	if opts.MaxWords <= 0 {
		opts.MaxWords = DefaultMaxWords
	}
	if opts.MaxDepth <= 0 {
		opts.MaxDepth = DefaultMaxDepth
	}
	opts.Home = vfs.Clean(opts.Home)
	if err := vfs.MkdirAll(opts.FS, opts.Home, 0o755); err != nil {
		return nil, err
	}
	if err := vfs.MkdirAll(opts.FS, "/tmp", 0o777); err != nil {
		return nil, err
	}
	s := &Shell{fs: opts.FS, opts: opts, commands: map[string]Command{}, descriptions: map[string]string{}}
	// Scripts run in this same interpreter, whatever shell they ask for.
	s.commands["sh"] = s.sh
	s.commands["bash"] = s.sh

	env := append([]string{
		"HOME=" + opts.Home,
		"PWD=" + opts.Home,
		"PATH=/bin",
		"TMPDIR=/tmp",
		"USER=user",
	}, opts.Env...)
	runner, err := interp.New(
		interp.Env(expand.ListEnviron(env...)),
		interp.Dir(opts.Home),
		interp.ExecHandlers(s.execMiddleware),
		interp.OpenHandler(s.open),
		interp.ReadDirHandler2(s.readDir),
		interp.StatHandler(s.stat),
		interp.LookupHandler(s.lookup),
		interp.Limits(opts.MaxValueBytes, opts.MaxWords, opts.MaxDepth),
	)
	if err != nil {
		return nil, err
	}
	s.runner = runner
	return s, nil
}

// FS returns the filesystem the shell works on.
func (s *Shell) FS() vfs.FileSystem { return s.fs }

// Home returns the home directory of the shell.
func (s *Shell) Home() string { return s.opts.Home }

// Dir returns the current working directory.
func (s *Shell) Dir() string { return s.runner.Dir }

// Chdir changes the working directory, as the cd builtin does.
func (s *Shell) Chdir(ctx context.Context, dir string) error {
	quoted, err := syntax.Quote(dir, syntax.LangBash)
	if err != nil {
		return err
	}
	if res := s.Run(ctx, "cd "+quoted); res.ExitCode != 0 {
		return fmt.Errorf("chdir %s: %s", dir, strings.TrimSpace(res.Stderr))
	}
	return nil
}

// Register adds or replaces a command. A command named like a builtin of the
// interpreter never runs: check with IsBuiltin first.
func (s *Shell) Register(name string, cmd Command) {
	s.commands[name] = cmd
	delete(s.descriptions, name)
}

// SetPolicy replaces Options.Allow and Options.Blocked, for the scripts run
// from then on. Call it between two runs: the commands of a pipeline read the
// policy while they start, without a lock.
func (s *Shell) SetPolicy(allow func(name string) bool, blocked []string) {
	s.opts.Allow = allow
	s.opts.Blocked = append([]string(nil), blocked...)
}

// Allowed reports whether the policy lets scripts run the command name.
func (s *Shell) Allowed(name string) bool {
	return s.opts.Allow == nil || s.opts.Allow(name)
}

// Describe attaches a one-line description to a registered command, for help.
func (s *Shell) Describe(name, description string) {
	if _, ok := s.commands[name]; ok && description != "" {
		s.descriptions[name] = description
	}
}

// Description returns the description of a command, or "" when it has none.
func (s *Shell) Description(name string) string {
	return s.descriptions[name]
}

// Has tells whether a command is registered under that name.
func (s *Shell) Has(name string) bool {
	_, ok := s.commands[name]
	return ok
}

// Commands returns the sorted names of the registered commands.
func (s *Shell) Commands() []string {
	names := make([]string, 0, len(s.commands))
	for name := range s.commands {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// RunOptions are the options of one RunWith call.
type RunOptions struct {
	// Output, when set, receives what the script writes to its standard
	// output, stream 1, and to its standard error, stream 2, as it writes
	// it: the same bytes the Result holds, within MaxOutput. It is called on
	// the goroutine that writes, one call at a time, never with an empty p,
	// and must not keep p.
	Output func(stream int, p []byte)
}

// Run executes a script and returns what it printed and how it ended.
// Errors of the script itself are reported in the Result, never as a Go error.
func (s *Shell) Run(ctx context.Context, script string) Result {
	return s.RunWith(ctx, script, RunOptions{})
}

// RunWith is Run with options.
func (s *Shell) RunWith(ctx context.Context, script string, opts RunOptions) Result {
	// One lock for both streams keeps the order in which the script wrote.
	var outMu sync.Mutex
	stdout := &capWriter{max: s.opts.MaxOutput, stream: 1, out: opts.Output, outMu: &outMu}
	stderr := &capWriter{max: s.opts.MaxOutput, stream: 2, out: opts.Output, outMu: &outMu}
	s.records, s.writeErr, s.scriptTimedOut, s.started, s.began = nil, nil, false, 0, time.Now()
	res := Result{}

	if reason := s.refused(script); reason != "" {
		fmt.Fprintf(stderr, "hardness: %s\n", reason)
		return s.finish(res, stdout, stderr, 126)
	}

	file, err := syntax.NewParser().Parse(strings.NewReader(script), "")
	if err != nil {
		fmt.Fprintf(stderr, "syntax error: %v\n", err)
		return s.finish(res, stdout, stderr, 2)
	}
	if reason := unsupported(file); reason != "" {
		fmt.Fprintf(stderr, "hardness: %s\n", reason)
		return s.finish(res, stdout, stderr, 2)
	}

	// The option only fails on invalid streams, and these are always valid.
	_ = interp.StdIO(nil, stdout, stderr)(s.runner)

	ctx = deadlineCtx{Context: ctx, deadline: time.Now().Add(s.opts.Timeout)}
	code := 0
	if err := s.run(ctx, file); err != nil {
		var status interp.ExitStatus
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			res.TimedOut = true
		case errors.As(err, &status):
			code = int(status)
		case errors.Is(err, errTooManyCommands):
			// Reported below, as when a script run with sh went over.
		default:
			code = 1
			fmt.Fprintf(stderr, "hardness: %v\n", err)
		}
	}
	s.mu.Lock()
	writeErr, scriptTimedOut := s.writeErr, s.scriptTimedOut
	tooMany := s.opts.MaxCommands > 0 && s.started > s.opts.MaxCommands
	s.mu.Unlock()
	if tooMany {
		code = 126
		fmt.Fprintf(stderr, "hardness: blocked by policy: the script started more than %d commands\n", s.opts.MaxCommands)
	}
	// The interpreter only reports the deadline when it notices it itself.
	// A command that stopped early because of it, or a script run with sh,
	// ends with a plain exit code, and what it printed so far is not the
	// output of a script that ran to its end.
	if scriptTimedOut || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		res.TimedOut = true
	}
	if res.TimedOut {
		code = 124
		fmt.Fprintf(stderr, "hardness: timed out after %s\n", s.opts.Timeout)
	}
	if writeErr != nil {
		fmt.Fprintf(stderr, "hardness: write error: %v\n", writeErr)
		if code == 0 {
			code = 1
		}
	}
	return s.finish(res, stdout, stderr, code)
}

// refused tells why the policy turns the text of a script away, or returns
// "". It applies to the scripts given to Run and to those run with sh; what
// eval and source read is not checked.
func (s *Shell) refused(script string) string {
	if s.opts.MaxScriptBytes > 0 && len(script) > s.opts.MaxScriptBytes {
		return fmt.Sprintf("the script is longer than %d bytes", s.opts.MaxScriptBytes)
	}
	for _, text := range s.opts.Blocked {
		if text != "" && strings.Contains(script, text) {
			return fmt.Sprintf("blocked by policy: the script contains %q", text)
		}
	}
	return ""
}

// run runs a parsed script. A panic of the interpreter or of a command ends
// the script with an error instead of the program: neither is supposed to
// panic, but a script must not be able to take its host down by finding where
// one does.
func (s *Shell) run(ctx context.Context, file *syntax.File) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = interp.PanicError{Value: p}
		}
		// The traps and the options a script sets are not for the next one.
		s.runner.EndScript()
	}()
	return s.runner.Run(ctx, file)
}

func (s *Shell) finish(res Result, stdout, stderr *capWriter, code int) Result {
	res.Stdout = stdout.String()
	res.Stderr = stderr.String()
	res.Truncated = stdout.truncated || stderr.truncated
	res.ExitCode = code
	res.Dir = s.runner.Dir
	res.Commands = s.records
	res.DurationMs = time.Since(s.began).Milliseconds()
	if res.Commands == nil {
		res.Commands = []CommandRecord{}
	}
	return res
}

// unsupported names the first construct of a script that this shell cannot
// run, or returns "". Refusing before running beats failing halfway.
func unsupported(file *syntax.File) string {
	reason := ""
	syntax.Walk(file, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.Stmt:
			if n.Background || n.Coprocess {
				reason = "background jobs (&) are not supported"
			}
		case *syntax.ProcSubst:
			reason = "process substitution, <(...) and >(...), is not supported"
		}
		return reason == ""
	})
	return reason
}

// Lookup tells whether a script in dir can run name as a command, other
// than a builtin of the interpreter or a function, and how type and
// command -v show it: the name of a registered command, or the path of an
// executable file. What the policy refuses is not found.
func (s *Shell) Lookup(dir, name string) (string, bool) {
	if !strings.Contains(name, "/") {
		_, ok := s.commands[name]
		return name, ok && s.Allowed(name)
	}
	p := (&Call{Dir: dir}).Path(name)
	info, err := s.fs.Stat(p)
	if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
		return "", false
	}
	// What runFile and runWasmFile would refuse is not found either.
	if s.isWasmFile(p) {
		return name, s.opts.RunWasm != nil && s.Allowed("wasm")
	}
	data, err := vfs.ReadFile(s.fs, p)
	if err != nil {
		return "", false
	}
	if interpreter := shebang(data); interpreter != "" && !isShell(interpreter) {
		return "", false
	}
	return name, s.Allowed("sh") && s.refused(string(data)) == ""
}

func (s *Shell) lookup(ctx context.Context, dir, name string) (string, bool) {
	return s.Lookup(dir, name)
}

// IsBuiltin tells whether name is a builtin of the interpreter, such as echo
// or cd. A builtin runs before any registered command of the same name.
func IsBuiltin(name string) bool { return interp.IsBuiltin(name) }

// IsRunnableBuiltin tells whether name is a builtin the interpreter runs:
// IsBuiltin also counts kill, jobs and the others it does not implement.
func IsRunnableBuiltin(name string) bool { return interp.IsRunnableBuiltin(name) }

func (s *Shell) execMiddleware(next interp.ExecHandlerFunc) interp.ExecHandlerFunc {
	return func(ctx context.Context, args []string) error {
		hc := interp.HandlerCtx(ctx)
		record := CommandRecord{Args: append([]string(nil), args...)}

		s.mu.Lock()
		s.started++
		over := s.opts.MaxCommands > 0 && s.started > s.opts.MaxCommands
		s.mu.Unlock()
		if over {
			// Not an exit status: the interpreter stops the script.
			return errTooManyCommands
		}

		stdin := hc.Stdin
		if stdin == nil {
			stdin = strings.NewReader("")
		}
		env := callEnv{getenv: func(name string) string { return hc.Env.Get(name).String() }, environ: func() []string { return exported(hc.Env, hc.Dir) }}
		start := time.Now()
		record.ExitCode, record.Blocked = s.dispatch(ctx, args, stdin, hc.Stdout, hc.Stderr, hc.Dir, env)
		record.DurationMs = time.Since(start).Milliseconds()
		s.mu.Lock()
		s.records = append(s.records, record)
		// A script run with sh that went over the limit ends this one too.
		over = s.opts.MaxCommands > 0 && s.started > s.opts.MaxCommands
		s.mu.Unlock()
		if over {
			return errTooManyCommands
		}
		if record.ExitCode != 0 {
			return interp.ExitStatus(record.ExitCode)
		}
		return nil
	}
}

// dispatch runs the command args names with the given streams, and tells
// whether it was unknown or refused.
func (s *Shell) dispatch(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, dir string, env callEnv) (code int, blocked bool) {
	name := args[0]
	cmd, ok := s.commands[name]
	// A name with a slash is the path of a script, as in ./build.sh.
	// Running one is running sh, as far as the policy goes.
	policyName := name
	if !ok && strings.Contains(name, "/") {
		cmd, ok, policyName = s.runFile, true, "sh"
		if s.isWasmFile((&Call{Dir: dir}).Path(name)) {
			cmd, policyName = s.runWasmFile, "wasm"
		}
	}
	if !ok && programBuiltins[name] {
		// Only Call.Exec gets here with a builtin: the interpreter runs its
		// builtins itself. These also exist as programs, which xargs runs;
		// a script may always run them, so the policy is not asked.
		return s.runScript(ctx, &Call{
			Args: args, Stdin: stdin, Stdout: stdout, Stderr: stderr, Dir: dir, FS: s.fs, Getenv: env.getenv, Environ: env.environ,
		}, name, strings.NewReader(`"$@"`), nil, args), false
	}
	switch {
	case !ok:
		fmt.Fprintf(stderr, "hardness: %s: command not found\n", name)
		return 127, true
	case s.opts.Allow != nil && !s.opts.Allow(policyName):
		fmt.Fprintf(stderr, "hardness: %s: blocked by policy\n", name)
		return 126, true
	}
	return cmd(ctx, &Call{
		Args:    args,
		Stdin:   ctxReader{ctx: ctx, r: stdin},
		Stdout:  ctxWriter{ctx: ctx, w: stdout},
		Stderr:  stderr,
		Dir:     dir,
		FS:      s.fs,
		Getenv:  env.getenv,
		Environ: env.environ,
		Exec: func(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
			return s.exec(ctx, args, stdin, stdout, stderr, dir, env)
		},
	}), false
}

// callEnv gives a command the variables of the script.
type callEnv struct {
	getenv  func(string) string
	environ func() []string
}

// exported returns the exported variables of env, as NAME=value, each once,
// and PWD, the directory dir. The environment of a subshell or a function
// gives its variables after those of its parent, which they hide or unset:
// the last of a name holds. The interpreter sets PWD unexported on a cd.
func exported(env expand.Environ, dir string) []string {
	var out []string
	at := map[string]int{}
	env.Each(func(name string, vr expand.Variable) bool {
		kv := ""
		if vr.Exported && vr.IsSet() && vr.Kind == expand.String {
			kv = name + "=" + vr.Str
		}
		if i, ok := at[name]; ok {
			out[i] = kv
		} else if kv != "" {
			at[name] = len(out)
			out = append(out, kv)
		}
		return true
	})
	kept := out[:0]
	for _, kv := range out {
		if kv != "" && !strings.HasPrefix(kv, "PWD=") {
			kept = append(kept, kv)
		}
	}
	return append(kept, "PWD="+dir)
}

// programBuiltins are the builtins of the interpreter that are also programs
// on a usual system, so that xargs echo runs echo.
var programBuiltins = map[string]bool{
	"echo": true, "printf": true, "true": true, "false": true,
	"test": true, "[": true, "pwd": true,
}

// exec runs a command for Call.Exec: counted and recorded as one of the
// script.
func (s *Shell) exec(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, dir string, env callEnv) int {
	if len(args) == 0 {
		return 0
	}
	if err := ctx.Err(); err != nil {
		return 1
	}
	s.mu.Lock()
	s.started++
	over := s.opts.MaxCommands > 0 && s.started > s.opts.MaxCommands
	s.mu.Unlock()
	if over {
		// The calling command ends the script when it returns: the
		// middleware sees the count over the limit.
		return 126
	}
	if stdin == nil {
		stdin = strings.NewReader("")
	}
	record := CommandRecord{Args: append([]string(nil), args...)}
	start := time.Now()
	record.ExitCode, record.Blocked = s.dispatch(ctx, args, stdin, stdout, stderr, dir, env)
	record.DurationMs = time.Since(start).Milliseconds()
	s.mu.Lock()
	s.records = append(s.records, record)
	s.mu.Unlock()
	return record.ExitCode
}

func (s *Shell) abs(ctx context.Context, p string) string {
	if path.IsAbs(p) {
		return vfs.Clean(p)
	}
	return vfs.Clean(path.Join(interp.HandlerCtx(ctx).Dir, p))
}

func (s *Shell) open(ctx context.Context, p string, flag int, perm os.FileMode) (io.ReadWriteCloser, error) {
	p = s.abs(ctx, p)
	if p == "/dev/null" {
		return devNull{}, nil
	}
	f, err := s.fs.OpenFile(p, flag, perm)
	if err != nil {
		return nil, err
	}
	return &trackedFile{File: f, shell: s}, nil
}

// trackedFile remembers the first write error of a redirection target.
type trackedFile struct {
	vfs.File
	shell *Shell
}

func (f *trackedFile) Write(p []byte) (int, error) {
	n, err := f.File.Write(p)
	if err != nil {
		f.shell.mu.Lock()
		if f.shell.writeErr == nil {
			f.shell.writeErr = err
		}
		f.shell.mu.Unlock()
	}
	return n, err
}

func (s *Shell) readDir(ctx context.Context, p string) ([]fs.DirEntry, error) {
	return s.fs.ReadDir(s.abs(ctx, p))
}

func (s *Shell) stat(ctx context.Context, p string, followSymlinks bool) (fs.FileInfo, error) {
	return s.fs.Stat(s.abs(ctx, p))
}

type devNull struct{}

func (devNull) Read([]byte) (int, error)    { return 0, io.EOF }
func (devNull) Write(p []byte) (int, error) { return len(p), nil }
func (devNull) Close() error                { return nil }

// capWriter keeps at most max bytes and remembers whether it dropped any.
type capWriter struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	max       int
	truncated bool
	// out, when set, receives what the buffer keeps, as stream, under outMu.
	out    func(stream int, p []byte)
	stream int
	outMu  *sync.Mutex
}

func (w *capWriter) Write(p []byte) (int, error) {
	if w.out != nil {
		w.outMu.Lock()
		defer w.outMu.Unlock()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	kept := p
	if room := w.max - w.buf.Len(); room < len(p) {
		w.truncated = true
		kept = p[:max(room, 0)]
	}
	w.buf.Write(kept)
	if w.out != nil && len(kept) > 0 {
		w.out(w.stream, kept)
	}
	return len(p), nil
}

func (w *capWriter) String() string { return w.buf.String() }

// ctxReader and ctxWriter fail once the context is done, so that a command
// in the middle of a long read or write ends with the script.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (r ctxReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

type ctxWriter struct {
	ctx context.Context
	w   io.Writer
}

func (w ctxWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.w.Write(p)
}

// deadlineCtx reports a deadline by comparing clocks on each Err call. A
// single-threaded WebAssembly guest cannot rely on a timer goroutine to fire
// while a script loops, so the interpreter polls instead.
type deadlineCtx struct {
	context.Context
	deadline time.Time
}

func (c deadlineCtx) Err() error {
	if time.Now().After(c.deadline) {
		return context.DeadlineExceeded
	}
	return c.Context.Err()
}

func (c deadlineCtx) Deadline() (time.Time, bool) { return c.deadline, true }
