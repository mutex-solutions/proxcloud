package platformlife

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

const (
	vaultPartBytes   = 8 << 20
	vaultMaxSnapshot = 10000 * int64(vaultPartBytes)
)

var (
	ErrVaultBackup = errors.New("vault: snapshot transfer or verification failed")
	ErrVaultSpace  = errors.New("vault: insufficient or unknown backup capacity")
	vaultClusterID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// VaultSnapshot is a receipt for a version that was read back, not proof of
// recovery. The lifecycle owner must store it outside the bucket. No fields
// are derived from an untrusted object name, response body or ETag.
type VaultSnapshot struct {
	InstallationID string                `json:"installationId"`
	ClusterID      string                `json:"clusterId"`
	SealID         string                `json:"sealId"`
	ServerVersion  string                `json:"serverVersion"`
	Voter          string                `json:"voter"`           // the active one
	Voters         [vaultHAVoters]string `json:"voters,omitzero"` // all, only with three
	TakenAt        time.Time             `json:"takenAt"`
	Object         string                `json:"object"`
	Version        string                `json:"version"`
	Size           int64                 `json:"size"`
	SHA256         string                `json:"sha256"`
	Control        vault.RecoveryControl `json:"control,omitzero"`
}

// VaultSpace describes one fresh observation, including other workloads and
// unfinished uploads. Used excludes this operation's parts, counted separately
// even when the backing store's usage metrics lag. All quantities are bytes.
type VaultSpace struct {
	Capacity, Free, WALReserve int64
	Budget, Used               int64
}

func (s VaultSpace) fits(written, next int64) bool {
	if s.Capacity <= 0 || s.Free <= 0 || s.Free > s.Capacity || s.WALReserve <= 0 || s.Budget <= 0 || s.Budget > s.Capacity || s.Used < 0 || s.Used > s.Budget || written < 0 || next <= 0 {
		return false
	}
	// Round 15% up without overflowing multiplication.
	spare := s.Capacity/100*15 + (s.Capacity%100*15+99)/100
	return s.Free >= spare && s.Free-spare >= s.WALReserve && next <= s.Free-spare-s.WALReserve-written && next <= s.Budget-s.Used-written
}

type snapshotSource interface {
	Snapshot(context.Context, string, int64, func(io.Reader) error) error
}

// VaultBackup uses two independent scoped SDK clients. There is no automatic
// use of store roots, database accounts or environment credentials.
type VaultBackup struct {
	id, sealID     string
	writer, reader *s3.Client
	recoveryDir    string // operator mount for isolated restores only
}

func vaultBucket(id string) string { return "pc-vault-snapshots-" + id }

// VaultBackupStore only constructs the data path. Provisioning, maintenance
// scheduling and serialization across replicas remain outside this operation.
func (in *Installation) VaultBackupStore(writer, reader S3Key) (*VaultBackup, error) {
	s := in.Spec.ObjectStore
	if !vaultInstallationID.MatchString(in.ID) || in.Status.Vault == nil || !vaultSealID.MatchString(in.Status.Vault.SealID) || !s.enabled() || !in.Status.StoreBootstrapDone ||
		!storeGatewayHost.MatchString(s.Host) || len(s.Host) > 253 || writer.AccessKey != "pc-vault-write-"+in.ID || reader.AccessKey != "pc-vault-read-"+in.ID ||
		writer.SecretKey == reader.SecretKey || len(writer.SecretKey) < 32 || len(reader.SecretKey) < 32 {
		return nil, ErrVaultBackup
	}
	ip, err := netip.ParseAddr(s.GatewayIP)
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || ip.As4()[0] == 0 || ip.As4()[0] >= 224 {
		return nil, ErrVaultBackup
	}
	var roots *x509.CertPool
	if ca := in.storeTrustBundle(); ca != "" {
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM([]byte(ca)) {
			return nil, ErrVaultBackup
		}
	} else if s.storeTLSMode() == StoreTLSInternal {
		return nil, ErrVaultBackup
	}
	endpoint := fmt.Sprintf("https://%s:%d", s.Host, storeAdminInternalPort)
	addr := netip.AddrPortFrom(ip, storeAdminInternalPort).String()
	client := func(k S3Key) *s3.Client {
		dial := &net.Dialer{Timeout: 5 * time.Second}
		h := &http.Client{Timeout: 30 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport: &http.Transport{DisableCompression: true, IdleConnTimeout: 60 * time.Second, ResponseHeaderTimeout: 60 * time.Second, TLSHandshakeTimeout: 5 * time.Second,
				TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, ServerName: s.Host, RootCAs: roots},
				DialContext:     func(ctx context.Context, _, _ string) (net.Conn, error) { return dial.DialContext(ctx, "tcp", addr) },
			},
		}
		return s3.New(s3.Options{BaseEndpoint: aws.String(endpoint), Region: storeRegion, UsePathStyle: true, HTTPClient: h,
			Credentials: credentials.NewStaticCredentialsProvider(k.AccessKey, k.SecretKey, ""), RetryMaxAttempts: 1,
			RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired, ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired})
	}
	return &VaultBackup{id: in.ID, sealID: in.Status.Vault.SealID, writer: client(writer), reader: client(reader),
		recoveryDir: "/var/lib/proxcloud/vault-recovery/" + in.ID}, nil
}

