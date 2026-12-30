package platformlife

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

var ErrVaultExport = errors.New("vault: export incomplete; discard the partial file")

type VaultExportReceipt struct {
	CompletedAt     time.Time        `json:"completedAt"`
	Bytes           int64            `json:"bytes"`
	SHA256          string           `json:"sha256"`
	SnapshotVersion string           `json:"snapshotVersion"`
	Journal         VaultJournalHead `json:"journal"`
}

type exportSink struct {
	io.Writer
	n int64
}

func (w *exportSink) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.n += int64(n)
	return n, err
}

// Export streams a tar bundle to an already authorized operator. The caller
// holds the installation lock and chooses the last verified manifest and
// current journal head from protected storage. Only a complete write gets a
// receipt. A receipt cannot prove the operator took the file off-site.
func (b *VaultBackup) Export(ctx context.Context, m VaultSnapshot, head VaultJournalHead, maxBytes int64, dst io.Writer) (VaultExportReceipt, error) {
	return b.export(ctx, m, head, VaultJournalHead{}, maxBytes, dst)
}

func (b *VaultBackup) export(ctx context.Context, m VaultSnapshot, head, snapshotHead VaultJournalHead, maxBytes int64, dst io.Writer) (VaultExportReceipt, error) {
	if b == nil || b.reader == nil || dst == nil || !b.manifestMatches(m, maxBytes) || head.Sequence == 0 {
		return VaultExportReceipt{}, ErrVaultExport
	}
	ctx, cancel := context.WithTimeout(ctx, time.Hour)
	defer cancel()
	if b.verify(ctx, m, maxBytes) != nil {
		return VaultExportReceipt{}, ErrVaultExport
	}
	hash := sha256.New()
	sink := &exportSink{Writer: io.MultiWriter(dst, hash)}
	tw := tar.NewWriter(sink)
	writeJSON := func(name string, value any) error {
		raw, err := json.Marshal(value)
		if err != nil || tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(raw))}) != nil {
			return ErrVaultExport
		}
		_, err = tw.Write(raw)
		return err
	}
	var previous string
	err := b.walkFence(ctx, m.ClusterID, head, snapshotHead, func(n uint64, e VaultFenceEntry) error {
		row := vaultRecord{b.id, m.ClusterID, n, previous, e}
		raw, err := json.Marshal(row)
		if err != nil {
			return err
		}
		previous = nextHead(n, raw).SHA256
		return writeJSON(fmt.Sprintf("journal/%020d.json", n), row)
	})
	if err != nil {
		return VaultExportReceipt{}, ErrVaultExport
	}
	data, err := b.version(ctx, m)
	if err != nil {
		return VaultExportReceipt{}, ErrVaultExport
	}
	defer data.Close()
	if tw.WriteHeader(&tar.Header{Name: "sealed.snap", Mode: 0600, Size: m.Size}) != nil {
		return VaultExportReceipt{}, ErrVaultExport
	}
	stream := &verifiedBody{source: data, left: m.Size, want: m.SHA256, hash: sha256.New()}
	if n, err := io.Copy(tw, stream); err != nil || n != m.Size || !stream.verified.Load() {
		return VaultExportReceipt{}, ErrVaultExport
	}
	manifest := struct {
		Snapshot VaultSnapshot    `json:"snapshot"`
		Journal  VaultJournalHead `json:"journal"`
	}{m, head}
	if writeJSON("manifest.json", manifest) != nil || tw.Close() != nil || ctx.Err() != nil {
		return VaultExportReceipt{}, ErrVaultExport
	}
	return VaultExportReceipt{CompletedAt: time.Now().UTC(), Bytes: sink.n, SHA256: hex.EncodeToString(hash.Sum(nil)), SnapshotVersion: m.Version, Journal: head}, nil
}
