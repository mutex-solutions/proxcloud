//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/truenas"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// exportNAS is a fake TrueNAS holding one NFS share: enough of the JSON-RPC surface for the export reconcile.
type exportNAS struct {
	mu       sync.Mutex
	networks []string
	maproot  string
	setperms int
	failing  bool
	updates  int
	onUpdate func() // runs at the moment the export changes
	name     string // the share's name; empty = "data"
	deleted  []string
	away     bool   // the pool is not imported: no dataset is listed, the parent neither
	noExport bool   // the dataset has no export
	noID     bool   // the export is listed without its id
	noPath   bool   // the export is listed without its path
	unlisted bool   // the query of the project's datasets leaves the share out
	old      string // a dataset under an earlier parent
}

func (n *exportNAS) current() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.networks
}

func (n *exportNAS) serve(t *testing.T, projectID string) string {
	t.Helper()
	if n.name == "" {
		n.name = "data"
	}
	dataset := "tank/shares/" + projectID + "-" + n.name
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			var req struct {
				ID     int               `json:"id"`
				Method string            `json:"method"`
				Params []json.RawMessage `json:"params"`
			}
			if err := wsjson.Read(r.Context(), conn, &req); err != nil {
				return
			}
			var result any = true
			resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
			n.mu.Lock()
			switch req.Method {
			case "auth.login_ex":
				result = map[string]any{"response_type": "SUCCESS"}
			case "pool.dataset.query":
				exact := strings.Contains(string(req.Params[0]), `"="`)
				if exact && !strings.Contains(string(req.Params[0]), dataset) {
					result = []any{}
					if n.old != "" && strings.Contains(string(req.Params[0]), `"`+n.old+`"`) {
						result = []any{map[string]any{"id": n.old}}
					}
				}
				if exact && strings.Contains(string(req.Params[0]), `"tank/shares"`) {
					result = []any{map[string]any{"id": "tank/shares", "available": map[string]any{"rawvalue": "1099511627776"}}}
				}
				if n.away || result == true && (slices.Contains(n.deleted, dataset) || n.unlisted && !exact) {
					result = []any{}
				}
				if result != true {
					break
				}
				result = []any{map[string]any{"id": dataset, "available": map[string]any{"rawvalue": "1099511627776"}, "user_properties": map[string]any{
					"proxcloud:project": map[string]any{"rawvalue": projectID}, "proxcloud:protocol": map[string]any{"rawvalue": "NFS"},
				}}}
			case "sharing.nfs.query":
				row := map[string]any{"id": 11, "path": "/mnt/" + dataset, "networks": n.networks, "maproot_user": nil, "maproot_group": nil}
				if n.maproot != "" {
					row["maproot_user"] = n.maproot
				}
				if n.noID {
					row["id"] = nil
				}
				if n.noPath {
					row["path"] = nil
				}
				result = []any{row}
				if n.noExport {
					result = []any{}
				}
			case "user.create":
				result = map[string]any{"id": 21, "uid": 3021}
			case "sharing.smb.create":
				result = map[string]any{"id": 12}
			case "sharing.nfs.create":
				result = map[string]any{"id": 11}
			case "filesystem.setperm":
				n.setperms++
				result = 7
			case "core.get_jobs":
				result = []any{map[string]any{"state": "SUCCESS"}}
			case "sharing.smb.query":
				result = []any{}
			case "pool.dataset.delete":
				var id string
				_ = json.Unmarshal(req.Params[0], &id)
				n.deleted = append(n.deleted, id)
			case "sharing.nfs.update":
				if n.failing {
					resp["error"] = map[string]any{"code": 1, "message": "NAS says no"}
					result = nil
					break
				}
				var body struct {
					Networks    []string `json:"networks"`
					MaprootUser *string  `json:"maproot_user"`
				}
				_ = json.Unmarshal(req.Params[1], &body)
				n.networks = body.Networks
				if body.MaprootUser == nil {
					n.maproot = ""
				}
				n.updates++
				if n.onUpdate != nil {
					n.onUpdate()
				}
			}
			n.mu.Unlock()
			if result != nil {
				resp["result"] = result
			}
			if err := wsjson.Write(r.Context(), conn, resp); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// Queue two creates and a resize at the same project lock. Each fits alone, no two fit together.
func TestShareQuotaSerializesCreatesAndResizes(t *testing.T) {
	f := newSbxFixture(t, nil)
	f.h.SetSDNLock(lock.New(f.db))
	nas := &exportNAS{}
	mustInsert(t, f.db, "externalService", pgdoc.M{"_id": "nas", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "truenas", "apiUrl": nas.serve(t, "pa"), "username": "u", "insecureTls": true, "parentDataset": "tank/shares", "defaultQuotaGiB": 10},
		"secret": pgdoc.M{"apiKey": "k"}})
	if _, err := f.db.C("project").SetByID(t.Context(), "pa", pgdoc.M{"services": []pgdoc.M{{"serviceId": "nas", "provider": "truenas"}}}, nil); err != nil {
		t.Fatal(err)
	}
	mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": "network", "projectId": "pa", "type": cloud.TypeNetwork, "data": pgdoc.M{"network": pgdoc.M{"cidr": "192.0.2.0/24"}}})
	mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": "data", "projectId": "pa", "serviceId": "nas", "type": cloud.TypeShare,
		"externalId": "tank/shares/pa-data", "data": pgdoc.M{"share": pgdoc.M{"sizeBytes": 1 << 30}}})
	mustInsert(t, f.db, "shedLock", pgdoc.M{"_id": "share-access-pa", "lockUntil": "2000-01-01T00:00:00Z"})
	answers := make(chan int, 3)
	order := func(path, body string) func() {
		return func() {
			code, out := f.do(sbxA, "POST", "/project/pa/cloud"+path, body)
			if code != http.StatusOK && (code != http.StatusConflict || !strings.Contains(out, "Quota exceeded for file shares")) {
				t.Errorf("%s: %d %s", body, code, out)
			}
			answers <- code
		}
	}
	whileLocked(t, f.db, "shedLock", "share-access-pa",
		order("/data/action", `{"action":"EXTEND","data":{"sizeGb":6}}`),
		order("", `{"type":"SHARE","data":{"name":"one","protocol":"NFS","sizeGb":6}}`),
		order("", `{"type":"SHARE","data":{"name":"two","protocol":"NFS","sizeGb":6}}`),
		func() {
			if len(answers) != 0 {
				t.Error("a share order did not wait for the project lock")
			}
		})
	close(answers)
	accepted := 0
	for code := range answers {
		if code == http.StatusOK {
			accepted++
		}
	}
	if accepted != 1 {
		t.Fatalf("accepted %d orders of 6 GiB under a 10 GiB quota, want 1", accepted)
	}
}

