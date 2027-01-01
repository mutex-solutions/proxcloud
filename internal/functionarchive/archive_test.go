package functionarchive

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func packed(t *testing.T, headers ...tar.Header) []byte {
	t.Helper()
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	w := tar.NewWriter(z)
	for _, h := range headers {
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(bytes.Repeat([]byte("x"), int(h.Size))); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}
func TestArchive(t *testing.T) {
	good := tar.Header{Name: "repo-sha/api/Dockerfile", Mode: 04755, Size: 4, Typeflag: tar.TypeReg}
	data := packed(t, good)
	dir := t.TempDir()
	if err := extract(bytes.NewReader(data), dir, "api", "Dockerfile", 1<<20, 8); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(dir, "source/api/Dockerfile"))
	if err != nil || st.Mode()&os.ModeSetuid != 0 {
		t.Fatal(st, err)
	}
	for _, tc := range []struct {
		name string
		h    tar.Header
	}{{"parent", tar.Header{Name: "repo-sha/../outside"}}, {"absolute", tar.Header{Name: "/repo-sha/file"}}, {"different root", tar.Header{Name: "another/file"}}, {"duplicate", good}, {"absolute link", tar.Header{Name: "repo-sha/link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}}, {"parent link", tar.Header{Name: "repo-sha/api/link", Typeflag: tar.TypeSymlink, Linkname: "../../outside"}}, {"root link", tar.Header{Name: "repo-sha", Typeflag: tar.TypeSymlink, Linkname: "api"}}, {"hardlink", tar.Header{Name: "repo-sha/link", Typeflag: tar.TypeLink, Linkname: good.Name}}, {"pipe", tar.Header{Name: "repo-sha/pipe", Typeflag: tar.TypeFifo}}} {
		t.Run(tc.name, func(t *testing.T) {
			if extract(bytes.NewReader(packed(t, good, tc.h)), t.TempDir(), "api", "Dockerfile", 1<<20, 8) == nil {
				t.Fatal("accepted")
			}
		})
	}
	for _, v := range []struct {
		root, file string
		limit      int64
		n          int
	}{{"", "missing", 1 << 20, 8}, {"../", "Dockerfile", 1 << 20, 8}, {"api", "Dockerfile", 512, 8}, {"api", "Dockerfile", 1 << 20, 0}} {
		if extract(bytes.NewReader(data), t.TempDir(), v.root, v.file, v.limit, v.n) == nil {
			t.Fatal(v)
		}
	}
	if extract(bytes.NewReader(data[:len(data)-4]), t.TempDir(), "api", "Dockerfile", 1<<20, 8) == nil {
		t.Fatal("accepted corrupt gzip")
	}
}

// The entries of a real archive of GitHub: a global header with the commit id, then owner-repo-sha/ with
// modes 0775 and 0664, long names as PAX records, submodules as empty directories and symbolic links.
func github(more ...tar.Header) []tar.Header {
	const top = "owner-repo-7fd1a60/"
	return append([]tar.Header{
		{Name: "pax_global_header", Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": "7fd1a60b01f91b314f59955a4e4d4e80d8edf11d"}},
		{Name: top, Typeflag: tar.TypeDir, Mode: 0775},
		{Name: top + "Dockerfile", Typeflag: tar.TypeReg, Mode: 0664, Size: 4},
		{Name: top + "run.sh", Typeflag: tar.TypeReg, Mode: 0775, Size: 4},
		{Name: top + "submodule/", Typeflag: tar.TypeDir, Mode: 0775},
		{Name: top + "docs/" + strings.Repeat("n", 200) + ".md", Typeflag: tar.TypeReg, Mode: 0664, Size: 4},
		{Name: top + `unit/dev-disk-by\x2d1.swap`, Typeflag: tar.TypeReg, Mode: 0664, Size: 4},
		{Name: top + "docs/run", Typeflag: tar.TypeSymlink, Mode: 0777, Linkname: "../run.sh"},
		{Name: top + "vendored", Typeflag: tar.TypeSymlink, Mode: 0777, Linkname: "submodule/not-in-the-archive"},
	}, more...)
}

func TestGitHubArchive(t *testing.T) {
	dir := t.TempDir()
	if err := extract(bytes.NewReader(packed(t, github()...)), dir, "", "Dockerfile", 1<<20, 20); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(filepath.Join(dir, "source/docs/run")); err != nil || st.Mode()&0111 == 0 {
		t.Fatal("link to the executable file", st, err)
	}
	for _, name := range []string{"submodule", "docs/" + strings.Repeat("n", 200) + ".md", `unit/dev-disk-by\x2d1.swap`} {
		if _, err := os.Stat(filepath.Join(dir, "source", name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "source/pax_global_header")); err == nil {
		t.Fatal("the global header became a file")
	}
}

// Each link alone looks harmless; followed together, or written through, they leave the source.
func TestArchiveLinksStayInside(t *testing.T) {
	const top = "owner-repo-7fd1a60/"
	link := func(name, target string) tar.Header {
		return tar.Header{Name: top + name, Typeflag: tar.TypeSymlink, Mode: 0777, Linkname: target}
	}
	for name, more := range map[string][]tar.Header{
		"chain":         {link("a/b/c/up", "../../.."), link("out", "a/b/c/up/../secret")},
		"write through": {link("up", ".."), {Name: top + "up/escaped", Typeflag: tar.TypeReg, Mode: 0664, Size: 4}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if extract(bytes.NewReader(packed(t, github(more...)...)), dir, "", "Dockerfile", 1<<20, 20) == nil {
				t.Fatal("accepted")
			}
			if _, err := os.Lstat(filepath.Join(dir, "escaped")); err == nil {
				t.Fatal("wrote outside the source")
			}
		})
	}
	outside := github(link("Dockerfile.link", "../Dockerfile"))
	if extract(bytes.NewReader(packed(t, outside...)), t.TempDir(), "", "Dockerfile.link", 1<<20, 20) == nil {
		t.Fatal("accepted a Dockerfile outside the source")
	}
}

// A Buildpacks source needs its context directory, never a Dockerfile; every other rule of the archive stays.
func TestBuildpacksArchive(t *testing.T) {
	const top = "owner-repo-7fd1a60/"
	source := []tar.Header{
		{Name: top + "api/package.json", Typeflag: tar.TypeReg, Mode: 0664, Size: 4},
		{Name: top + "api/start", Typeflag: tar.TypeReg, Mode: 0775, Size: 4},
		{Name: top + "api/current", Typeflag: tar.TypeSymlink, Mode: 0777, Linkname: "start"},
		{Name: top + "file", Typeflag: tar.TypeReg, Mode: 0664, Size: 4},
		{Name: top + "latest", Typeflag: tar.TypeSymlink, Mode: 0777, Linkname: "api"},
	}
	stage := func(dir, rootDir string, more ...tar.Header) error {
		return extract(bytes.NewReader(packed(t, append(source[:len(source):len(source)], more...)...)), dir, rootDir, "", 1<<20, 20)
	}
	for _, rootDir := range []string{"", "api"} {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0775|os.ModeSetgid); err != nil { // as a volume with fsGroup
			t.Fatal(err)
		}
		if err := stage(dir, rootDir); err != nil {
			t.Fatal(rootDir, err)
		}
		if to, err := os.Readlink(filepath.Join(dir, "source/api/current")); err != nil || to != "start" {
			t.Fatal(to, err)
		}
		for name, want := range map[string]os.FileMode{"api": 0755, "api/start": 0755, "api/package.json": 0644} {
			if st, err := os.Stat(filepath.Join(dir, "source", name)); err != nil || st.Mode()&(os.ModePerm|os.ModeSetgid) != want {
				t.Fatal(name, st, err)
			}
		}
	}
	for _, rootDir := range []string{"missing", "file", "latest", "../", "/api", "."} {
		if stage(t.TempDir(), rootDir) == nil {
			t.Fatal("accepted context", rootDir)
		}
	}
	for _, more := range []tar.Header{
		{Name: top + "out", Typeflag: tar.TypeSymlink, Mode: 0777, Linkname: "../.."},
		{Name: top + "hard", Typeflag: tar.TypeLink, Linkname: top + "file"},
	} {
		if stage(t.TempDir(), "", more) == nil {
			t.Fatal("accepted", more.Name)
		}
	}
	link := "https://codeload.github.com/owner/repo/legacy.tar.gz/commit"
	if err := Fetch(t.Context(), link, t.TempDir(), "", ""); err != invalid {
		t.Fatal("a Dockerfile build started without a Dockerfile path", err)
	}
	if FetchBuildpacks(t.Context(), "https://example.org/file", t.TempDir(), "") != invalid {
		t.Fatal("accepted another source host")
	}
}
func TestArchiveURL(t *testing.T) {
	if !ValidURL("https://codeload.github.com/owner/repo/legacy.tar.gz/commit?token=fixture") {
		t.Fatal("valid URL rejected")
	}
	for _, url := range []string{"http://codeload.github.com/file", "https://codeload.github.com:443/file", "https://example.org/file", "https://other@codeload.github.com/file", "https://codeload.github.com/file#fragment"} {
		if ValidURL(url) {
			t.Fatal(url)
		}
	}
}
