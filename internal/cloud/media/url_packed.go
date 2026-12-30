package media

import (
	"bufio"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
)

type URLCompression string

const (
	URLRaw   URLCompression = ""
	URLGzip  URLCompression = "gzip"
	URLBzip2 URLCompression = "bzip2"
)

var (
	ErrURLCompression  = errors.New("choose no compression, gzip or bzip2 for the ISO URL")
	ErrBadPackedDigest = errors.New("the packed SHA-256 requires a gzip or bzip2 URL and a 64-character hex digest")
	ErrPackedDigest    = errors.New("the compressed download SHA-256 does not match the supplied packed digest")
	ErrPackedStream    = errors.New("the compressed ISO download is incomplete or invalid for the selected format")
)

// ValidateURLCompression validates the explicit source format and checksum
// before reservation or any network reads. Raw stays the backward-compatible
// default; sniffing a body to decide its reservation would read before quota.
func ValidateURLCompression(format URLCompression, packedDigest string) error {
	switch format {
	case URLRaw, URLGzip, URLBzip2:
	default:
		return ErrURLCompression
	}
	if packedDigest != "" && (format == URLRaw || !validISODigest(packedDigest)) {
		return ErrBadPackedDigest
	}
	return nil
}

func validISODigest(digest string) bool {
	if len(digest) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

// packedBody bounds the transport independently of the expanded output.
// The source may omit or lie about its declared length. A one-byte probe
// distinguishes a complete body from an oversized one without handing extra
// bytes to the decoder or the hasher.
type packedBody struct {
	ctx       context.Context
	source    io.Reader
	remaining int64
	exact     bool
	ended     bool
}

func (r *packedBody) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if r.ended {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	if r.remaining == 0 {
		var extra [1]byte
		n, err := r.source.Read(extra[:])
		if n != 0 {
			return 0, ErrSize
		}
		if err != io.EOF {
			return 0, err
		}
		r.ended = true
		return 0, io.EOF
	}
	if int64(len(p)) > r.remaining {
		p = p[:r.remaining]
	}
	n, err := r.source.Read(p)
	r.remaining -= int64(n)
	if err == io.EOF {
		if r.exact && r.remaining != 0 {
			return n, ErrSize
		}
		r.ended = true
	}
	return n, err
}

func stagePackedISO(ctx context.Context, f *os.File, source io.Reader, format URLCompression, held, packedSize int64, digest, packedDigest string) (int64, string, error) {
	if held <= 0 || packedSize == 0 || packedSize < -1 || packedSize > held {
		return 0, "", ErrSize
	}
	packed := &packedBody{ctx: ctx, source: source, remaining: held}
	if packedSize >= 0 {
		packed.remaining, packed.exact = packedSize, true
	}
	h := sha256.New()
	// Tee before buffering/decoding so the digest covers the transport file,
	// not an unpacked prefix or any reconstructed representation.
	input := bufio.NewReader(io.TeeReader(packed, h))
	var decoded io.Reader
	switch format {
	case URLGzip:
		gz, err := gzip.NewReader(input)
		if err != nil {
			return 0, "", compressedReadError(err)
		}
		defer gz.Close() // Read to EOF below to check all member trailers.
		decoded = gz
	case URLBzip2:
		decoded = bzip2.NewReader(input)
	default:
		return 0, "", ErrURLCompression
	}
	n, sum, err := stageISO(f, packedISOReader{ctx, decoded}, held, -1, digest)
	if err != nil {
		return 0, "", err
	}
	// The decoders read through valid member trailers. Also require transport
	// EOF, with no buffered leftovers: never adopt a decoded prefix.
	if _, err := input.Peek(1); err == nil {
		return 0, "", ErrPackedStream
	} else if err != io.EOF {
		return 0, "", compressedReadError(err)
	}
	if !packed.ended || packed.exact && packed.remaining != 0 {
		return 0, "", ErrSize
	}
	if packedDigest != "" && !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), packedDigest) {
		return 0, "", ErrPackedDigest
	}
	return n, sum, nil
}

func compressedReadError(err error) error {
	switch {
	case errors.Is(err, ErrSize), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	default:
		return ErrPackedStream // don't expose decoder text or source details
	}
}

type packedISOReader struct {
	ctx context.Context
	r   io.Reader
}

func (r packedISOReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.r.Read(p)
	if err != nil && err != io.EOF {
		err = compressedReadError(err)
	}
	return n, err
}
