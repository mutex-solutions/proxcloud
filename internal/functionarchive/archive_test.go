package functionarchive

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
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
	}{{"parent", tar.Header{Name: "repo-sha/../outside"}}, {"absolute", tar.Header{Name: "/repo-sha/file"}}, {"different root", tar.Header{Name: "another/file"}}, {"duplicate", good}, {"symlink", tar.Header{Name: "repo-sha/link", Typeflag: tar.TypeSymlink, Linkname: "api"}}, {"hardlink", tar.Header{Name: "repo-sha/link", Typeflag: tar.TypeLink, Linkname: good.Name}}, {"pipe", tar.Header{Name: "repo-sha/pipe", Typeflag: tar.TypeFifo}}} {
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
