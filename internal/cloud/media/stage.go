// Package media prepares customer installation media without mounting or running it.
package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"syscall"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/safeurl"
)

const (
	URLSource = "url"
	// MetalSource is an ISO that was fetched for the installation of one physical server. It is never in the library, never
	// goes to Proxmox, and goes away with the installation.
	MetalSource = "metal"
)

var (
	ErrSize       = errors.New("the ISO is empty, does not match its stated size, or exceeds the configured limit")
	ErrCompressed = errors.New("this file is compressed; unpack it and upload the .iso")
	ErrDisk       = errors.New("this file has a disk-image header; choose an installation ISO")
	ErrNotISO     = errors.New("this file does not contain an ISO 9660 or UDF descriptor")
	ErrStalled    = errors.New("the ISO source stopped sending data")
	ErrDigest     = errors.New("the ISO SHA-256 does not match the supplied digest")
	ErrBadDigest  = errors.New("the ISO SHA-256 must be a 64-character hex digest")
)

// Staged is a private file and its measured, uncompressed identity. Its
// reservation must remain held until cleanup has closed and removed the file.
type Staged struct {
	File   *os.File
	Size   int64
	SHA256 string
}

// Reservation records the original volume and the exclusive empty file
// before the first body byte. Release runs only after durable removal.
type Reservation func(ctx context.Context, volume, inode string, bytes int64) (release func(context.Context) error, err error)

type URLStage struct {
	Dir          string
	Filename     string // immutable reservation identity; local basename, never customer-supplied
	URL          string
	MaxBytes     int64
	Timeout      time.Duration
	Stall        time.Duration
	SHA256       string
	Compression  URLCompression
	PackedSHA256 string
	Blocked      func(netip.Addr) bool
	Reserve      Reservation
	Open         OpenURL // nil: safeurl.Open, as everywhere but in tests
}

type OpenURL func(context.Context, string, func(netip.Addr) bool) (*safeurl.Source, error)

// Stage downloads via safeurl (including redirects and checked dial addresses)
// and stages to disk. Cleanup is required even if the downstream copy fails.
func (a URLStage) Stage(ctx context.Context) (s Staged, cleanup func(context.Context) error, err error) {
	if a.Open != nil {
		return a.stage(ctx, a.Open)
	}
	return a.stage(ctx, safeurl.Open)
}

func (a URLStage) stage(ctx context.Context, open OpenURL) (Staged, func(context.Context) error, error) {
	if !filepath.IsAbs(a.Dir) || a.MaxBytes <= 0 || a.Timeout <= 0 || a.Stall <= 0 || a.Reserve == nil ||
		a.Filename == "" || a.Filename != filepath.Base(a.Filename) || a.Filename == "." || a.Filename == ".." {
		return Staged{}, nil, fmt.Errorf("invalid ISO staging configuration")
	}
	if a.SHA256 != "" && !validISODigest(a.SHA256) {
		return Staged{}, nil, ErrBadDigest
	}
	if err := ValidateURLCompression(a.Compression, a.PackedSHA256); err != nil {
		return Staged{}, nil, err
	}
	root, volume, err := UploadVolume(a.Dir)
	if err != nil {
		return Staged{}, nil, err
	}
	defer root.Close()
	ctx, cancel := context.WithTimeout(ctx, a.Timeout)
	defer cancel()
	fetchCtx, abort := context.WithCancelCause(ctx)
	defer abort(nil)
	src, err := open(fetchCtx, a.URL, a.Blocked)
	if err != nil {
		return Staged{}, nil, err
	}
	defer src.Body.Close()
	if src.Size == 0 || src.Size > a.MaxBytes || src.Size < -1 {
		return Staged{}, nil, ErrSize
	}
	held := a.MaxBytes
	if a.Compression == URLRaw && src.Size >= 0 {
		held = src.Size
	}
	f, err := openStageFile(root, a.Filename, os.O_CREATE|os.O_EXCL)
	if err != nil {
		return Staged{}, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return Staged{}, nil, err
	}
	inode := stageInode(fi)
	release, err := a.Reserve(ctx, volume, inode, held)
	if err == nil && release == nil {
		err = fmt.Errorf("the staging reservation has no cleanup")
	}
	if err != nil {
		defer f.Close()
		return Staged{}, nil, errors.Join(err, removeStageFile(root, a.Filename, inode, f))
	}
	s := Staged{File: f}
	remove := sync.OnceValue(func() error {
		defer f.Close()
		original, id, err := UploadVolume(a.Dir)
		if err != nil {
			return err
		}
		defer original.Close()
		if id != volume {
			return ErrStageVolume
		}
		return removeStageFile(original, a.Filename, inode, f)
	})
	cleanup := func(ctx context.Context) error {
		if err := remove(); err != nil {
			return err
		}
		return releaseStaging(ctx, release)
	}
	r := &stallReader{r: src.Body, timeout: a.Stall, abort: abort}
	if a.Compression == URLRaw {
		s.Size, s.SHA256, err = stageISO(f, r, held, src.Size, a.SHA256)
	} else {
		s.Size, s.SHA256, err = stagePackedISO(fetchCtx, f, r, a.Compression, held, src.Size, a.SHA256, a.PackedSHA256)
	}
	if cause := context.Cause(fetchCtx); cause != nil {
		err = cause
	}
	if err != nil {
		cleanErr := cleanup(ctx)
		if cleanErr != nil {
			return Staged{}, cleanup, errors.Join(err, cleanErr)
		}
		return Staged{}, nil, err
	}
	return s, cleanup, nil
}

