package tools

import (
	"archive/zip"
	"bufio"
	"bytes"
	"compress/flate"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"path"
	"strings"
	"time"
)

// maxZipEntryBytes bounds a file that zip compresses: it holds the file and
// its compressed form in memory to keep whichever is smaller.
const maxZipEntryBytes = 256 << 20

// globMatch matches name against a pattern of unzip, where * and ? also
// match a slash.
func globMatch(pattern, name string) bool {
	for len(pattern) > 0 {
		switch pattern[0] {
		case '*':
			for len(pattern) > 0 && pattern[0] == '*' {
				pattern = pattern[1:]
			}
			if pattern == "" {
				return true
			}
			for i := 0; i <= len(name); i++ {
				if globMatch(pattern, name[i:]) {
					return true
				}
			}
			return false
		case '?':
			if name == "" {
				return false
			}
			pattern, name = pattern[1:], name[1:]
		case '[':
			end := strings.IndexByte(pattern[1:], ']')
			if end < 0 || name == "" {
				if name == "" || name[0] != '[' {
					return false
				}
				pattern, name = pattern[1:], name[1:]
				continue
			}
			class := pattern[1 : end+1]
			pattern = pattern[end+2:]
			negate := strings.HasPrefix(class, "!") || strings.HasPrefix(class, "^")
			if negate {
				class = class[1:]
			}
			ok := false
			for i := 0; i < len(class); i++ {
				if i+2 < len(class) && class[i+1] == '-' {
					if class[i] <= name[0] && name[0] <= class[i+2] {
						ok = true
					}
					i += 2
				} else if class[i] == name[0] {
					ok = true
				}
			}
			if ok == negate {
				return false
			}
			name = name[1:]
		case '\\':
			if len(pattern) > 1 {
				pattern = pattern[1:]
			}
			fallthrough
		default:
			if name == "" || name[0] != pattern[0] {
				return false
			}
			pattern, name = pattern[1:], name[1:]
		}
	}
	return name == ""
}

// unzipArgs takes the names after -x out of the arguments of unzip.
func unzipArgs(args []string) (rest, excludes []string) {
	for i := 0; i < len(args); i++ {
		if args[i] != "-x" {
			rest = append(rest, args[i])
			continue
		}
		for i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			i++
			excludes = append(excludes, args[i])
		}
	}
	return rest, excludes
}

// openZip opens the archive name, or name.zip, as unzip does. It reports a
// failure and returns its exit code.
func openZip(c *Call, name string, quiet bool) (*zip.Reader, string, int) {
	shown := name
	p := c.Path(name)
	info, err := c.FS.Stat(p)
	if err != nil || info.IsDir() {
		for _, ext := range []string{".zip", ".ZIP"} {
			if alt, altErr := c.FS.Stat(p + ext); altErr == nil && !alt.IsDir() {
				p, shown, info, err = p+ext, name+ext, alt, nil
				break
			}
		}
	}
	if err != nil || info.IsDir() {
		fmt.Fprintf(c.Stderr, "unzip:  cannot find or open %s, %s.zip or %s.ZIP.\n", name, name, name)
		return nil, "", 9
	}
	data, err := readAll(c.FS, p)
	if err != nil {
		fmt.Fprintf(c.Stderr, "unzip:  cannot find or open %s, %s.zip or %s.ZIP.\n", name, name, name)
		return nil, "", 9
	}
	r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		if !quiet {
			fmt.Fprintf(c.Stdout, "Archive:  %s\n", shown)
		}
		fmt.Fprintf(c.Stderr, "  End-of-central-directory signature not found.  Either this file is not\n"+
			"  a zipfile, or it constitutes one disk of a multi-part archive.  In the\n"+
			"  latter case the central directory and zipfile comment will be found on\n"+
			"  the last disk(s) of this archive.\n"+
			"unzip:  cannot find zipfile directory in one of %s or\n"+
			"        %s.zip, and cannot find %s.ZIP, period.\n", shown, shown, shown)
		return nil, "", 9
	}
	return r, shown, 0
}

