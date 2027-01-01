package durablejobs

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
)

// A new kind is either deleted when it is finished, or kept here for a reason.
func TestEveryKindIsPrunedOrKept(t *testing.T) {
	raw, err := os.ReadFile("testdata/payloads.json")
	if err != nil {
		t.Fatal(err)
	}
	var samples map[string]json.RawMessage
	if err := json.Unmarshal(raw, &samples); err != nil {
		t.Fatal(err)
	}
	kept := []string{TemplateUpdateSandbox}
	for _, kind := range []string{AppRun, LoadBalancerCreate, ImageRebuild} { // they have no sample
		samples[kind] = nil
	}
	for kind := range samples {
		if External(kind) && slices.Contains(prunedOthers, kind) == slices.Contains(kept, kind) {
			t.Errorf("%s: say in prunedOthers that its finished jobs are deleted, or here that they stay", kind)
		}
	}
}
