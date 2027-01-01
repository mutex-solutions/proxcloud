package coding

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

type tree map[string]string // path → content; a path that ends in * is executable

func write(t testing.TB, dir string, files tree) {
	t.Helper()
	for name, content := range files {
		name, x := strings.CutSuffix(name, "*")
		path, mode := filepath.Join(dir, name), os.FileMode(0o644)
		if x {
			mode = 0o755
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
}

func git(t testing.TB, dir string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "core.quotePath=false", "-c", "core.autocrlf=false",
		"-c", "user.name=a", "-c", "user.email=a@example.com"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, stderr.String())
	}
	return out
}

// gitDiff makes the patch from before to after as the sandbox does.
func gitDiff(t testing.TB, before, after tree) (dir string, patch []byte) {
	t.Helper()
	dir = t.TempDir()
	git(t, dir, "init", "-q")
	write(t, dir, before)
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "--allow-empty", "-m", "base")
	git(t, dir, "rm", "-rfq", "--ignore-unmatch", ".")
	write(t, dir, after)
	git(t, dir, "add", "-A")
	return dir, git(t, dir, "diff", "--cached", "--no-renames", "--no-color", "--no-ext-diff", "--no-textconv", "--full-index", "HEAD")
}

func numbered(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "func line%d() {\n", i)
	}
	return b.String()
}

// rewrite writes a patch again from what was understood of it.
func rewrite(p *Patch) []byte {
	var b bytes.Buffer
	span := func(before, n int) string {
		switch n {
		case 0:
			return fmt.Sprintf("%d,0", before)
		case 1:
			return fmt.Sprint(before + 1)
		}
		return fmt.Sprintf("%d,%d", before+1, n)
	}
	for _, f := range p.files {
		fmt.Fprintf(&b, "diff --git a/%s b/%s\n", f.Path, f.Path)
		suffix := ""
		switch {
		case f.Status == "added":
			fmt.Fprintf(&b, "new file mode %s\n", f.NewMode)
		case f.Status == "deleted":
			fmt.Fprintf(&b, "deleted file mode %s\n", f.OldMode)
		case f.OldMode != f.NewMode:
			fmt.Fprintf(&b, "old mode %s\nnew mode %s\n", f.OldMode, f.NewMode)
		default:
			suffix = " " + f.OldMode
		}
		if f.OldID != "" {
			fmt.Fprintf(&b, "index %s..%s%s\n", f.OldID, f.NewID, suffix)
		}
		if len(f.hunks) > 0 {
			tab, from, to := "", "a/"+f.Path, "b/"+f.Path
			if strings.Contains(f.Path, " ") {
				tab = "\t"
			}
			from, to = from+tab, to+tab
			if f.Status == "added" {
				from = "/dev/null"
			}
			if f.Status == "deleted" {
				to = "/dev/null"
			}
			fmt.Fprintf(&b, "--- %s\n+++ %s\n", from, to)
		}
		for _, h := range f.hunks {
			var old, new int
			var body bytes.Buffer
			for sign, line := range p.lines(h) {
				if sign != '+' {
					old++
				}
				if sign != '-' {
					new++
				}
				body.WriteByte(sign)
				body.Write(line)
				if !bytes.HasSuffix(line, []byte("\n")) {
					body.WriteString("\n\\ No newline at end of file\n")
				}
			}
			header := p.raw[bytes.LastIndexByte(p.raw[:h.start-1], '\n')+1 : h.start]
			_, heading, _ := bytes.Cut(header[2:], []byte("@@"))
			fmt.Fprintf(&b, "@@ -%s +%s @@%s%s", span(int(h.old), old), span(int(h.new), new), heading, body.Bytes())
		}
	}
	return b.Bytes()
}

