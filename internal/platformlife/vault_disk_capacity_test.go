package platformlife

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

type vaultClaimFixture capacityFixture

func newVaultClaimFixture(t *testing.T) vaultClaimFixture {
	t.Helper()
	f := vaultClaimFixture(storeCapacityFixture(t, 0))
	f.in.Spec.Vault = vaultSpecFixture(t).Spec.Vault
	return f
}

func (f vaultClaimFixture) check(t *testing.T, want error) {
	t.Helper()
	if err := checkVaultClaimCapacity(f.in, f.defs, f.rows, storeHeadroomPct); err != want {
		t.Fatalf("got %v; want %v", err, want)
	}
}

func TestVaultClaimCapacityEveryCandidate(t *testing.T) {
	f := newVaultClaimFixture(t)
	// Existing object-store volumes neither preclude the check nor count
	// towards the space available for a new Raft disk.
	storesInstalled(f.in)
	for _, rows := range f.rows {
		rows[1].Avail = (16 + 30) * storeGiBBytes // claim plus 15% of 200 GiB
	}
	f.check(t, nil)
	for _, node := range []string{"pve1", "pve2"} {
		f.rows[node][1].Avail--
		f.check(t, errVaultClaimCapacityShort)
		f.rows[node][1].Avail++
	}
	f.in.Spec.Vault.SizeGiB++
	f.check(t, errVaultClaimCapacityShort)
	f.rows["pve2"] = nil
	f.check(t, errVaultClaimCapacityUnknown)
}

func TestVaultClaimCapacityLocalOnly(t *testing.T) {
	f := newVaultClaimFixture(t)
	// The definition and every observation agree, including Shared=0.
	// The type alone must rule out a network backend.
	for _, kind := range []string{"rbd", "nfs", "cephfs", "dir", "", "lvmthin", "lvm", "zfspool"} {
		t.Run(kind, func(t *testing.T) {
			f.defs[0].Type = kind
			for _, rows := range f.rows {
				rows[1].Type = kind
			}
			switch kind {
			case "lvmthin", "lvm", "zfspool":
				f.check(t, nil)
			default:
				f.check(t, errVaultClaimCapacityUnknown)
			}
		})
	}
	f.defs[0].Shared = 1
	for _, rows := range f.rows {
		rows[1].Shared = 1
	}
	f.check(t, errVaultClaimCapacityUnknown)
}

func TestVaultClaimCapacityUnknown(t *testing.T) {
	for name, edit := range map[string]func(f *vaultClaimFixture){
		"nil installation":     func(f *vaultClaimFixture) { f.in = nil },
		"vault disabled":       func(f *vaultClaimFixture) { f.in.Spec.Vault.Enabled = false },
		"size too small":       func(f *vaultClaimFixture) { f.in.Spec.Vault.SizeGiB = 15 },
		"size too large":       func(f *vaultClaimFixture) { f.in.Spec.Vault.SizeGiB = 4097 },
		"no system machines":   func(f *vaultClaimFixture) { f.in.Spec.Clusters[0].NodeGroups[0].Count = 0 },
		"no nodes":             func(f *vaultClaimFixture) { f.in.Spec.Clusters[0].NodeGroups[0].Nodes = nil },
		"duplicate node":       func(f *vaultClaimFixture) { f.in.Spec.Clusters[0].NodeGroups[0].Nodes[0] = "pve1" },
		"duplicate definition": func(f *vaultClaimFixture) { f.defs = append(f.defs, f.defs[0]) },
		"node excluded":        func(f *vaultClaimFixture) { f.defs[0].Nodes = "pve1,pve21" },
		"inactive":             func(f *vaultClaimFixture) { f.rows["pve2"][1].Active = 0 },
		"inconsistent total":   func(f *vaultClaimFixture) { f.rows["pve1"][1].Used++ },
	} {
		t.Run(name, func(t *testing.T) {
			f := newVaultClaimFixture(t)
			edit(&f)
			f.check(t, errVaultClaimCapacityUnknown)
		})
	}
}

func vaultClaimSpaceClient(t *testing.T, routes map[string]string) *pve.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := routes[r.Method+" "+r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"errors":{"path":"site details"}}`)
			return
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	c, err := pve.New(pve.Config{APIURL: srv.URL, TokenID: "proxcloud@pve!t1", Secret: "sec"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestVaultClaimSpaceProblem(t *testing.T) {
	f := newVaultClaimFixture(t)
	// The autoscaling floor places a machine on each host even with Count=0.
	g := &f.in.Spec.Clusters[0].NodeGroups[0]
	g.Count, g.Autoscale = 0, &Autoscale{Enabled: true, Min: 2, Max: 4}
	boot := f.in.Spec.Storage.Boot
	defs := fmt.Sprintf(`{"data":[{"storage":%q,"type":"lvmthin","content":"images,rootdir"}]}`, boot)
	row := func(avail int64) string {
		return fmt.Sprintf(`{"data":[{"storage":%q,"type":"lvmthin","content":"images","active":1,"enabled":1,"total":%d,"avail":%d}]}`, boot, 200*storeGiBBytes, avail)
	}
	room := row(170 * storeGiBBytes)
	tight := row(46*storeGiBBytes - 1)
	pve1, pve2 := "GET /api2/json/nodes/pve1/storage", "GET /api2/json/nodes/pve2/storage"
	list := "GET /api2/json/storage"
	for _, tc := range []struct {
		name   string
		routes map[string]string
		want   error
	}{
		{"fits", map[string]string{list: defs, pve1: room, pve2: room}, nil},
		{"short", map[string]string{list: defs, pve1: tight, pve2: room}, errVaultClaimCapacityShort},
		{"unreadable node", map[string]string{list: defs, pve2: room}, errVaultClaimCapacityUnknown},
		{"unreadable definitions", nil, errVaultClaimCapacityUnknown},
		{"missing boot store", map[string]string{list: `{"data":[]}`, pve1: room, pve2: room}, errVaultClaimCapacityUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Require the bare sentinel, not a wrapped provider error.
			if err := VaultClaimSpaceProblem(t.Context(), f.in, vaultClaimSpaceClient(t, tc.routes)); err != tc.want {
				t.Fatalf("got %v; want %v", err, tc.want)
			}
		})
	}
	c := vaultClaimSpaceClient(t, map[string]string{list: defs, pve1: room, pve2: room})
	g.Autoscale.Min = 1
	if err := VaultClaimSpaceProblem(t.Context(), f.in, c); err != errVaultClaimCapacityUnknown {
		t.Fatal("accepted a floor without a machine per chosen host", err)
	}
	f.in.Spec.Clusters = nil
	if err := VaultClaimSpaceProblem(t.Context(), f.in, c); err != errVaultClaimCapacityUnknown {
		t.Fatal("accepted missing placement", err)
	}
}
