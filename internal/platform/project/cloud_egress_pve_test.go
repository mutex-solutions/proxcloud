package project

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

func TestPVEReusedVMIDPolicyDeleteMatchesOldRecord(t *testing.T) {
	for _, tt := range []struct {
		uuid string
		want any
	}{
		{"first-vm", "first-vm"},
		{"", nil}, // legacy record with omitted UUID; must not match a replacement's UUID
	} {
		want := pgdoc.M{"_id": "svc/101", "projectId": "p1", "vmUuid": tt.want}
		if got := egressDeleteFilter("svc/101", "p1", tt.uuid); !reflect.DeepEqual(got, want) {
			t.Errorf("delete filter = %#v, want %#v", got, want)
		}
	}
}

func TestPVESweptBuildPolicyCleanupRequiresIdentityAndCutoff(t *testing.T) {
	cutoff := time.Date(2026, 12, 30, 14, 0, 0, 0, time.UTC)
	writeErr := errors.New("delete failed")
	var calls int
	deleteMatching := func(_ context.Context, filter pgdoc.M) (int64, error) {
		calls++
		want := pgdoc.M{"_id": "svc/500", "projectId": "p1", "vmUuid": "old-build", "at": pgdoc.M{"$lt": cutoff}}
		if !reflect.DeepEqual(filter, want) {
			t.Errorf("delete filter = %#v, want %#v", filter, want)
		}
		return 0, writeErr
	}
	if err := forgetSweptBuildEgress(t.Context(), deleteMatching, "svc", "p1", "500", "", cutoff); err != nil || calls != 0 {
		t.Fatalf("unknown VM identity: calls %d, err %v; want no delete", calls, err)
	}
	if err := forgetSweptBuildEgress(t.Context(), deleteMatching, "svc", "p1", "500", "old-build", cutoff); !errors.Is(err, writeErr) || calls != 1 {
		t.Fatalf("known VM identity: calls %d, err %v; want one delete with original error", calls, err)
	}
}