// survivesJSON: a person reads the patch out of a JSON answer, so it must come through that unchanged.
func survivesJSON(t testing.TB, raw []byte) bool {
	t.Helper()
	text, err := json.Marshal(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	var back string
	if err := json.Unmarshal(text, &back); err != nil {
		t.Fatal(err)
	}
	return back == string(raw)
}

func TestPatchesOfRealGit(t *testing.T) {
	long := numbered(60)
	cases := map[string]struct{ before, after tree }{
		"nothing":                {tree{"a": "1\n"}, tree{"a": "1\n"}},
		"added":                  {tree{}, tree{"dir/new.txt": "1\n2\n"}},
		"added executable":       {tree{}, tree{"run.sh*": "#!/bin/sh\n"}},
		"added empty":            {tree{}, tree{"empty": ""}},
		"deleted":                {tree{"a": "1\n2\n", "b": "1\n"}, tree{"b": "1\n"}},
		"deleted empty":          {tree{"a": ""}, tree{}},
		"changed in two places":  {tree{"a": long}, tree{"a": strings.Replace(strings.Replace(long, "line5()", "x()", 1), "func line40() {\n", "", 1)}},
		"emptied":                {tree{"a": "1\n"}, tree{"a": ""}},
		"filled":                 {tree{"a": ""}, tree{"a": "1\n"}},
		"only the mode":          {tree{"a": "1\n"}, tree{"a*": "1\n"}},
		"mode and content":       {tree{"a*": "1\n"}, tree{"a": "2\n"}},
		"no newline before":      {tree{"a": "1\n2"}, tree{"a": "1\n2\n"}},
		"no newline after":       {tree{"a": "1\n2\n"}, tree{"a": "1\n2"}},
		"no newline on both":     {tree{"a": "1\n2\n3"}, tree{"a": "0\n2\n3"}},
		"no newline, new end":    {tree{"a": "1\n2"}, tree{"a": "1\n2\n3"}},
		"carriage returns":       {tree{"a": "1\r\n2\r\n3\r\n"}, tree{"a": "1\r\n2\n3\r\n"}},
		"space and umlaut":       {tree{"mit ä/b c": "1\n"}, tree{"mit ä/b c": "2\n", "ü": "1\n", "x b/x": "1\n"}},
		"line of 1 MiB":          {tree{"a": strings.Repeat("x", 1<<20) + "\nb\n"}, tree{"a": strings.Repeat("x", 1<<20) + "\nc\n" + strings.Repeat("y", 1<<20)}},
		"lines like headers":     {tree{"a": "-- a/x\n@@ -1 +1 @@\n"}, tree{"a": "++ b/x\ndiff --git a/a b/a\n\\ No newline at end of file\n\n"}},
		"long umlauts behind @@": {tree{"a": "func " + strings.Repeat("ä", 60) + "\n" + strings.Repeat(" 1\n", 9)}, tree{"a": "func " + strings.Repeat("ä", 60) + "\n" + strings.Repeat(" 1\n", 9) + " 2\n"}},
		"many at once":           {tree{"a": "1\n", "b": "1\n", "c": "1\n"}, tree{"b": "2\n", "c*": "1\n", "d": "1\n"}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dir, raw := gitDiff(t, c.before, c.after)
			p, err := ParsePatch(raw)
			if err != nil {
				t.Fatalf("%v\n%.2000s", err, raw)
			}
			if !survivesJSON(t, raw) {
				t.Fatal("the patch is another one after JSON")
			}
			if again := rewrite(p); !bytes.Equal(again, raw) {
				t.Fatalf("written again:\n%.2000s\nwant:\n%.2000s", again, raw)
			}
			have := maps.Clone(c.before)
			for _, f := range p.Files() {
				var old []byte
				oldKey, newKey := f.Path, f.Path
				if f.OldMode == "100755" {
					oldKey += "*"
				}
				if f.NewMode == "100755" {
					newKey += "*"
				}
				if f.Status != "added" {
					content, ok := have[oldKey]
					if !ok {
						t.Fatalf("%+v: no such file before", f)
					}
					old = []byte(content)
				}
				out, err := p.Apply(f.Path, old)
				if err != nil {
					t.Fatalf("%s: %v", f.Path, err)
				}
				delete(have, oldKey)
				if f.Status == "deleted" {
					if out != nil || f.NewMode != "" || f.NewID != zeroID {
						t.Fatalf("%+v gave %d bytes", f, len(out))
					}
					continue
				}
				have[newKey] = string(out)
				if id := strings.TrimSpace(string(git(t, dir, "hash-object", "--no-filters", f.Path))); id != BlobID(out) || f.NewID != "" && id != f.NewID {
					t.Fatalf("%s: id %s, git has %s", f.Path, BlobID(out), id)
				}
			}
			if !maps.Equal(have, c.after) {
				t.Fatal("the applied patch is not what git has")
			}
		})
	}
}

