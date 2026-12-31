package platformlife

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const testVaultCluster = "12345678-1234-4321-a000-123456789abc"

type fakeSnapshot []byte

func (s fakeSnapshot) Snapshot(_ context.Context, token string, _ int64, consume func(io.Reader) error) error {
	if token != "reader" {
		return errors.New("unexpected reader")
	}
	return consume(bytes.NewReader(s))
}

func snapshotArchive(t *testing.T, size int, sealed bool) fakeSnapshot {
	t.Helper()
	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.NoCompression)
	if err != nil {
		t.Fatal(err)
	}
	w := tar.NewWriter(gz)
	for _, name := range []string{"meta.json", "state.bin", "SHA256SUMS", "SHA256SUMS.sealed"} {
		if !sealed && name == "SHA256SUMS.sealed" {
			continue
		}
		data := []byte("fixture")
		if name == "state.bin" {
			data = make([]byte, size)
		}
		if err := w.WriteHeader(&tar.Header{Name: name, Size: int64(len(data)), Mode: 0600}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type snapshotStoreFake struct {
	t                                  *testing.T
	mode                               string
	id, seal                           string // empty: the fixture's
	buf                                bytes.Buffer
	path                               string
	parts                              []int
	started, aborted, completed, reads int
}

// Fake at the SDK transport boundary: no real server, account or network.
func (s *snapshotStoreFake) RoundTrip(r *http.Request) (*http.Response, error) {
	q := r.URL.Query()
	if s.path == "" {
		s.path = r.URL.Path
	}
	if r.URL.Scheme != "https" || r.URL.Host != "s3.example.invalid:9444" || r.URL.Path != s.path || !strings.HasPrefix(s.path, "/pc-vault-snapshots-"+cmp.Or(s.id, "pi-1234abcd")+"/snapshots/"+testVaultCluster+"/"+cmp.Or(s.seal, "generation-1")+"/") {
		s.t.Error("unexpected store route")
	}
	role := "write"
	if r.Method == "GET" {
		role = "read"
	}
	if !strings.Contains(r.Header.Get("Authorization"), "Credential=pc-vault-"+role+"-"+cmp.Or(s.id, "pi-1234abcd")+"/") {
		s.t.Error("wrong store principal")
	}
	if len(r.TransferEncoding) != 0 {
		s.t.Error("chunked request")
	}
	resp := &http.Response{StatusCode: 200, Header: make(http.Header), Request: r}
	body := []byte{}
	switch {
	case r.Method == "POST" && q.Has("uploads"):
		s.started++
		body = []byte(`<InitiateMultipartUploadResult><UploadId>pending</UploadId></InitiateMultipartUploadResult>`)
	case r.Method == "PUT" && q.Get("uploadId") == "pending":
		if s.mode == "upload failure" {
			return nil, errors.New("private diagnostic")
		}
		if q.Get("partNumber") != strconv.Itoa(len(s.parts)+1) {
			s.t.Error("unordered part")
		}
		n, err := io.Copy(&s.buf, r.Body)
		if err != nil || n != r.ContentLength || n <= 0 || n > vaultPartBytes {
			s.t.Error("invalid content length")
		}
		s.parts = append(s.parts, int(n))
		resp.Header.Set("ETag", `"not-a-checksum"`)
	case r.Method == "POST" && q.Get("uploadId") == "pending":
		s.completed++
		body = []byte(`<CompleteMultipartUploadResult><ETag>not-a-checksum</ETag></CompleteMultipartUploadResult>`)
		if s.mode != "unversioned" {
			resp.Header.Set("X-Amz-Version-Id", "v1")
		}
	case r.Method == "DELETE" && q.Get("uploadId") == "pending":
		s.aborted++
		resp.StatusCode = 204
	case r.Method == "GET" && q.Get("versionId") == "v1":
		s.reads++
		body = s.buf.Bytes()
		resp.Header.Set("X-Amz-Version-Id", "v1")
		switch s.mode {
		case "changed on restore":
			if s.reads == 3 {
				body = slices.Clone(body)
				body[4] ^= 1
			}
		case "wrong version":
			resp.Header.Set("X-Amz-Version-Id", "v2")
		case "different bytes":
			body = slices.Clone(body)
			body[4] ^= 1 // valid gzip, different compressed digest
		case "short":
			body = body[:len(body)-1]
		}
	default:
		s.t.Error("operation outside the restricted bucket contract")
		return nil, ErrVaultBackup
	}
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

func testVaultBackup(t *testing.T, mode string) (*VaultBackup, *snapshotStoreFake) {
	t.Helper()
	in, _ := vaultSealFixture(t)
	in.Status.StoreBootstrapDone = true
	in.Status.Vault = &VaultStatus{SealID: "generation-1"}
	in.Spec.ObjectStore.TLS = &StoreTLS{Mode: StoreTLSUpload}
	b, err := in.VaultBackupStore(S3Key{AccessKey: "pc-vault-write-" + in.ID, SecretKey: strings.Repeat("x", 32)}, S3Key{AccessKey: "pc-vault-read-" + in.ID, SecretKey: strings.Repeat("y", 32)})
	if err != nil {
		t.Fatal(err)
	}
	fake := &snapshotStoreFake{t: t, mode: mode}
	for _, client := range []*http.Client{b.writer.Options().HTTPClient.(*http.Client), b.reader.Options().HTTPClient.(*http.Client)} {
		transport := client.Transport.(*http.Transport)
		if transport.Proxy != nil || transport.TLSClientConfig.InsecureSkipVerify || transport.TLSClientConfig.ServerName != "s3.example.invalid" || client.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
			t.Fatal("wrong transport")
		}
		client.Transport = fake
	}
	return b, fake
}

func roomForSnapshot(context.Context) (VaultSpace, error) {
	return VaultSpace{Capacity: 1 << 30, Free: 1 << 29, WALReserve: 1 << 20, Budget: 1 << 28}, nil
}

func TestVaultBackupMultipartReceipt(t *testing.T) {
	b, fake := testVaultBackup(t, "")
	archive := snapshotArchive(t, vaultPartBytes, true)
	checks := 0
	m, err := b.Save(t.Context(), archive, "reader", testVaultCluster, int64(len(archive)), func(ctx context.Context) (VaultSpace, error) { checks++; return roomForSnapshot(ctx) })
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(archive)
	if !slices.Equal(fake.parts, []int{vaultPartBytes, len(archive) - vaultPartBytes}) || checks != 2 || fake.completed != 1 || fake.aborted != 0 || fake.reads != 1 {
		t.Error("incomplete multipart verification")
	}
	if m.Size != int64(len(archive)) || m.SHA256 != hex.EncodeToString(sum[:]) || m.Version != "v1" || m.InstallationID != b.id || m.ClusterID != testVaultCluster || m.SealID != b.sealID || m.Voter != "bao-"+b.id+"-0" || m.TakenAt.IsZero() || m.ServerVersion != "2.7.4" {
		t.Error("incomplete receipt")
	}
}

func TestVaultBackupFailureNeverPublishes(t *testing.T) {
	for _, mode := range []string{"empty", "overflow", "upload failure", "unversioned", "wrong version", "short", "different bytes", "unsealed", "truncated gzip", "space unavailable", "space lost"} {
		t.Run(mode, func(t *testing.T) {
			b, fake := testVaultBackup(t, mode)
			archive := snapshotArchive(t, 100, mode != "unsealed")
			if mode == "space lost" {
				archive = snapshotArchive(t, vaultPartBytes, true)
			}
			if mode == "empty" {
				archive = nil
			}
			if mode == "truncated gzip" {
				archive = archive[:len(archive)-4]
			}
			limit := int64(len(archive) + 1)
			if mode == "overflow" {
				limit -= 2
			}
			checks := 0
			m, err := b.Save(t.Context(), archive, "reader", testVaultCluster, limit, func(ctx context.Context) (VaultSpace, error) {
				checks++
				if mode == "space unavailable" || (mode == "space lost" && checks == 2) {
					return VaultSpace{}, errors.New("private diagnostic")
				}
				return roomForSnapshot(ctx)
			})
			if m != (VaultSnapshot{}) || (err != ErrVaultBackup && err != ErrVaultSpace) {
				t.Fatal("failed backup returned a receipt or raw error")
			}
			if (mode == "upload failure" || mode == "space lost") && (fake.aborted != 1 || fake.completed != 0) {
				t.Error("did not abort failed upload")
			}
			if (mode == "space unavailable" || mode == "empty" || mode == "overflow") && fake.started != 0 {
				t.Error("created multipart despite refusal")
			}
		})
	}
}

func TestVaultBackupSpace(t *testing.T) {
	s := VaultSpace{Capacity: 1000, Free: 351, WALReserve: 100, Budget: 200, Used: 99}
	if !s.fits(100, 1) || s.fits(100, 2) || s.fits(101, 1) {
		t.Error("budget or spare floor")
	}
	s.Free--
	if s.fits(100, 1) {
		t.Error("ignored in-flight part bytes when sampled physical space lagged")
	}
	s.Free = 251
	s.Capacity++
	if s.fits(0, 1) {
		t.Error("did not round safety margin up")
	}
	s.Free = 1000
	s.WALReserve = 0
	if s.fits(0, 1) {
		t.Error("unknown WAL reserve accepted")
	}
}