// safeZipName cleans the name of an entry for extraction, as unzip does: no
// leading slash, no "." or ".." elements. It says what it removed.
func safeZipName(c *Call, name string) (string, bool) {
	warned := false
	if strings.HasPrefix(name, "/") {
		fmt.Fprintf(c.Stderr, "warning:  stripped absolute path spec from %s\n", name)
		warned = true
	}
	dir := strings.HasSuffix(name, "/")
	var parts []string
	dots := false
	for _, part := range strings.Split(strings.ReplaceAll(name, "\\", "/"), "/") {
		switch part {
		case "", ".":
		case "..":
			dots = true
		default:
			parts = append(parts, part)
		}
	}
	if dots {
		fmt.Fprintf(c.Stderr, "warning:  skipped \"../\" path component(s) in %s\n", name)
		warned = true
	}
	clean := strings.Join(parts, "/")
	if dir && clean != "" {
		clean += "/"
	}
	return clean, warned
}

func unzip(ctx context.Context, c *Call) int {
	args, excludes := unzipArgs(c.Args[1:])
	// -Z1 lists the names, as zipinfo -1 does.
	zipinfo := false
	for i, arg := range args {
		if arg == "-Z1" || arg == "-Z" && i+1 < len(args) && args[i+1] == "-1" {
			zipinfo = true
			args = append(args[:i:i], args[i+1:]...)
			if arg == "-Z" {
				args = append(args[:i:i], args[i+1:]...)
			}
			break
		}
	}
	f, err := parseFlags(args, "lotpqnjd:avC", nil)
	if err != nil {
		fmt.Fprintf(c.Stderr, "unzip:  %v\n", err)
		return 10
	}
	if len(f.rest) == 0 {
		fmt.Fprintf(c.Stderr, "UnZip: give the name of a zip archive, as in unzip archive.zip [-d dir]\n")
		return 10
	}
	quiet := 0
	for _, o := range f.order {
		if o == 'q' {
			quiet++
		}
	}
	r, shown, code := openZip(c, f.rest[0], quiet > 0 || f.has('p') || zipinfo)
	if r == nil {
		return code
	}
	patterns := f.rest[1:]
	matched := make([]bool, len(patterns))
	wanted := func(name string) bool {
		for _, x := range excludes {
			if globMatch(x, name) {
				return false
			}
		}
		if len(patterns) == 0 {
			return true
		}
		ok := false
		for i, p := range patterns {
			if globMatch(p, name) {
				matched[i] = true
				ok = true
			}
		}
		return ok
	}
	out := bufio.NewWriter(c.Stdout)
	defer func() { _ = out.Flush() }() // the reader is gone if this fails
	notMatched := func() int {
		any := len(patterns) == 0
		for i, ok := range matched {
			if ok {
				any = true
			} else {
				_ = out.Flush()
				fmt.Fprintf(c.Stderr, "caution: filename not matched:  %s\n", patterns[i])
			}
		}
		if !any {
			return 11
		}
		return 0
	}

	switch {
	case zipinfo:
		for _, file := range r.File {
			if wanted(file.Name) {
				fmt.Fprintln(out, file.Name)
			}
		}
		return notMatched()
	case f.has('l'):
		if quiet < 2 {
			fmt.Fprintf(out, "Archive:  %s\n", shown)
			fmt.Fprintf(out, "  Length      Date    Time    Name\n---------  ---------- -----   ----\n")
		}
		var total uint64
		count := 0
		for _, file := range r.File {
			if !wanted(file.Name) {
				continue
			}
			fmt.Fprintf(out, "%9d  %s   %s\n", file.UncompressedSize64, file.Modified.UTC().Format("2006-01-02 15:04"), file.Name)
			total += file.UncompressedSize64
			count++
		}
		if quiet < 2 {
			plural := "s"
			if count == 1 {
				plural = ""
			}
			fmt.Fprintf(out, "---------                     -------\n%9d                     %d file%s\n", total, count, plural)
		}
		return notMatched()
	case f.has('v') && !f.has('t') && !f.has('p'):
		// The verbose listing of Info-ZIP. With -t or -p, -v only adds
		// detail, as there.
		if quiet == 0 {
			fmt.Fprintf(out, "Archive:  %s\n", shown)
		}
		if quiet < 2 {
			fmt.Fprintf(out, " Length   Method    Size  Cmpr    Date    Time   CRC-32   Name\n--------  ------  ------- ---- ---------- ----- --------  ----\n")
		}
		var size, packed uint64
		count := 0
		for _, file := range r.File {
			if !wanted(file.Name) {
				continue
			}
			fmt.Fprintf(out, "%8d  %-6s %8d %3d%% %s %08x  %s\n", file.UncompressedSize64, zipMethod(file), file.CompressedSize64,
				zipRatio(file.UncompressedSize64, file.CompressedSize64), file.Modified.UTC().Format("2006-01-02 15:04"), file.CRC32, file.Name)
			size += file.UncompressedSize64
			packed += file.CompressedSize64
			count++
		}
		if quiet < 2 {
			plural := "s"
			if count == 1 {
				plural = ""
			}
			fmt.Fprintf(out, "--------          -------  ---                            -------\n%8d          %7d %3d%%                            %d file%s\n",
				size, packed, zipRatio(size, packed), count, plural)
		}
		return notMatched()
	case f.has('t'):
		if quiet == 0 {
			fmt.Fprintf(out, "Archive:  %s\n", shown)
		}
		bad := 0
		for _, file := range r.File {
			if !wanted(file.Name) {
				continue
			}
			err := checkZipEntry(file)
			status := "OK"
			if err != nil {
				status = err.Error()
				bad++
			}
			if quiet == 0 || err != nil {
				fmt.Fprintf(out, "    testing: %-22s   %s\n", file.Name, status)
			}
		}
		if code := notMatched(); code != 0 {
			return code
		}
		switch {
		case bad > 0:
			fmt.Fprintf(out, "At least one error was detected in %s.\n", shown)
			return 2
		case quiet < 2:
			fmt.Fprintf(out, "No errors detected in compressed data of %s.\n", shown)
		}
		return 0
	}

	if f.has('p') {
		for _, file := range r.File {
			if !wanted(file.Name) || strings.HasSuffix(file.Name, "/") {
				continue
			}
			rc, err := file.Open()
			if err != nil {
				_ = out.Flush()
				fmt.Fprintf(c.Stderr, "unzip:  %s: %s\n", file.Name, err)
				code = 2
				continue
			}
			_, err = io.Copy(out, rc)
			_ = rc.Close()
			if err != nil {
				if isClosedPipe(err) {
					return code
				}
				_ = out.Flush()
				fmt.Fprintf(c.Stderr, "unzip:  %s: %s\n", file.Name, err)
				code = 2
			}
		}
		if nm := notMatched(); nm != 0 {
			return nm
		}
		return code
	}

	dest := c.Dir
	if f.has('d') {
		dest = c.Path(f.values['d'])
		if err := mkdirAll(c.FS, dest, 0o755); err != nil {
			fmt.Fprintf(c.Stderr, "unzip:  cannot create extraction directory: %s\n", f.values['d'])
			return 3
		}
	}
	if quiet == 0 {
		fmt.Fprintf(out, "Archive:  %s\n", shown)
	}
	// Without -o or -n, the first file that exists asks; with no one to
	// answer, unzip takes it as "none" for every file after it.
	overwrite, never := f.has('o'), f.has('n')
	for _, file := range r.File {
		if !wanted(file.Name) {
			continue
		}
		_ = out.Flush()
		name, warned := safeZipName(c, file.Name)
		if warned {
			code = max(code, 1)
		}
		if f.has('j') {
			if strings.HasSuffix(name, "/") {
				continue
			}
			name = path.Base(name)
		}
		if name == "" {
			continue
		}
		target := path.Join(dest, name)
		if strings.HasSuffix(name, "/") || file.Mode().IsDir() {
			if quiet == 0 {
				fmt.Fprintf(out, "   creating: %s\n", strings.TrimSuffix(name, "/")+"/")
			}
			if err := mkdirAll(c.FS, target, 0o755); err != nil {
				_ = out.Flush()
				fmt.Fprintf(c.Stderr, "checkdir error:  cannot create %s\n                 %s\n", name, errText(err))
				code = max(code, 1)
			}
			continue
		}
		if file.Flags&1 != 0 {
			_ = out.Flush()
			fmt.Fprintf(c.Stderr, "   skipping: %-22s  unable to get password\n", name)
			code = max(code, 81)
			continue
		}
		if file.Mode()&fs.ModeSymlink != 0 {
			_ = out.Flush()
			fmt.Fprintf(c.Stderr, "   skipping: %-22s  symbolic links are not available here\n", name)
			code = max(code, 1)
			continue
		}
		if info, err := c.FS.Stat(target); err == nil {
			switch {
			case info.IsDir():
				_ = out.Flush()
				fmt.Fprintf(c.Stderr, "error:  cannot create %s\n        Is a directory\n", name)
				code = max(code, 1)
				continue
			case never:
				continue
			case !overwrite:
				_ = out.Flush()
				fmt.Fprintf(c.Stderr, "replace %s? [y]es, [n]o, [A]ll, [N]one, [r]ename:  NULL\n(EOF or read error, treating as \"[N]one\" ...)\n", name)
				never = true
				code = max(code, 1)
				continue
			}
		}
		if quiet == 0 {
			action := " extracting"
			if file.Method != zip.Store {
				action = "  inflating"
			}
			fmt.Fprintf(out, "%s: %-22s  \n", action, name)
		}
		if err := extractZipEntry(c, file, target); err != nil {
			_ = out.Flush()
			fmt.Fprintf(c.Stderr, "error:  cannot create %s\n        %s\n", name, errText(err))
			code = max(code, 50)
		}
	}
	if nm := notMatched(); nm != 0 {
		return nm
	}
	return code
}

