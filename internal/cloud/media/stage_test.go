package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/safeurl"
)

func imageWith(marks ...string) []byte {
	p := make([]byte, 70<<10)
	for i, mark := range marks {
		copy(p[(16+i)*2048+1:], mark)
	}
	return p
}

func TestMediaHeadersAndMeasuredDigest(t *testing.T) {
	disk := imageWith("CD001")
	copy(disk, "QFI\xfb")
	compressed := imageWith("CD001")
	copy(compressed, "\x1f\x8b")
	vmdk := func(head string) []byte { b := imageWith("CD001"); copy(b, head); return b }
	for _, tc := range []struct {
		name string
		body []byte
		want error
	}{{"ISO9660", imageWith("CD001"), nil}, {"UDF", imageWith("BEA01", "BOOT2", "NSR03"), nil},
		{"not UDF", imageWith("BEA01", "TEA01", "NSR03"), ErrNotISO}, {"conflicting markers", disk, ErrDisk},
		{"bare VMDK descriptor", vmdk("version=1\nCID=1\n"), ErrDisk}, {"VMDK after comment and blank lines", vmdk("# x\r\n  \r\n\nversion=3\r\n"), ErrDisk},
		{"text that is no VMDK", vmdk("# x\nversion=10\n"), nil},
		{"compressed", compressed, ErrCompressed}, {"truncated", []byte("CD001"), ErrNotISO}} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := os.CreateTemp(t.TempDir(), "iso")
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			n, digest, err := stageISO(f, bytes.NewReader(tc.body), int64(len(tc.body)), int64(len(tc.body)), "")
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if err == nil && (n != int64(len(tc.body)) || digest != fmt.Sprintf("%x", sha256.Sum256(tc.body))) {
				t.Fatalf("wrong size/digest: %d %s", n, digest)
			}
		})
	}
}

type checkedReader struct {
	io.Reader
	before func()
}

func (c checkedReader) Read(p []byte) (int, error) { c.before(); return c.Reader.Read(p) }

func TestMediaStageHoldsBeforeReadingAndRemovesBeforeReleasing(t *testing.T) {
	dir := privateStageDir(t)
	body := imageWith("CD001")
	for _, size := range []int64{int64(len(body)), -1} {
		for _, reject := range []bool{false, true} {
			var reserved, released, read bool
			max := int64(len(body) + 1)
			file := "pc-iso-test"
			a := URLStage{Dir: dir, Filename: file, MaxBytes: max, Timeout: time.Second, Stall: time.Second}
			a.Reserve = func(_ context.Context, volume, inode string, bytes int64) (func(context.Context) error, error) {
				want := size
				if want < 0 {
					want = max
				}
				if volume == "" || inode == "" || bytes != want || read {
					t.Fatalf("reservation: %s %d, read=%v", volume, bytes, read)
				}
				if reject {
					return nil, ErrState
				}
				reserved = true
				return func(ctx context.Context) error {
					if _, err := os.Stat(filepath.Join(dir, file)); !errors.Is(err, os.ErrNotExist) || ctx.Err() != nil {
						t.Fatalf("released before removing the file: %v, ctx %v", err, ctx.Err())
					}
					released = true
					return nil
				}, nil
			}
			got, cleanup, err := a.stage(t.Context(), func(context.Context, string, func(netip.Addr) bool) (*safeurl.Source, error) {
				r := checkedReader{Reader: bytes.NewReader(body), before: func() {
					read = true
					if !reserved || reject {
						t.Fatal("source read before reservation")
					}
				}}
				return &safeurl.Source{Size: size, Body: io.NopCloser(r)}, nil
			})
			if reject {
				if !errors.Is(err, ErrState) || read || cleanup != nil {
					t.Fatalf("denied reservation: %v, read=%v", err, read)
				}
				continue
			}
			if err != nil || got.Size != int64(len(body)) || released || !read {
				t.Fatalf("stage result: %#v %v, released=%v, read=%v", got, err, released, read)
			}
			if err := cleanup(t.Context()); err != nil || !released {
				t.Fatalf("cleanup: %v, released=%v", err, released)
			}
		}
	}
}

