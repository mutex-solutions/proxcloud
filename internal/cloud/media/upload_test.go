package media

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"testing"
)

const simulatedUploadID = "0123456789abcdef01234567"

func privateTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestUploadResumesAtDurableOffsetAndVerifiesISO(t *testing.T) {
	root, _, err := UploadVolume(privateTempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	iso := make([]byte, 64<<10)
	copy(iso[32769:], "CD001")
	copy(iso[len(iso)-10:], "synthetic!")
	size := int64(len(iso))
	offset := size * 9 / 10
	f, err := OpenUpload(root, simulatedUploadID, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := AppendUpload(root, f, bytes.NewReader(iso[:offset]), 0, offset, size); err != nil {
		t.Fatal(err)
	}
	if err := AppendUpload(root, f, strings.NewReader("partial"), offset, size-offset, size); !errors.Is(err, ErrChunkRead) {
		t.Fatalf("interrupted chunk: %v", err)
	}
	if f, err := OpenUpload(root, simulatedUploadID, false); !errors.Is(err, ErrState) {
		if f != nil {
			f.Close()
		}
		t.Fatalf("concurrent operation did not lose the file lock: %v", err)
	}
	if err := RemoveUpload(root, simulatedUploadID, nil); !errors.Is(err, ErrState) {
		t.Fatalf("cleanup while writing: %v", err)
	}
	if _, err := f.WriteAt([]byte("uncommitted tail"), offset); err != nil {
		t.Fatal(err)
	}
	f.Close()
	f, err = OpenUpload(root, simulatedUploadID, false)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := AppendUpload(root, f, bytes.NewReader(iso[offset:]), offset, size-offset+1, size); !errors.Is(err, ErrSize) {
		t.Fatalf("oversized remainder: %v", err)
	}
	if err := AppendUpload(root, f, bytes.NewReader(iso[offset:]), offset, size-offset, size); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(iso)
	digest := hex.EncodeToString(sum[:])
	if _, err := ValidateUpload(t.Context(), f, size, size, strings.Repeat("0", 64)); !errors.Is(err, ErrDigest) {
		t.Fatalf("mismatched digest: %v", err)
	}
	staged, err := ValidateUpload(t.Context(), f, size, size, digest)
	if err != nil || staged.Size != size || staged.SHA256 != digest {
		t.Fatalf("resumed ISO: %+v, %v", staged, err)
	}
	if _, err := ValidateUpload(t.Context(), f, size+1, size+1, digest); !errors.Is(err, ErrStageVolume) {
		t.Fatalf("short file was not refused: %v", err)
	}
	if err := RemoveUpload(root, simulatedUploadID, f); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenUpload(root, simulatedUploadID, false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging was not removed: %v", err)
	}
}

func TestUploadVolumeIdentityAndSymlinkRefusal(t *testing.T) {
	dir := privateTempDir(t)
	a, ida, err := UploadVolume(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, idb, err := UploadVolume(dir)
	if err != nil || ida == "" || ida != idb {
		t.Fatalf("identity not stable: %q %q: %v", ida, idb, err)
	}
	b.Close()
	c, idc, err := UploadVolume(privateTempDir(t))
	if err != nil || idc == ida {
		t.Fatalf("different volume considered equal: %q, %v", idc, err)
	}
	c.Close()
	name, _ := uploadName(simulatedUploadID)
	if err := a.Symlink(volumeMarker, name); err != nil {
		t.Fatal(err)
	}
	if f, err := OpenUpload(a, simulatedUploadID, true); err == nil {
		f.Close()
		t.Fatal("opened a symlink rather than refusing")
	}
	if err := RemoveUpload(a, simulatedUploadID, nil); err == nil {
		t.Fatal("removed an unverified staging name")
	}
}
