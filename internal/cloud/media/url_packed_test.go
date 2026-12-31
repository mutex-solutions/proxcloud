package media

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/safeurl"
)

func testISOGzip(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// This bzip2 vector was generated from the same synthetic bytes as the gzip
// test. Keeping it as hex avoids a bzip2 executable, fixture file or network.
const packedBzip2Fixture = "425a6831314159265359747a61350000804dc0c00060000c0003201642008000082000314c000054a8323266a5005f813be924225ecdf99aceeaabe4483f177245385090747a6135"

func TestMediaPackedURLStagesOneVerifiedRawFile(t *testing.T) {
	raw := imageWith("CD001")
	copy(raw[len(raw)-7:], "fixture")
	bzip, err := hex.DecodeString(packedBzip2Fixture)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		format URLCompression
		body   []byte
	}{{URLGzip, testISOGzip(t, raw)}, {URLBzip2, bzip}} {
		for _, declared := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/declared=%t", tc.format, declared), func(t *testing.T) {
				dir := privateStageDir(t)
				maxBytes := int64(len(raw)) // exact cap exercises decode through the trailers at the limit
				rawSum := fmt.Sprintf("%x", sha256.Sum256(raw))
				packedSum := fmt.Sprintf("%X", sha256.Sum256(tc.body))
				held, released := false, false
				a := URLStage{Dir: dir, Filename: "iso", MaxBytes: maxBytes, Timeout: time.Second, Stall: time.Second,
					Compression: tc.format, SHA256: rawSum, PackedSHA256: packedSum,
					Reserve: func(_ context.Context, volume, inode string, size int64) (func(context.Context) error, error) {
						if volume == "" || inode == "" || size != maxBytes {
							t.Fatalf("hold %s %d, want %s %d", volume, size, dir, maxBytes)
						}
						held = true
						return func(context.Context) error {
							files, err := os.ReadDir(dir)
							if err != nil || len(files) != 1 || files[0].Name() != volumeMarker {
								t.Fatalf("staging files survived release: %v %v", files, err)
							}
							released = true
							return nil
						}, nil
					}}
				size := int64(-1)
				if declared {
					size = int64(len(tc.body))
				}
				got, cleanup, err := a.stage(t.Context(), fakePackedSource(size, checkedReader{bytes.NewReader(tc.body), func() {
					if !held || released {
						t.Fatal("packed bytes read without reservation")
					}
				}}))
				if err != nil || cleanup == nil || got.Size != int64(len(raw)) || got.SHA256 != rawSum || released {
					t.Fatalf("stage = %+v, %v; hold released=%t", got, err, released)
				}
				files, err := os.ReadDir(dir)
				if err != nil || len(files) != 2 || files[0].Name() != volumeMarker || files[1].Name() != "iso" {
					t.Fatalf("expected only the raw stage file: %v %v", files, err)
				}
				if data, err := io.ReadAll(got.File); err != nil || !bytes.Equal(data, raw) {
					t.Fatalf("staged bytes differ: size %d, %v", len(data), err)
				}
				if err := cleanup(t.Context()); err != nil || !released {
					t.Fatalf("cleanup not completed: %v, released=%t", err, released)
				}
			})
		}
	}
}