// The password of an SMB share is in the answer to its create and nowhere else, so nothing may keep that answer.
func TestShareCreateAnswerIsNotCached(t *testing.T) {
	f := newSbxFixture(t, nil)
	f.h.SetSDNLock(lock.New(f.db))
	nas := &exportNAS{}
	mustInsert(t, f.db, "externalService", pgdoc.M{"_id": "nas", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "truenas", "apiUrl": nas.serve(t, "pa"), "username": "u", "insecureTls": true, "parentDataset": "tank/shares"},
		"secret": pgdoc.M{"apiKey": "k"}})
	if _, err := f.db.C("project").SetByID(t.Context(), "pa", pgdoc.M{"services": []pgdoc.M{{"serviceId": "nas", "provider": "truenas"}}}, nil); err != nil {
		t.Fatal(err)
	}
	mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": "network", "projectId": "pa", "type": cloud.TypeNetwork, "data": pgdoc.M{"network": pgdoc.M{"cidr": "192.0.2.0/24"}}})
	req := httptest.NewRequest(http.MethodPost, "/project/pa/cloud", strings.NewReader(`{"type":"SHARE","data":{"name":"docs","protocol":"SMB","sizeGb":1}}`))
	req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: sbxA}))
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"password":"`) || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create an SMB share: %d, a password %v, Cache-Control %q", w.Code, strings.Contains(w.Body.String(), `"password":"`), w.Header().Get("Cache-Control"))
	}
}

type shareAccessFixture struct {
	db        *pgdoc.DB
	handler   *project.Handler
	ips       *project.PublicIPRepo
	nas       *exportNAS
	projectID string
}

