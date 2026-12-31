package media

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/safeurl"
)

var ErrCatalogSignature = errors.New("the catalog ISO publisher signature could not be verified")

// StageCatalog takes only a release ID and the site's staging settings. The
// pinned source and both digests always replace any values in the URL stage.
func StageCatalog(ctx context.Context, id string, a URLStage) (Staged, *CatalogProvenance, func(context.Context) error, error) {
	pin, ok := catalogReleases[id]
	if !ok {
		return Staged{}, nil, nil, ErrNotFound
	}
	return pin.stage(ctx, id, a, safeurl.OpenPinnedHTTPS)
}

func (p catalogRelease) stage(ctx context.Context, id string, a URLStage, open OpenURL) (Staged, *CatalogProvenance, func(context.Context) error, error) {
	if !strings.HasPrefix(p.SourceURL, "https://") || p.Name == "" || p.LicenceRevision == "" ||
		!validISODigest(p.PackedSHA256) || !validISODigest(p.RawSHA256) || p.Compression == URLRaw {
		return Staged{}, nil, nil, ErrCatalogUnverified
	}
	if p.SignatureRequired && (!strings.HasPrefix(p.SignatureURL, "https://") || p.PublicKey == "") {
		return Staged{}, nil, nil, ErrCatalogSignature
	}
	if p.RawBytes > 0 {
		a.MaxBytes = min(a.MaxBytes, p.RawBytes)
	}
	a.URL, a.SHA256, a.PackedSHA256, a.Compression = p.SourceURL, p.RawSHA256, p.PackedSHA256, p.Compression
	ctx, cancel := context.WithTimeout(ctx, a.Timeout)
	defer cancel()
	staged, cleanup, err := a.stage(ctx, open)
	if err != nil {
		return Staged{}, nil, cleanup, err
	}
	if p.SignatureRequired && !p.verifySignature(ctx, a, staged.SHA256, open) {
		if err := cleanup(ctx); err != nil {
			return Staged{}, nil, cleanup, errors.Join(ErrCatalogSignature, err)
		}
		return Staged{}, nil, nil, ErrCatalogSignature
	}
	return staged, &CatalogProvenance{ReleaseID: id, SourceURL: p.SourceURL, PackedSHA256: p.PackedSHA256,
		LicenceRevision: p.LicenceRevision, SignatureVerified: p.SignatureRequired}, cleanup, nil
}

// OPNsense publishes a base64-encoded OpenSSL SHA-256 signature of the raw ISO.
// The digest comes from the private staging write, not from the mirror's key,
// its checksum response, or an operator's assertion.
func (p catalogRelease) verifySignature(ctx context.Context, a URLStage, rawDigest string, open OpenURL) bool {
	block, rest := pem.Decode([]byte(p.PublicKey))
	if block == nil || block.Type != "PUBLIC KEY" || len(rest) != 0 {
		return false
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	pub, ok := key.(*rsa.PublicKey)
	if err != nil || !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, min(a.Stall, 30*time.Second))
	defer cancel()
	src, err := open(ctx, p.SignatureURL, a.Blocked)
	if err != nil {
		return false
	}
	defer src.Body.Close()
	const maxSignature = 4096
	text, err := io.ReadAll(io.LimitReader(src.Body, maxSignature+1))
	if err != nil || len(text) > maxSignature || src.Size >= 0 && src.Size != int64(len(text)) {
		return false
	}
	sig, err := base64.StdEncoding.Strict().DecodeString(strings.TrimSpace(string(text)))
	if err != nil {
		return false
	}
	digest, err := hex.DecodeString(rawDigest)
	return err == nil && rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest, sig) == nil
}