// checkZipEntry reads an entry to its end: the reader checks its CRC.
func checkZipEntry(file *zip.File) error {
	if file.Flags&1 != 0 {
		return errors.New("encrypted")
	}
	rc, err := file.Open()
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	if _, err := io.Copy(io.Discard, rc); err != nil {
		if errors.Is(err, zip.ErrChecksum) {
			return errors.New("bad CRC")
		}
		return err
	}
	return nil
}

func extractZipEntry(c *Call, file *zip.File, target string) error {
	if err := mkdirAll(c.FS, path.Dir(target), 0o755); err != nil {
		return err
	}
	rc, err := file.Open()
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	perm := file.Mode().Perm()
	if perm == 0 {
		perm = 0o644
	}
	w, err := c.FS.OpenFile(target, writeFlags, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(w, rc); err != nil {
		_ = w.Close()
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	if file.CreatorVersion>>8 == 3 { // made on Unix: the permissions are meant
		_ = c.FS.Chmod(target, perm)
	}
	if !file.Modified.IsZero() {
		_ = c.FS.Chtimes(target, file.Modified)
	}
	return nil
}

// zipEntry is what zip puts in an archive for one name.
type zipEntry struct {
	name string
	// existing is an entry of the archive being updated, kept as it is.
	existing *zip.File
	header   *zip.FileHeader
	data     []byte // compressed when header.Method is Deflate
}

func zipCmd(ctx context.Context, c *Call) int {
	args, excludes := unzipArgs(c.Args[1:])
	f, err := parseFlags(args, "rqjdD0123456789", map[string]byte{"recurse-paths": 'r', "quiet": 'q', "junk-paths": 'j', "delete": 'd', "no-dir-entries": 'D'})
	if err != nil {
		fmt.Fprintf(c.Stderr, "zip error: Invalid command arguments (%v)\n", err)
		return 16
	}
	if len(f.rest) == 0 {
		fmt.Fprintf(c.Stderr, "zip error: Invalid command arguments (give the name of the archive, then the files to add)\n")
		return 16
	}
	// The level is a digit among the options, -q0 as well as -0: the last wins.
	level := flate.DefaultCompression
	for _, o := range f.order {
		if o >= '0' && o <= '9' {
			level = int(o - '0')
		}
	}
	archive := f.rest[0]
	if path.Ext(path.Base(archive)) == "" {
		archive += ".zip"
	}
	archivePath := c.Path(archive)
	quiet := f.has('q')
	say := func(format string, args ...any) {
		if !quiet {
			fmt.Fprintf(c.Stdout, format, args...)
		}
	}

	// The entries of the archive being updated, in their order.
	var entries []*zipEntry
	index := map[string]int{}
	if info, err := c.FS.Stat(archivePath); err == nil && !info.IsDir() {
		data, err := readAll(c.FS, archivePath)
		if err != nil {
			fmt.Fprintf(c.Stderr, "zip error: Could not open zip file (%s): %s\n", archive, errText(err))
			return 15
		}
		r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			fmt.Fprintf(c.Stderr, "zip error: Zip file structure invalid (%s)\n", archive)
			return 3
		}
		for _, file := range r.File {
			index[file.Name] = len(entries)
			entries = append(entries, &zipEntry{name: file.Name, existing: file})
		}
	} else if f.has('d') {
		fmt.Fprintf(c.Stderr, "zip error: Nothing to do! (%s)\n", archive)
		return 12
	}

	changed := false
	if f.has('d') {
		var left []*zipEntry
		for _, e := range entries {
			drop := false
			for _, p := range f.rest[1:] {
				if globMatch(p, e.name) {
					drop = true
				}
			}
			if drop {
				say("deleting: %s\n", e.name)
				changed = true
				continue
			}
			left = append(left, e)
		}
		entries = left
	} else {
		code, ok := zipAdd(c, f, level, excludes, archivePath, &entries, index, say)
		if !ok {
			return code
		}
		changed = true
	}
	if !changed {
		fmt.Fprintf(c.Stderr, "zip error: Nothing to do! (%s)\n", archive)
		return 12
	}
	if len(entries) == 0 {
		fmt.Fprintf(c.Stderr, "\tzip warning: zip file empty\n")
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		var err error
		if e.existing != nil {
			err = zw.Copy(e.existing)
		} else {
			var w io.Writer
			w, err = zw.CreateRaw(e.header)
			if err == nil {
				_, err = w.Write(e.data)
			}
		}
		if err != nil {
			fmt.Fprintf(c.Stderr, "zip error: %s: %v\n", e.name, err)
			return 15
		}
	}
	if err := zw.Close(); err != nil {
		fmt.Fprintf(c.Stderr, "zip error: %v\n", err)
		return 15
	}
	if err := writeWhole(c, archivePath, buf.Bytes()); err != nil {
		fmt.Fprintf(c.Stderr, "zip error: Could not create output file (%s): %s\n", archive, errText(err))
		return 15
	}
	return 0
}

// writeWhole writes data to p through a temporary file, so that a failed
// write leaves the old file in place.
func writeWhole(c *Call, p string, data []byte) error {
	tmp := path.Join(path.Dir(p), ".zi"+fmt.Sprintf("%x", crc32.ChecksumIEEE([]byte(p)))+".tmp")
	w, err := c.FS.OpenFile(tmp, writeFlags, 0o644)
	if err != nil {
		return err
	}
	if _, err := w.Write(data); err != nil {
		_ = w.Close()
		_ = c.FS.Remove(tmp)
		return err
	}
	if err := w.Close(); err != nil {
		_ = c.FS.Remove(tmp)
		return err
	}
	if err := c.FS.Rename(tmp, p); err != nil {
		_ = c.FS.Remove(tmp)
		return err
	}
	return nil
}

// zipAdd adds the files named after the archive to entries. It returns an
// exit code and false when zip is to stop.
func zipAdd(c *Call, f *flags, level int, excludes []string, archivePath string, entries *[]*zipEntry, index map[string]int, say func(string, ...any)) (int, bool) {
	added := 0
	var add func(name, p string, top bool) bool
	add = func(name, p string, top bool) bool {
		info, err := c.FS.Stat(p)
		if err != nil {
			fmt.Fprintf(c.Stderr, "\tzip warning: name not matched: %s\n", name)
			return true
		}
		if p == archivePath {
			return true
		}
		entryName := zipEntryName(name, f.has('j'))
		matchName := entryName
		if info.IsDir() {
			matchName += "/"
		}
		for _, x := range excludes {
			if globMatch(x, matchName) {
				return true
			}
		}
		if info.IsDir() {
			if !f.has('j') && !f.has('D') && entryName != "" {
				if !addZipEntry(c, entryName+"/", info, nil, level, entries, index, say) {
					return false
				}
				added++
			}
			if !f.has('r') {
				return true
			}
			children, err := c.FS.ReadDir(p)
			if err != nil {
				fmt.Fprintf(c.Stderr, "\tzip warning: could not open for reading: %s\n", name)
				return true
			}
			for _, child := range children {
				childName := strings.TrimSuffix(name, "/") + "/" + child.Name()
				if !add(childName, path.Join(p, child.Name()), false) {
					return false
				}
			}
			return true
		}
		if info.Size() > maxZipEntryBytes {
			fmt.Fprintf(c.Stderr, "\tzip warning: %s is over %d MiB, left out\n", name, maxZipEntryBytes>>20)
			return true
		}
		data, err := readAll(c.FS, p)
		if err != nil {
			fmt.Fprintf(c.Stderr, "\tzip warning: could not open for reading: %s\n", name)
			return true
		}
		if !addZipEntry(c, entryName, info, data, level, entries, index, say) {
			return false
		}
		added++
		return true
	}
	for _, name := range f.rest[1:] {
		if !add(name, c.Path(name), true) {
			return 15, false
		}
	}
	if added == 0 {
		// zip says it on stdout, -q or not.
		fmt.Fprintf(c.Stdout, "\nzip error: Nothing to do! (%s)\n", f.rest[0])
		return 12, false
	}
	return 0, true
}

// zipMethod names the method of an entry as unzip -v does.
func zipMethod(file *zip.File) string {
	switch file.Method {
	case zip.Store:
		return "Stored"
	case zip.Deflate:
		return "Defl:" + string("NXFS"[file.Flags>>1&3])
	default:
		return fmt.Sprintf("Unk:%03d", file.Method)
	}
}

// zipRatio is the space an entry saves, in percent rounded as Info-ZIP does.
func zipRatio(size, packed uint64) int {
	if size == 0 {
		return 0
	}
	permille := (int64(size) - int64(packed)) * 1000 / int64(size)
	if permille < 0 {
		return int((permille - 5) / 10)
	}
	return int((permille + 5) / 10)
}

// msDosTime packs t as zip stores it, to two seconds.
func msDosTime(t time.Time) (date, clock uint16) {
	if t.Year() < 1980 {
		t = time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	date = uint16(t.Day() + int(t.Month())<<5 + (t.Year()-1980)<<9)
	clock = uint16(t.Second()/2 + t.Minute()<<5 + t.Hour()<<11)
	return date, clock
}

// zipEntryName is the name in the archive of a file given as name: relative,
// without "." and ".." elements.
func zipEntryName(name string, junk bool) string {
	if junk {
		return path.Base(name)
	}
	var parts []string
	for _, part := range strings.Split(name, "/") {
		switch part {
		case "", ".", "..":
		default:
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, "/")
}

func addZipEntry(c *Call, name string, info fs.FileInfo, data []byte, level int, entries *[]*zipEntry, index map[string]int, say func(string, ...any)) bool {
	mtime := info.ModTime().UTC()
	header := &zip.FileHeader{
		Name:     name,
		Method:   zip.Store,
		Modified: mtime,
	}
	// CreateRaw writes the MS-DOS date as it is in the header.
	header.ModifiedDate, header.ModifiedTime = msDosTime(mtime) //nolint:staticcheck // CreateRaw does not set them from Modified
	mode := info.Mode().Perm()
	if info.IsDir() {
		mode |= fs.ModeDir
	}
	header.SetMode(mode)
	header.CRC32 = crc32.ChecksumIEEE(data)
	header.UncompressedSize64 = uint64(len(data))
	body := data
	if len(data) > 0 && level != 0 {
		var buf bytes.Buffer
		fw, err := flate.NewWriter(&buf, level)
		if err == nil {
			_, err = fw.Write(data)
		}
		if err == nil {
			err = fw.Close()
		}
		if err != nil {
			fmt.Fprintf(c.Stderr, "zip error: %s: %v\n", name, err)
			return false
		}
		if buf.Len() < len(data) {
			header.Method = zip.Deflate
			body = buf.Bytes()
		}
	}
	header.CompressedSize64 = uint64(len(body))
	verb := "  adding"
	entry := &zipEntry{name: name, header: header, data: body}
	if i, ok := index[name]; ok {
		verb = "updating"
		(*entries)[i] = entry
	} else {
		index[name] = len(*entries)
		*entries = append(*entries, entry)
	}
	method, percent := "stored", 0
	if header.Method == zip.Deflate {
		method = "deflated"
		percent = int((uint64(len(data))-uint64(len(body)))*100/uint64(len(data)) + 0)
	}
	say("%s: %s (%s %d%%)\n", verb, name, method, percent)
	return true
}
