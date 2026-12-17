package tools

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// fileHeadBytes is how much of a file file reads to tell its kind.
const fileHeadBytes = 1 << 20

// fileKind is what file says about one file: a description and a MIME type.
type fileKind struct {
	desc, mime, charset string
}

func file(ctx context.Context, c *Call) int {
	f, err := parseFlags(c.Args[1:], "biLhkr", map[string]byte{
		"brief": 'b', "mime": 'i', "mime-type": 'T', "mime-encoding": 'M', "dereference": 'L', "no-dereference": 'h',
	})
	if err != nil {
		c.Errorf("%v", err)
		return 1
	}
	if len(f.rest) == 0 {
		fmt.Fprintf(c.Stderr, "Usage: file [-bL] [--mime-type] [--mime] file...\n")
		return 1
	}
	width := 0
	for _, name := range f.rest {
		width = max(width, len(displayName(name))+1)
	}
	for _, name := range f.rest {
		kind := fileKindOf(c, name)
		var text string
		switch {
		case f.has('T'):
			text = kind.mime
		case f.has('M'):
			text = kind.charset
		case f.has('i'):
			text = kind.mime
			if kind.charset != "" {
				text += "; charset=" + kind.charset
			}
		default:
			text = kind.desc
		}
		if f.has('b') {
			fmt.Fprintln(c.Stdout, text)
		} else {
			fmt.Fprintf(c.Stdout, "%-*s %s\n", width, displayName(name)+":", text)
		}
	}
	return 0
}

func displayName(name string) string {
	if name == "-" {
		return "/dev/stdin"
	}
	return name
}

func fileKindOf(c *Call, name string) fileKind {
	if name != "-" {
		info, err := c.FS.Stat(c.Path(name))
		if err != nil {
			return fileKind{desc: fmt.Sprintf("cannot open `%s' (%s)", name, errText(err)), mime: "cannot open"}
		}
		if info.IsDir() {
			return fileKind{desc: "directory", mime: "inode/directory", charset: "binary"}
		}
	}
	r, err := openInput(c, name)
	if err != nil {
		return fileKind{desc: fmt.Sprintf("cannot open `%s' (%s)", name, errText(err)), mime: "cannot open"}
	}
	defer func() { _ = r.Close() }()
	head, err := io.ReadAll(io.LimitReader(r, fileHeadBytes))
	if err != nil {
		return fileKind{desc: fmt.Sprintf("cannot read `%s' (%s)", name, errText(err)), mime: "cannot open"}
	}
	return classify(head)
}

// classify tells the kind of a file from its first bytes.
func classify(b []byte) fileKind {
	if len(b) == 0 {
		return fileKind{desc: "empty", mime: "inode/x-empty", charset: "binary"}
	}
	if len(b) == 1 {
		return fileKind{desc: "very short file (no magic)", mime: "application/octet-stream", charset: "binary"}
	}
	if k, ok := magic(b); ok {
		if k.charset == "" {
			k.charset = "binary"
		}
		return k
	}
	return classifyText(b)
}

