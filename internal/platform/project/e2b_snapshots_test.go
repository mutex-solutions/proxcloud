package project

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
)

// A capture cut anywhere must be caught, a whole one not; the size counted is the archive's (it is billed).
func TestCheckLayer(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := strings.Repeat("x", 100_000)
	_ = tw.WriteHeader(&tar.Header{Name: "home/user/a", Mode: 0o644, Size: int64(len(body))})
	_, _ = tw.Write([]byte(body))
	_ = tw.Close()
	_ = gz.Close()
	whole := buf.Bytes()
	if n, err := checkLayer(bytes.NewReader(whole), maxSnapshotBytes); err != nil || n != int64(len(whole)) {
		t.Fatalf("whole archive: %d of %d, %v", n, len(whole), err)
	}
	for _, n := range []int{0, 5, len(whole) / 2, len(whole) - 4, len(whole) - 1} {
		if _, err := checkLayer(bytes.NewReader(whole[:n]), maxSnapshotBytes); err == nil {
			t.Errorf("cut at %d of %d: accepted", n, len(whole))
		}
	}
	if _, err := checkLayer(strings.NewReader("not a gzip stream"), maxSnapshotBytes); err == nil {
		t.Error("plain bytes accepted")
	}
}

// What a layer unpacks to is counted, not what it weighs as an archive: a small one that unpacks past the limit is
// refused with words for the project, by its files' sizes and by its own bytes.
func TestCheckLayerRefusesALargeUnpackedSize(t *testing.T) {
	archive := func(write func(tw *tar.Writer)) []byte {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		write(tw)
		_ = tw.Close()
		_ = gz.Close()
		return buf.Bytes()
	}
	files := func(n, size int) []byte {
		return archive(func(tw *tar.Writer) {
			for range n {
				_ = tw.WriteHeader(&tar.Header{Name: "home/user/zeros", Mode: 0o644, Size: int64(size)})
				_, _ = tw.Write(make([]byte, size))
			}
		})
	}
	const limit = 1 << 20
	for name, c := range map[string]struct {
		layer []byte
		want  error
	}{
		"under the limit":    {files(2, 400<<10), nil},
		"one file over":      {files(1, limit+1), errSnapshotTooLarge},
		"files over as one":  {files(3, 400<<10), errSnapshotTooLarge},
		"only empty entries": {files(3000, 0), errSnapshotTooLarge},
	} {
		if len(c.layer) > limit/4 {
			t.Fatalf("%s: the archive itself has %d bytes", name, len(c.layer))
		}
		if _, err := checkLayer(bytes.NewReader(c.layer), limit); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	// Nor may the archive itself be larger, whatever it unpacks to: the bucket stores it as it comes.
	var empty bytes.Buffer
	_ = gzip.NewWriter(&empty).Close()
	if n, err := checkLayer(io.MultiReader(bytes.NewReader(files(1, 10)), bytes.NewReader(bytes.Repeat(empty.Bytes(), limit/empty.Len()+1))), limit); !errors.Is(err, errSnapshotTooLarge) {
		t.Errorf("an archive of %d bytes that unpacks to nothing more: %v", n, err)
	}
	if code, msg := e2bError(errSnapshotTooLarge); code != 400 || !strings.Contains(msg, "20 GiB") {
		t.Errorf("answer: %d %q", code, msg)
	}
}

// Ready snapshot history is retained as an artifact root, like ordinary templates;
// changing the default tag is not an explicit reference-aware history deletion.
func TestTrimBuildsSnapshot(t *testing.T) {
	mk := func(kind string) *sandboxTemplateDoc {
		return &sandboxTemplateDoc{Kind: kind, Tags: map[string]string{"default": "b2"}, Builds: []templateBuild{
			{BuildID: "b1", Status: sandbox.BuildReady}, {BuildID: "b2", Status: sandbox.BuildReady},
			{BuildID: "b3", Status: sandbox.BuildError}, {BuildID: "b4", Status: sandbox.BuildBuilding}}}
	}
	s := mk("snapshot")
	trimBuilds(s)
	if len(s.Builds) != 4 || s.Builds[0].BuildID != "b1" {
		t.Fatalf("snapshot kept %+v", s.Builds)
	}
	tp := mk("")
	trimBuilds(tp)
	if len(tp.Builds) != 4 {
		t.Fatalf("template kept %+v", tp.Builds)
	}
}
