package externalservice

import (
	"maps"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

func TestMergeSDNReloads(t *testing.T) {
	reads := 0
	reason := func(pve.NodeTask) string { reads++; return "ifreload failed" }
	members := map[string]struct{}{"pve1": {}, "pve2": {}}
	failed := map[string]pve.NodeTask{"pve2": {StartTime: 101, Status: "error"}}
	warnings := mergeSDNReloads(nil, members, failed, reason)
	if len(warnings) != 1 || warnings["pve2"].Reason != "ifreload failed" {
		t.Fatalf("failure not recorded: %v", warnings)
	}
	old := map[string]pve.NodeTask{"pve2": {StartTime: 99, Status: "OK"}}
	for _, view := range []map[string]pve.NodeTask{failed, nil, old} {
		if got := mergeSDNReloads(warnings, members, view, reason); !maps.Equal(got, warnings) || reads != 1 {
			t.Fatalf("duplicate, unreadable or older task changed the warning: %v; reads=%d", got, reads)
		}
	}
	if got := mergeSDNReloads(warnings, members, map[string]pve.NodeTask{"pve2": {StartTime: 201, Status: "OK"}}, reason); len(got) != 0 {
		t.Fatalf("later successful apply did not clear warning: %v", got)
	}
	for _, unknown := range []map[string]struct{}{nil, {}} {
		if got := mergeSDNReloads(warnings, unknown, nil, reason); len(got) != 1 || got["pve2"].Reason != "ifreload failed" {
			t.Fatalf("unknown membership cleared warning: %v", got)
		}
	}
	delete(members, "pve2")
	if got := mergeSDNReloads(warnings, members, nil, reason); len(got) != 0 {
		t.Fatalf("removed node's warning remained without a later apply: %v", got)
	}
}
