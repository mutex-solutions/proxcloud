package pve

import (
	"net/http"
	"testing"
)

// A tagged VM without a replication job is only observed as shared when every
// dependency is proved on both inventory nodes. All fixture routes are GET-only.
func TestObserveVerifiedSeedFileParity(t *testing.T) {
	const current = "nas:iso/" + testSeedName
	const legacy = "nas:iso/pcseed-101-a1b2c3.iso"
	const installer = "z:iso/install.iso"
	const cd = ",media=cdrom"
	for _, tc := range []struct {
		name, raw, missing string
		shared             bool
	}{
		{"positional current", current + cd, "", true},
		{"explicit current", "file=" + current + cd, "", true},
		{"positional legacy", legacy + cd, "", true},
		{"explicit legacy", "file=" + legacy + cd, "", true},
		{"positional missing definition", current + cd, "definition", false},
		{"explicit missing definition", "file=" + current + cd, "definition", false},
		{"positional missing second node", legacy + cd, "second", false},
		{"explicit missing second node", "file=" + legacy + cd, "second", false},
		{"explicit missing source", "file=" + legacy + cd, "source", false},
		{"explicit incomplete second node status", "file=" + current + cd, "inactive", false},
		{"installer first then seed", installer + cd + ",file=" + current, "second", false},
		{"seed first then installer", legacy + cd + ",file=" + installer, "", false},
		{"empty CD then seed", "none" + cd + ",file=" + current, "", false},
		{"no seed or nas dependency", installer + cd + ",serial=file=" + legacy, "definition", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const diskDef = `{"storage":"z","type":"rbd","shared":1}`
			const seedDef = `,{"storage":"nas","type":"nfs","shared":1}`
			const diskRow = `{"storage":"z","type":"rbd","shared":1,"active":1,"enabled":1}`
			const seedRow = `,{"storage":"nas","type":"nfs","shared":1,"active":1,"enabled":1}`
			defs, a, b := diskDef+seedDef, diskRow+seedRow, diskRow+seedRow
			switch tc.missing {
			case "definition":
				defs = diskDef
			case "second":
				b = diskRow
			case "source":
				a = diskRow
			case "inactive":
				b = diskRow + `,{"storage":"nas","type":"nfs","shared":1,"enabled":1}`
			}
			rows := func(contents string) func(http.ResponseWriter, *http.Request) {
				return say(`{"data":[` + contents + `]}`)
			}
			s, _ := fakeVMInventoryService(t, []ClusterResource{{Type: "qemu", VMID: 101, Node: "n1", Name: "vm", Pool: "pc-p1", Tags: tagProtected}}, map[int]VMConfig{101: {"ide2": tc.raw}}, fakeRoutes{
				"GET /api2/json/nodes":                rows(`{"node":"n1","status":"online"},{"node":"n2","status":"online"}`),
				"GET /api2/json/cluster/replication":  rows(""),
				"GET /api2/json/cluster/ha/resources": rows(`{"sid":"vm:101","state":"started"}`),
				"GET /api2/json/storage":              rows(defs),
				"GET /api2/json/nodes/n1/storage":     rows(a),
				"GET /api2/json/nodes/n2/storage":     rows(b),
			})
			p := s.ServerSyncProvider("region", "p1", nil)
			refs, err := p.List(t.Context())
			if err != nil || len(refs) != 1 {
				t.Fatalf("inventory refs=%d err=%v", len(refs), err)
			}
			if err = p.VerifyInventory(t.Context(), nil, refs); err != nil {
				t.Fatal(err)
			}
			refs[0].ID, refs[0].ServiceID = "row", "svc"
			o := p.ObserveVerified(t.Context(), refs)
			if tc.shared {
				if o.ProtectionTrust != ObservationVerified || len(o.Servers) != 1 || o.Servers[0].Mode != ProtectionModeShared || !o.Servers[0].HA {
					t.Fatalf("expected verified shared observation, got %+v", o)
				}
			} else if o.ProtectionTrust == ObservationVerified || len(o.Servers) != 0 {
				t.Fatalf("unproven storage exported as shared: %+v", o)
			}
		})
	}
}