func newShareAccessFixture(t *testing.T) *shareAccessFixture {
	t.Helper()
	ctx := context.Background()
	db := freshPG(t)
	repo := project.NewRepo(db)
	p, err := repo.Insert(ctx, &project.Project{Name: "a", Status: "ENABLED", OrganizationID: "o", Services: []any{
		map[string]any{"serviceId": "svc-pve"}, map[string]any{"serviceId": "svc-nas"}, map[string]any{"serviceId": "svc-k8s"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	nas := &exportNAS{networks: []string{"10.100.0.0/24", "10.89.0.10/32"}}
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "svc-pve", "type": externalservice.TypeCloud,
		"config": pgdoc.M{"provider": "proxmox"}})
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "svc-nas", "type": externalservice.TypeCloud,
		"config": pgdoc.M{"provider": "truenas", "apiUrl": nas.serve(t, p.ID), "username": "u", "insecureTls": true, "parentDataset": "tank/shares"},
		"secret": pgdoc.M{"apiKey": "k"}})
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "svc-k8s", "type": externalservice.TypeCloud,
		"config": pgdoc.M{"provider": "kamaji", "cluster": pgdoc.M{"sharedWorkers": pgdoc.M{"bridge": "vmbrw"}}}})
	mustInsert(t, db, "pvePublicIp", pgdoc.M{"_id": "svc-pve/vmbr1/10.89.0.10", "serviceId": "svc-pve", "networkId": "vmbr1",
		"ip": "10.89.0.10", "prefix": 24, "projectId": p.ID, "serverId": "100", "nic": "net1"})
	cloudRepo := cloud.NewRepo(db)
	if _, err := cloudRepo.Insert(ctx, &cloud.CloudResource{ServiceID: "svc-pve", ProjectID: p.ID, Type: cloud.TypeNetwork, ExternalID: "v1",
		Data: map[string]any{"network": map[string]any{"cidr": "10.100.0.0/24", "subnets": []any{"10.100.0.0/24", "10.100.1.0/24"}}}}); err != nil {
		t.Fatal(err)
	}
	svc := project.NewService(repo, nil, nil, nil, nil)
	es := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("k"))
	h := project.NewHandler(svc, nil, nil, nil, nil, nil, cloudRepo, es, nil, nil, "")
	ips := project.NewPublicIPRepo(db)
	h.SetPublicIPs(ips)
	return &shareAccessFixture{db: db, handler: h, ips: ips, nas: nas, projectID: p.ID}
}

func (f *shareAccessFixture) held(t *testing.T) int {
	t.Helper()
	n, err := f.ips.CountForProject(context.Background(), "svc-pve", f.projectID)
	if err != nil {
		t.Fatal(err)
	}
	return int(n)
}

// A public address released while a share's export lists it: it comes off the export before the row goes, because the
// row is what keeps it from being reallocated to another tenant.
func TestReleasedAddressLeavesExportsFirst(t *testing.T) {
	ctx := context.Background()
	f := newShareAccessFixture(t)
	heldAtUpdate := -1
	f.nas.onUpdate = func() { heldAtUpdate = f.held(t) }

	if err := f.ips.ReleaseNIC(ctx, "svc-pve", "100", "net1"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.nas.current(), ","); strings.Contains(got, "10.89.0.10") {
		t.Fatalf("export still lists the released address: %s", got)
	}
	if heldAtUpdate != 1 {
		t.Fatalf("address was held by %d rows when the export changed, want 1", heldAtUpdate)
	}
	if n := f.held(t); n != 0 {
		t.Fatalf("%d rows left", n)
	}
}

// A NAS that refuses: the address stays allocated, so no other tenant can get it while the export lists it.
func TestReleaseFailsClosedWhenTheExportCannotBeUpdated(t *testing.T) {
	ctx := context.Background()
	f := newShareAccessFixture(t)
	f.nas.failing = true
	if err := f.ips.ReleaseServer(ctx, "svc-pve", "100"); err == nil {
		t.Fatal("release succeeded with a stale export")
	}
	if n := f.held(t); n != 1 {
		t.Fatalf("address was freed: %d rows", n)
	}
	f.nas.failing = false
	if err := f.ips.ReleaseServer(ctx, "svc-pve", "100"); err != nil {
		t.Fatal(err)
	}
	if n := f.held(t); n != 0 {
		t.Fatalf("retry left %d rows", n)
	}
}

