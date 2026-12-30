package platformlife

import (
	"maps"
	"testing"
)

// Restore both local copies to an earlier, honest checkpoint. Integrity of
// the recovered prefix is expected to pass; it is not evidence of freshness.
func TestVaultMatchingRolledBackCopiesRequireOwnerReview(t *testing.T) {
	b, bucket, snapshot, before := vaultJournalFixture(t)
	oldRows := maps.Clone(bucket.rows) // the fake stores immutable record bytes
	after, err := b.AppendFence(t.Context(), snapshot.ClusterID, before, deletionEntry())
	if err != nil || after.Sequence != before.Sequence+1 {
		t.Fatal("missing subsequent fence decision", err)
	}
	if err := b.WalkFence(t.Context(), snapshot.ClusterID, before, ignoreVaultFence); err != ErrVaultJournal {
		t.Fatal("portal-only rollback should see the suffix", err)
	}
	bucket.rows = oldRows
	if err := b.WalkFence(t.Context(), snapshot.ClusterID, before, ignoreVaultFence); err != nil {
		t.Fatal("the restored historical prefix is intact", err)
	}
	s := VaultFenceState{JournalVerified: true, PortalSequence: before.Sequence, JournalSequence: before.Sequence}
	if got := s.Next(); got != VaultOwnerReview {
		t.Fatalf("matched local rollback without independent history: got %s, want owner review", got)
	}
}
