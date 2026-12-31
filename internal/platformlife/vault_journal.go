package platformlife

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

var (
	ErrVaultJournal = errors.New("vault: revocation journal not verified; keep access closed")
	opaqueVaultID   = regexp.MustCompile(`^[0-9a-f]{24,64}$`)
)

// VaultFenceEntry contains only opaque references. A deletion receipt binds
// the item ID to the path's original creation time, never the cleartext path.
type VaultFenceEntry struct {
	Action      string `json:"action"`
	ProjectID   string `json:"projectId"`
	SubjectID   string `json:"subjectId"`
	CreatedTime string `json:"createdTime,omitempty"`
	PathSHA256  string `json:"pathSha256,omitempty"`
}

// ForgetReceipt records the path identity without placing a label in an
// export. A digest is a comparison aid, not confidentiality for short names.
func ForgetReceipt(projectID, path, itemID, createdTime string) (VaultFenceEntry, error) {
	sum := sha256.Sum256([]byte(path))
	e := VaultFenceEntry{Action: "forget_item", ProjectID: projectID, SubjectID: itemID, CreatedTime: createdTime, PathSHA256: hex.EncodeToString(sum[:])}
	if !vault.ValidPath(path) || !e.valid() {
		return VaultFenceEntry{}, ErrVaultJournal
	}
	return e, nil
}

// vaultFenceLost stands for an entry that went with a lost object store and that the exported copy does not have. Only a
// recovery case writes it (refillJournal), and no project opens after it without a review.
const vaultFenceLost = "lost"

func (e VaultFenceEntry) valid() bool {
	if e.Action == "genesis" || e.Action == vaultFenceLost {
		return e.ProjectID == "" && e.SubjectID == "" && e.CreatedTime == "" && e.PathSHA256 == ""
	}
	if len(e.ProjectID) != 24 || !opaqueVaultID.MatchString(e.ProjectID) || !opaqueVaultID.MatchString(e.SubjectID) {
		return false
	}
	switch e.Action {
	case "create_login":
		// New login subjects are immutable portal IDs, not role names or SecretIDs.
		return len(e.SubjectID) == 24 && e.CreatedTime == "" && e.PathSHA256 == ""
	case "revoke_session", "revoke_login", "remove_grant", "delete_namespace", "cutover":
		// Keep older, already-hashed revocation rows readable. The current
		// login write gate requires exactly 24 hex digits for either action.
		return e.CreatedTime == "" && e.PathSHA256 == ""
	case "forget_item":
		t, err := time.Parse(time.RFC3339Nano, e.CreatedTime)
		return err == nil && !t.IsZero() && len(e.CreatedTime) <= 35 && sha256Hex.MatchString(e.PathSHA256)
	default:
		return false
	}
}

// MatchesDeletion must be called on metadata fetched for the journal's item
// path under the project lock. A mismatch is quarantine, never permission to
// delete a later secret that reused the name.
func (e VaultFenceEntry) MatchesDeletion(projectID, path, itemID, createdTime string) bool {
	got, err := ForgetReceipt(projectID, path, itemID, createdTime)
	return err == nil && got == e
}

// VaultJournalHead is a protected high-water mark kept outside S3. A missing
// history cannot be inferred from an empty or unavailable bucket.
type VaultJournalHead struct {
	Sequence uint64 `json:"sequence"`
	SHA256   string `json:"sha256"`
}

type vaultRecord struct {
	InstallationID string          `json:"installationId"`
	ClusterID      string          `json:"clusterId"`
	Sequence       uint64          `json:"sequence"`
	Previous       string          `json:"previous"`
	Entry          VaultFenceEntry `json:"entry"`
}

const vaultJournalLimit = 4096

func (b *VaultBackup) journalKey(cluster string, n uint64) string {
	return fmt.Sprintf("fence/%s/%020d.json", cluster, n)
}

func (b *VaultBackup) journalRead(ctx context.Context, cluster string, n uint64) ([]byte, bool, error) {
	obj, err := b.reader.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(vaultBucket(b.id)), Key: aws.String(b.journalKey(cluster, n))})
	if err != nil {
		var api smithy.APIError
		if errors.As(err, &api) && api.ErrorCode() == "NoSuchKey" {
			return nil, false, nil
		}
		return nil, false, ErrVaultJournal
	}
	if obj.Body == nil {
		return nil, false, ErrVaultJournal
	}
	defer obj.Body.Close()
	version := aws.ToString(obj.VersionId)
	if version == "" || version == "null" || aws.ToInt64(obj.ContentLength) < 1 || aws.ToInt64(obj.ContentLength) > vaultJournalLimit {
		return nil, false, ErrVaultJournal
	}
	raw, err := io.ReadAll(io.LimitReader(obj.Body, vaultJournalLimit+1))
	if err != nil || int64(len(raw)) != *obj.ContentLength {
		return nil, false, ErrVaultJournal
	}
	return raw, true, nil
}

func nextHead(sequence uint64, raw []byte) VaultJournalHead {
	h := sha256.Sum256(raw)
	return VaultJournalHead{Sequence: sequence, SHA256: hex.EncodeToString(h[:])}
}

