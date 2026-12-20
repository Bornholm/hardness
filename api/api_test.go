package api_test

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/bornholm/hardness/api"
	"github.com/bornholm/hardness/hostcmd"
	"github.com/bornholm/hardness/shell"
	"github.com/bornholm/hardness/vfs"
)

func call(t *testing.T, s *api.Session, req api.Request) api.Response {
	t.Helper()
	res, err := roundTrip(s, req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// roundTrip sends a request through JSON, its payload beside, as a host of
// the WebAssembly module does.
func roundTrip(s *api.Session, req api.Request) (api.Response, error) {
	var res api.Response
	data, err := json.Marshal(req)
	if err != nil {
		return res, err
	}
	out, payload := s.HandleJSONWithPayload(data, req.Payload)
	if err := json.Unmarshal(out, &res); err != nil {
		return res, err
	}
	res.Payload = payload
	return res, nil
}

func caller(s *api.Session) api.Caller {
	return func(req api.Request) (api.Response, error) { return roundTrip(s, req) }
}

// snapshotOf reads the files of a session, content included.
func snapshotOf(t *testing.T, s *api.Session) (*api.Snapshot, api.Contents) {
	t.Helper()
	snapshot, contents, err := api.ReadSnapshot(caller(s))
	if err != nil {
		t.Fatal(err)
	}
	return snapshot, contents
}

// restore brings files back into a session. A failure comes back as a
// response with OK false.
func restore(s *api.Session, snapshot *api.Snapshot, contents api.Contents) api.Response {
	res, err := api.Restore(caller(s), snapshot, contents)
	if err != nil {
		return api.Response{Error: err.Error()}
	}
	return res
}

func newSession(t *testing.T) *api.Session {
	t.Helper()
	s, err := api.NewSession(api.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSnapshotAndRestore(t *testing.T) {
	first := newSession(t)
	call(t, first, api.Request{Op: "write_file", Path: "notes/a.txt", Content: "alpha\n"})
	call(t, first, api.Request{Op: "exec", Script: `mkdir -p work/empty && cd work && printf '\x00\xff' > bin`})

	snap, contents := snapshotOf(t, first)

	second := newSession(t)
	if res := restore(second, snap, contents); !res.OK {
		t.Fatalf("restore failed: %s", res.Error)
	}
	res := call(t, second, api.Request{Op: "exec", Script: `pwd; cat ../notes/a.txt; wc -c < bin; ls -a ..`})
	if want := "/home/user/work\nalpha\n2\nnotes/\nwork/\n"; res.Result.Stdout != want {
		t.Fatalf("stdout=%q stderr=%q, want %q", res.Result.Stdout, res.Result.Stderr, want)
	}
	if res := call(t, second, api.Request{Op: "stat", Path: "/home/user/work/empty"}); !res.OK || !res.Entry.IsDir {
		t.Fatalf("empty directory not restored: %+v", res)
	}
}

func TestGenerationTracksChanges(t *testing.T) {
	s := newSession(t)
	start := call(t, s, api.Request{Op: "exec", Script: `echo hello; ls; pwd`}).Generation
	if again := call(t, s, api.Request{Op: "read_file", Path: "/nope"}).Generation; again != start {
		t.Fatalf("a failed read changed the generation: %d -> %d", start, again)
	}
	if again := call(t, s, api.Request{Op: "exec", Script: `cd /tmp; X=1; echo $X`}).Generation; again != start {
		t.Fatalf("a script without writes changed the generation: %d -> %d", start, again)
	}
	steps := []api.Request{
		{Op: "exec", Script: `echo x > f`},
		{Op: "exec", Script: `echo y >> f`},
		{Op: "exec", Script: `mv f g`},
		{Op: "mkdir", Path: "d"},
		{Op: "remove", Path: "d"},
		{Op: "write_file", Path: "g", Content: "z"},
	}
	last := start
	for _, req := range steps {
		got := call(t, s, req).Generation
		if got <= last {
			t.Fatalf("%+v did not advance the generation (%d -> %d)", req, last, got)
		}
		last = got
	}
}

func TestReadBytes(t *testing.T) {
	s := newSession(t)
	call(t, s, api.Request{Op: "exec", Script: `printf '\x00\xffab' > bin; touch empty`})
	if res := call(t, s, api.Request{Op: "read_file", Path: "bin"}); res.OK {
		t.Fatalf("read_file accepted a binary file")
	}
	res := call(t, s, api.Request{Op: "read_bytes", Path: "bin"})
	if !res.OK || res.Data == nil || string(*res.Data) != "\x00\xffab" {
		t.Fatalf("read_bytes: %+v", res)
	}
	if res := call(t, s, api.Request{Op: "read_bytes", Path: "empty"}); !res.OK || res.Data == nil || len(*res.Data) != 0 {
		t.Fatalf("read_bytes of an empty file: %+v", res)
	}
}

// applyChanges replays a change set on a copy of the files, the way a store does.
func applyChanges(files map[string]string, set *api.ChangeSet, contents api.Contents) {
	for _, removed := range set.Removed {
		for p := range files {
			if p == removed || strings.HasPrefix(p, removed+"/") {
				delete(files, p)
			}
		}
	}
	for _, entry := range set.Upserts {
		if entry.IsDir {
			files[entry.Path] = "<dir>"
		} else {
			files[entry.Path] = string(contents[entry.Path])
		}
	}
}

func TestChangesKeepACopyInSync(t *testing.T) {
	s := newSession(t)
	mirror := map[string]string{}
	var since uint64
	sync := func() *api.ChangeSet {
		t.Helper()
		set, contents, err := api.ReadChanges(caller(s), since)
		if err != nil {
			t.Fatalf("changes failed: %v", err)
		}
		applyChanges(mirror, set, contents)
		since = set.Generation
		return set
	}
	// expect compares the mirror with a full snapshot of the session.
	expect := func(step string) {
		t.Helper()
		want := map[string]string{}
		snapshot, contents := snapshotOf(t, s)
		for _, entry := range snapshot.Entries {
			if entry.IsDir {
				want[entry.Path] = "<dir>"
			} else {
				want[entry.Path] = string(contents[entry.Path])
			}
		}
		if !reflect.DeepEqual(mirror, want) {
			t.Fatalf("%s: mirror=%v\nwant %v", step, mirror, want)
		}
	}

	sync()
	expect("initial")

	steps := []string{
		`mkdir -p a/b && echo one > a/b/f.txt && echo two > a/g.txt`,
		`echo more >> a/g.txt`,
		`mv a/b a/c`,
		`mv a z`,
		`rm z/g.txt && touch z/empty`,
		`cp -r z y && rm -r z`,
		`mkdir -p deep/1/2/3 && rm -r deep`,
		`echo x > y/c/f.txt; sed -i 's/x/replaced/' y/c/f.txt`,
		`echo file > swap; rm swap; mkdir swap; echo in > swap/f`,
		`rm -r swap; echo now-a-file > swap`,
	}
	for _, script := range steps {
		if res := call(t, s, api.Request{Op: "exec", Script: script}); res.Result.ExitCode != 0 {
			t.Fatalf("%s: %s", script, res.Result.Stderr)
		}
		sync()
		expect(script)
	}

	if set := sync(); len(set.Upserts) != 0 || len(set.Removed) != 0 {
		t.Fatalf("a second sync without changes is not empty: %+v", set)
	}
	call(t, s, api.Request{Op: "exec", Script: `echo small > y/new.txt`})
	set := sync()
	// The directory comes too: creating a file in it changed its date.
	var paths []string
	for _, entry := range set.Upserts {
		paths = append(paths, entry.Path)
	}
	if want := []string{"/home/user/y", "/home/user/y/new.txt"}; !reflect.DeepEqual(paths, want) || len(set.Removed) != 0 {
		t.Fatalf("one new file yielded %v, removed %v, want %v", paths, set.Removed, want)
	}
}

func TestRestoreWithoutItsWorkingDirectory(t *testing.T) {
	first := newSession(t)
	call(t, first, api.Request{Op: "exec", Script: `echo kept > f; mkdir gone && cd gone && rm -r ../gone`})
	snap, contents := snapshotOf(t, first)
	if snap.Dir != "/home/user/gone" {
		t.Fatalf("cwd=%q, the test needs a snapshot of a removed directory", snap.Dir)
	}

	second := newSession(t)
	if res := restore(second, snap, contents); !res.OK {
		t.Fatalf("restore failed: %s", res.Error)
	}
	res := call(t, second, api.Request{Op: "exec", Script: `pwd; cat f`})
	if want := "/home/user\nkept\n"; res.Result.Stdout != want {
		t.Fatalf("stdout=%q stderr=%q, want %q", res.Result.Stdout, res.Result.Stderr, want)
	}
}

func TestRestoreReplacesTheFiles(t *testing.T) {
	s := newSession(t)
	call(t, s, api.Request{Op: "exec", Script: `mkdir d && echo old > d/f && echo kept > kept`})
	snap, contents := snapshotOf(t, s)
	synced := snap.Generation

	call(t, s, api.Request{Op: "exec", Script: `echo new > d/f; echo late > late; rm kept; mkdir -p x/y; cd x/y`})
	if res := restore(s, snap, contents); !res.OK {
		t.Fatalf("restore failed: %s", res.Error)
	}
	res := call(t, s, api.Request{Op: "exec", Script: `pwd; cat d/f kept; ls; [ -d /tmp ] && echo tmp`})
	if want := "/home/user\nold\nkept\nd/\nkept\ntmp\n"; res.Result.Stdout != want {
		t.Fatalf("stdout=%q stderr=%q, want %q", res.Result.Stdout, res.Result.Stderr, want)
	}
	// A copy kept in sync through changes sees the removals too.
	changes := call(t, s, api.Request{Op: "changes", Since: synced}).Changes
	removed := strings.Join(changes.Removed, " ")
	for _, p := range []string{"/home/user/late", "/home/user/x"} {
		if !strings.Contains(removed, p) {
			t.Errorf("%s is not among the removed paths: %v", p, changes.Removed)
		}
	}
}

// A snapshot taken from a session comes back whatever the session did to its
// own base directories and modes.
func TestRestoreTakesWhatSnapshotGives(t *testing.T) {
	// A script cannot put a file at the root: a snapshot taken before it
	// could, which these restore first. Each holds a directory or a file.
	type file struct {
		path, content string
		dir           bool
	}
	for name, setup := range map[string]struct {
		files  []file
		script string
	}{
		"/tmp is a file":      {files: []file{{path: "/home", dir: true}, {path: "/home/user", dir: true}, {path: "/home/user/f", content: "f\n"}, {path: "/tmp", content: "x\n"}}},
		"the home is a file":  {files: []file{{path: "/f", content: "f\n"}, {path: "/home", dir: true}, {path: "/home/user", content: "x\n"}, {path: "/tmp", dir: true}}},
		"/home is a file":     {files: []file{{path: "/f", content: "f\n"}, {path: "/home", content: "x\n"}, {path: "/tmp", dir: true}}},
		"a mode of zero":      {script: `echo f > f && mkdir d && chmod 000 f d`},
		"/tmp was removed":    {script: `rm -r /tmp && echo f > f`},
		"nothing was changed": {script: `echo f > f`},
	} {
		s := newSession(t)
		if setup.files != nil {
			snap, contents := &api.Snapshot{}, api.Contents{}
			for _, f := range setup.files {
				snap.Entries = append(snap.Entries, api.SnapshotEntry{Path: f.path, IsDir: f.dir, Size: int64(len(f.content))})
				if !f.dir {
					contents[f.path] = []byte(f.content)
				}
			}
			if res := restore(s, snap, contents); !res.OK {
				t.Fatalf("%s: setup failed: %s", name, res.Error)
			}
		} else if res := call(t, s, api.Request{Op: "exec", Script: setup.script}); res.Result.ExitCode != 0 {
			t.Fatalf("%s: setup failed: %s", name, res.Result.Stderr)
		}
		const look = `cd /; ls -l / /home /home/user 2>&1 | cut -d' ' -f1,5-`
		before := call(t, s, api.Request{Op: "exec", Script: look}).Result.Stdout
		snap, contents := snapshotOf(t, s)

		// Applied to a new session, then to itself after a failed restore.
		fresh := newSession(t)
		if res := restore(fresh, snap, contents); !res.OK {
			t.Fatalf("%s: restore failed: %s", name, res.Error)
		}
		after := call(t, fresh, api.Request{Op: "exec", Script: look}).Result.Stdout
		if name == "/tmp was removed" {
			// A restore gives a session its /tmp back.
			if !strings.Contains(after, "drwxrwxrwx") {
				t.Errorf("%s: no /tmp after the restore:\n%s", name, after)
			}
		} else if after != before {
			t.Errorf("%s: after the restore:\n%s\nwant:\n%s", name, after, before)
		}

		bad := &api.Snapshot{Entries: []api.SnapshotEntry{{Path: "/a"}, {Path: "/a/b"}}}
		badContents := api.Contents{"/a": []byte("file"), "/a/b": []byte("below a file")}
		if res := restore(s, bad, badContents); res.OK {
			t.Fatalf("%s: the bad restore succeeded", name)
		} else if strings.Contains(res.Error, "bringing the files back") {
			t.Fatalf("%s: %s", name, res.Error)
		}
		if got := call(t, s, api.Request{Op: "exec", Script: look}).Result.Stdout; got != before {
			t.Errorf("%s: after the failed restore:\n%s\nwant:\n%s", name, got, before)
		}
	}
}

func TestFailedRestoreBringsTheFilesBack(t *testing.T) {
	s, err := api.NewSession(api.Options{MaxBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	call(t, s, api.Request{Op: "exec", Script: `mkdir work && cd work && echo precious > f && chmod 600 f`})
	bad := map[string]api.Contents{
		"over the quota":             {"/home/user/big": bytes.Repeat([]byte("x"), 4096)},
		"a file used as a directory": {"/home/user/a": []byte("file"), "/home/user/a/b": []byte("below a file")},
	}
	for name, contents := range bad {
		snapshot := &api.Snapshot{}
		for _, p := range []string{"/home/user/a", "/home/user/a/b", "/home/user/big"} {
			if _, ok := contents[p]; ok {
				snapshot.Entries = append(snapshot.Entries, api.SnapshotEntry{Path: p})
			}
		}
		if res := restore(s, snapshot, contents); res.OK {
			t.Fatalf("%s: the restore succeeded", name)
		}
		res := call(t, s, api.Request{Op: "exec", Script: `pwd; cat f; ls -l f | cut -d' ' -f1; ls ..`})
		if want := "/home/user/work\nprecious\n-rw-------\nwork/\n"; res.Result.Stdout != want {
			t.Fatalf("%s: stdout=%q stderr=%q, want %q", name, res.Result.Stdout, res.Result.Stderr, want)
		}
	}
}

func TestHostCommandNames(t *testing.T) {
	s, err := api.NewSession(api.Options{Host: func(context.Context, hostcmd.Call) hostcmd.Result {
		return hostcmd.Result{Stdout: []byte("from the host\n")}
	}})
	if err != nil {
		t.Fatal(err)
	}
	refused := map[string][]hostcmd.Info{
		"a builtin of the interpreter": {{Name: "echo"}},
		"a command of the shell":       {{Name: "cat"}},
		"the same name twice":          {{Name: "one"}, {Name: "one"}},
	}
	for name, infos := range refused {
		if res := call(t, s, api.Request{Op: "register_commands", Commands: infos}); res.OK {
			t.Errorf("%s was accepted", name)
		}
	}
	if res := call(t, s, api.Request{Op: "exec", Script: `echo hi; one`}); res.Result.Stdout != "hi\n" || res.Result.ExitCode != 127 {
		t.Fatalf("a refused request left something behind: %+v", res.Result)
	}
}

func TestRestoreKeepsModificationTimes(t *testing.T) {
	first := newSession(t)
	call(t, first, api.Request{Op: "exec", Script: `mkdir d && echo a > d/f`})
	snap, contents := snapshotOf(t, first)
	second := newSession(t)
	if res := restore(second, snap, contents); !res.OK {
		t.Fatal(res.Error)
	}
	for _, p := range []string{"/home/user/d", "/home/user/d/f"} {
		before := call(t, first, api.Request{Op: "stat", Path: p}).Entry.ModTime
		after := call(t, second, api.Request{Op: "stat", Path: p}).Entry.ModTime
		if before != after {
			t.Errorf("%s: mod time %s became %s", p, before, after)
		}
	}
}

func TestHostCommands(t *testing.T) {
	var calls []hostcmd.Call
	host := func(ctx context.Context, call hostcmd.Call) hostcmd.Result {
		calls = append(calls, call)
		switch call.Name {
		case "upper":
			return hostcmd.Result{Stdout: bytes.ToUpper(call.Stdin)}
		case "greet":
			return hostcmd.Result{Stdout: []byte("hello " + strings.Join(call.Args, "+") + "\n")}
		case "fail":
			return hostcmd.Result{Stderr: []byte("no\n"), ExitCode: 3}
		}
		return hostcmd.Result{Error: "the server is away"}
	}
	s, err := api.NewSession(api.Options{Host: host})
	if err != nil {
		t.Fatal(err)
	}
	res := call(t, s, api.Request{Op: "register_commands", Commands: []hostcmd.Info{
		{Name: "upper", Description: "Upper-case the input", Stdin: true},
		{Name: "greet"},
		{Name: "fail"},
		{Name: "away"},
	}})
	if !res.OK {
		t.Fatal(res.Error)
	}

	cases := []struct {
		script, stdout, stderr string
		code                   int
	}{
		{`echo abc | upper | tr B x`, "AxC\n", "", 0},
		{`greet a "b c"`, "hello a+b c\n", "", 0},
		{`fail; echo "code=$?"`, "code=3\n", "no\n", 0},
		{`away || echo recovered`, "recovered\n", "away: the server is away\n", 0},
		// A command that does not read its input leaves it to the loop.
		{`printf 'a\nb\n' | while read name; do greet "$name"; done`, "hello a\nhello b\n", "", 0},
		{`mkdir -p d && cd d && greet here > out.txt && cat out.txt`, "hello here\n", "", 0},
		{`help | grep upper`, "  upper: Upper-case the input\n", "", 0},
	}
	for _, c := range cases {
		result := call(t, s, api.Request{Op: "exec", Script: c.script}).Result
		if result.Stdout != c.stdout || result.Stderr != c.stderr || result.ExitCode != c.code {
			t.Errorf("%s: stdout=%q stderr=%q code=%d", c.script, result.Stdout, result.Stderr, result.ExitCode)
		}
	}
	if last := calls[len(calls)-1]; last.Dir != "/home/user/d" {
		t.Errorf("the call does not carry the working directory: %+v", last)
	}

	for _, name := range []string{"cat", "help", "", "a/b", "two words"} {
		res := call(t, s, api.Request{Op: "register_commands", Commands: []hostcmd.Info{{Name: name}}})
		if res.OK {
			t.Errorf("registering %q should fail", name)
		}
	}
	if out := call(t, s, api.Request{Op: "exec", Script: `echo ok | cat`}).Result.Stdout; out != "ok\n" {
		t.Errorf("cat was replaced: %q", out)
	}
	if res := call(t, newSession(t), api.Request{Op: "register_commands", Commands: []hostcmd.Info{{Name: "x"}}}); res.OK {
		t.Error("registering without a host should fail")
	}
}

func TestExecutableBitSurvivesSnapshotsAndChanges(t *testing.T) {
	first := newSession(t)
	call(t, first, api.Request{Op: "changes"})
	since := call(t, first, api.Request{Op: "exec", Script: `echo 'echo ran' > run.sh`}).Generation
	call(t, first, api.Request{Op: "changes", Since: since})
	call(t, first, api.Request{Op: "exec", Script: `chmod +x run.sh`})

	// chmod alone is a change a store must hear about.
	set := call(t, first, api.Request{Op: "changes", Since: since}).Changes
	if len(set.Upserts) != 1 || set.Upserts[0].Path != "/home/user/run.sh" || set.Upserts[0].Mode == nil || *set.Upserts[0].Mode != 0o755 {
		t.Fatalf("chmod is not reported: %+v", set.Upserts)
	}

	second := newSession(t)
	snap, contents := snapshotOf(t, first)
	if res := restore(second, snap, contents); !res.OK {
		t.Fatal(res.Error)
	}
	if out := call(t, second, api.Request{Op: "exec", Script: `./run.sh`}).Result; out.Stdout != "ran\n" {
		t.Fatalf("the restored script does not run: %+v", out)
	}
}

func TestRequestsOfAnotherProtocolVersionAreRefused(t *testing.T) {
	s := newSession(t)
	for _, version := range []int{0, api.ProtocolVersion} {
		res := s.Handle(context.Background(), api.Request{Version: version, Op: "exec", Script: "echo ok"})
		if !res.OK || res.Version != api.ProtocolVersion {
			t.Fatalf("version %d: %+v", version, res)
		}
	}
	res := s.Handle(context.Background(), api.Request{Version: api.ProtocolVersion + 1, Op: "exec", Script: "echo late > f"})
	if res.OK || !strings.Contains(res.Error, "protocol version") || res.Version != api.ProtocolVersion {
		t.Fatalf("a later version was accepted: %+v", res)
	}
	if res := call(t, s, api.Request{Op: "exec", Script: "ls"}); res.Result.Stdout != "" {
		t.Fatalf("the refused request ran: %q", res.Result.Stdout)
	}
	var decoded api.Response
	if err := json.Unmarshal(s.HandleJSON([]byte(`not json`)), &decoded); err != nil || decoded.Version != api.ProtocolVersion {
		t.Fatalf("a request that is not JSON: %+v, %v", decoded, err)
	}
}

// Run with -race: requests sent from several goroutines are handled one after
// the other.
func TestSessionHandlesConcurrentRequests(t *testing.T) {
	s := newSession(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				name := fmt.Sprintf("f%d", i)
				res := s.Handle(context.Background(), api.Request{Op: "exec", Script: fmt.Sprintf("echo %d >> %s; cd /tmp; cd", j, name)})
				if !res.OK || res.Result.ExitCode != 0 {
					t.Errorf("exec: %+v", res)
					return
				}
				s.Handle(context.Background(), api.Request{Op: "snapshot"})
				s.Handle(context.Background(), api.Request{Op: "read_file", Path: name})
			}
		}(i)
	}
	wg.Wait()
	res := call(t, s, api.Request{Op: "exec", Script: "cat f* | wc -l"})
	if strings.TrimSpace(res.Result.Stdout) != "160" {
		t.Fatalf("lines written: %q", res.Result.Stdout)
	}
}

func TestConfigSetsThePolicyAndTheLimits(t *testing.T) {
	config := api.Config{
		TimeoutMs: 200, MaxFileBytes: 100, MaxFiles: 4, MaxCommands: 3,
		Allow: []string{"cat", "seq", "sh"}, Deny: []string{"cat"}, Blocked: []string{"secret"},
	}
	for name, c := range map[string]struct {
		script string
		code   int
		stderr string
	}{
		"a command not allowed":      {"ls", 126, "ls: blocked by policy"},
		"a denied command":           {"cat f", 126, "cat: blocked by policy"},
		"a blocked text":             {"echo secret", 126, `contains "secret"`},
		"too many commands":          {"seq 1; seq 1; seq 1; seq 1", 126, "more than 3 commands"},
		"a file over the byte quota": {"seq 1 100 > f", 1, "quota"},
		"too many files":             {": > a; : > b; : > c; : > d", 1, "too many files"},
		"an endless loop":            {"while :; do :; done", 124, "timed out"},
	} {
		// A session each: the cases use up files and commands, and a map
		// gives them in any order.
		s, err := api.NewSession(config.Options())
		if err != nil {
			t.Fatal(err)
		}
		res := s.Handle(context.Background(), api.Request{Op: "exec", Script: c.script})
		if !res.OK || res.Result.ExitCode != c.code || !strings.Contains(res.Result.Stderr, c.stderr) {
			t.Errorf("%s: %+v", name, res.Result)
		}
	}
	s, err := api.NewSession(config.Options())
	if err != nil {
		t.Fatal(err)
	}
	short, err := api.NewSession(api.Config{MaxOutputBytes: 10}.Options())
	if err != nil {
		t.Fatal(err)
	}
	res := short.Handle(context.Background(), api.Request{Op: "exec", Script: "seq 1 20"})
	if !res.Result.Truncated || len(res.Result.Stdout) != 10 {
		t.Errorf("output over the limit: %+v", res.Result)
	}
	if res := s.Handle(context.Background(), api.Request{Op: "configure", Config: &config}); res.OK {
		t.Errorf("a session was configured after it was created")
	}
}

func TestSetPolicyChangesThePolicyOfASession(t *testing.T) {
	s, err := api.NewSession(api.Config{MaxCommands: 5, Deny: []string{"rm"}}.Options())
	if err != nil {
		t.Fatal(err)
	}
	exec := func(script string) *shell.Result {
		t.Helper()
		return call(t, s, api.Request{Op: "exec", Script: script}).Result
	}
	call(t, s, api.Request{Op: "exec", Script: "echo kept > f; X=still"})
	call(t, s, api.Request{Op: "set_policy", Config: &api.Config{Allow: []string{"cat", "echo", "rm"}, Deny: []string{"cat"}, Blocked: []string{"secret"}}})
	for script, want := range map[string]string{
		"rm f":        "",
		"cat f":       "cat: blocked by policy",
		"ls":          "ls: blocked by policy",
		"echo secret": `contains "secret"`,
		"help | wc":   "help: blocked by policy",
	} {
		res := exec(script)
		if want == "" && res.ExitCode != 0 || !strings.Contains(res.Stderr, want) {
			t.Errorf("%s: %+v", script, res)
		}
	}
	// The variables of the shell outlive the change, and an empty policy
	// allows everything again.
	call(t, s, api.Request{Op: "set_policy", Config: &api.Config{}})
	if res := exec(`echo "$X"; ls`); res.Stdout != "still\n" || res.ExitCode != 0 {
		t.Errorf("after the policy was emptied: %+v", res)
	}
	// The limits stay those of the session.
	if res := exec("seq 1; seq 1; seq 1; seq 1; seq 1; seq 1"); !strings.Contains(res.Stderr, "more than 5 commands") {
		t.Errorf("the limits changed with the policy: %+v", res)
	}
	for _, c := range []*api.Config{nil, {TimeoutMs: 1}, {MaxCommands: 100, Allow: []string{"ls"}}} {
		if res := s.Handle(context.Background(), api.Request{Op: "set_policy", Config: c}); res.OK {
			t.Errorf("set_policy took %+v", c)
		}
	}
}

func TestHelpLeavesOutWhatThePolicyRefuses(t *testing.T) {
	s, err := api.NewSession(api.Config{Deny: []string{"rm", "sed"}}.Options())
	if err != nil {
		t.Fatal(err)
	}
	out := s.Handle(context.Background(), api.Request{Op: "exec", Script: "help"}).Result.Stdout
	if strings.Contains(out, " rm ") || strings.Contains(out, " sed ") || !strings.Contains(out, " cat ") {
		t.Fatalf("help: %s", out)
	}
}

func TestChunkedRestoreChecksItsParts(t *testing.T) {
	s, err := api.NewSession(api.Options{MaxBytes: 1 << 10})
	if err != nil {
		t.Fatal(err)
	}
	call(t, s, api.Request{Op: "exec", Script: `echo precious > f`})
	five := &api.Snapshot{Dir: "/home/user", Entries: []api.SnapshotEntry{{Path: "/home/user/g", Size: 5}}}
	refused := func(step string, req api.Request, want string) {
		t.Helper()
		if res := call(t, s, req); res.OK || !strings.Contains(res.Error, want) {
			t.Fatalf("%s: %+v, want an error with %q", step, res, want)
		}
	}
	refused("a write before restore_begin", api.Request{Op: "restore_write", Path: "/home/user/g", Payload: []byte("x")}, "no restore under way")
	refused("a commit before restore_begin", api.Request{Op: "restore_commit"}, "no restore under way")
	refused("a snapshot over the quota", api.Request{Op: "restore_begin", Snapshot: &api.Snapshot{Entries: []api.SnapshotEntry{{Path: "/big", Size: 4 << 10}}}}, "quota")
	refused("a negative size", api.Request{Op: "restore_begin", Snapshot: &api.Snapshot{Entries: []api.SnapshotEntry{{Path: "/n", Size: -1}}}}, "invalid size")

	if res := call(t, s, api.Request{Op: "restore_begin", Snapshot: five}); !res.OK {
		t.Fatal(res.Error)
	}
	refused("a part out of order", api.Request{Op: "restore_write", Path: "/home/user/g", Offset: 2, Payload: []byte("abc")}, "starts at 0")
	refused("a part past the size", api.Request{Op: "restore_write", Path: "/home/user/g", Payload: []byte("abcdef")}, "5 bytes")
	refused("a file not in the snapshot", api.Request{Op: "restore_write", Path: "/home/user/h", Payload: []byte("a")}, "not a file of the snapshot")
	if res := call(t, s, api.Request{Op: "restore_write", Path: "/home/user/g", Payload: []byte("abc")}); !res.OK {
		t.Fatal(res.Error)
	}
	refused("a commit with missing bytes", api.Request{Op: "restore_commit"}, "3 of its 5 bytes")
	refused("a second commit", api.Request{Op: "restore_commit"}, "no restore under way")
	if out := call(t, s, api.Request{Op: "exec", Script: `cat f; ls`}).Result.Stdout; out != "precious\nf\n" {
		t.Fatalf("the failed restores changed the files: %q", out)
	}
}

func TestLargeFilesTravelInChunks(t *testing.T) {
	s, err := api.NewSession(api.Options{MaxBytes: 32 << 20})
	if err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 3*api.ChunkBytes+7)
	for i := range big {
		big[i] = byte(i * 7)
	}
	snapshot := &api.Snapshot{Dir: "/home/user", Entries: []api.SnapshotEntry{
		{Path: "/home/user"}, {Path: "/home/user/big"}, {Path: "/home/user/empty"},
	}}
	snapshot.Entries[0].IsDir = true
	if res := restore(s, snapshot, api.Contents{"/home/user/big": big, "/home/user/empty": {}}); !res.OK {
		t.Fatal(res.Error)
	}
	if out := call(t, s, api.Request{Op: "exec", Script: `wc -c < big; wc -c < empty`}).Result.Stdout; out != fmt.Sprintf("%d\n0\n", len(big)) {
		t.Fatalf("sizes after the restore: %q", out)
	}
	back, contents := snapshotOf(t, s)
	if !bytes.Equal(contents["/home/user/big"], big) {
		t.Fatal("the content read back differs")
	}
	for _, entry := range back.Entries {
		if entry.Path == "/home/user/big" && entry.Size != int64(len(big)) {
			t.Fatalf("size in the snapshot: %d", entry.Size)
		}
	}

	if res := call(t, s, api.Request{Op: "read_chunk", Path: "big", Offset: int64(len(big)) - 2, Length: 10}); !res.OK || string(res.Payload) != string(big[len(big)-2:]) {
		t.Fatalf("the last bytes: %+v", res)
	}
	if res := call(t, s, api.Request{Op: "read_chunk", Path: "big", Offset: int64(len(big)) + 5}); !res.OK || len(res.Payload) != 0 {
		t.Fatalf("past the end: %+v", res)
	}
	for name, req := range map[string]api.Request{
		"a part too large":  {Op: "read_chunk", Path: "big", Length: api.MaxChunkBytes + 1},
		"a negative offset": {Op: "read_chunk", Path: "big", Offset: -1},
		"a directory":       {Op: "read_chunk", Path: "/home"},
	} {
		if res := call(t, s, req); res.OK {
			t.Errorf("%s was read", name)
		}
	}
}

// wrapped passes every call on to a *vfs.Memory and counts the ReadDir calls,
// which copying its tree would make.
type wrapped struct {
	vfs.FileSystem
	memory   *vfs.Memory
	readDirs int
}

func (w *wrapped) ReadDir(p string) ([]fs.DirEntry, error) {
	w.readDirs++
	return w.FileSystem.ReadDir(p)
}

// replaceable is wrapped with vfs.Replaceable.
type replaceable struct {
	*wrapped
	replaced int
}

func (r *replaceable) Sibling() *vfs.Memory { return r.memory.Sibling() }

func (r *replaceable) ReplaceWith(other *vfs.Memory) error {
	r.replaced++
	return r.memory.ReplaceWith(other)
}

// A filesystem that wraps a vfs.Memory is restored without a copy when it
// implements vfs.Replaceable, and with one otherwise.
func TestRestoreIntoAWrappedFilesystem(t *testing.T) {
	first := newSession(t)
	call(t, first, api.Request{Op: "exec", Script: `mkdir d && echo kept > d/f`})
	snapshot, contents := snapshotOf(t, first)

	newWrapped := func() *wrapped {
		memory := vfs.NewMemory(vfs.MemoryOptions{})
		return &wrapped{FileSystem: memory, memory: memory}
	}
	plain := newWrapped()
	swapping := &replaceable{wrapped: newWrapped()}
	for name, w := range map[string]*wrapped{"without Replaceable": plain, "with Replaceable": swapping.wrapped} {
		var fsys vfs.FileSystem = w
		if w == swapping.wrapped {
			fsys = swapping
		}
		s, err := api.NewSession(api.Options{FS: fsys})
		if err != nil {
			t.Fatal(err)
		}
		call(t, s, api.Request{Op: "exec", Script: `echo gone > g`})
		w.readDirs = 0
		if res := restore(s, snapshot, contents); !res.OK {
			t.Fatalf("%s: %s", name, res.Error)
		}
		if name == "with Replaceable" && w.readDirs != 0 {
			t.Errorf("with Replaceable: the restore read %d directories, a copy of the tree", w.readDirs)
		}
		if out := call(t, s, api.Request{Op: "exec", Script: `cat d/f; ls`}).Result.Stdout; out != "kept\nd/\n" {
			t.Errorf("%s: after the restore: %q", name, out)
		}
	}
	if swapping.replaced != 1 {
		t.Errorf("with Replaceable: %d swaps, want one", swapping.replaced)
	}
	if plain.readDirs == 0 {
		t.Error("without Replaceable: the tree was not copied")
	}
}

// A file of the snapshot with no content fails the restore instead of
// coming back empty.
func TestRestoreRefusesAMissingContent(t *testing.T) {
	first := newSession(t)
	call(t, first, api.Request{Op: "exec", Script: `echo kept > f`})
	snapshot, contents := snapshotOf(t, first)
	delete(contents, "/home/user/f")
	second := newSession(t)
	call(t, second, api.Request{Op: "exec", Script: `echo mine > g`})
	if _, err := api.Restore(caller(second), snapshot, contents); err == nil || !strings.Contains(err.Error(), "no content for /home/user/f") {
		t.Fatalf("restore without the content of f: %v", err)
	}
	if out := call(t, second, api.Request{Op: "exec", Script: `cat g`}).Result.Stdout; out != "mine\n" {
		t.Errorf("the failed restore changed the session: %q", out)
	}
}

// A snapshot names its generation even when it is 0.
func TestSnapshotNamesGenerationZero(t *testing.T) {
	data, err := json.Marshal(api.Snapshot{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"generation":0`) {
		t.Errorf("snapshot JSON: %s", data)
	}
}

func TestBaseStaysOutOfTheWorkspace(t *testing.T) {
	s := newSession(t)
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for name, data := range map[string]string{"python3.15/os.py": "import sys\n", "python3.15/enc/utf8.py": "u\n"} {
		_ = w.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(data))})
		_, _ = w.Write([]byte(data))
	}
	_ = w.Close()
	before := call(t, s, api.Request{Op: "exec", Script: "true"}).Generation
	if res := call(t, s, api.Request{Op: "add_base", Path: "/usr/local/lib", Payload: buf.Bytes()}); !res.OK {
		t.Fatal(res.Error)
	}
	if res := call(t, s, api.Request{Op: "add_base", Path: "relative", Payload: buf.Bytes()}); res.OK {
		t.Error("a relative path was accepted")
	}
	if res := call(t, s, api.Request{Op: "add_base", Path: "/gz", Payload: []byte{0x1f, 0x8b, 8, 0}}); res.OK || !strings.Contains(res.Error, "gzipped") {
		t.Errorf("a gzipped archive: %+v", res)
	}
	res := call(t, s, api.Request{Op: "exec", Script: "cat /usr/local/lib/python3.15/os.py; ls /usr/local/lib/python3.15; rm /usr/local/lib/python3.15/os.py; echo code $?"})
	if res.Result.Stdout != "import sys\nenc/\nos.py\ncode 1\n" {
		t.Errorf("%+v", res.Result)
	}
	if res.Generation != before {
		t.Errorf("the base changed the generation: %d, then %d", before, res.Generation)
	}
	snapshot, _ := snapshotOf(t, s)
	for _, e := range snapshot.Entries {
		if strings.HasPrefix(e.Path, "/usr") {
			t.Errorf("the snapshot holds %s", e.Path)
		}
	}
	// A change below the base is a change of the workspace, and a restore
	// leaves the base alone.
	call(t, s, api.Request{Op: "exec", Script: "echo mine > /usr/local/lib/python3.15/mine.py"})
	changes := call(t, s, api.Request{Op: "changes", Since: before}).Changes
	var paths []string
	for _, e := range changes.Upserts {
		paths = append(paths, e.Path)
	}
	if got := strings.Join(paths, " "); got != "/usr /usr/local /usr/local/lib /usr/local/lib/python3.15 /usr/local/lib/python3.15/mine.py" {
		t.Errorf("changes: %q", got)
	}
	if res := restore(s, snapshot, api.Contents{}); !res.OK {
		t.Fatal(res.Error)
	}
	res = call(t, s, api.Request{Op: "exec", Script: "ls /usr/local/lib/python3.15"})
	if res.Result.Stdout != "enc/\nos.py\n" {
		t.Errorf("after the restore: %q", res.Result.Stdout)
	}
}

func TestBaseGivenByTheHost(t *testing.T) {
	base := vfs.NewMemory(vfs.MemoryOptions{})
	_ = vfs.MkdirAll(base, "/opt/tool", 0o755)
	_ = vfs.WriteFile(base, "/opt/tool/README", []byte("tool\n"), 0o644)
	workspace := vfs.NewMemory(vfs.MemoryOptions{MaxBytes: 1 << 20})
	s, err := api.NewSession(api.Options{FS: workspace, Base: base})
	if err != nil {
		t.Fatal(err)
	}
	res := call(t, s, api.Request{Op: "exec", Script: "cat /opt/tool/README; echo x >> /opt/tool/README; cat /opt/tool/README"})
	if res.Result.Stdout != "tool\ntool\nx\n" {
		t.Errorf("%+v", res.Result)
	}
	if got, _ := vfs.ReadFile(base, "/opt/tool/README"); string(got) != "tool\n" {
		t.Errorf("the base changed: %q", got)
	}
	if got, _ := vfs.ReadFile(workspace, "/opt/tool/README"); string(got) != "tool\nx\n" {
		t.Errorf("the copy: %q", got)
	}
}

func TestExecStreams(t *testing.T) {
	var got strings.Builder
	s, err := api.NewSession(api.Options{Output: func(stream int, p []byte) { fmt.Fprintf(&got, "%d%s", stream, p) }})
	if err != nil {
		t.Fatal(err)
	}
	call(t, s, api.Request{Op: "exec", Script: "echo quiet"})
	res := call(t, s, api.Request{Op: "exec", Script: "echo loud", Stream: true})
	if got.String() != "1loud1\n" || res.Result.Stdout != "loud\n" {
		t.Errorf("output %q, result %+v", got.String(), res.Result)
	}
}
