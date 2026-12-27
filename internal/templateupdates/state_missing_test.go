package templateupdates

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

// A template that is gone leaves its receipt as a row of the list. Proxmox gives the freed VMID to the next guest,
// often the next import on that node: the old row then names no VMID, so the list does not show one VMID twice. While
// nothing holds the VMID the row keeps it.
func TestMissingTemplateRowDropsAVMIDAnotherGuestHolds(t *testing.T) {
	old := Receipt{ID: "old", Step: StepSucceeded, VMID: 9201, Payload: VMPayload{ServiceID: "svc", Node: "pve1", Digest: "sha256:" + strings.Repeat("a", 64)}}
	readAt := time.Now()
	old.UpdatedAt = readAt.Add(-pveListLag - time.Second)
	marked := old
	marked.TemplateGone, marked.UpdatedAt = true, readAt
	taken := map[string]ProviderRows{"svc": {readAt: readAt, Rows: []pve.ClusterResource{{Type: "qemu", VMID: 9201, Node: "pve1", Template: 1, Pool: pve.TemplatePool, Name: "another-image"}}}}
	free := map[string]ProviderRows{"svc": {readAt: readAt, Rows: []pve.ClusterResource{{Type: "qemu", VMID: 100, Node: "pve1"}}}}
	s := &Service{}
	fresh := old
	fresh.UpdatedAt = readAt.Add(-pveListLag + time.Second) // read after the import, from a list that can be older
	if st := s.stateOf(t.Context(), fresh, taken, nil); st.State != StateImporting || st.VMID != fresh.VMID || len(st.Warnings) != 0 {
		t.Errorf("no VM list newer than the import: %+v", st)
	}
	for name, rec := range map[string]Receipt{"read as missing": old, "marked gone": marked} {
		if st := s.stateOf(context.Background(), rec, taken, nil); st.State != StateTemplateMissing || st.VMID != 0 || len(st.Warnings) != 1 || !strings.Contains(st.Warnings[0], "9201") {
			t.Errorf("%s, the VMID taken: %+v", name, st)
		}
		if st := s.stateOf(context.Background(), rec, free, nil); st.State != StateTemplateMissing || st.VMID != 9201 || len(st.Warnings) != 0 {
			t.Errorf("%s, the VMID free: %+v", name, st)
		}
	}
}