func releaseStaging(ctx context.Context, release func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return release(ctx)
}

type stallReader struct {
	r       io.Reader
	timeout time.Duration
	abort   context.CancelCauseFunc
}

func (s *stallReader) Read(p []byte) (int, error) {
	t := time.AfterFunc(s.timeout, func() { s.abort(ErrStalled) })
	defer t.Stop()
	return s.r.Read(p)
}

// The reader never writes more than held, including when the source lies or
// reports no length. The first descriptors are inspected before the full copy.
func stageISO(f *os.File, body io.Reader, held, stated int64, digest string) (int64, string, error) {
	const descriptors = 32 * 2048
	if held <= 0 {
		return 0, "", ErrSize
	}
	bounded := &io.LimitedReader{R: body, N: held}
	prefix, err := io.ReadAll(io.LimitReader(bounded, descriptors))
	if err != nil {
		return 0, "", err
	}
	if err := checkISO(prefix); err != nil {
		return 0, "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.MultiReader(bytes.NewReader(prefix), bounded))
	if err != nil {
		return 0, "", err
	}
	if bounded.N == 0 {
		var extra [1]byte
		switch _, err := io.ReadFull(body, extra[:]); err {
		case io.EOF:
		case nil:
			return 0, "", ErrSize
		default:
			return 0, "", err
		}
	}
	if stated >= 0 && stated != n {
		return 0, "", ErrSize
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if digest != "" && !bytes.EqualFold([]byte(sum), []byte(digest)) {
		return 0, "", ErrDigest
	}
	if err := f.Sync(); err != nil {
		return 0, "", err
	}
	_, err = f.Seek(0, io.SeekStart)
	return n, sum, err
}

// vmdkDescriptor is what QEMU takes for a VMDK descriptor file: comment lines
// and blank lines are optional before the version.
var vmdkDescriptor = regexp.MustCompile(`^(?:#[^\n]*\n| +\r?\n|[\r\n])*version=[123]\r?\n`)

func checkISO(header []byte) error {
	for _, magic := range []string{"\x1f\x8b", "BZh", "\xfd7zXZ\x00", "PK\x03\x04", "PK\x05\x06", "PK\x07\x08"} {
		if bytes.HasPrefix(header, []byte(magic)) {
			return ErrCompressed
		}
	}
	for _, magic := range []string{"QFI\xfb", "KDMV", "COWD", "# Disk DescriptorFile", "vhdxfile", "<<< Oracle VM VirtualBox Disk Image >>>", "LUKS\xba\xbe"} {
		if bytes.HasPrefix(header, []byte(magic)) {
			return ErrDisk
		}
	}
	if vmdkDescriptor.Match(header) {
		return ErrDisk
	}
	if len(header) >= 68 && bytes.Equal(header[64:68], []byte{0x7f, 0x10, 0xda, 0xbe}) { // VDI binary signature
		return ErrDisk
	}
	const sector = 2048
	mark := func(n int) string {
		off := n*sector + 1
		if off+5 > len(header) {
			return ""
		}
		return string(header[off : off+5])
	}
	switch mark(16) {
	case "CD001":
		return nil
	case "BEA01":
		for n := 17; n < 32; n++ {
			switch mark(n) {
			case "NSR02", "NSR03":
				return nil
			case "", "TEA01":
				return ErrNotISO
			}
		}
	}
	return ErrNotISO
}

// FreeBytes returns filesystem space available to an unprivileged process.
// Keep this separate from reservations: Statfs alone omits unfilled holds.
func FreeBytes(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}
