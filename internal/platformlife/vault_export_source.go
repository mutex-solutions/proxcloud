package platformlife

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

// version opens the exact snapshot selected by the recovery case. A private
// operator mount selects the export instead of S3; a bad copy never falls back.
// Admission, capture and export use storedVersion directly.
func (b *VaultBackup) version(ctx context.Context, m VaultSnapshot) (io.ReadCloser, error) {
	root, err := os.OpenRoot(b.recoveryDir)
	if errors.Is(err, os.ErrNotExist) {
		return b.storedVersion(ctx, m)
	}
	if err != nil {
		return nil, ErrVaultRestore
	}
	defer root.Close()
	receipt, err := openPrivateVaultFile(root, "receipt.json", os.O_RDONLY)
	if err != nil {
		return nil, ErrVaultRestore
	}
	defer receipt.Close()
	var r VaultExportReceipt
	raw, err := io.ReadAll(io.LimitReader(receipt, 8193))
	if err != nil || len(raw) > 8192 || json.Unmarshal(raw, &r) != nil || !r.Journal.valid() || !sha256Hex.MatchString(r.SHA256) ||
		r.SnapshotVersion != m.Version || r.CompletedAt.Before(m.TakenAt) || !b.manifestMatches(m, vaultMaxSnapshot) || !m.Control.Valid() {
		return nil, ErrVaultRestore
	}
	f, err := openPrivateVaultFile(root, "export.tar", os.O_RDONLY)
	if err != nil {
		return nil, ErrVaultRestore
	}
	a := &vaultExportSource{file: f, receipt: r}
	if a.open(ctx, m) != nil {
		f.Close()
		return nil, ErrVaultRestore
	}
	return a, nil
}

type vaultExportSource struct {
	*io.SectionReader
	file    *os.File
	receipt VaultExportReceipt
	prefix  VaultJournalHead
}

func (a *vaultExportSource) Close() error { return a.file.Close() }

// The manifest follows the snapshot. Seek past the payload for the case-open
// check; the full read and hash run under the longer restore deadline.
func (a *vaultExportSource) open(ctx context.Context, m VaultSnapshot) error {
	s, err := a.file.Stat()
	if err != nil || s.Size() != a.receipt.Bytes || s.Size() <= m.Size || s.Size()%512 != 0 {
		return ErrVaultRestore
	}
	tr := tar.NewReader(a.file)
	for n := uint64(1); n <= a.receipt.Journal.Sequence; n++ {
		h, err := tr.Next()
		if err != nil || ctx.Err() != nil || h.Typeflag != tar.TypeReg || h.Name != fmt.Sprintf("journal/%020d.json", n) || h.Size < 1 || h.Size > vaultJournalLimit {
			return ErrVaultRestore
		}
	}
	h, err := tr.Next()
	if err != nil || h.Typeflag != tar.TypeReg || h.Name != "sealed.snap" || h.Size != m.Size {
		return ErrVaultRestore
	}
	offset, err := a.file.Seek(0, io.SeekCurrent)
	if err != nil {
		return ErrVaultRestore
	}
	h, err = tr.Next()
	if err != nil || h.Typeflag != tar.TypeReg || h.Name != "manifest.json" || h.Size < 1 || h.Size > 16<<10 {
		return ErrVaultRestore
	}
	var manifest vaultExportManifest
	raw, err := io.ReadAll(tr)
	if err != nil || json.Unmarshal(raw, &manifest) != nil || manifest.Snapshot != m || manifest.Journal != a.receipt.Journal ||
		!manifest.SnapshotJournal.valid() || manifest.SnapshotJournal.Sequence > manifest.Journal.Sequence {
		return ErrVaultRestore
	}
	canonical, err := json.Marshal(manifest)
	if err != nil || !bytes.Equal(raw, canonical) {
		return ErrVaultRestore
	}
	// archive/tar accepts missing end blocks and ignores appended data.
	end, err := a.file.Seek(0, io.SeekCurrent)
	if err != nil || (end+511)/512*512+1024 != s.Size() {
		return ErrVaultRestore
	}
	if _, err := tr.Next(); err != io.EOF {
		return ErrVaultRestore
	}
	a.prefix = manifest.SnapshotJournal
	a.SectionReader = io.NewSectionReader(a.file, offset, m.Size)
	return nil
}

// Check both heads against the same history. The copy is not evidence that
// the live journal was untouched and never advances it or the independent head.
func (a *vaultExportSource) verify(ctx context.Context, b *VaultBackup, m VaultSnapshot, maxBytes int64) error {
	hash := sha256.New()
	sink := &exportSink{Writer: hash}
	stream := io.TeeReader(io.NewSectionReader(a.file, 0, a.receipt.Bytes), sink)
	tr := tar.NewReader(stream)
	if _, err := a.journal(ctx, b, m.ClusterID, tr); err != nil {
		return err
	}
	_, offset, _ := a.Outer()
	h, err := tr.Next()
	if err != nil || sink.n != offset || h.Size != m.Size || verifyVaultArchive(tr, m, maxBytes) != nil {
		return ErrVaultRestore
	}
	if _, err := io.Copy(io.Discard, stream); err != nil || sink.n != a.receipt.Bytes || hex.EncodeToString(hash.Sum(nil)) != a.receipt.SHA256 {
		return ErrVaultRestore
	}
	return ctx.Err()
}

// journal reads the entries at the start of the copy and checks their chain up to the head of the receipt.
func (a *vaultExportSource) journal(ctx context.Context, b *VaultBackup, cluster string, tr *tar.Reader) ([][]byte, error) {
	var head VaultJournalHead
	var rows [][]byte
	for head.Sequence < a.receipt.Journal.Sequence {
		h, err := tr.Next()
		if err != nil || ctx.Err() != nil || h.Size > vaultJournalLimit {
			return nil, ErrVaultRestore
		}
		raw, err := io.ReadAll(tr)
		if _, ok := b.fenceEntry(raw, cluster, head); err != nil || !ok {
			return nil, ErrVaultRestore
		}
		head = nextHead(head.Sequence+1, raw)
		if head.Sequence == a.prefix.Sequence && head != a.prefix {
			return nil, ErrVaultRestore
		}
		rows = append(rows, raw)
	}
	if head != a.receipt.Journal {
		return nil, ErrVaultRestore
	}
	return rows, nil
}

// copiedJournal is the journal in the operator's mounted copy, nil when none is mounted.
func (b *VaultBackup) copiedJournal(ctx context.Context, m VaultSnapshot) ([][]byte, error) {
	if _, err := os.Stat(b.recoveryDir); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	data, err := b.version(ctx, m)
	if err != nil {
		return nil, err
	}
	defer data.Close()
	a, ok := data.(*vaultExportSource)
	if !ok {
		return nil, nil
	}
	return a.journal(ctx, b, m.ClusterID, tar.NewReader(io.NewSectionReader(a.file, 0, a.receipt.Bytes)))
}

// verify checks the source that version opens. The dispatch opens it again and
// hashes what it sends, so a file changed in between is never sent complete.
func (b *VaultBackup) verify(ctx context.Context, m VaultSnapshot, maxBytes int64) error {
	data, err := b.version(ctx, m)
	if err != nil {
		return err
	}
	defer data.Close()
	if a, ok := data.(*vaultExportSource); ok {
		return a.verify(ctx, b, m, maxBytes)
	}
	return verifyVaultArchive(data, m, maxBytes)
}