func TestMediaOversizeNeverWritesPastReservation(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	body := imageWith("CD001")
	held := int64(len(body) - 9)
	if _, _, err := stageISO(f, bytes.NewReader(body), held, -1, ""); !errors.Is(err, ErrSize) {
		t.Fatalf("oversize accepted: %v", err)
	}
	info, err := f.Stat()
	if err != nil || info.Size() > held {
		t.Fatalf("reserved %d, file stat: %+v %v", held, info, err)
	}
}

type deadlineBody struct {
	ctx   context.Context
	delay time.Duration
}

func privateStageDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func (b deadlineBody) Read(p []byte) (int, error) {
	t := time.NewTimer(b.delay)
	defer t.Stop()
	select {
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	case <-t.C:
		p[0] = 1
		return 1, nil
	}
}

func TestMediaFetchHasStallAndTotalDeadline(t *testing.T) {
	for _, tc := range []struct {
		name        string
		stall, drip time.Duration
		want        error
	}{{"stall", 30 * time.Millisecond, time.Second, ErrStalled}, {"trickle", 250 * time.Millisecond, time.Millisecond, context.DeadlineExceeded}} {
		t.Run(tc.name, func(t *testing.T) {
			released := false
			a := URLStage{Dir: privateStageDir(t), Filename: "iso", MaxBytes: 1 << 20, Timeout: 150 * time.Millisecond, Stall: tc.stall,
				Reserve: func(context.Context, string, string, int64) (func(context.Context) error, error) {
					return func(ctx context.Context) error { released = true; return ctx.Err() }, nil
				}}
			_, _, err := a.stage(t.Context(), func(ctx context.Context, _ string, _ func(netip.Addr) bool) (*safeurl.Source, error) {
				return &safeurl.Source{Size: -1, Body: io.NopCloser(deadlineBody{ctx: ctx, delay: tc.drip})}, nil
			})
			if !errors.Is(err, tc.want) || !released {
				t.Fatalf("got %v, want %v, released=%v", err, tc.want, released)
			}
		})
	}
}

func TestURLStageCleanupRequiresOriginalLockedFile(t *testing.T) {
	dir := privateStageDir(t)
	name := "pc-iso-" + simulatedUploadID
	var inode, volume string
	a := URLStage{Dir: dir, Filename: name, MaxBytes: 1 << 20, Timeout: time.Second, Stall: time.Second,
		Reserve: func(_ context.Context, v, i string, _ int64) (func(context.Context) error, error) {
			volume, inode = v, i
			return func(context.Context) error { t.Fatal("unexpected request cleanup"); return nil }, nil
		}}
	root, v, err := UploadVolume(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	assertLocked := func() {
		t.Helper()
		if err := RemoveURLStage(root, simulatedUploadID, inode); !errors.Is(err, ErrState) {
			t.Fatalf("removed active stage: %v", err)
		}
	}
	body := checkedReader{bytes.NewReader(imageWith("CD001")), assertLocked}
	s, _, err := a.stage(t.Context(), fakePackedSource(-1, body))
	if err != nil || v != volume {
		t.Fatal("stage or volume journal failed", err)
	}
	assertLocked() // the provider push still needs the staged file
	s.File.Close() // process lost before its cleanup callback
	if err := root.Rename(name, "original"); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile(name, []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveURLStage(root, simulatedUploadID, inode); !errors.Is(err, ErrStageVolume) {
		t.Fatalf("removed replacement: %v", err)
	}
	if err := root.Rename(name, "other"); err != nil {
		t.Fatal(err)
	}
	if err := root.Rename("original", name); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := RemoveURLStage(root, simulatedUploadID, inode); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := root.Stat(name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stage not removed: %v", err)
	}
	if b, err := root.ReadFile("other"); err != nil || string(b) != "other" {
		t.Fatal("other file touched", err)
	}
}