func magic(b []byte) (fileKind, bool) {
	has := func(prefix string) bool { return bytes.HasPrefix(b, []byte(prefix)) }
	switch {
	case has("%PDF-"):
		version := ""
		if len(b) >= 8 {
			version = ", version " + string(bytes.TrimRight(b[5:8], "\r\n "))
		}
		return fileKind{desc: "PDF document" + version, mime: "application/pdf"}, true
	case has("\x89PNG\r\n\x1a\n"):
		desc := "PNG image data"
		if len(b) >= 29 && string(b[12:16]) == "IHDR" {
			w, h := binary.BigEndian.Uint32(b[16:]), binary.BigEndian.Uint32(b[20:])
			depth, color, interlace := b[24], b[25], b[28]
			colors := map[byte]string{0: "grayscale", 2: "RGB", 3: "colormap", 4: "gray+alpha", 6: "RGBA"}[color]
			desc += fmt.Sprintf(", %d x %d, %d-bit", w, h, depth)
			if color == 2 || color == 6 {
				desc += "/color " + colors
			} else if colors != "" {
				desc += " " + colors
			}
			if interlace == 0 {
				desc += ", non-interlaced"
			} else {
				desc += ", interlaced"
			}
		}
		return fileKind{desc: desc, mime: "image/png"}, true
	case has("\xff\xd8\xff"):
		return fileKind{desc: "JPEG image data", mime: "image/jpeg"}, true
	case has("GIF87a"), has("GIF89a"):
		desc := "GIF image data, version " + string(b[3:6])
		if len(b) >= 10 {
			desc += fmt.Sprintf(", %d x %d", binary.LittleEndian.Uint16(b[6:]), binary.LittleEndian.Uint16(b[8:]))
		}
		return fileKind{desc: desc, mime: "image/gif"}, true
	case has("RIFF") && len(b) >= 12 && string(b[8:12]) == "WEBP":
		return fileKind{desc: "RIFF (little-endian) data, Web/P image", mime: "image/webp"}, true
	case has("\x00\x00\x01\x00") && len(b) >= 6:
		return fileKind{desc: "MS Windows icon resource", mime: "image/vnd.microsoft.icon"}, true
	case has("PK\x03\x04"), has("PK\x05\x06"):
		return zipKind(b), true
	case has("\x1f\x8b"):
		return fileKind{desc: "gzip compressed data", mime: "application/gzip"}, true
	case has("BZh"):
		return fileKind{desc: "bzip2 compressed data", mime: "application/x-bzip2"}, true
	case has("\xfd7zXZ\x00"):
		return fileKind{desc: "XZ compressed data", mime: "application/x-xz"}, true
	case has("\x28\xb5\x2f\xfd"):
		return fileKind{desc: "Zstandard compressed data", mime: "application/zstd"}, true
	case has("7z\xbc\xaf\x27\x1c"):
		return fileKind{desc: "7-zip archive data", mime: "application/x-7z-compressed"}, true
	case len(b) >= 262 && string(b[257:263]) == "ustar\x00":
		return fileKind{desc: "POSIX tar archive", mime: "application/x-tar"}, true
	case len(b) >= 265 && string(b[257:265]) == "ustar  \x00":
		return fileKind{desc: "POSIX tar archive (GNU)", mime: "application/x-tar"}, true
	case has("\x00asm"):
		desc := "WebAssembly (wasm) binary"
		if len(b) >= 8 {
			desc += fmt.Sprintf(" version %#x", binary.LittleEndian.Uint32(b[4:]))
			if binary.LittleEndian.Uint32(b[4:]) == 1 {
				desc += " (MVP module)"
			}
		}
		return fileKind{desc: desc, mime: "application/wasm"}, true
	case has("\x7fELF") && len(b) >= 18:
		bits := map[byte]string{1: "32-bit", 2: "64-bit"}[b[4]]
		order := map[byte]string{1: "LSB", 2: "MSB"}[b[5]]
		var kind uint16
		if b[5] == 2 {
			kind = binary.BigEndian.Uint16(b[16:])
		} else {
			kind = binary.LittleEndian.Uint16(b[16:])
		}
		what := map[uint16]string{1: "relocatable", 2: "executable", 3: "shared object", 4: "core file"}[kind]
		return fileKind{desc: strings.TrimSpace(fmt.Sprintf("ELF %s %s %s", bits, order, what)), mime: "application/x-executable"}, true
	case has("SQLite format 3\x00") && len(b) >= 100:
		return fileKind{desc: "SQLite 3.x database", mime: "application/vnd.sqlite3"}, true
	case has("wOFF"):
		return fileKind{desc: "Web Open Font Format", mime: "font/woff"}, true
	case has("wOF2"):
		return fileKind{desc: "Web Open Font Format (Version 2)", mime: "font/woff2"}, true
	case has("\x00\x01\x00\x00\x00"):
		return fileKind{desc: "TrueType Font data", mime: "font/sfnt"}, true
	case has("OTTO"):
		return fileKind{desc: "OpenType font data", mime: "font/otf"}, true
	case has("ID3"), len(b) > 1 && b[0] == 0xff && b[1]&0xe0 == 0xe0:
		return fileKind{desc: "Audio file with ID3", mime: "audio/mpeg"}, true
	case len(b) >= 12 && string(b[4:8]) == "ftyp":
		return fileKind{desc: "ISO Media", mime: "video/mp4"}, true
	case has("OggS"):
		return fileKind{desc: "Ogg data", mime: "audio/ogg"}, true
	}
	return fileKind{}, false
}