// An export from before root squash, with the right addresses: the sync still brings it in line, once.
func TestReconcileShareAccessSquashesAnOldExport(t *testing.T) {
	ctx := context.Background()
	f := newShareAccessFixture(t)
	f.nas.networks = []string{"10.100.0.0/24", "10.100.1.0/24", "10.89.0.10/32"}
	f.nas.maproot = "root"
	if err := f.handler.ReconcileShareAccess(ctx, f.projectID); err != nil {
		t.Fatal(err)
	}
	if f.nas.maproot != "" || f.nas.updates != 1 || f.nas.setperms != 1 {
		t.Fatalf("maproot=%q updates=%d setperms=%d", f.nas.maproot, f.nas.updates, f.nas.setperms)
	}
	if err := f.handler.ReconcileShareAccess(ctx, f.projectID); err != nil {
		t.Fatal(err)
	}
	if f.nas.updates != 1 || f.nas.setperms != 1 {
		t.Fatalf("a second pass changed it again: updates=%d setperms=%d", f.nas.updates, f.nas.setperms)
	}
}

// The sync's backstop rewrites a stale export, every subnet of a network included, and leaves a correct one alone.
func TestReconcileShareAccessRewritesStaleExports(t *testing.T) {
	ctx := context.Background()
	f := newShareAccessFixture(t)
	f.nas.networks = []string{"10.100.0.0/24", "10.89.0.10/32", "10.200.7.7/32"}
	if err := f.handler.ReconcileShareAccess(ctx, f.projectID); err != nil {
		t.Fatal(err)
	}
	want := "10.100.0.0/24,10.100.1.0/24,10.89.0.10/32"
	if got := strings.Join(f.nas.current(), ","); got != want {
		t.Fatalf("export = %s, want %s", got, want)
	}
	if err := f.handler.ReconcileShareAccess(ctx, f.projectID); err != nil {
		t.Fatal(err)
	}
	if f.nas.updates != 1 {
		t.Fatalf("%d writes, want 1: an unchanged export must not be rewritten", f.nas.updates)
	}
}

func (f *shareAccessFixture) reserve(t *testing.T, network, ip, cluster string) {
	t.Helper()
	mustInsert(t, f.db, "pvePublicIp", pgdoc.M{"_id": "svc-pve/" + network + "/" + ip, "serviceId": "svc-pve", "networkId": network,
		"ip": ip, "prefix": 24, "projectId": f.projectID, "serverId": "k8s:" + cluster, "nic": project.ReservedNIC})
}

func (f *shareAccessFixture) clusterRows(t *testing.T, network string) int {
	t.Helper()
	rows, err := f.ips.InNetwork(context.Background(), "svc-pve", network)
	if err != nil {
		t.Fatal(err)
	}
	return len(rows)
}

// A cluster on a project network is covered by the subnet, so its addresses never reach an export on their own: a row
// left on a deleted vnet would keep a freed CIDR's addresses open to the tenant it goes to next.
func TestProjectNetworkClusterAddressesStayOffExports(t *testing.T) {
	ctx := context.Background()
	f := newShareAccessFixture(t)
	f.reserve(t, "v1", "10.100.0.250", "pc-c-live")
	f.reserve(t, "v-deleted", "10.100.9.250", "pc-c-stale")
	f.nas.networks = []string{"10.100.0.0/24", "10.100.9.250/32"} // written before this rule
	if err := f.handler.ReconcileShareAccess(ctx, f.projectID); err != nil {
		t.Fatal(err)
	}
	want := "10.100.0.0/24,10.100.1.0/24,10.89.0.10/32"
	if got := strings.Join(f.nas.current(), ","); got != want {
		t.Fatalf("export = %s, want %s", got, want)
	}
}

