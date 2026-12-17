package tools_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"io/fs"
	"strings"
	"testing"

	"github.com/bornholm/hardness/shell"
	"github.com/bornholm/hardness/vfs"
)

// paths lists every file and directory of a shell, below /.
func paths(t *testing.T, sh *shell.Shell) []string {
	t.Helper()
	var out []string
	var walk func(p string)
	walk = func(p string) {
		entries, err := sh.FS().ReadDir(p)
		if err != nil {
			return
		}
		for _, e := range entries {
			child := strings.TrimSuffix(p, "/") + "/" + e.Name()
			out = append(out, child)
			if e.IsDir() {
				walk(child)
			}
		}
	}
	walk("/")
	return out
}

// Names with "..", a leading slash or a link in an archive never put a file
// outside the directory it is extracted to.
func TestArchivesStayInTheirDirectory(t *testing.T) {
	names := []string{"../up.txt", "/abs.txt", "ok/../../z.txt", "ok/./fine.txt"}
	var zipped bytes.Buffer
	zw := zip.NewWriter(&zipped)
	for _, name := range names {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(name))
	}
	link := &zip.FileHeader{Name: "link"}
	link.SetMode(fs.ModeSymlink | 0o777)
	if w, err := zw.CreateHeader(link); err == nil {
		w.Write([]byte("/etc/passwd"))
	}
	zw.Close()

	var tarred bytes.Buffer
	tw := tar.NewWriter(&tarred)
	for _, name := range names {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(name)), Typeflag: tar.TypeReg})
		tw.Write([]byte(name))
	}
	tw.WriteHeader(&tar.Header{Name: "link", Linkname: "/etc/passwd", Typeflag: tar.TypeSymlink})
	tw.WriteHeader(&tar.Header{Name: "hard", Linkname: "../up.txt", Typeflag: tar.TypeLink})
	tw.Close()

	for _, tc := range []struct {
		name, script string
		archive      []byte
		file         string
	}{
		{"unzip", "unzip -o evil.zip -d out", zipped.Bytes(), "evil.zip"},
		{"tar", "tar -xf evil.tar -C out", tarred.Bytes(), "evil.tar"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sh := newShell(t)
			if err := vfs.WriteFile(sh.FS(), "/home/user/"+tc.file, tc.archive, 0o644); err != nil {
				t.Fatal(err)
			}
			res := sh.Run(context.Background(), "mkdir out && "+tc.script)
			if res.ExitCode == 0 {
				t.Errorf("exit 0 for an archive with unsafe names: %s", res.Stderr)
			}
			for _, p := range paths(t, sh) {
				if p == "/home/user/out" || strings.HasPrefix(p, "/home/user/out/") || p == "/home" || p == "/home/user" || p == "/tmp" || p == "/home/user/"+tc.file {
					continue
				}
				t.Errorf("%s created %s\nstderr: %s", tc.script, p, res.Stderr)
			}
			if out := sh.Run(context.Background(), "cat out/ok/fine.txt").Stdout; out != "ok/./fine.txt" {
				t.Errorf("ok/./fine.txt holds %q", out)
			}
		})
	}
}

// gunzip, unzip and tar stop at a damaged archive with an error, and leave
// no half-written file of gzip behind.
func TestDamagedArchivesFail(t *testing.T) {
	sh := newShell(t)
	script := `printf 'hello\n' > f && gzip f && head -c 20 f.gz > cut.gz && gunzip cut.gz; echo "gunzip=$?"; ls
tar -cf a.tar f.gz && head -c 520 a.tar > cut.tar && tar -xf cut.tar -C /tmp; echo "tar=$?"
printf 'PK\003\004garbage' > bad.zip && unzip bad.zip; echo "unzip=$?"`
	res := sh.Run(context.Background(), script)
	for _, want := range []string{"gunzip=1", "tar=2", "unzip=9"} {
		if !strings.Contains(res.Stdout, want) {
			t.Errorf("want %s in %q, stderr %q", want, res.Stdout, res.Stderr)
		}
	}
	if strings.Contains(res.Stdout, "\ncut\n") {
		t.Errorf("gunzip left a partial file: %q", res.Stdout)
	}
}
