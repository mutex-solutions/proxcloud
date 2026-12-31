package media

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	UploadSource    = "upload"
	UploadChunkSize = 32 << 20
	UploadIdle      = 24 * time.Hour
	volumeMarker    = ".proxcloud-iso-upload-volume"
)

var ErrStageVolume = errors.New("the original private ISO staging volume is not available")

// UploadVolume opens the private staging directory and identifies the actual
// volume, not its mount path. A different pod-local disk or an unmounted PVC
// must never be mistaken for proof that the original staging file is gone.
func UploadVolume(dir string) (*os.Root, string, error) {
	root, err := openStagingDir(dir)
	if err != nil {
		return nil, "", err
	}
	id, err := uploadVolumeID(root)
	if err != nil {
		root.Close()
		return nil, "", err
	}
	return root, id, nil
}

func openStagingDir(dir string) (*os.Root, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) == "/" {
		return nil, ErrStageVolume
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, ErrStageVolume
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, ErrStageVolume
	}
	if opened, err := root.Stat("."); err != nil || !os.SameFile(info, opened) {
		root.Close()
		return nil, ErrStageVolume
	}
	return root, nil
}

// CheckStagingDir reads whether dir can be the staging directory. Unlike
// UploadVolume it writes nothing, not even the identity marker.
func CheckStagingDir(dir string) error {
	root, err := openStagingDir(dir)
	if err != nil {
		return err
	}
	return root.Close()
}

func uploadVolumeID(root *os.Root) (string, error) {
	read := func() (string, error) {
		f, err := root.OpenFile(volumeMarker, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
		if err != nil {
			return "", err
		}
		defer f.Close()
		if err := privateUploadFile(f); err != nil {
			return "", err
		}
		b, err := io.ReadAll(io.LimitReader(f, 33))
		if err != nil || !hexID(string(b), 32) {
			return "", ErrStageVolume
		}
		return string(b), nil
	}
	if id, err := read(); !errors.Is(err, os.ErrNotExist) {
		return id, err
	}
	// Publish an already synced marker without overwriting another replica's
	// marker. A crash can leave a tiny temp, but never a half-written identity.
	id := rand.Text()
	temp := volumeMarker + "-" + id
	f, err := root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	defer root.Remove(temp)
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	_, writeErr := f.WriteString(hex.EncodeToString(raw[:]))
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		return "", err
	}
	if err := root.Link(temp, volumeMarker); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	if err := syncUploadDir(root); err != nil {
		return "", err
	}
	return read()
}

func hexID(s string, length int) bool {
	if len(s) != length {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && strings.ToLower(s) == s
}

func privateUploadFile(f *os.File) error {
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0600 {
		return ErrStageVolume
	}
	return nil
}

func syncUploadDir(root *os.Root) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func uploadName(id string) (string, error) {
	if !hexID(id, 24) {
		return "", ErrState
	}
	return "pc-iso-upload-" + id, nil
}

// OpenUpload holds an additional filesystem lock until Close, so a request
// that has lost its database session cannot race another disk writer. The
// caller also holds the upload's database advisory lock for row transitions.
func OpenUpload(root *os.Root, id string, create bool) (*os.File, error) {
	name, err := uploadName(id)
	if err != nil {
		return nil, err
	}
	f, err := openStageFile(root, name, 0)
	if errors.Is(err, os.ErrNotExist) && create {
		return openStageFile(root, name, os.O_CREATE|os.O_EXCL)
	}
	return f, err
}

func openStageFile(root *os.Root, name string, flags int) (*os.File, error) {
	f, err := root.OpenFile(name, flags|os.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	if err := privateUploadFile(f); err != nil {
		f.Close()
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, ErrState
		}
		return nil, err
	}
	// Verify the name still refers to the locked inode after taking the lock.
	fi, statErr := f.Stat()
	named, nameErr := root.Lstat(name)
	if statErr != nil || nameErr != nil || !os.SameFile(fi, named) {
		f.Close()
		return nil, ErrState
	}
	return f, nil
}

// RewindUpload discards bytes written after the last committed database
// offset, and never fabricates missing bytes when the file is shorter.
func RewindUpload(f *os.File, offset int64) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if offset < 0 || fi.Size() < offset {
		return ErrStageVolume
	}
	if fi.Size() > offset {
		if err := f.Truncate(offset); err != nil {
			return err
		}
	}
	_, err = f.Seek(offset, io.SeekStart)
	return err
}