// Save publishes nothing on failure. The caller must have checked live
// cluster identity, voter state and pin and hold the installation's backup lock.
func (b *VaultBackup) Save(ctx context.Context, source snapshotSource, readerToken, clusterID string, maxBytes int64, space func(context.Context) (VaultSpace, error)) (VaultSnapshot, error) {
	if source == nil || readerToken == "" {
		return VaultSnapshot{}, ErrVaultBackup
	}
	return b.saveStream(ctx, func(ctx context.Context, limit int64, consume func(io.Reader) error) error {
		return source.Snapshot(ctx, readerToken, limit, consume)
	}, clusterID, vaultPeers{Voter: vaultNames{id: b.id}.pod(0)}, maxBytes, space, vault.RecoveryControl{}, nil)
}

func (b *VaultBackup) saveStream(ctx context.Context, stream func(context.Context, int64, func(io.Reader) error) error, clusterID string, peers vaultPeers, maxBytes int64, space func(context.Context) (VaultSpace, error), control vault.RecoveryControl, record func(context.Context, VaultSnapshot) error) (VaultSnapshot, error) {
	if b == nil || b.writer == nil || b.reader == nil || b.writer == b.reader || stream == nil || !vaultClusterID.MatchString(clusterID) || maxBytes < 1 || maxBytes > vaultMaxSnapshot || space == nil {
		return VaultSnapshot{}, ErrVaultBackup
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Minute)
	defer cancel()
	stamp := time.Now().UTC()
	var run [16]byte
	rand.Read(run[:])
	m := VaultSnapshot{InstallationID: b.id, SealID: b.sealID, ClusterID: clusterID, TakenAt: stamp, Control: control, ServerVersion: vault.ServerVersion, Voter: peers.Voter, Voters: peers.Voters}
	m.Object = "snapshots/" + clusterID + "/" + b.sealID + "/" + stamp.Format("20060102T150405Z") + "-" + hex.EncodeToString(run[:]) + ".snap"
	err := stream(ctx, maxBytes, func(stream io.Reader) error {
		return b.upload(ctx, &m, stream, maxBytes, space, record)
	})
	if err != nil {
		if errors.Is(err, ErrVaultSpace) || errors.Is(err, ErrVaultJobsState) || errors.Is(err, ErrVaultRetention) {
			return VaultSnapshot{}, err
		}
		return VaultSnapshot{}, ErrVaultBackup
	}
	if m.Version == "" || m.Size == 0 || b.verifyStored(ctx, m, maxBytes) != nil {
		return VaultSnapshot{}, ErrVaultBackup
	}
	return m, nil
}