// A shared worker pool sits on no project network, so its addresses are listed, and go through the same guard as a
// public address: off the exports first, and held if the NAS refuses.
func TestSharedPoolClusterAddressLeavesExportsFirst(t *testing.T) {
	ctx := context.Background()
	f := newShareAccessFixture(t)
	f.reserve(t, "vmbrw", "10.89.0.99", "pc-c-a")
	if err := f.handler.ReconcileShareAccess(ctx, f.projectID); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.nas.current(), ","); !strings.Contains(got, "10.89.0.99/32") {
		t.Fatalf("a shared worker is off the export: %s", got)
	}

	f.nas.failing = true
	if err := f.ips.ReleaseServer(ctx, "svc-pve", "k8s:pc-c-a"); err == nil {
		t.Fatal("release succeeded with a stale export")
	}
	if n := f.clusterRows(t, "vmbrw"); n != 1 {
		t.Fatalf("address was freed while exported: %d rows", n)
	}

	f.nas.failing = false
	heldAtUpdate := -1
	f.nas.onUpdate = func() { heldAtUpdate = f.clusterRows(t, "vmbrw") }
	if err := f.ips.ReleaseServer(ctx, "svc-pve", "k8s:pc-c-a"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.nas.current(), ","); strings.Contains(got, "10.89.0.99") {
		t.Fatalf("export still lists the released address: %s", got)
	}
	if heldAtUpdate != 1 || f.clusterRows(t, "vmbrw") != 0 {
		t.Fatalf("held at update = %d, rows left = %d", heldAtUpdate, f.clusterRows(t, "vmbrw"))
	}
}

type failingServices struct{ err error }

func (s failingServices) Get(context.Context, string) (*externalservice.ExternalService, error) {
	return nil, s.err
}

// A failed read of the compute provider says nothing about it: the sweep must keep the marker and retry. A provider
// that is really gone has no tokens left to revoke, and everything else is still released.
func TestClusterReleaseKeepsItsRecordUntilDone(t *testing.T) {
	ctx := context.Background()
	f := newShareAccessFixture(t)
	f.reserve(t, "vmbrw", "10.89.0.99", "pc-c-a")
	cloudRepo := cloud.NewRepo(f.db)
	if err := project.KamajiReleaseCluster(failingServices{errors.New("db down")}, cloudRepo, nil, f.ips, false, nil)(ctx, "svc-pve", f.projectID, "pc-c-a"); err == nil {
		t.Fatal("release reported success after a failed provider read")
	}
	if n := f.clusterRows(t, "vmbrw"); n != 1 {
		t.Fatalf("%d rows after a failed read", n)
	}

	es := externalservice.NewService(externalservice.NewRepo(f.db), textcrypt.New("k"))
	if err := project.KamajiReleaseCluster(es, cloudRepo, nil, f.ips, false, nil)(ctx, "no-such-provider", f.projectID, "pc-c-a"); err != nil {
		t.Fatal(err)
	}

	// A CSI step that fails keeps the marker (an error), and the addresses go all the same; it runs on every retry.
	f.reserve(t, "vmbrx", "10.89.0.98", "pc-c-b")
	calls := 0
	csiFails := func(_ context.Context, id string) error {
		calls++
		if id != "pc-c-b" {
			t.Errorf("csi release of %s", id)
		}
		return errors.New("disk in use")
	}
	release := project.KamajiReleaseCluster(es, cloudRepo, nil, f.ips, false, csiFails)
	for i := 0; i < 2; i++ {
		if err := release(ctx, "svc-pve", f.projectID, "pc-c-b"); err == nil || !strings.Contains(err.Error(), "disk in use") {
			t.Fatalf("release with a failing CSI step: %v", err)
		}
	}
	if n := f.clusterRows(t, "vmbrx"); n != 0 || calls != 2 {
		t.Fatalf("%d address rows left, %d CSI calls", n, calls)
	}
}