func TestFileCounts(t *testing.T) {
	_, raw := gitDiff(t, tree{"a": "1\n2\n3\n", "gone": "1\n"}, tree{"a": "1\nx\ny\n3\n", ".github/workflows/ci.yml": "on: push\n", ".github/workflows.md": "1\n"})
	p, err := ParsePatch(raw)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range p.Files() {
		got = append(got, fmt.Sprintf("%s %s +%d -%d", f.Path, f.Status, f.Added, f.Deleted))
	}
	want := []string{".github/workflows.md added +1 -0", ".github/workflows/ci.yml added +1 -0", "a changed +2 -1", "gone deleted +0 -1"}
	if !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
	if got := p.Paths(".github/workflows"); !slices.Equal(got, []string{".github/workflows/ci.yml"}) {
		t.Fatalf("%q", got)
	}
}

const (
	id1 = "d00491fd7e5bb6fa28c517a0bb32b8b506539d4d" // "1\n"
	id2 = "0cfbf08886fca9a91cb753ec8734c84fcbe52c9f" // "2\n"
)

// change is a good patch of one file from "1\n" to "2\n".
func change(path string) string {
	tab := ""
	if strings.Contains(path, " ") {
		tab = "\t"
	}
	return "diff --git a/" + path + " b/" + path + "\nindex " + id1 + ".." + id2 + " 100644\n--- a/" + path + tab + "\n+++ b/" + path + tab + "\n@@ -1 +1 @@\n-1\n+2\n"
}

func added(path, mode string) string {
	return "diff --git a/" + path + " b/" + path + "\nnew file mode " + mode + "\nindex " + zeroID + ".." + id1 + "\n--- /dev/null\n+++ b/" + path + "\n@@ -0,0 +1 @@\n+1\n"
}

