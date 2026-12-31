package platformlife

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

type vaultClaimFixture struct {
	in   *Installation
	defs []pve.StorageDef
	rows map[string][]pve.NodeStorage
}

func newVaultClaimFixture(t *testing.T) vaultClaimFixture {
	t.Helper()
	_, in, _ := gatewayPreviewFixture(t)
	in.Spec.Vault = &VaultSpec{Enabled: true, Host: "vault.example.invalid", Address: "10.200.200.209", PortalSources: []string{"192.168.50.13/32"}, SizeGiB: 16, SnapshotBudgetGiB: 8}
	g := &in.Spec.Clusters[0].NodeGroups[0]
	g.Nodes, g.Count = []string{"pve2", "pve1"}, 2
	if g.Name != GroupSystem || in.Validate() != nil {
		t.Fatal("invalid system group fixture")
	}
	boot := in.Spec.Storage.Boot
	defs := []pve.StorageDef{{Storage: boot, Type: "lvmthin", Content: "images,rootdir"}, {Storage: "other"}}
	rows := map[string][]pve.NodeStorage{}
	for _, node := range g.Nodes {
		rows[node] = []pve.NodeStorage{{Storage: "other", Avail: math.MaxInt64}, {
			Storage: boot, Type: "lvmthin", Content: "images", Active: 1, Enabled: 1,
			Total: 200 * storeGiBBytes, Used: 30 * storeGiBBytes, Avail: 170 * storeGiBBytes,
		}}
	}
	return vaultClaimFixture{in: in, defs: defs, rows: rows}
}

func (f vaultClaimFixture) check(t *testing.T, pct float64, wantErr error) {
	t.Helper()
	if err := checkVaultClaimCapacity(f.in, f.defs, f.rows, pct); !errors.Is(err, wantErr) {
		t.Fatalf("got %v; want %v", err, wantErr)
	}
}

func TestVaultClaimCapacityEveryCandidate(t *testing.T) {
	const need = 16 * storeGiBBytes
	f := newVaultClaimFixture(t)
	before, _ := json.Marshal([]any{f.in, f.defs, f.rows})
	f.check(t, 15, nil)
	after, _ := json.Marshal([]any{f.in, f.defs, f.rows})
	if len(before) == 0 || !reflect.DeepEqual(before, after) {
		t.Fatal("the calculation changed installation state")
	}
	// Every candidate must hold the claim on its own boot store: one short
	// node refuses the claim, and two half-full views never pool into a fit.
	for _, node := range []string{"pve1", "pve2"} {
		f.rows[node][1].Avail = need - 1
		f.check(t, 15, errVaultClaimCapacityShort)
		f.rows[node][1].Avail = need
		f.check(t, 15, errVaultClaimCapacityShort) // 0% of the total kept free
		f.rows[node][1].Avail = 170 * storeGiBBytes
	}
	for _, node := range []string{"pve1", "pve2"} {
		f.rows[node][1].Avail = need
	}
	f.check(t, 15, errVaultClaimCapacityShort)
	// A shortage does not excuse missing data elsewhere. Unknown evidence
	// takes precedence, independent of node order.
	f.rows["pve2"] = nil
	f.check(t, 15, errVaultClaimCapacityUnknown)
}