// The dataset goes from the NAS its share row names. A broken provider holding nothing of this cluster is not asked.
func TestClusterReleaseOnlyTouchesTheNASHoldingItsDataset(t *testing.T) {
	ctx := context.Background()
	f := newShareAccessFixture(t)
	mustInsert(t, f.db, "externalService", pgdoc.M{"_id": "svc-dead", "type": externalservice.TypeCloud,
		"config": pgdoc.M{"provider": "truenas", "apiUrl": "https://127.0.0.1:1", "username": "u", "insecureTls": true, "parentDataset": "tank/shares"},
		"secret": pgdoc.M{"apiKey": "k"}})
	es := externalservice.NewService(externalservice.NewRepo(f.db), textcrypt.New("k"))
	cloudRepo := cloud.NewRepo(f.db)
	release := project.KamajiReleaseCluster(es, cloudRepo, nil, f.ips, true, nil)

	// No share row: nothing on any NAS to reach.
	f.reserve(t, "vmbrw", "10.89.0.99", "pc-c-a")
	if err := release(ctx, "svc-pve", f.projectID, "pc-c-a"); err != nil {
		t.Fatal(err)
	}
	if n := f.clusterRows(t, "vmbrw"); n != 0 {
		t.Fatalf("%d rows left", n)
	}

	// A row on the fake NAS: its dataset goes, even though the dead provider is still registered.
	nas := &exportNAS{name: "k8s-pc-c-b"}
	url := nas.serve(t, f.projectID)
	mustInsert(t, f.db, "externalService", pgdoc.M{"_id": "svc-nas2", "type": externalservice.TypeCloud,
		"config": pgdoc.M{"provider": "truenas", "apiUrl": url, "username": "u", "insecureTls": true, "parentDataset": "tank/shares"},
		"secret": pgdoc.M{"apiKey": "k"}})
	dataset := "tank/shares/" + f.projectID + "-k8s-pc-c-b"
	if _, err := cloudRepo.Insert(ctx, &cloud.CloudResource{ServiceID: "svc-nas2", ProjectID: f.projectID, Type: cloud.TypeShare, ExternalID: dataset}); err != nil {
		t.Fatal(err)
	}
	if err := release(ctx, "svc-pve", f.projectID, "pc-c-b"); err != nil {
		t.Fatal(err)
	}
	if len(nas.deleted) != 1 || nas.deleted[0] != dataset {
		t.Fatalf("deleted = %v, want %s", nas.deleted, dataset)
	}
}

// A provider's NAT address stays on the export through the sync and through a release, and leaves with the setting. A
// provider without the setting holds only the project's addresses, as the other tests here show.
func TestSNATSourceFollowsTheProviderSetting(t *testing.T) {
	ctx := context.Background()
	f := newShareAccessFixture(t)
	setSNAT := func(v any) {
		t.Helper()
		if _, err := f.db.Pool.Exec(ctx, `UPDATE "externalService" SET doc = jsonb_set(doc, '{config,snatSources}', $1::jsonb) WHERE id = 'svc-nas'`, v); err != nil {
			t.Fatal(err)
		}
	}
	const own = "10.100.0.0/24,10.100.1.0/24,10.89.0.10/32"

	setSNAT(`["192.0.2.1"]`)
	f.nas.networks = []string{"10.100.0.0/24", "10.89.0.10/32"}
	if err := f.handler.ReconcileShareAccess(ctx, f.projectID); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.nas.current(), ","); got != own+",192.0.2.1/32" {
		t.Fatalf("with the setting: %s", got)
	}
	writes := f.nas.updates
	if err := f.handler.ReconcileShareAccess(ctx, f.projectID); err != nil {
		t.Fatal(err)
	}
	if f.nas.updates != writes {
		t.Fatal("a current export was rewritten")
	}

	if err := f.ips.ReleaseServer(ctx, "svc-pve", "100"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.nas.current(), ","); got != "10.100.0.0/24,10.100.1.0/24,192.0.2.1/32" {
		t.Fatalf("after a release: %s", got)
	}

	setSNAT(`[]`)
	if err := f.handler.ReconcileShareAccess(ctx, f.projectID); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.nas.current(), ","); got != "10.100.0.0/24,10.100.1.0/24" {
		t.Fatalf("setting removed: %s", got)
	}
}

// A dataset that a cut create left has no export, so nothing on the NAS lists an address of the project: it holds back
// neither the release of an address or subnet nor the sync.
func TestShareWithoutExportHoldsNoAddress(t *testing.T) {
	f := newShareAccessFixture(t)
	f.nas.noExport = true
	if err := f.handler.ReconcileShareAccess(t.Context(), f.projectID); err != nil {
		t.Fatal(err)
	}
	if err := f.ips.ReleaseNIC(t.Context(), "svc-pve", "100", "net1"); err != nil || f.held(t) != 0 || f.nas.updates != 0 {
		t.Fatalf("%v, %d addresses held, %d exports written", err, f.held(t), f.nas.updates)
	}
}