// refusals are made by hand: git does not write them, or writes them for things that are not allowed.
func refusals() map[string]struct{ code, patch string } {
	good := change("f")
	with := func(old, new string) string {
		if !strings.Contains(good, old) {
			panic(old)
		}
		return strings.Replace(good, old, new, 1)
	}
	head := with("@@ -1 +1 @@\n-1\n+2\n", "")
	many := ""
	for i := range MaxFiles + 1 {
		many += change(fmt.Sprint("f", i))
	}
	return map[string]struct{ code, patch string }{
		"binary":                    {CodeBinary, "diff --git a/f b/f\nindex " + id1 + ".." + id2 + " 100644\nBinary files a/f and b/f differ\n"},
		"binary patch":              {CodeBinary, "diff --git a/f b/f\nindex " + id1 + ".." + id2 + " 100644\nGIT binary patch\nliteral 1\n"},
		"zero byte":                 {CodeBinary, with("+2\n", "+2\x00\n")},
		"broken text added":         {CodeBinary, with("+2\n", "+caf\xe9\n")},
		"broken text deleted":       {CodeBinary, with("-1\n", "-caf\xe9\n")},
		"broken text as context":    {CodeBinary, with("@@ -1 +1 @@\n", "@@ -1,2 +1,2 @@\n caf\xe9\n")},
		"broken text behind a hunk": {CodeBinary, with("+1 @@", "+1 @@ caf\xe9")},
		"blank new mode":            {CodeMode, "diff --git a/f b/f\nold mode 100644\nnew mode \n"},
		"blank old mode":            {CodeMode, "diff --git a/f b/f\nold mode \nnew mode 100644\n"},
		"blank mode on an add":      {CodeMode, added("f", "")},
		"blank mode, mode in index": {CodeMode, strings.Replace(added("f", ""), id1+"\n", id1+" 100644\n", 1)},
		"blank mode on a delete":    {CodeMode, "diff --git a/f b/f\ndeleted file mode \nindex " + id1 + ".." + zeroID + " 100644\n--- a/f\n+++ /dev/null\n@@ -1 +0,0 @@\n-1\n"},
		"mode twice on an add":      {CodeFormat, strings.Replace(added("f", "100644"), id1+"\n", id1+" 100644\n", 1)},
		"link":                      {CodeMode, added("f", "120000")},
		"submodule":                 {CodeMode, with("100644", "160000")},
		"group writable":            {CodeMode, added("f", "100664")},
		"mode change to a link":     {CodeMode, "diff --git a/f b/f\nold mode 100644\nnew mode 120000\n"},
		"quoted name":               {CodeName, "diff --git \"a/f\\tx\" \"b/f\\tx\"\nold mode 100644\nnew mode 100755\n"},
		"quote in the name":         {CodeName, change(`f"x`)},
		"control character":         {CodeName, change("f\x1bx")},
		"C1 control character":      {CodeName, change("f\u0085x")},
		"broken name":               {CodeName, change("f\xffx")},
		"absolute":                  {CodeName, change("/etc/passwd")},
		"empty name":                {CodeName, change("")},
		"empty part":                {CodeName, change("a//b")},
		"dot":                       {CodeName, change("a/./b")},
		"dot dot":                   {CodeName, change("../b")},
		"backslash":                 {CodeName, change(`a\b`)},
		".git":                      {CodeName, change(".git/config")},
		".GIT below":                {CodeName, change("sub/.GiT/hooks/x")},
		"short name of .git":        {CodeName, change("GIT~1/config")},
		".git with a dot":           {CodeName, change(".git. ./config")},
		".git as a stream":          {CodeName, change(".git::$INDEX_ALLOCATION/config")},
		".git with a joiner":        {CodeName, change(".g\u200cit/config")},
		"long name":                 {CodeName, change(strings.Repeat("x", 1025))},
		"case":                      {CodeCollision, change("README") + change("readme")},
		"sharp s":                   {CodeCollision, change("STRASSE") + change("straße")},
		"two forms of an umlaut":    {CodeCollision, change("a\u0308") + change("ä")},
		"file as directory":         {CodeCollision, change("a") + change("A/b/c")},
		"directory first":           {CodeCollision, change("a/b/c") + change("a/b")},
		"twice":                     {CodeTwice, good + change("g") + good},
		"too many":                  {CodeTooMany, many},
		"too large":                 {CodeTooLarge, good + strings.Repeat("x", MaxPatch)},
		"text before":               {CodeFormat, "hello\n" + good},
		"text between":              {CodeFormat, good + "hello\n" + change("g")},
		"text after":                {CodeFormat, good + "hello\n"},
		"empty line after":          {CodeFormat, good + "\n"},
		"no last newline":           {CodeFormat, strings.TrimSuffix(good, "\n")},
		"cut in the middle":         {CodeFormat, strings.TrimSuffix(good, "+2\n")},
		"no hunk":                   {CodeFormat, head},
		"only a header":             {CodeFormat, "diff --git a/f b/f\n"},
		"rename":                    {CodeFormat, "diff --git a/f b/g\nsimilarity index 100%\nrename from f\nrename to g\n"},
		"two names":                 {CodeFormat, with("diff --git a/f b/f", "diff --git a/f b/g")},
		"another file in +++":       {CodeFormat, with("+++ b/f", "+++ b/g")},
		"another file in ---":       {CodeFormat, with("--- a/f", "--- a/g")},
		"missing side on a change":  {CodeFormat, with("--- a/f", "--- /dev/null")},
		"existing side on an add":   {CodeFormat, strings.Replace(added("f", "100644"), "--- /dev/null", "--- a/f", 1)},
		"tab after a plain name":    {CodeFormat, with("+++ b/f", "+++ b/f\t")},
		"short ids":                 {CodeFormat, with(id1, id1[:7])},
		"same ids":                  {CodeFormat, with(id1, id2)},
		"zero id on a change":       {CodeFormat, with(id1, zeroID)},
		"old id on an add":          {CodeFormat, strings.Replace(added("f", "100644"), zeroID, id2, 1)},
		"no mode":                   {CodeFormat, with(" 100644", "")},
		"two modes":                 {CodeFormat, with("index ", "old mode 100644\nnew mode 100755\nindex ")},
		"same mode twice":           {CodeFormat, "diff --git a/f b/f\nold mode 100644\nnew mode 100644\n"},
		"half a mode change":        {CodeFormat, "diff --git a/f b/f\nold mode 100644\n" + change("g")},
		"more lines than counted":   {CodeFormat, with("+2\n", "+2\n+3\n")},
		"fewer lines than counted":  {CodeFormat, with("+1 @@", "+1,2 @@") + change("g")},
		"count of 1":                {CodeFormat, with("-1 +1", "-1,1 +1")},
		"zero in front":             {CodeFormat, with("-1 +1", "-01 +1")},
		"huge count":                {CodeFormat, with("-1 +1", "-1,99999999999999999999 +1")},
		"line zero":                 {CodeFormat, with("-1 +1", "-0 +0")},
		"shifted":                   {CodeFormat, with("-1 +1", "-1 +3")},
		"nothing changed":           {CodeFormat, with("-1\n+2\n", " 1\n")},
		"unknown sign":              {CodeFormat, with("+2\n", "*2\n")},
		"line without a sign":       {CodeFormat, with("-1\n+2\n", "\n")},
		"old lines on an add":       {CodeFormat, strings.Replace(added("f", "100644"), "@@ -0,0 +1 @@\n", "@@ -1 +1 @@\n-0\n", 1)},
		"lines in an empty file":    {CodeFormat, strings.Replace(added("f", "100644"), id1, emptyID, 1)},
		"overlapping hunks":         {CodeFormat, with("@@ -1 +1 @@\n-1\n+2\n", "@@ -1,2 +1,2 @@\n-1\n+2\n 3\n@@ -2 +2 @@\n-3\n+4\n")},
		"hunks in the wrong order":  {CodeFormat, with("@@ -1 +1 @@\n-1\n+2\n", "@@ -9 +9 @@\n-1\n+2\n@@ -2 +2 @@\n-3\n+4\n")},
		"line after the end":        {CodeFormat, with("@@ -1 +1 @@\n-1\n+2\n", "@@ -1 +1,2 @@\n-1\n+2\n\\ No newline at end of file\n+3\n")},
		"hunk after the end":        {CodeFormat, with("+2\n", "+2\n\\ No newline at end of file\n@@ -9 +9 @@\n-1\n+2\n")},
		"hunks that touch":          {CodeFormat, good + "@@ -2 +2 @@\n-3\n+4\n"},
		"old line after the end":    {CodeFormat, with("@@ -1 +1 @@\n-1\n", "@@ -1,2 +1 @@\n-1\n\\ No newline at end of file\n-2\n")},
		"end without a line":        {CodeFormat, with("+2\n", "+\n\\ No newline at end of file\n")},
		"two ends":                  {CodeFormat, with("+2\n", "+2\n\\ No newline at end of file\n\\ No newline at end of file\n")},
		"another text for the end":  {CodeFormat, with("+2\n", "+2\n\\ no newline\n")},
		"long text behind the hunk": {CodeFormat, with("+1 @@", "+1 @@ "+strings.Repeat("x", 81))},
	}
}