// nextFence is the only record that can follow head for this entry.
func (b *VaultBackup) nextFence(cluster string, head VaultJournalHead, e VaultFenceEntry) ([]byte, VaultJournalHead, error) {
	if b == nil || b.reader == nil || b.writer == nil || !vaultClusterID.MatchString(cluster) || !e.valid() || (head.Sequence == 0) != (e.Action == "genesis") || head.Sequence >= ^uint64(0)-1 ||
		(head.Sequence == 0 && head.SHA256 != "") || (head.Sequence != 0 && !sha256Hex.MatchString(head.SHA256)) {
		return nil, VaultJournalHead{}, ErrVaultJournal
	}
	n := head.Sequence + 1
	raw, err := json.Marshal(vaultRecord{b.id, cluster, n, head.SHA256, e})
	if err != nil {
		return nil, VaultJournalHead{}, ErrVaultJournal
	}
	return raw, nextHead(n, raw), nil
}

// AppendFence runs under the regional lock. The caller stores the returned
// head in its transaction before acknowledging a grant change. A lost response
// can be settled only by matching the entire intended record on readback.
func (b *VaultBackup) AppendFence(ctx context.Context, cluster string, head VaultJournalHead, e VaultFenceEntry) (VaultJournalHead, error) {
	raw, next, err := b.nextFence(cluster, head, e)
	if err != nil {
		return VaultJournalHead{}, err
	}
	if head.Sequence != 0 {
		previous, ok, err := b.journalRead(ctx, cluster, head.Sequence)
		if err != nil || !ok || nextHead(head.Sequence, previous) != head {
			return VaultJournalHead{}, ErrVaultJournal
		}
	}
	if err := b.putFence(ctx, cluster, next.Sequence, raw); err != nil {
		return VaultJournalHead{}, err
	}
	return next, nil
}

func (b *VaultBackup) putFence(ctx context.Context, cluster string, n uint64, raw []byte) error {
	_, err := b.writer.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(vaultBucket(b.id)), Key: aws.String(b.journalKey(cluster, n)),
		Body: bytes.NewReader(raw), ContentLength: aws.Int64(int64(len(raw))), ContentType: aws.String("application/json"), IfNoneMatch: aws.String("*")})
	// Includes an ambiguous transport failure, a previous attempt or a race.
	// Never issue an unconditional PUT, even for a retry of the same sequence.
	if err != nil && ctx.Err() != nil {
		return ErrVaultJournal
	}
	got, ok, err := b.journalRead(ctx, cluster, n)
	if err != nil || !ok || !bytes.Equal(raw, got) {
		return ErrVaultJournal
	}
	return nil
}

// The bucket and an off-site copy must have the same canonical chain from genesis.
func (b *VaultBackup) fenceEntry(raw []byte, cluster string, previous VaultJournalHead) (VaultFenceEntry, bool) {
	var row vaultRecord
	if json.Unmarshal(raw, &row) != nil || row.InstallationID != b.id || row.ClusterID != cluster || row.Sequence != previous.Sequence+1 ||
		row.Previous != previous.SHA256 || !row.Entry.valid() || (row.Sequence == 1) != (row.Entry.Action == "genesis") {
		return VaultFenceEntry{}, false
	}
	canonical, err := json.Marshal(row)
	return row.Entry, err == nil && bytes.Equal(canonical, raw)
}

// WalkFence verifies the entire prefix against the protected head. The
// visitor receives tentative rows only: it may stage an export but must not
// apply decisions until the walk returns success. A journal ahead of this
// head is not evidence of equality with a rolled-back portal.
func (b *VaultBackup) WalkFence(ctx context.Context, cluster string, head VaultJournalHead, visit func(uint64, VaultFenceEntry) error) error {
	return b.walkFence(ctx, cluster, head, VaultJournalHead{}, visit)
}

// A later head must extend the protected portal prefix, not replace it. Where the entry of the prefix itself was lost,
// only the later head, which the independent storage has, vouches for the history.
func (b *VaultBackup) walkFence(ctx context.Context, cluster string, head, prefix VaultJournalHead, visit func(uint64, VaultFenceEntry) error) error {
	return b.walkFenceFrom(ctx, cluster, VaultJournalHead{}, head, prefix, visit)
}

// walkFenceFrom reads only what follows walked, a head whose own history this
// caller verified before. The entry at walked must still be the same.
func (b *VaultBackup) walkFenceFrom(ctx context.Context, cluster string, walked, head, prefix VaultJournalHead, visit func(uint64, VaultFenceEntry) error) error {
	if b == nil || b.reader == nil || !vaultClusterID.MatchString(cluster) || !head.valid() || visit == nil ||
		prefix != (VaultJournalHead{}) && (!prefix.valid() || prefix.Sequence > head.Sequence) {
		return ErrVaultJournal
	}
	if walked != (VaultJournalHead{}) {
		if !walked.valid() || walked.Sequence > head.Sequence || prefix.Sequence == walked.Sequence && prefix != walked {
			return ErrVaultJournal
		}
		if raw, ok, err := b.journalRead(ctx, cluster, walked.Sequence); err != nil || !ok || nextHead(walked.Sequence, raw) != walked {
			return ErrVaultJournal
		}
	}
	current := walked
	for n := walked.Sequence + 1; n <= head.Sequence; n++ {
		if ctx.Err() != nil {
			return ErrVaultJournal
		}
		raw, ok, err := b.journalRead(ctx, cluster, n)
		if err != nil || !ok {
			return ErrVaultJournal
		}
		entry, ok := b.fenceEntry(raw, cluster, current)
		if !ok || visit(n, entry) != nil {
			return ErrVaultJournal
		}
		current = nextHead(n, raw)
		if n == prefix.Sequence && current != prefix && entry.Action != vaultFenceLost {
			return ErrVaultJournal
		}
	}
	if current != head {
		return ErrVaultJournal
	}
	if _, exists, err := b.journalRead(ctx, cluster, head.Sequence+1); err != nil || exists {
		return ErrVaultJournal
	}
	return nil
}