func TestMediaPackedURLRejectsWithoutPublishingPrefix(t *testing.T) {
	raw := imageWith("CD001")
	gz := testISOGzip(t, raw)
	bzip, _ := hex.DecodeString(packedBzip2Fixture)
	corrupt := bytes.Clone(gz)
	corrupt[len(corrupt)-8] ^= 1 // gzip footer CRC, after all output bytes
	oversizedInput := testISOGzip(t, nil)
	for len(oversizedInput) <= len(raw) {
		oversizedInput = append(oversizedInput, oversizedInput...)
	}
	disk := bytes.Clone(raw)
	copy(disk, "QFI\xfb")
	zip := bytes.Clone(raw)
	copy(zip, "PK\x03\x04")
	for _, tc := range []struct {
		name, rawSum, packedSum string
		format                  URLCompression
		body                    []byte
		limit, size             int64
		want                    error
	}{
		{name: "packed checksum mismatch", format: URLGzip, body: gz, packedSum: strings.Repeat("0", 64), want: ErrPackedDigest},
		{name: "raw checksum mismatch", format: URLGzip, body: gz, rawSum: strings.Repeat("0", 64), want: ErrDigest},
		{name: "gzip footer corrupt", format: URLGzip, body: corrupt, want: ErrPackedStream},
		{name: "gzip truncation", format: URLGzip, body: gz[:len(gz)-1], want: ErrPackedStream},
		{name: "gzip extra bytes", format: URLGzip, body: append(bytes.Clone(gz), 'x'), want: ErrPackedStream},
		{name: "bzip2 truncation", format: URLBzip2, body: bzip[:len(bzip)-1], want: ErrPackedStream},
		{name: "bzip2 extra bytes", format: URLBzip2, body: append(bytes.Clone(bzip), 'x', 'y'), want: ErrPackedStream},
		{name: "wrong declared compression", format: URLGzip, body: bzip, want: ErrPackedStream},
		{name: "wrong announced size short", format: URLGzip, body: gz, size: int64(len(gz) - 1), want: ErrSize},
		{name: "wrong announced size long", format: URLGzip, body: gz, size: int64(len(gz) + 1), want: ErrSize},
		{name: "gzip expansion cap", format: URLGzip, body: gz, limit: int64(len(raw) - 1), want: ErrSize},
		{name: "bzip2 expansion cap", format: URLBzip2, body: bzip, limit: int64(len(raw) - 1), want: ErrSize},
		{name: "packed source cap without declared size", format: URLGzip, body: oversizedInput, want: ErrSize},
		{name: "wrapped disk with ISO mark", format: URLGzip, body: testISOGzip(t, disk), want: ErrDisk},
		{name: "wrapped zip with ISO mark", format: URLGzip, body: testISOGzip(t, zip), want: ErrCompressed},
		{name: "packed SHA is not the raw SHA", format: URLGzip, body: gz, packedSum: fmt.Sprintf("%x", sha256.Sum256(raw)), want: ErrPackedDigest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := privateStageDir(t)
			limit := tc.limit
			if limit == 0 {
				limit = int64(len(raw))
			}
			size := tc.size
			if size == 0 {
				size = -1
			}
			released := false
			a := URLStage{Dir: dir, Filename: "iso", MaxBytes: limit, Timeout: time.Second, Stall: time.Second,
				Compression: tc.format, SHA256: tc.rawSum, PackedSHA256: tc.packedSum,
				Reserve: func(context.Context, string, string, int64) (func(context.Context) error, error) {
					return func(context.Context) error {
						if _, err := os.Stat(filepath.Join(dir, "iso")); !errors.Is(err, os.ErrNotExist) {
							t.Fatalf("release before cleanup: %v", err)
						}
						released = true
						return nil
					}, nil
				}}
			got, cleanup, err := a.stage(t.Context(), fakePackedSource(size, bytes.NewReader(tc.body)))
			if got.File != nil || got.Size != 0 || got.SHA256 != "" || cleanup != nil || !errors.Is(err, tc.want) || !released {
				t.Fatalf("got staged=%+v, err=%v, released=%t; want %v and no staged file", got, err, released, tc.want)
			}
		})
	}
}

func TestMediaPackedURLDeniedReservationDoesNotReadBody(t *testing.T) {
	a := URLStage{Dir: privateStageDir(t), Filename: "iso", MaxBytes: 1 << 20, Timeout: time.Second, Stall: time.Second,
		Compression: URLGzip, Reserve: func(context.Context, string, string, int64) (func(context.Context) error, error) {
			return nil, ErrState
		}}
	r := checkedReader{strings.NewReader("unread"), func() { t.Fatal("read source after reservation denial") }}
	if got, cleanup, err := a.stage(t.Context(), fakePackedSource(-1, r)); !errors.Is(err, ErrState) || cleanup != nil || got.File != nil {
		t.Fatalf("unexpected admission result: %+v, %v", got, err)
	}
}

func TestMediaPackedURLWritesAtMostReservedRawBytes(t *testing.T) {
	f, err := os.CreateTemp(privateStageDir(t), "iso")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	raw := imageWith("CD001")
	packed := testISOGzip(t, raw)
	held := int64(len(raw) - 1)
	if _, _, err := stagePackedISO(t.Context(), f, bytes.NewReader(packed), URLGzip, held, int64(len(packed)), "", ""); !errors.Is(err, ErrSize) {
		t.Fatalf("over-limit expansion: %v", err)
	}
	if info, err := f.Stat(); err != nil || info.Size() != held {
		t.Fatalf("raw writes did not stop at the hold: %v, %v", info, err)
	}
}

func TestMediaPackedURLUsesFetchDeadlineWhileReadingHeader(t *testing.T) {
	for _, format := range []URLCompression{URLGzip, URLBzip2} {
		t.Run(string(format), func(t *testing.T) {
			released := false
			a := URLStage{Dir: privateStageDir(t), Filename: "iso", MaxBytes: 1 << 20, Timeout: time.Second, Stall: 20 * time.Millisecond,
				Compression: format, Reserve: func(context.Context, string, string, int64) (func(context.Context) error, error) {
					return func(context.Context) error { released = true; return nil }, nil
				}}
			_, _, err := a.stage(t.Context(), func(ctx context.Context, _ string, _ func(netip.Addr) bool) (*safeurl.Source, error) {
				return &safeurl.Source{Size: -1, Body: io.NopCloser(deadlineBody{ctx: ctx, delay: time.Second})}, nil
			})
			if !errors.Is(err, ErrStalled) || !released {
				t.Fatalf("packed stall: %v, released=%t", err, released)
			}
		})
	}
}

func fakePackedSource(size int64, r io.Reader) openURL {
	return func(context.Context, string, func(netip.Addr) bool) (*safeurl.Source, error) {
		return &safeurl.Source{Size: size, Body: io.NopCloser(r)}, nil
	}
}