func TestRefusedPatches(t *testing.T) {
	for _, good := range []string{"", change("f"), change("f x"), added("f", "100755"), change("a") + change("a.b"), change(".github/x") + change(".gitignore") + change("...")} {
		if _, err := ParsePatch([]byte(good)); err != nil {
			t.Fatalf("%v:\n%s", err, good)
		}
	}
	for name, c := range refusals() {
		t.Run(name, func(t *testing.T) {
			p, err := ParsePatch([]byte(c.patch))
			var refused *PatchError
			if p != nil || !errors.As(err, &refused) || refused.Code != c.code {
				t.Fatalf("got %v, want %s", err, c.code)
			}
			if c.code != CodeFormat && c.code != CodeTooLarge && c.code != CodeTooMany && name != "empty name" && refused.Path == "" {
				t.Fatal("the file is not named")
			}
			if strings.ContainsAny(err.Error(), "\x00\x1b\n\xff") || strings.Contains(err.Error(), "hello") {
				t.Fatalf("error holds a raw text: %q", err)
			}
		})
	}
	_, err := ParsePatch([]byte("diff --git \"a/\\303\\274\\n\" \"b/\\303\\274\\n\"\n"))
	if err == nil || err.Error() != `patch refused: name in ü\n at line 1` {
		t.Fatalf("%v", err)
	}
}