func (b *VaultBackup) upload(ctx context.Context, m *VaultSnapshot, src io.Reader, limit int64, space func(context.Context) (VaultSpace, error), record func(context.Context, VaultSnapshot) error) error {
	bucket := vaultBucket(b.id)
	var uploadID *string
	defer func() {
		if uploadID != nil {
			cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer stop()
			_, _ = b.writer.AbortMultipartUpload(cleanup, &s3.AbortMultipartUploadInput{Bucket: &bucket, Key: &m.Object, UploadId: uploadID})
		}
	}()
	var parts []types.CompletedPart
	hash := sha256.New()
	buf := make([]byte, min(limit+1, int64(vaultPartBytes)))
	defer clear(buf)
	for {
		n, err := io.ReadFull(src, buf[:min(int64(len(buf)), limit-m.Size+1)])
		if err == io.EOF {
			break
		}
		if err != nil && err != io.ErrUnexpectedEOF || int64(n) > limit-m.Size || len(parts) >= 10000 {
			return ErrVaultBackup
		}
		room, err := space(ctx)
		if err != nil || !room.fits(m.Size, int64(n)) {
			return ErrVaultSpace
		}
		if uploadID == nil {
			// Reserve the exact random key before S3 can create an upload.
			if record != nil {
				if err := record(ctx, *m); err != nil {
					return err
				}
			}
			up, err := b.writer.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: &bucket, Key: &m.Object, ContentType: aws.String("application/gzip")})
			if err != nil || aws.ToString(up.UploadId) == "" {
				return ErrVaultBackup
			}
			uploadID = up.UploadId
		}
		num := int32(len(parts) + 1)
		part, err := b.writer.UploadPart(ctx, &s3.UploadPartInput{Bucket: &bucket, Key: &m.Object, UploadId: uploadID, PartNumber: &num, ContentLength: aws.Int64(int64(n)), Body: bytes.NewReader(buf[:n])})
		if err != nil || aws.ToString(part.ETag) == "" {
			return ErrVaultBackup
		}
		parts = append(parts, types.CompletedPart{PartNumber: &num, ETag: part.ETag})
		hash.Write(buf[:n])
		m.Size += int64(n)
	}
	if uploadID == nil {
		return ErrVaultBackup
	}
	done, err := b.writer.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: &bucket, Key: &m.Object, UploadId: uploadID, MultipartUpload: &types.CompletedMultipartUpload{Parts: parts}})
	if err != nil {
		return ErrVaultBackup
	}
	uploadID = nil
	m.Version = aws.ToString(done.VersionId)
	if m.Version == "" || m.Version == "null" || len(m.Version) > 1024 {
		return ErrVaultBackup
	}
	m.SHA256 = hex.EncodeToString(hash.Sum(nil))
	// Record ownership of this exact version even if readback fails.
	if record != nil {
		return record(ctx, *m)
	}
	return nil
}

func (b *VaultBackup) storedVersion(ctx context.Context, m VaultSnapshot) (io.ReadCloser, error) {
	get, err := b.reader.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(vaultBucket(b.id)), Key: &m.Object, VersionId: &m.Version})
	if err != nil || get.Body == nil {
		return nil, ErrVaultBackup
	}
	if aws.ToString(get.VersionId) != m.Version || aws.ToInt64(get.ContentLength) != m.Size {
		get.Body.Close()
		return nil, ErrVaultBackup
	}
	return get.Body, nil
}

// holds: the store still has exactly this copy, by version and length.
func (b *VaultBackup) holds(ctx context.Context, m VaultSnapshot) bool {
	data, err := b.storedVersion(ctx, m)
	return err == nil && data.Close() == nil
}

func (b *VaultBackup) verifyStored(ctx context.Context, m VaultSnapshot, maxBytes int64) error {
	data, err := b.storedVersion(ctx, m)
	if err != nil {
		return err
	}
	defer data.Close()
	return verifyVaultArchive(data, m, maxBytes)
}

// Verify compressed bytes as well as the pinned archive's structure. Never
// extract files to disk. Only OpenBao can authenticate the sealed sums during
// normal restore; a storage receipt alone cannot establish recoverability.
func verifyVaultArchive(src io.Reader, m VaultSnapshot, maxBytes int64) error {
	hash := sha256.New()
	bounded := &io.LimitedReader{R: src, N: m.Size + 1}
	compressed := io.TeeReader(bounded, hash)
	gz, err := gzip.NewReader(compressed)
	if err != nil {
		return ErrVaultBackup
	}
	defer gz.Close()
	// Limit decompression independently of the compressed size.
	plain := &io.LimitedReader{R: gz, N: maxBytes + (1 << 20)}
	archive := tar.NewReader(plain)
	required := map[string]bool{"meta.json": true, "state.bin": true, "SHA256SUMS": true, "SHA256SUMS.sealed": true}
	for len(required) > 0 {
		header, err := archive.Next()
		if err != nil || header.Typeflag != tar.TypeReg || !required[header.Name] || header.Size <= 0 || header.Size > maxBytes {
			return ErrVaultBackup
		}
		delete(required, header.Name)
		if _, err := io.Copy(io.Discard, archive); err != nil {
			return ErrVaultBackup
		}
	}
	if _, err := archive.Next(); err != io.EOF {
		return ErrVaultBackup
	}
	if n, err := io.Copy(io.Discard, plain); err != nil || n != 0 || plain.N <= 0 || bounded.N != 1 || hex.EncodeToString(hash.Sum(nil)) != m.SHA256 {
		return ErrVaultBackup
	}
	return nil
}
