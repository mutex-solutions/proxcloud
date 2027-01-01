// Package coding holds what the coding tasks need of an agent's sandbox and its change, without network and database.
package coding

import (
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"iter"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// MaxPatch is the limit of a patch and of each file before and after it, MaxFiles the limit of files in one patch.
const MaxPatch, MaxFiles = 4 << 20, 200

const maxName, maxHunkHeading = 1024, 80 // git cuts the text behind the second @@ at 80 bytes

// The codes of a PatchError.
const (
	CodeBinary    = "binary"    // not a UTF-8 text, or a file with a zero byte
	CodeMode      = "mode"      // neither 100644 nor 100755: a link, a submodule
	CodeName      = "name"      // a name that git quotes, or that is not safe on every system
	CodeCollision = "collision" // two names that are one on some systems, or a file that is also a directory
	CodeTwice     = "twice"     // one file in two places of the patch
	CodeFormat    = "format"    // not what git diff writes, or parts that do not agree
	CodeTooLarge  = "too-large"
	CodeTooMany   = "too-many"
	CodeDiffers   = "differs" // Apply: the file is not the one that the patch was made for, or the result is not the promised one
)

const (
	statusAdded, statusChanged, statusDeleted = "added", "changed", "deleted"

	devNull   = "/dev/null"
	noNewline = `\ No newline at end of file`
	zeroID    = "0000000000000000000000000000000000000000"
)

var (
	emptyID   = BlobID(nil)
	indexLine = regexp.MustCompile(`^([0-9a-f]{40})\.\.([0-9a-f]{40})(?: ([0-9]{6}))?$`)
	// git writes no count of 1 and no leading zero, so these are refused.
	hunkLine = regexp.MustCompile(`^@@ -(0|[1-9][0-9]{0,8})(?:,(0|[2-9]|[1-9][0-9]{1,8}))? \+(0|[1-9][0-9]{0,8})(?:,(0|[2-9]|[1-9][0-9]{1,8}))? @@(?s: (.+))?$`)
)

// PatchError says why a patch was refused. It never holds a line of the patch. Line counts the lines of the patch, 0 = none.
type PatchError struct {
	Code string
	Path string // made printable
	Line int
}

func (e *PatchError) Error() string {
	s := "patch refused: " + e.Code
	if e.Path != "" {
		s += " in " + e.Path
	}
	if e.Line > 0 {
		s += " at line " + strconv.Itoa(e.Line)
	}
	return s
}

// File is one file of a patch. A side that does not exist has the mode "" and the zero id. A change of nothing but the mode
// has both modes and no ids: git does not write them.
type File struct {
	Path    string `json:"path"`
	Status  string `json:"status"` // added | changed | deleted
	Added   int    `json:"added"`
	Deleted int    `json:"deleted"`
	OldMode string `json:"-"`
	NewMode string `json:"-"`
	OldID   string `json:"-"`
	NewID   string `json:"-"`
}

type patchFile struct {
	File
	line  int // of its first header
	hunks []hunk
}

// hunk is small, because a patch of 4 MiB can have 200,000 of them: lines before it on each side, and its body in Patch.raw.
type hunk struct{ old, new, start, end int32 }

// Patch is a patch that was read and understood completely.
type Patch struct {
	raw   []byte
	files []patchFile
}

// ParsePatch reads the output of
//
//	git -c core.quotePath=false diff --cached --no-renames --no-color --no-ext-diff --no-textconv --full-index <base>
//
// and refuses everything else. The caller must not change raw afterwards.
func ParsePatch(raw []byte) (*Patch, error) {
	if len(raw) > MaxPatch {
		return nil, &PatchError{Code: CodeTooLarge}
	}
	p, r := &Patch{raw: raw}, &patchReader{raw: raw}
	for r.pos < len(raw) {
		if len(p.files) == MaxFiles {
			return nil, &PatchError{Code: CodeTooMany, Line: r.line + 1}
		}
		f, code := r.file()
		if code != "" {
			return nil, &PatchError{Code: code, Path: printable(f.Path), Line: r.line}
		}
		p.files = append(p.files, f)
	}
	if err := p.checkNames(); err != nil {
		return nil, err
	}
	return p, nil
}

type patchReader struct {
	raw       []byte
	pos, line int // line is the number of the last line that was read
}

func (r *patchReader) peek() ([]byte, bool) {
	i := bytes.IndexByte(r.raw[r.pos:], '\n')
	if i < 0 {
		return nil, false
	}
	return r.raw[r.pos : r.pos+i], true
}

func (r *patchReader) next() ([]byte, bool) {
	line, ok := r.peek()
	r.line++
	if ok {
		r.pos += len(line) + 1
	}
	return line, ok
}

// take reads the next line when it begins with prefix and gives the rest of it.
func (r *patchReader) take(prefix string) (string, bool) {
	if !bytes.HasPrefix(r.raw[r.pos:], []byte(prefix)) {
		return "", false
	}
	line, ok := r.next()
	if !ok {
		return "", false
	}
	return string(line[len(prefix):]), true
}

// exact reads the next line when it is this one.
func (r *patchReader) exact(line string) bool {
	if !bytes.HasPrefix(r.raw[r.pos:], []byte(line+"\n")) {
		return false
	}
	r.next()
	return true
}

// file reads one file with all its headers and hunks. It gives the code of the refusal, "" = fine.
func (r *patchReader) file() (f patchFile, code string) {
	f.line = r.line + 1
	names, ok := r.take("diff --git ")
	if !ok {
		r.line = f.line
		return f, CodeFormat
	}
	if quoted, err := strconv.QuotedPrefix(names); err == nil && names[0] == '"' {
		name, _ := strconv.Unquote(quoted)
		f.Path = strings.TrimPrefix(name, "a/")
		return f, CodeName
	}
	n := (len(names) - len("a/ b/")) / 2
	if n < 0 || names != "a/"+names[2:2+n]+" b/"+names[2:2+n] {
		return f, CodeFormat
	}
	f.Path = names[2 : 2+n]
	if !validName(f.Path) {
		return f, CodeName
	}

	said, valid := true, true // whether a line before the index names the mode, and whether the modes there are fine
	if f.NewMode, ok = r.take("new file mode "); ok {
		f.Status, f.OldID, valid = statusAdded, zeroID, validMode(f.NewMode)
	} else if f.OldMode, ok = r.take("deleted file mode "); ok {
		f.Status, f.NewID, valid = statusDeleted, zeroID, validMode(f.OldMode)
	} else if f.OldMode, ok = r.take("old mode "); ok {
		f.Status = statusChanged
		if f.NewMode, ok = r.take("new mode "); !ok || f.NewMode == f.OldMode {
			return f, CodeFormat
		}
		valid = validMode(f.OldMode) && validMode(f.NewMode)
	} else {
		f.Status, said = statusChanged, false
	}
	if !valid {
		return f, CodeMode
	}
	index, ok := r.take("index ")
	if !ok {
		if f.Status == statusChanged && said {
			return f, "" // only the mode
		}
		return f, CodeFormat
	}
	m := indexLine.FindStringSubmatch(index)
	if m == nil {
		return f, CodeFormat
	}
	f.OldID, f.NewID = m[1], m[2]
	// The mode stands here only when no line before said it.
	if (m[3] != "") == said || f.OldID == f.NewID ||
		(f.OldID == zeroID) != (f.Status == statusAdded) || (f.NewID == zeroID) != (f.Status == statusDeleted) {
		return f, CodeFormat
	}
	if !said {
		f.OldMode, f.NewMode = m[3], m[3]
		if !validMode(m[3]) {
			return f, CodeMode
		}
	}
	if next := r.raw[r.pos:]; bytes.HasPrefix(next, []byte("Binary files ")) || bytes.HasPrefix(next, []byte("GIT binary patch\n")) {
		r.line++
		return f, CodeBinary
	}
	if f.Status == statusAdded && f.NewID == emptyID || f.Status == statusDeleted && f.OldID == emptyID {
		return f, "" // an empty file has no lines to show
	}

	tab := "" // git ends a name with a space in it by a tab
	if strings.Contains(f.Path, " ") {
		tab = "\t"
	}
	oldName, newName := "a/"+f.Path+tab, "b/"+f.Path+tab
	switch f.Status {
	case statusAdded:
		oldName = devNull
	case statusDeleted:
		newName = devNull
	}
	if !r.exact("--- "+oldName) || !r.exact("+++ "+newName) {
		r.line++
		return f, CodeFormat
	}
	var s sides
	for len(f.hunks) == 0 || bytes.HasPrefix(r.raw[r.pos:], []byte("@@")) {
		if code := r.hunk(&f, &s); code != "" {
			return f, code
		}
	}
	if f.Status == statusAdded && s.old != 0 || f.Status == statusDeleted && s.new != 0 {
		return f, CodeFormat
	}
	return f, ""
}

// sides is how far the hunks of a file have come: lines on each side, and whether that side ended without a newline.
type sides struct {
	old, new           int
	oldEnded, newEnded bool
}

func (r *patchReader) hunk(f *patchFile, s *sides) string {
	line, ok := r.next()
	if !ok || len(line) > 64+maxHunkHeading {
		return CodeFormat
	}
	if !isText(line) {
		return CodeBinary
	}
	m := hunkLine.FindSubmatch(line)
	if m == nil || len(m[5]) > maxHunkHeading {
		return CodeFormat
	}
	oldAt, oldLeft, oldOK := hunkRange(m[1], m[2])
	newAt, newLeft, newOK := hunkRange(m[3], m[4])
	// Between two hunks lies at least one line, and the same number on both sides.
	if !oldOK || !newOK || oldAt < s.old || oldAt-s.old != newAt-s.new || len(f.hunks) > 0 && oldAt == s.old {
		return CodeFormat
	}
	s.old, s.new = oldAt+oldLeft, newAt+newLeft
	h := hunk{old: int32(oldAt), new: int32(newAt), start: int32(r.pos)}
	changed := false
	for oldLeft > 0 || newLeft > 0 {
		line, ok := r.next()
		if !ok || len(line) == 0 || !strings.Contains(" +-", string(line[:1])) {
			return CodeFormat
		}
		inOld, inNew := line[0] != '+', line[0] != '-'
		if inOld && (oldLeft == 0 || s.oldEnded) || inNew && (newLeft == 0 || s.newEnded) {
			return CodeFormat
		}
		if !isText(line) {
			return CodeBinary
		}
		if inOld {
			oldLeft--
		} else {
			f.Added++
		}
		if inNew {
			newLeft--
		} else {
			f.Deleted++
		}
		changed = changed || inOld != inNew
		if r.exact(noNewline) {
			if len(line) == 1 {
				return CodeFormat // an empty line without a newline is no line
			}
			s.oldEnded, s.newEnded = s.oldEnded || inOld, s.newEnded || inNew
		}
	}
	if !changed {
		return CodeFormat
	}
	h.end = int32(r.pos)
	f.hunks = append(f.hunks, h)
	return ""
}

// hunkRange turns "start[,count]" into the number of lines before the hunk and in it.
func hunkRange(start, count []byte) (before, n int, ok bool) {
	before, _ = strconv.Atoi(string(start))
	n = 1
	if len(count) > 0 {
		n, _ = strconv.Atoi(string(count))
	}
	if n == 0 {
		return before, 0, true // git names the line before an empty range
	}
	return before - 1, n, before > 0
}

// lines gives the sign and the content of each line of a hunk, with its newline where the file has one.
func (p *Patch) lines(h hunk) iter.Seq2[byte, []byte] {
	return func(yield func(byte, []byte) bool) {
		for body := p.raw[h.start:h.end]; len(body) > 0; {
			n := bytes.IndexByte(body, '\n') + 1
			sign, line := body[0], body[1:n]
			body = body[n:]
			if len(body) > 0 && body[0] == '\\' {
				line, body = line[:len(line)-1], body[len(noNewline)+1:]
			}
			if !yield(sign, line) {
				return
			}
		}
	}
}

// isText is true for what a person can read in a JSON answer byte for byte: JSON cannot hold broken UTF-8.
func isText(line []byte) bool { return utf8.Valid(line) && bytes.IndexByte(line, 0) < 0 }

func validMode(mode string) bool { return mode == "100644" || mode == "100755" }

func validName(name string) bool {
	if len(name) > maxName || !utf8.ValidString(name) || strings.ContainsAny(name, `\"`) || strings.ContainsFunc(name, unicode.IsControl) {
		return false
	}
	for part := range strings.SplitSeq(name, "/") { // an absolute name begins with an empty part
		if part == "" || part == "." || part == ".." || isDotGit(part) {
			return false
		}
	}
	return true
}

// isDotGit also finds the spellings that macOS (invisible characters) and Windows (case, short name, stream, dots and
// spaces at the end) open as .git.
func isDotGit(part string) bool {
	part = strings.Map(func(r rune) rune {
		if invisible(r) {
			return -1
		}
		return r
	}, part)
	part, _, _ = strings.Cut(part, ":")
	part = strings.TrimRight(part, " .")
	return strings.EqualFold(part, ".git") || strings.EqualFold(part, "git~1")
}

// checkNames refuses a patch whose files would meet each other on a system that compares names loosely.
func (p *Patch) checkNames() error {
	exact, folded := map[string]bool{}, map[string]bool{}
	fold := cases.Fold()
	keys := make([]string, len(p.files))
	for i, f := range p.files {
		keys[i] = norm.NFC.String(fold.String(norm.NFD.String(f.Path)))
		code := ""
		if exact[f.Path] {
			code = CodeTwice
		} else if folded[keys[i]] {
			code = CodeCollision
		}
		if code != "" {
			return &PatchError{Code: code, Path: printable(f.Path), Line: f.line}
		}
		exact[f.Path], folded[keys[i]] = true, true
	}
	for i, f := range p.files {
		for at, c := range keys[i] {
			if c == '/' && folded[keys[i][:at]] {
				return &PatchError{Code: CodeCollision, Path: printable(f.Path), Line: f.line}
			}
		}
	}
	return nil
}

// printable shows a name that may come from anywhere: no invisible character, no broken text, not too long.
func printable(name string) string {
	if len(name) > maxName {
		name = name[:maxName]
	}
	q := strconv.QuoteToGraphic(name)
	return q[1 : len(q)-1]
}

// Files gives the files in the order of the patch.
func (p *Patch) Files() []File {
	files := make([]File, len(p.files))
	for i, f := range p.files {
		files[i] = f.File
	}
	return files
}

// Paths gives the files that are the path under or lie below it.
func (p *Patch) Paths(under string) []string {
	var paths []string
	for _, f := range p.files {
		if f.Path == under || strings.HasPrefix(f.Path, under+"/") {
			paths = append(paths, f.Path)
		}
	}
	return paths
}

// Apply gives the content of a file after the patch. There is no tolerance: old must be the very version the patch was
// made from (nil for an added file), and the result must be the one the patch names. A deleted file gives nil. An old file
// with a zero byte anywhere is refused, also where the patch does not show it or changes only the mode.
func (p *Patch) Apply(path string, old []byte) ([]byte, error) {
	refuse := func(code string) ([]byte, error) { return nil, &PatchError{Code: code, Path: printable(path)} }
	var f *patchFile
	for i := range p.files {
		if p.files[i].Path == path {
			f = &p.files[i]
		}
	}
	if f == nil {
		return refuse(CodeDiffers)
	}
	if len(old) > MaxPatch {
		return refuse(CodeTooLarge)
	}
	if bytes.IndexByte(old, 0) >= 0 {
		return refuse(CodeBinary)
	}
	if f.OldID == "" {
		return old, nil // only the mode
	}
	if f.Status == statusAdded && old != nil || f.Status != statusAdded && BlobID(old) != f.OldID {
		return refuse(CodeDiffers)
	}

	var out []byte
	rest, at, whole := old, int32(0), true
	next := func() []byte {
		n := bytes.IndexByte(rest, '\n') + 1
		if n == 0 {
			n = len(rest)
		}
		line := rest[:n]
		rest, at = rest[n:], at+1
		return line
	}
	add := func(line []byte) {
		// Nothing may follow a line without a newline: the two would become one that nobody saw.
		whole = whole && (len(out) == 0 || len(line) == 0 || out[len(out)-1] == '\n')
		out = append(out, line...)
	}
	for _, h := range f.hunks {
		for at < h.old && len(rest) > 0 {
			add(next())
		}
		if at != h.old {
			return refuse(CodeDiffers)
		}
		for sign, line := range p.lines(h) {
			if sign != '+' && !bytes.Equal(next(), line) {
				return refuse(CodeDiffers)
			}
			if sign != '-' {
				add(line)
			}
		}
	}
	add(rest)
	if len(out) > MaxPatch {
		return refuse(CodeTooLarge)
	}
	if f.Status == statusDeleted {
		if len(out) > 0 {
			return refuse(CodeDiffers)
		}
		return nil, nil
	}
	if !whole || BlobID(out) != f.NewID {
		return refuse(CodeDiffers)
	}
	return out, nil
}

// BlobID is the id that git gives to a file with this content.
func BlobID(content []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(content))
	h.Write(content)
	return hex.EncodeToString(h.Sum(nil))
}

// Digest names one change: what a person read and approved. Every part goes in with its length in front.
func Digest(repositoryID int64, task string, turn int, base string, raw []byte) string {
	h := sha256.New()
	for _, part := range [][]byte{[]byte("proxcloud-coding-change/v1"), strconv.AppendInt(nil, repositoryID, 10), []byte(task),
		strconv.AppendInt(nil, int64(turn), 10), []byte(base), raw} {
		h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(part))))
		h.Write(part)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Pack compresses a patch with gzip.
func Pack(raw []byte) ([]byte, error) {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write(raw); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// Unpack undoes Pack and stops at MaxPatch, whatever the packed text claims.
func Unpack(packed []byte) ([]byte, error) {
	r, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return nil, &PatchError{Code: CodeFormat}
	}
	raw, err := io.ReadAll(io.LimitReader(r, MaxPatch+1))
	if len(raw) > MaxPatch {
		return nil, &PatchError{Code: CodeTooLarge}
	}
	if err != nil {
		return nil, &PatchError{Code: CodeFormat}
	}
	return raw, nil
}