// An export that the NAS lists without its id or path still lists the address, which stays held.
func TestIncompleteExportHoldsItsAddress(t *testing.T) {
	f := newShareAccessFixture(t)
	for _, lack := range []*bool{&f.nas.noID, &f.nas.noPath} {
		*lack = true
		if err := f.ips.ReleaseNIC(t.Context(), "svc-pve", "100", "net1"); err == nil || f.held(t) != 1 {
			t.Fatalf("%v, %d addresses held", err, f.held(t))
		}
		*lack = false
	}
}

// A share whose dataset the NAS leaves out of the project's list still exports to the address, which stays held. Once the
// dataset is gone too, nothing holds it.
func TestShareLeftOutOfTheListHoldsItsAddress(t *testing.T) {
	f := newShareAccessFixture(t)
	mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": "data", "projectId": f.projectID, "serviceId": "svc-nas", "type": cloud.TypeShare,
		"externalId": "tank/shares/" + f.projectID + "-data", "data": pgdoc.M{"share": pgdoc.M{"name": "data"}}})
	f.nas.unlisted = true
	if err := f.ips.ReleaseNIC(t.Context(), "svc-pve", "100", "net1"); err == nil || f.held(t) != 1 || f.nas.updates != 0 {
		t.Fatalf("%v, %d addresses held, %d exports written", err, f.held(t), f.nas.updates)
	}
	f.nas.deleted = []string{"tank/shares/" + f.projectID + "-data"}
	if err := f.ips.ReleaseNIC(t.Context(), "svc-pve", "100", "net1"); err != nil || f.held(t) != 0 {
		t.Fatalf("%v, %d addresses held", err, f.held(t))
	}
}