func TestApplyHasNoTolerance(t *testing.T) {
	apply := func(patch, old string) error {
		t.Helper()
		p, err := ParsePatch([]byte(patch))
		if err != nil {
			t.Fatal(err)
		}
		_, err = p.Apply("f", []byte(old))
		return err
	}
	if err := apply(change("f"), "1\n"); err != nil {
		t.Fatal(err)
	}
	ids := func(old, new string) *strings.Replacer {
		return strings.NewReplacer(id1, BlobID([]byte(old)), id2, BlobID([]byte(new)))
	}
	hunk := func(s string) *strings.Replacer { return strings.NewReplacer("@@ -1 +1 @@\n-1\n+2\n", s) }
	for name, c := range map[string]struct{ patch, old string }{
		"another version":              {change("f"), "1\n\n"},
		"another old id":               {strings.Replace(change("f"), id1, BlobID([]byte("3\n")), 1), "1\n"},
		"another new id":               {strings.Replace(change("f"), id2, BlobID([]byte("3\n")), 1), "1\n"},
		"deleted line is another":      {ids("3\n", "2\n").Replace(change("f")), "3\n"},
		"context is another":           {ids("1\n3\n", "2\n4\n").Replace(hunk("@@ -1,2 +1,2 @@\n-1\n+2\n 4\n").Replace(change("f"))), "1\n3\n"},
		"one line further down":        {ids("0\n1\n", "0\n2\n").Replace(change("f")), "0\n1\n"},
		"behind the end":               {ids("1\n", "1\n2\n").Replace(hunk("@@ -5,0 +6 @@\n+2\n").Replace(change("f"))), "1\n"},
		"newline is missing there":     {ids("1", "2\n").Replace(change("f")), "1"},
		"text goes on behind the end":  {ids("1\n3\n", "23\n").Replace(hunk("@@ -1 +1 @@\n-1\n+2\n\\ No newline at end of file\n").Replace(change("f"))), "1\n3\n"},
		"deleted file is not read out": {"diff --git a/f b/f\ndeleted file mode 100644\nindex " + BlobID([]byte("1\n3\n")) + ".." + zeroID + "\n--- a/f\n+++ /dev/null\n@@ -1 +0,0 @@\n-1\n", "1\n3\n"},
		"added file exists":            {added("f", "100644"), ""},
		"not in the patch":             {change("g"), "1\n"},
	} {
		var refused *PatchError
		if err := apply(c.patch, c.old); !errors.As(err, &refused) || refused.Code != CodeDiffers {
			t.Errorf("%s: %v", name, err)
		}
	}

	big := strings.Repeat("x", MaxPatch-1) + "\n"
	grow := ids(big, "2\n"+big).Replace(hunk("@@ -0,0 +1 @@\n+2\n").Replace(change("f")))
	var refused *PatchError
	for _, old := range []string{big, big + "y"} {
		if err := apply(grow, old); !errors.As(err, &refused) || refused.Code != CodeTooLarge {
			t.Errorf("%d bytes: %v", len(old), err)
		}
	}
}