func AppendUpload(root *os.Root, f *os.File, body io.Reader, offset, chunk, size int64) error {
	if offset < 0 || offset > size || chunk <= 0 || chunk > UploadChunkSize || chunk > size-offset {
		return ErrSize
	}
	if err := RewindUpload(f, offset); err != nil {
		return err
	}
	_, err := io.CopyN(f, body, chunk)
	if err != nil {
		// The journal still points to offset. Even if truncate fails, the
		// next writer must rewind before doing any more writes.
		return errors.Join(fmt.Errorf("%w: %w", ErrChunkRead, err), f.Truncate(offset))
	}
	if err := f.Sync(); err != nil {
		return err
	}
	// Make the directory entry durable too before publishing a nonzero offset.
	if offset == 0 {
		return syncUploadDir(root)
	}
	return nil
}

var ErrChunkRead = errors.New("the ISO chunk could not be read in full")

// ValidateUpload computes the identity of the staged file without copying it.
// The same header checks used for URL imports run before any PVE upload.
func ValidateUpload(ctx context.Context, f *os.File, size, max int64, digest string) (Staged, error) {
	if size <= 0 || size > max {
		return Staged{}, ErrSize
	}
	if err := RewindUpload(f, size); err != nil {
		return Staged{}, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return Staged{}, err
	}
	prefix, err := io.ReadAll(io.LimitReader(f, 32*2048))
	if err != nil {
		return Staged{}, err
	}
	if err := checkISO(prefix); err != nil {
		return Staged{}, err
	}
	h := sha256.New()
	_, _ = h.Write(prefix)
	n, err := io.Copy(h, uploadContextReader{ctx, f})
	if err != nil {
		return Staged{}, err
	}
	if n+int64(len(prefix)) != size {
		return Staged{}, ErrSize
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if digest != "" && !strings.EqualFold(sum, digest) {
		return Staged{}, ErrDigest
	}
	_, err = f.Seek(0, io.SeekStart)
	return Staged{File: f, Size: size, SHA256: sum}, err
}

type uploadContextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r uploadContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// OpenStaged opens the whole, checked staging file of the row to read it. It takes no lock: many readers may have it open,
// and the row's StagedFor keeps it there.
func OpenStaged(root *os.Root, row Row) (*os.File, error) {
	name, err := uploadName(row.ID)
	if err != nil {
		return nil, err
	}
	if row.Source != UploadSource {
		name = "pc-iso-" + row.ID
	}
	f, err := root.OpenFile(name, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrStageVolume
	}
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil {
		err = privateUploadFile(f)
	}
	if err == nil && (row.SHA256 == "" || fi.Size() != row.Size || row.StageInode != "" && stageInode(fi) != row.StageInode) {
		err = ErrStageVolume
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// RemoveUpload requires a verified volume and a file lock when the file
// exists. Return success only after absence is durable on that volume.
func RemoveUpload(root *os.Root, id string, locked *os.File) error {
	name, err := uploadName(id)
	if err != nil {
		return err
	}
	return removeStageFile(root, name, "", locked)
}

func stageInode(fi os.FileInfo) string {
	return fmt.Sprintf("%x", fi.Sys().(*syscall.Stat_t).Ino)
}

// A URL download creates one exclusive file. A replacement at the same
// name, even a private regular file, isn't covered by its reservation.
func RemoveURLStage(root *os.Root, id, inode string) error {
	if !hexID(id, 24) || inode == "" {
		return ErrStageVolume
	}
	return removeStageFile(root, "pc-iso-"+id, inode, nil)
}

func removeStageFile(root *os.Root, name, inode string, locked *os.File) error {
	if locked == nil {
		var err error
		locked, err = openStageFile(root, name, 0)
		if errors.Is(err, os.ErrNotExist) {
			return syncUploadDir(root)
		}
		if err != nil {
			return err
		}
		defer locked.Close()
	}
	fi, err := locked.Stat()
	if err != nil {
		return err
	}
	named, err := root.Lstat(name)
	if err != nil || !os.SameFile(fi, named) || inode != "" && stageInode(fi) != inode {
		return ErrStageVolume
	}
	if err := root.Remove(name); err != nil {
		return err
	}
	// An unlinked but open inode still occupies space. Close it before the
	// caller releases the hold.
	return errors.Join(locked.Close(), syncUploadDir(root))
}