// The NAS answers while the pool with the shares is not imported. The project waits for it, and then its data goes.
func TestTeardownWaitsForThePoolOfTheShares(t *testing.T) {
	ctx := t.Context()
	e := newTeardownEnv(t)
	nas := &exportNAS{away: true}
	mustInsert(t, e.db, "externalService", pgdoc.M{"_id": "nas", "type": externalservice.TypeCloud,
		"config": pgdoc.M{"provider": "truenas", "apiUrl": nas.serve(t, "p1"), "username": "u", "insecureTls": true, "parentDataset": "tank/shares"},
		"secret": pgdoc.M{"apiKey": "k"}})
	mustInsert(t, e.db, "project", pgdoc.M{"_id": "p1", "name": "p1", "status": project.StatusDeleteInProgress,
		"services": []pgdoc.M{{"serviceId": "nas", "provider": "truenas"}}})
	mustInsert(t, e.db, "cloudResource", pgdoc.M{"_id": "data", "projectId": "p1", "serviceId": "nas", "type": cloud.TypeShare,
		"externalId": "tank/shares/p1-data", "data": pgdoc.M{"share": pgdoc.M{"name": "data"}}})
	rows := func() int64 {
		t.Helper()
		n, err := e.db.C("cloudResource").Count(ctx, pgdoc.M{"projectId": "p1"})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if err := e.h.TeardownProject(ctx, "p1"); err == nil || rows() != 1 || len(nas.deleted) != 0 {
		t.Fatalf("without the pool: %v, %d rows, deleted %v", err, rows(), nas.deleted)
	}
	e.status(t, "p1", project.StatusDeleteInProgress)
	nas.mu.Lock()
	nas.away, nas.unlisted = false, true
	nas.mu.Unlock()
	// A sync that saw this list keeps the row: it is what the deletion finds the dataset by.
	es, err := externalservice.NewService(externalservice.NewRepo(e.db), textcrypt.New("k")).Get(ctx, "nas")
	if err != nil {
		t.Fatal(err)
	}
	ts, err := es.TrueNASService()
	if err != nil {
		t.Fatal(err)
	}
	defer ts.C.Close()
	sync := func() error {
		_, err := providers.Reconcile(ctx, ts.ShareSyncProvider("r1", "p1"), cloud.NewRepo(e.db), "nas", time.Now().UTC())
		return err
	}
	if err := sync(); !errors.Is(err, truenas.ErrShare) || rows() != 1 {
		t.Fatalf("a sync that leaves out the share: %v, %d rows", err, rows())
	}
	if err := e.h.TeardownProject(ctx, "p1"); err == nil || rows() != 1 || len(nas.deleted) != 0 {
		t.Fatalf("with a share that the list leaves out: %v, %d rows, deleted %v", err, rows(), nas.deleted)
	}
	nas.mu.Lock()
	nas.unlisted = false
	nas.mu.Unlock()
	if err := sync(); err != nil || rows() != 1 {
		t.Fatalf("a sync with the whole list: %v, %d rows", err, rows())
	}
	if err := e.h.TeardownProject(ctx, "p1"); err != nil || rows() != 0 || !slices.Contains(nas.deleted, "tank/shares/p1-data") {
		t.Fatalf("with the pool back: %v, %d rows, deleted %v", err, rows(), nas.deleted)
	}
	e.status(t, "p1", project.StatusDeleted)
}

// The operator gave the provider another parentDataset while a project waited. A share row from before it names a dataset
// under the earlier one: the project waits, with the reason, while the NAS has that dataset, and ends once it is gone.
func TestTeardownOfAShareUnderAnEarlierParent(t *testing.T) {
	ctx := t.Context()
	e := newTeardownEnv(t)
	nas := &exportNAS{old: "old/shares/p1-data", deleted: []string{"tank/shares/p1-data"}}
	mustInsert(t, e.db, "externalService", pgdoc.M{"_id": "nas", "type": externalservice.TypeCloud,
		"config": pgdoc.M{"provider": "truenas", "apiUrl": nas.serve(t, "p1"), "username": "u", "insecureTls": true, "parentDataset": "tank/shares"},
		"secret": pgdoc.M{"apiKey": "k"}})
	mustInsert(t, e.db, "project", pgdoc.M{"_id": "p1", "name": "p1", "status": project.StatusDeleteInProgress,
		"services": []pgdoc.M{{"serviceId": "nas", "provider": "truenas"}}})
	mustInsert(t, e.db, "cloudResource", pgdoc.M{"_id": "data", "projectId": "p1", "serviceId": "nas", "type": cloud.TypeShare,
		"externalId": nas.old, "data": pgdoc.M{"share": pgdoc.M{"name": "data"}}})
	pass := func() (left int64, reason string, err error) {
		t.Helper()
		err = e.h.TeardownProject(ctx, "p1")
		left, cerr := e.db.C("cloudResource").Count(ctx, pgdoc.M{"projectId": "p1"})
		p, perr := project.NewRepo(e.db).FindByID(ctx, "p1")
		if cerr != nil || perr != nil {
			t.Fatal(cerr, perr)
		}
		return left, p.ProvisionFailures["nas"].Message, err
	}
	if left, reason, err := pass(); err == nil || left != 1 || !strings.Contains(reason, nas.old) || len(nas.deleted) != 1 {
		t.Fatalf("with the earlier dataset: %v, %d rows, reason %q, deleted %v", err, left, reason, nas.deleted)
	}
	e.status(t, "p1", project.StatusDeleteInProgress)
	nas.mu.Lock()
	nas.old = ""
	nas.mu.Unlock()
	if left, reason, err := pass(); err != nil || left != 0 || reason != "" {
		t.Fatalf("without the earlier dataset: %v, %d rows, reason %q", err, left, reason)
	}
	e.status(t, "p1", project.StatusDeleted)
}

// A NAS that does not answer at a project's end: its export may still list the project's addresses, so nothing that gives
// them back may run. The Proxmox teardown waits for the next sweep.
func TestTeardownKeepsAddressesWhileASharesExportIsLeft(t *testing.T) {
	ctx := context.Background()
	f := newShareAccessFixture(t)
	if _, err := f.db.C("externalService").SetByID(ctx, "svc-nas", pgdoc.M{"config.apiUrl": "wss://127.0.0.1:1/api/current"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.C("project").SetByID(ctx, f.projectID, pgdoc.M{"status": project.StatusDeleteInProgress,
		"services": []pgdoc.M{{"serviceId": "svc-nas"}, {"serviceId": "svc-pve"}}}, nil); err != nil {
		t.Fatal(err)
	}
	proxmox := 0
	f.handler.SetProxmox(func(*externalservice.ExternalService) (*pve.Service, error) {
		proxmox++
		return nil, errors.New("not in this test")
	})
	if err := f.handler.TeardownProject(ctx, f.projectID); err == nil {
		t.Fatal("the teardown is called complete")
	}
	if proxmox != 0 || f.held(t) != 1 {
		t.Fatalf("Proxmox was asked %d times and %d address rows are held, want 0 and 1", proxmox, f.held(t))
	}
}
