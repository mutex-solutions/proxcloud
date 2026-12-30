package project

import (
	"errors"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
)

func TestWorkerIntentRequiresLifecycleCheck(t *testing.T) {
	_, _, err := (&Handler{}).RecordWorkerIntent(t.Context(), "s", "l", metal.WorkerIntentRequest{}, "op", nil)
	if !errors.Is(err, metal.ErrConflict) {
		t.Fatal(err)
	}
}