func TestVaultClaimCapacityExactHeadroom(t *testing.T) {
	f := newVaultClaimFixture(t)
	const need = 16 * storeGiBBytes
	for _, tc := range []struct {
		pct            float64
		total, reserve int64
	}{
		{0, need, 0},
		{15, 200 * storeGiBBytes, 30 * storeGiBBytes},
		{12.5, 200 * storeGiBBytes, 25 * storeGiBBytes},
		{50, 1<<53 + 1, 1<<52 + 1},
		{50, math.MaxInt64, 1 << 62},
	} {
		for _, rows := range f.rows {
			rows[1].Total, rows[1].Avail, rows[1].Used = tc.total, need+tc.reserve, 0
		}
		f.check(t, tc.pct, nil)
		f.rows["pve2"][1].Avail--
		f.check(t, tc.pct, errVaultClaimCapacityShort)
	}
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
		"missing definition":   func(f *vaultClaimFixture) { f.defs = f.defs[1:] },
		"duplicate definition": func(f *vaultClaimFixture) { f.defs = append(f.defs, f.defs[0]) },
		"disabled storage":     func(f *vaultClaimFixture) { f.defs[0].Disable = 1 },
		"shared storage":       func(f *vaultClaimFixture) { f.defs[0].Shared = 1 },
		"unknown sharing":      func(f *vaultClaimFixture) { f.defs[0].Shared = 2 },
		"rbd backend":          func(f *vaultClaimFixture) { f.defs[0].Type = "rbd" },
		"nfs backend":          func(f *vaultClaimFixture) { f.defs[0].Type = "nfs" },
		"cephfs backend":       func(f *vaultClaimFixture) { f.defs[0].Type = "cephfs" },
		"no type":              func(f *vaultClaimFixture) { f.defs[0].Type = "" },
		"no images":            func(f *vaultClaimFixture) { f.defs[0].Content = "iso,rootdir" },
		"node excluded":        func(f *vaultClaimFixture) { f.defs[0].Nodes = "pve1,pve21" },
		"no measurements":      func(f *vaultClaimFixture) { f.rows = nil },
		"node missing":         func(f *vaultClaimFixture) { delete(f.rows, "pve1") },
		"storage missing":      func(f *vaultClaimFixture) { f.rows["pve2"] = f.rows["pve2"][:1] },
		"duplicate row":        func(f *vaultClaimFixture) { f.rows["pve1"] = append(f.rows["pve1"], f.rows["pve1"][1]) },
		"inactive":             func(f *vaultClaimFixture) { f.rows["pve2"][1].Active = 0 },
		"disabled on node":     func(f *vaultClaimFixture) { f.rows["pve1"][1].Enabled = 0 },
		"storage type drift":   func(f *vaultClaimFixture) { f.rows["pve1"][1].Type = "dir" },
		"sharing drift":        func(f *vaultClaimFixture) { f.rows["pve2"][1].Shared = 1 },
		"content drift":        func(f *vaultClaimFixture) { f.rows["pve1"][1].Content = "images-old" },
		"zero total":           func(f *vaultClaimFixture) { f.rows["pve1"][1].Total = 0 },
		"negative available":   func(f *vaultClaimFixture) { f.rows["pve2"][1].Avail = math.MinInt64 },
		"negative used":        func(f *vaultClaimFixture) { f.rows["pve1"][1].Used = -1 },
		"too much available":   func(f *vaultClaimFixture) { f.rows["pve1"][1].Avail = math.MaxInt64 },
		"too much used":        func(f *vaultClaimFixture) { f.rows["pve1"][1].Used = math.MaxInt64 },
		"inconsistent total":   func(f *vaultClaimFixture) { f.rows["pve1"][1].Used++ },
	} {
		t.Run(name, func(t *testing.T) {
			f := newVaultClaimFixture(t)
			edit(&f)
			f.check(t, 15, errVaultClaimCapacityUnknown)
		})
	}
	f := newVaultClaimFixture(t)
	for _, pct := range []float64{-1, 100, math.NaN(), math.Inf(1), math.Inf(-1)} {
		f.check(t, pct, errVaultClaimCapacityUnknown)
	}
}

// vaultClaimSpaceClient is a minimal Proxmox API fake: routes match on
// "METHOD path" and answer with the {"data": ...} envelope.
func vaultClaimSpaceClient(t *testing.T, routes map[string]string) *pve.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := routes[r.Method+" "+r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"errors":{"path":"no fake"}}`)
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
	boot := f.in.Spec.Storage.Boot
	defs := fmt.Sprintf(`{"data":[{"storage":%q,"type":"lvmthin","content":"images,rootdir"},{"storage":"other"}]}`, boot)
	row := func(total, used, avail int64) string {
		return fmt.Sprintf(`{"data":[{"storage":%q,"type":"lvmthin","content":"images","active":1,"enabled":1,"shared":0,"total":%d,"used":%d,"avail":%d}]}`, boot, total, used, avail)
	}
	room := row(200*storeGiBBytes, 30*storeGiBBytes, 170*storeGiBBytes)
	tight := row(200*storeGiBBytes, 184*storeGiBBytes, 16*storeGiBBytes) // 0% kept free after the claim
	pve1, pve2 := "GET /api2/json/nodes/pve1/storage", "GET /api2/json/nodes/pve2/storage"
	list := "GET /api2/json/storage"

	c := vaultClaimSpaceClient(t, map[string]string{list: defs, pve1: room, pve2: room})
	if err := VaultClaimSpaceProblem(t.Context(), f.in, c); err != nil {
		t.Fatal("every candidate has room:", err)
	}
	c = vaultClaimSpaceClient(t, map[string]string{list: defs, pve1: tight, pve2: room})
	if err := VaultClaimSpaceProblem(t.Context(), f.in, c); !errors.Is(err, errVaultClaimCapacityShort) {
		t.Fatal("one tight candidate must refuse the claim:", err)
	}
	c = vaultClaimSpaceClient(t, map[string]string{list: defs, pve2: room})
	if err := VaultClaimSpaceProblem(t.Context(), f.in, c); err == nil {
		t.Fatal("an unreadable candidate must refuse the claim")
	}
	c = vaultClaimSpaceClient(t, map[string]string{list: `{"data":[]}`, pve1: room, pve2: room})
	if err := VaultClaimSpaceProblem(t.Context(), f.in, c); !errors.Is(err, errVaultClaimCapacityUnknown) {
		t.Fatal("a missing boot store definition must be unknown:", err)
	}
	if err := VaultClaimSpaceProblem(t.Context(), nil, c); !errors.Is(err, errVaultClaimCapacityUnknown) {
		t.Fatal("a nil installation must be unknown:", err)
	}
	if err := VaultClaimSpaceProblem(t.Context(), f.in, nil); !errors.Is(err, errVaultClaimCapacityUnknown) {
		t.Fatal("a nil client must be unknown:", err)
	}
}
