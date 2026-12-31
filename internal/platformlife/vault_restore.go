package platformlife

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

var (
	ErrVaultRestore          = errors.New("vault: isolated restore prerequisites or snapshot verification failed")
	ErrVaultRestoreUncertain = errors.New("vault: restore outcome uncertain; keep target isolated and verify before another attempt")
)

// VaultRestoreProof comes from the controller's live inventory and authenticated
// custody checks under the regional maintenance lock. It is not a request DTO.
// Only an isolated, separate disk is allowed; the old volume stays fenced.
type VaultRestoreProof struct {
	ClusterID, SealID, ServerVersion                                string
	OldVolumeUID, TargetVolumeUID                                   string
	RecoveryKitChecked, SourceFenced, TargetIsolated, ChangesFrozen bool
	MaxBytes                                                        int64
}

func (p VaultRestoreProof) matches(m VaultSnapshot) bool {
	return p.RecoveryKitChecked && p.SourceFenced && p.TargetIsolated && p.ChangesFrozen &&
		vaultClusterID.MatchString(p.OldVolumeUID) && vaultClusterID.MatchString(p.TargetVolumeUID) && p.OldVolumeUID != p.TargetVolumeUID &&
		p.SealID == m.SealID && p.ClusterID == m.ClusterID && p.ServerVersion == m.ServerVersion && p.MaxBytes >= m.Size && p.MaxBytes <= vaultMaxSnapshot
}

func (b *VaultBackup) manifestMatches(m VaultSnapshot, maxBytes int64) bool {
	return b != nil && b.reader != nil && vaultManifestMatches(b.id, b.sealID, m, maxBytes)
}

func vaultManifestMatches(id, seal string, m VaultSnapshot, maxBytes int64) bool {
	if !vaultInstallationID.MatchString(id) || !vaultSealID.MatchString(seal) ||
		m.InstallationID != id || m.SealID != seal || !vaultClusterID.MatchString(m.ClusterID) ||
		m.ServerVersion != vault.ServerVersion || !m.votersMatch(id) || m.TakenAt.IsZero() ||
		m.Version == "" || m.Version == "null" || len(m.Version) > 1024 || !sha256Hex.MatchString(m.SHA256) || m.Size < 1 || m.Size > maxBytes || maxBytes > vaultMaxSnapshot {
		return false
	}
	return vaultSnapshotKeyMatches(m, seal)
}

func vaultSnapshotKeyMatches(m VaultSnapshot, seal string) bool {
	prefix := "snapshots/" + m.ClusterID + "/" + seal + "/" + m.TakenAt.UTC().Format("20060102T150405Z") + "-"
	if !strings.HasPrefix(m.Object, prefix) || !strings.HasSuffix(m.Object, ".snap") || len(m.Object) != len(prefix)+32+len(".snap") {
		return false
	}
	run := m.Object[len(prefix) : len(prefix)+32]
	_, err := hex.DecodeString(run)
	return err == nil && strings.ToLower(run) == run
}

// VaultFenceState is measured independently of the restored Raft snapshot.
// A matching sequence is meaningful only if at least one source survived
// rollback and the journal has been checked for gaps and ownership.
type VaultFenceState struct {
	PortalUntouched, JournalUntouched, JournalVerified bool
	PortalSequence, JournalSequence                    uint64
}

type VaultRecoveryAction string

const (
	VaultOwnerReview   VaultRecoveryAction = "owner_review"
	VaultReplayJournal VaultRecoveryAction = "replay_journal"
	VaultRebuildGrants VaultRecoveryAction = "rebuild_grants"
)

// Next is a recovery step, never authorization to reopen reads. Even a
// verified journal cannot revive a pre-restore session or app credential.
func (s VaultFenceState) Next() VaultRecoveryAction {
	switch {
	case !s.JournalVerified || !s.PortalUntouched && !s.JournalUntouched || s.JournalSequence < s.PortalSequence:
		return VaultOwnerReview
	case s.JournalSequence > s.PortalSequence:
		return VaultReplayJournal
	default:
		return VaultRebuildGrants
	}
}

type snapshotRestorer interface {
	RestoreSnapshot(context.Context, string, io.Reader, int64) error
}

// restoreIsolated uses the caller's protected manifest, never a manifest
// supplied by the object store. Recheck the pinned object before contacting
// the isolated target. A second exact-version read avoids a local snapshot
// file and is hashed again. The normal restore checks the seal in OpenBao.
// Success does not mark the target ready or remove the source fence.
func (b *VaultBackup) restoreIsolated(ctx context.Context, m VaultSnapshot, p VaultRestoreProof, target snapshotRestorer, restoreToken string, beforeDispatch func(context.Context) error) error {
	if target == nil || restoreToken == "" || beforeDispatch == nil || !b.manifestMatches(m, p.MaxBytes) || !p.matches(m) {
		return ErrVaultRestore
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Minute)
	defer cancel()
	if b.verify(ctx, m, p.MaxBytes) != nil {
		return ErrVaultRestore
	}
	data, err := b.version(ctx, m)
	if err != nil {
		return ErrVaultRestore
	}
	defer data.Close()
	// No permit is spent on a failed source preflight. Once a regional
	// caller spends it, failure or interruption never authorizes another POST.
	if err := beforeDispatch(ctx); err != nil {
		return err
	}
	body := &verifiedBody{source: data, left: m.Size, want: m.SHA256, hash: sha256.New()}
	if err := target.RestoreSnapshot(ctx, restoreToken, body, m.Size); err != nil || !body.verified.Load() {
		return ErrVaultRestoreUncertain
	}
	return nil
}

// Withhold the last byte until EOF and checksum agree. The receiving server
// must not see a complete Content-Length body on a changed second read.
type verifiedBody struct {
	source   io.Reader
	left     int64
	want     string
	hash     hash.Hash
	verified atomic.Bool
}

func (r *verifiedBody) Read(p []byte) (int, error) {
	if r.verified.Load() {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	if r.left <= 0 {
		return 0, ErrVaultRestore
	}
	n, err := r.source.Read(p[:min(int64(len(p)), r.left)])
	if err != nil && err != io.EOF || n == 0 {
		return 0, ErrVaultRestore
	}
	r.hash.Write(p[:n])
	r.left -= int64(n)
	if r.left != 0 {
		if err == io.EOF {
			return 0, ErrVaultRestore
		}
		return n, nil
	}
	var extra [1]byte
	if count, end := r.source.Read(extra[:]); count != 0 || end != io.EOF || hex.EncodeToString(r.hash.Sum(nil)) != r.want {
		return 0, ErrVaultRestore
	}
	r.verified.Store(true)
	return n, io.EOF
}