// git looks for a zero byte only in the first 8,000 bytes, and not at all when nothing but the mode changes.
func TestApplyRefusesAZeroByteThatThePatchDoesNotShow(t *testing.T) {
	tail := strings.Repeat("line\n", 4000) + "\x00\n"
	for name, c := range map[string]struct{ before, after tree }{
		"only the mode":  {tree{"f": "1\x00\n"}, tree{"f*": "1\x00\n"}},
		"unchanged tail": {tree{"f": "1\n" + tail}, tree{"f": "2\n" + tail}},
	} {
		_, raw := gitDiff(t, c.before, c.after)
		p, err := ParsePatch(raw)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var refused *PatchError
		if out, err := p.Apply("f", []byte(c.before["f"])); out != nil || !errors.As(err, &refused) || refused.Code != CodeBinary || refused.Path != "f" {
			t.Errorf("%s: %d bytes, %v", name, len(out), err)
		}
	}
}

func TestPackAndUnpack(t *testing.T) {
	for _, raw := range []string{"", change("f"), strings.Repeat("x", MaxPatch)} {
		packed, err := Pack([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := Unpack(packed); err != nil || string(got) != raw {
			t.Fatalf("%d bytes came back as %d: %v", len(raw), len(got), err)
		}
	}
	bomb, err := Pack(make([]byte, 64<<20))
	if err != nil {
		t.Fatal(err)
	}
	good, _ := Pack([]byte("good"))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, err := Unpack(bomb); err == nil {
		t.Fatal("the bomb was unpacked")
	}
	if runtime.ReadMemStats(&after); after.TotalAlloc-before.TotalAlloc > 32<<20 {
		t.Fatalf("the bomb took %d bytes", after.TotalAlloc-before.TotalAlloc)
	}
	for code, packed := range map[string][][]byte{
		CodeTooLarge: {bomb, slices.Concat(bomb, bomb)},
		CodeFormat:   {nil, []byte("no gzip"), good[:len(good)-3], append(slices.Clone(good), "rest"...)},
	} {
		for _, p := range packed {
			var refused *PatchError
			if raw, err := Unpack(p); raw != nil || !errors.As(err, &refused) || refused.Code != code {
				t.Errorf("%d bytes: %v, want %s", len(p), err, code)
			}
		}
	}
}

func TestDigestHoldsEveryPart(t *testing.T) {
	seen := map[string]bool{}
	for _, d := range []string{
		Digest(1, "task", 1, "base", []byte("raw")), Digest(2, "task", 1, "base", []byte("raw")), Digest(1, "tasks", 1, "base", []byte("raw")),
		Digest(1, "task", 2, "base", []byte("raw")), Digest(1, "task", 1, "other", []byte("raw")), Digest(1, "task", 1, "base", []byte("row")),
		Digest(1, "task", 1, "baser", []byte("aw")), Digest(11, "task", 1, "base", []byte("raw")), Digest(1, "task", 11, "base", []byte("raw")),
		Digest(1, "task1", 1, "base", []byte("raw")),
	} {
		if len(d) != 64 || seen[d] {
			t.Fatalf("digest %q came twice", d)
		}
		seen[d] = true
	}
	if Digest(1, "task", 1, "base", []byte("raw")) != Digest(1, "task", 1, "base", []byte("raw")) {
		t.Fatal("not stable")
	}
}

func FuzzParsePatch(f *testing.F) {
	for _, c := range refusals() {
		if len(c.patch) < 10000 {
			f.Add([]byte(c.patch))
		}
	}
	f.Add([]byte(change("f") + added("g", "100755") + change("with space")))
	f.Add([]byte("diff --git a/f b/f\nold mode 100644\nnew mode 100755\n"))
	f.Fuzz(func(t *testing.T, raw []byte) {
		p, err := ParsePatch(raw)
		if err != nil {
			_ = err.Error()
			return
		}
		if !survivesJSON(t, raw) {
			t.Fatalf("accepted, but JSON changes it:\n%q", raw)
		}
		if again := rewrite(p); !bytes.Equal(again, raw) {
			t.Fatalf("accepted:\n%q\nunderstood:\n%q", raw, again)
		}
		p.Warnings()
		for _, file := range p.Files() {
			for _, old := range [][]byte{nil, []byte("1\n"), raw} {
				if out, err := p.Apply(file.Path, old); err == nil && file.Status != "deleted" && file.NewID != "" && BlobID(out) != file.NewID {
					t.Fatal("applied to something else")
				}
			}
		}
	})
}
