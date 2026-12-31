package media

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"io"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/safeurl"
)

func TestStageCatalogRequiresBothDigestsAndPublisherSignature(t *testing.T) {
	raw := imageWith("CD001")
	packed := testISOGzip(t, raw)
	rawSum, packedSum := sha256.Sum256(raw), sha256.Sum256(packed)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, rawSum[:])
	if err != nil {
		t.Fatal(err)
	}
	good := catalogRelease{Name: "fixture.iso", SourceURL: "https://example.invalid/dvd.iso.gz", SignatureURL: "https://example.invalid/dvd.iso.sig",
		Compression: URLGzip, RawBytes: int64(len(raw)), LicenceRevision: "fixture-v1", SignatureRequired: true,
		RawSHA256: hex.EncodeToString(rawSum[:]), PackedSHA256: hex.EncodeToString(packedSum[:]),
		PublicKey: string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))}
	for _, tc := range []struct {
		name string
		want error
	}{
		{"valid", nil}, {"packed mismatch", ErrPackedDigest}, {"raw mismatch", ErrDigest},
		{"missing signature", ErrCatalogSignature}, {"bad signature", ErrCatalogSignature},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pin := good
			if tc.want == ErrDigest {
				pin.RawSHA256 = strings.Repeat("0", 64)
			}
			if tc.want == ErrPackedDigest {
				pin.PackedSHA256 = strings.Repeat("0", 64)
			}
			dir := privateStageDir(t)
			held := false
			a := URLStage{Dir: dir, Filename: "fixture", URL: "http://not-the-pin.invalid", MaxBytes: 1 << 20,
				SHA256: "not-the-pin", Timeout: 3 * time.Second, Stall: time.Second,
				Reserve: func(_ context.Context, volume, inode string, size int64) (func(context.Context) error, error) {
					if volume == "" || inode == "" || size != pin.RawBytes {
						t.Fatalf("reservation = %q %q %d", volume, inode, size)
					}
					held = true
					return func(context.Context) error { held = false; return nil }, nil
				}}
			open := func(_ context.Context, url string, _ func(netip.Addr) bool) (*safeurl.Source, error) {
				body := packed
				switch url {
				case pin.SourceURL:
				case pin.SignatureURL:
					if !held || tc.want == ErrDigest || tc.want == ErrPackedDigest {
						t.Fatal("signature requested before staged digest validation")
					}
					if tc.name == "missing signature" {
						return nil, errors.New("not found")
					}
					signature := bytes.Clone(sig)
					if tc.name == "bad signature" {
						signature[0] ^= 1
					}
					body = []byte(base64.StdEncoding.EncodeToString(signature) + "\n")
				default:
					t.Fatalf("unexpected fetch %q", url)
				}
				return &safeurl.Source{Body: io.NopCloser(bytes.NewReader(body)), Size: int64(len(body))}, nil
			}
			staged, p, cleanup, err := pin.stage(t.Context(), "fixture", a, open)
			if !errors.Is(err, tc.want) {
				t.Fatalf("stage error = %v; want %v", err, tc.want)
			}
			if err != nil {
				if staged.File != nil || p != nil || cleanup != nil || held {
					t.Fatal("refused artifact remained staged or acquired provenance")
				}
			} else {
				want := CatalogProvenance{"fixture", pin.SourceURL, pin.PackedSHA256, pin.LicenceRevision, true}
				if p == nil || *p != want || staged.SHA256 != pin.RawSHA256 || !held {
					t.Fatalf("unexpected staged artifact: %+v %+v", staged, p)
				}
				got, err := io.ReadAll(staged.File)
				if err != nil || !bytes.Equal(got, raw) {
					t.Fatalf("wrong staged data: %d bytes, %v", len(got), err)
				}
				if err := cleanup(t.Context()); err != nil || held {
					t.Fatalf("cleanup: %v, held=%v", err, held)
				}
			}
			if files, err := os.ReadDir(dir); err != nil || len(files) != 1 || files[0].Name() != volumeMarker {
				t.Fatalf("staging files after cleanup: %v, %v", files, err)
			}
		})
	}
	if staged, p, cleanup, err := StageCatalog(t.Context(), "unknown-release", URLStage{}); !errors.Is(err, ErrNotFound) || staged.File != nil || p != nil || cleanup != nil {
		t.Fatalf("unknown release unexpectedly staged: %+v %+v %v", staged, p, err)
	}
}

func TestApprovedOPNsenseDVDSignature(t *testing.T) {
	// https://pkg.opnsense.org/releases/26.7/OPNsense-26.7-dvd-amd64.iso.sig
	const publisherSignature = `HtPqajWK0zVgTM1HJf/uLx52FAf7wnN49yTvDgzPMpJFsbKEuVEQzmBwnOfPE1Wy
1rildu21DEeJcOsBqYZ63Rzp61RdKIkv4iSoWNKHQjVlrSniZB9cg4qCGV2nADZL
kqO6D3E5at65akB3NO05Qb3Sp1Zt7Npo35k4fokjrTmMCJLr30Ik4BSFXWfgRCrb
CRBm29lTzNuln6wn5NMnA0xPkW8wAJhJChfxXg29nu6kdP8Y3EDSbkJ5qXVxcqX3
esGpxbilX07siCpu6eosLzVRX81/ke9IYzwJubi4zomEzwY6oyN2wTv6D7AVd8oQ
G0gHPLZCldC4iNkyrkdNw/dzIiNcVUU3b1hTAKpquzmK4faKlJpVxYoCHFHElfyd
mtQRXzqq01cIQqm5B0N4K0cU8xdrmbVnyI7hP0pgkdxEuKb/hQUBK22n9wPUoApc
cPajFOgPc3ODJUHP9iibIJM1yMqe6MHi09E/nJ0yMwE9RCJeJiOqgZQn4omq7mIm
T3CJV8A9f1+kiLGtqhVR+2nKCMLqFMhNkmSuWGdCU0JIB2ySYUqy6aM3bk0cMjrZ
Mrtn5YC044lDIDQoFO6IYtHVt8vbk0eN6eY4r1lA7jBkFOWSc5BCe03q6AZGeudz
ye/gTsPd2OYDmZBpWibUIV1+ZNMwxkxQIQvBZIJ7368=
`
	pin := catalogReleases["opnsense-26.7-dvd-amd64"]
	open := func(_ context.Context, url string, _ func(netip.Addr) bool) (*safeurl.Source, error) {
		if url != "https://pkg.opnsense.org/releases/26.7/OPNsense-26.7-dvd-amd64.iso.sig" {
			t.Fatalf("signature source changed: %s", url)
		}
		return &safeurl.Source{Size: int64(len(publisherSignature)), Body: io.NopCloser(strings.NewReader(publisherSignature))}, nil
	}
	if !pin.SignatureRequired || !pin.verifySignature(t.Context(), URLStage{Stall: time.Second}, pin.RawSHA256, open) {
		t.Fatal("publisher's signature does not validate the pinned DVD digest")
	}
}