// zipKind tells a zip archive apart from the formats built on zip.
func zipKind(b []byte) fileKind {
	// The first entry of an EPUB or an OpenDocument file is its mimetype.
	if len(b) >= 30 {
		nameLen := int(binary.LittleEndian.Uint16(b[26:]))
		extraLen := int(binary.LittleEndian.Uint16(b[28:]))
		if 30+nameLen <= len(b) {
			name := string(b[30 : 30+nameLen])
			start := 30 + nameLen + extraLen
			switch {
			case name == "mimetype" && start < len(b):
				mime := string(b[start:min(len(b), start+80)])
				switch {
				case strings.HasPrefix(mime, "application/epub+zip"):
					return fileKind{desc: "EPUB document", mime: "application/epub+zip"}
				case strings.HasPrefix(mime, "application/vnd.oasis.opendocument.text"):
					return fileKind{desc: "OpenDocument Text", mime: "application/vnd.oasis.opendocument.text"}
				}
			case name == "[Content_Types].xml":
				switch {
				case bytes.Contains(b, []byte("word/")):
					return fileKind{desc: "Microsoft Word 2007+", mime: "application/vnd.openxmlformats-officedocument.wordprocessingml.document"}
				case bytes.Contains(b, []byte("xl/")):
					return fileKind{desc: "Microsoft Excel 2007+", mime: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"}
				case bytes.Contains(b, []byte("ppt/")):
					return fileKind{desc: "Microsoft PowerPoint 2007+", mime: "application/vnd.openxmlformats-officedocument.presentationml.presentation"}
				}
			case name == "META-INF/MANIFEST.MF" || name == "META-INF/":
				return fileKind{desc: "Java archive data (JAR)", mime: "application/java-archive"}
			}
		}
	}
	return fileKind{desc: "Zip archive data", mime: "application/zip"}
}

// classifyText tells the encoding and the kind of a text file, or "data".
func classifyText(b []byte) fileKind {
	bom := bytes.HasPrefix(b, []byte("\xef\xbb\xbf"))
	body := bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
	// The read may cut a character in two at its end.
	check := body
	if len(body) == fileHeadBytes {
		for i := 0; i < utf8.UTFMax && len(check) > 0 && !utf8.Valid(check); i++ {
			check = check[:len(check)-1]
		}
	}
	ascii, escapes := true, false
	for _, c := range body {
		switch {
		case c == 0x1b:
			escapes = true
		case c >= 0x80:
			ascii = false
		case c < 0x20 && c != '\n' && c != '\r' && c != '\t' && c != '\f' && c != '\b' && c != '\a' && c != '\v':
			return fileKind{desc: "data", mime: "application/octet-stream", charset: "binary"}
		case c == 0x7f:
			return fileKind{desc: "data", mime: "application/octet-stream", charset: "binary"}
		}
	}
	var encoding, charset string
	switch {
	case ascii && !bom:
		encoding, charset = "ASCII text", "us-ascii"
	case utf8.Valid(check) && bom:
		encoding, charset = "Unicode text, UTF-8 (with BOM) text", "utf-8"
	case utf8.Valid(check):
		encoding, charset = "Unicode text, UTF-8 text", "utf-8"
	default:
		for _, c := range body {
			if c >= 0x80 && c < 0xa0 {
				return fileKind{desc: "data", mime: "application/octet-stream", charset: "binary"}
			}
		}
		encoding, charset = "ISO-8859 text", "iso-8859-1"
	}
	kind, mime, executable := textKind(body)
	desc := encoding
	switch {
	case kind != "" && executable && strings.HasSuffix(kind, " text executable"):
		desc = kind
	case kind != "" && executable && strings.HasSuffix(kind, " executable"):
		desc = kind + ", " + encoding
	case kind != "" && executable:
		desc = kind + ", " + encoding + " executable"
	case kind == "JSON text data", kind == "SVG Scalable Vector Graphics image":
		return fileKind{desc: kind, mime: mime, charset: charset}
	case kind == "CSV":
		desc = "CSV " + encoding
	case kind != "":
		desc = kind + ", " + encoding
	}
	desc += lineSuffix(body, escapes)
	if mime == "" {
		mime = "text/plain"
	}
	return fileKind{desc: desc, mime: mime, charset: charset}
}

// textKind recognizes scripts and markup.
func textKind(b []byte) (kind, mime string, executable bool) {
	if bytes.HasPrefix(b, []byte("#!")) {
		line, _, _ := bytes.Cut(b[2:], []byte("\n"))
		fields := strings.Fields(string(line))
		interp := ""
		if len(fields) > 0 {
			interp = fields[0][strings.LastIndex(fields[0], "/")+1:]
			if interp == "env" && len(fields) > 1 {
				interp = fields[1]
			}
		}
		switch {
		case interp == "sh" || interp == "dash" || interp == "ash":
			return "POSIX shell script", "text/x-shellscript", true
		case interp == "bash":
			return "Bourne-Again shell script", "text/x-shellscript", true
		case interp == "zsh":
			return "Paul Falstad's zsh script", "text/x-shellscript", true
		case strings.HasPrefix(interp, "python"):
			return "Python script", "text/x-script.python", true
		case interp == "node" || interp == "nodejs":
			return "Node.js script executable", "text/javascript", true
		case interp == "perl":
			return "Perl script text executable", "text/x-perl", true
		case interp == "ruby":
			return "Ruby script", "text/x-ruby", true
		case interp == "awk" || interp == "gawk":
			return "awk or perl script", "text/x-awk", true
		}
		return "a " + strings.Join(fields, " ") + " script", "text/plain", true
	}
	trimmed := bytes.TrimSpace(b)
	lower := strings.ToLower(string(trimmed[:min(len(trimmed), 512)]))
	switch {
	case (bytes.HasPrefix(trimmed, []byte("{")) || bytes.HasPrefix(trimmed, []byte("["))) && json.Valid(trimmed):
		return "JSON text data", "application/json", false
	case strings.Contains(lower, "<svg") && (strings.HasPrefix(lower, "<svg") || strings.HasPrefix(lower, "<?xml")):
		return "SVG Scalable Vector Graphics image", "image/svg+xml", false
	case strings.HasPrefix(lower, "<!doctype html") || strings.HasPrefix(lower, "<html") || strings.HasPrefix(lower, "<head") || strings.HasPrefix(lower, "<body"):
		return "HTML document", "text/html", false
	case strings.HasPrefix(lower, "<?xml"):
		return "XML 1.0 document", "text/xml", false
	case isCSV(trimmed):
		return "CSV", "text/csv", false
	}
	return "", "", false
}

// isCSV tells whether every line of b has the same number of commas, at
// least one, over two lines at least.
func isCSV(b []byte) bool {
	lines := strings.Split(strings.TrimRight(string(b), "\r\n"), "\n")
	if len(lines) < 2 {
		return false
	}
	want := strings.Count(lines[0], ",")
	if want == 0 {
		return false
	}
	for _, line := range lines[1:] {
		if strings.Count(strings.TrimRight(line, "\r"), ",") != want {
			return false
		}
	}
	return true
}

// lineSuffix describes the line ends and the lines of a text, as file does.
func lineSuffix(b []byte, escapes bool) string {
	crlf, cr, lf := 0, 0, 0
	longest, current := 0, 0
	for i := 0; i < len(b); i++ {
		switch b[i] {
		case '\r':
			if i+1 < len(b) && b[i+1] == '\n' {
				crlf++
				i++
			} else {
				cr++
			}
			longest, current = max(longest, current), 0
		case '\n':
			lf++
			longest, current = max(longest, current), 0
		default:
			current++
		}
	}
	longest = max(longest, current)
	var parts []string
	if longest > 300 {
		parts = append(parts, fmt.Sprintf("very long lines (%d)", longest))
	}
	switch {
	case crlf > 0 && lf == 0 && cr == 0:
		parts = append(parts, "CRLF line terminators")
	case cr > 0 && lf == 0 && crlf == 0:
		parts = append(parts, "CR line terminators")
	case crlf+cr+lf == 0:
		parts = append(parts, "no line terminators")
	case crlf > 0 || cr > 0:
		parts = append(parts, "mixed line terminators")
	}
	if escapes {
		parts = append(parts, "escape sequences")
	}
	if len(parts) == 0 {
		return ""
	}
	return ", with " + strings.Join(parts, ", with ")
}
