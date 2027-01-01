package project

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/internal/templateupdates"
)

// Start a disposable PostgreSQL (trust authentication, TCP disabled) and point
// KAMAJI_GPU_LEASE_TEST_SOCKET to its socket file, e.g. /tmp/lease-test/.s.PGSQL.5432.
// The fixture never reads an application DSN and creates its own schema.
func leaseTestSocket(t *testing.T) (dir, port string) {
	t.Helper()
	socket := os.Getenv("KAMAJI_GPU_LEASE_TEST_SOCKET")
	if socket == "" {
		t.Skip("set KAMAJI_GPU_LEASE_TEST_SOCKET to a disposable PostgreSQL Unix socket")
	}
	port, hasPrefix := strings.CutPrefix(filepath.Base(socket), ".s.PGSQL.")
	if _, err := strconv.ParseUint(port, 10, 16); !filepath.IsAbs(socket) || !hasPrefix || strings.Contains(socket, ",") || err != nil {
		t.Fatal("KAMAJI_GPU_LEASE_TEST_SOCKET must be an absolute PostgreSQL Unix socket path")
	}
	if fi, err := os.Lstat(socket); err != nil || fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("missing disposable Unix socket at %s: %v", socket, err)
	}
	return filepath.Dir(socket), port
}

func kamajiGroupsLeaseDB(t *testing.T) *pgdoc.DB {
	t.Helper()
	dir, port := leaseTestSocket(t)
	u := url.URL{Scheme: "postgres", Path: "/postgres", User: url.User("postgres")}
	q := url.Values{"host": {dir}, "port": {port}, "sslmode": {"disable"}}
	u.RawQuery = q.Encode()
	admin, err := pgx.Connect(t.Context(), u.String())
	if err != nil {
		t.Fatal(err)
	}
	schema := pgx.Identifier{"kamaji_lease_" + pgdoc.NewID()}.Sanitize()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
		_ = admin.Close(ctx)
	})
	if _, err := admin.Exec(t.Context(), "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	dsn := u.String()
	db, err := pgdoc.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close(context.Background()) })
	return db
}

func TestKamajiSetNodeGroupsApplicationLease(t *testing.T) {
	db := kamajiGroupsLeaseDB(t)
	for _, when := range []string{"placement-read", "acl-in-flight", "apply-error", "apply-ack-after-loss"} {
		t.Run(when, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			k8sID, pveID, projectID := "k8s-"+pgdoc.NewID(), "pve-"+pgdoc.NewID(), pgdoc.NewID()
			cpu, gpu := pgdoc.NewID(), pgdoc.NewID()
			const clusterID = "pc-c-lease-qa"
			const version = "1.37.4"
			const gpuMapping = "k8s-3090"
			for _, row := range []pgdoc.M{
				{"_id": cpu, "slug": "cpu", "vcpus": 2, "ramMb": 2048, "diskGb": 20, "active": true},
				{"_id": gpu, "slug": "gpu", "vcpus": 2, "ramMb": 2048, "diskGb": 20, "gpuModel": "NVIDIA_3090", "gpuCount": 1, "active": true},
			} {
				if _, err := db.C("flavor").InsertOne(ctx, row); err != nil {
					t.Fatal(err)
				}
			}
			for _, row := range []pgdoc.M{
				{"_id": k8sID, "type": externalservice.TypeCloud, "config": map[string]any{"provider": "kamaji"}},
				{"_id": pveID, "type": externalservice.TypeCloud, "config": map[string]any{
					"provider": "proxmox", "region": "test", "nvidiaDriver": map[string]any{"geforce": true},
					"gpus": map[string]any{gpuMapping: map[string]any{"alias": "NVIDIA_3090", "kubernetes": true}},
				}},
			} {
				if _, err := db.C("externalService").InsertOne(ctx, row); err != nil {
					t.Fatal(err)
				}
			}
			cfg := kamaji.Config{ArgoNamespace: "argocd", ChartVersion: kamaji.GPUChartVersion,
				Defaults: kamaji.ClusterDefaults{RootVolumeGiB: 20, GPUNodeGroups: true, Versions: map[string]string{version: "pve1=9000"}}}
			oldGroups := []kamaji.NodeGroup{{Name: "cpu", FlavorID: cpu, Count: 1, Placement: map[string]int{"pve1": 1}, Cores: 2, MemoryMiB: 2048, RootVolumeGiB: 20,
				Tags: []string{pve.TagManaged, pve.FlavorTag("cpu"), "pc-k8s-" + clusterID}}}
			oldValues := map[string]any{"kubernetesVersion": version, "nodeGroups": kamaji.NodeGroupValues(cfg.Defaults, version, oldGroups),
				"proxmox": map[string]any{"region": "test", "storage": "local", "network": map[string]any{"bridge": "vmbr0"}}}
			api := &groupsLeaseQAAPI{computeID: pveID, app: map[string]any{
				"metadata": map[string]any{"name": clusterID, "labels": map[string]any{
					kamaji.LabelManagedBy: kamaji.ManagedByValue, kamaji.LabelService: k8sID, kamaji.LabelProject: projectID}},
				"spec": map[string]any{"source": map[string]any{"targetRevision": cfg.ChartVersion, "helm": map[string]any{"valuesObject": oldValues}}},
			}}
			ks := kamaji.NewWithAPI(api, cfg, k8sID)
			var mu sync.Mutex
			var lost, placement bool
			var expire context.CancelFunc
			var acl []string
			taken, released := 0, 0
			var firstWork context.Context
			ks.AppLock = func(parent context.Context, _ string, _, _ time.Duration) (context.Context, func(), bool, error) {
				mu.Lock()
				defer mu.Unlock()
				if taken != released || parent.Err() != nil {
					t.Error("expected a fresh App lock and a live parent")
				}
				work, cancel := context.WithCancel(parent)
				taken++
				if taken == 1 {
					firstWork, expire = work, cancel
				}
				return work, func() {
					mu.Lock()
					defer mu.Unlock()
					released++
					cancel()
				}, true, nil
			}
			lose := func() { // call under mu
				if lost || expire == nil {
					t.Error("lease loss must happen once, after acquisition")
					return
				}
				expire()
				lost = true
			}
			const gpuTemplate = "ubuntu-2604-nvidia-kube-v1.37.4-202612261200"
			const gpuTags = "proxcloud;pc-k8s;pc-k8s-1-37-4;pc-k8s-os-ubuntu-2604-nvidia;pc-v-202612261200"
			pveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				path := strings.TrimPrefix(r.URL.Path, "/api2/json")
				var data any = []any{}
				node := map[string]any{"node": "pve1", "type": "node", "status": "online", "maxcpu": 64, "maxmem": int64(128) << 30}
				switch {
				case r.Method == http.MethodPut && path == "/access/acl":
					if err := r.ParseForm(); err != nil {
						t.Error(err)
					}
					if r.Form.Get("path") != "/mapping/pci/"+gpuMapping || r.Form.Get("tokens") != "capmox@pve!"+clusterID ||
						r.Form.Get("roles") != "PVEMappingUser" || r.Form.Has("delete") {
						t.Errorf("unexpected ACL request: %v", r.Form)
					}
					state := "before-loss"
					if lost {
						state = "after-loss"
					}
					acl = append(acl, state)
					if when == "acl-in-flight" {
						lose() // the server has received this write; only the reply comes after loss
					}
					data = nil
				case r.Method != http.MethodGet:
					t.Errorf("unexpected Proxmox write %s %s", r.Method, path)
				case path == "/cluster/replication":
					placement = true // ReserveMem, inside the placement callback
					if taken != 1 || released != 0 {
						t.Error("placement must run under the edit's App lock")
					}
					if when == "placement-read" && !lost {
						lose() // the slow read returns only after ownership has been lost
					}
				case path == "/nodes" || (path == "/cluster/resources" && r.URL.Query().Get("type") == "node"):
					data = []any{node}
				case path == "/storage":
					data = []any{map[string]any{"storage": "local", "type": "dir", "content": "images"}}
				case path == "/cluster/resources" && r.URL.Query().Get("type") == "storage":
					data = []any{map[string]any{"type": "storage", "node": "pve1", "status": "available", "storage": "local", "maxdisk": int64(1) << 40, "content": "images"}}
				case path == "/cluster/resources" && r.URL.Query().Get("type") == "vm":
					data = []any{
						map[string]any{"type": "qemu", "vmid": 9000, "node": "pve1", "template": 1, "pool": pve.TemplatePool},
						map[string]any{"type": "qemu", "vmid": 9001, "node": "pve1", "template": 1, "pool": pve.TemplatePool, "name": gpuTemplate, "tags": gpuTags},
					}
				case path == "/nodes/pve1/qemu/9001/config":
					data = map[string]any{"template": 1, "name": gpuTemplate, "tags": gpuTags, "scsi0": "local:base-9001-disk-0,size=20G"}
				case path == "/cluster/mapping/pci":
					data = []any{map[string]any{"id": gpuMapping, "map": []string{
						"node=pve1,path=0000:18:00.0,id=10de:2204,iommugroup=18,description=proxcloud socket=0 at=pci0000:15/0000:18:00.0 peers=none",
						"node=pve1,path=0000:19:00.0,id=10de:2204,iommugroup=19,description=proxcloud socket=0 at=pci0000:15/0000:19:00.0 peers=none",
					}}}
				default:
					t.Errorf("unexpected Proxmox read %s?%s", path, r.URL.RawQuery)
					http.Error(w, "fixture does not serve this request", http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			}))
			defer pveSrv.Close()
			ps, err := pve.NewService(pve.Config{APIURL: pveSrv.URL, TokenID: "fake@pve!test", Secret: "fake"}, pveID, "pc-")
			if err != nil {
				t.Fatal(err)
			}
			h := &Handler{cloud: cloud.NewRepo(db), esSvc: externalservice.NewService(externalservice.NewRepo(db), nil), pveFlavors: pveflavor.New(db),
				pveReservations: NewPVEReservationRepo(db),
				sdnLock:         lock.New(db),
				kamajiFor:       func(*externalservice.ExternalService) (*kamaji.Service, error) { return ks, nil },
				pveFor:          func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil },
				nodesGetGPUs:    func(context.Context, string) (bool, error) { return true, nil },
			}
			es, err := h.esSvc.Get(ctx, k8sID)
			if err != nil {
				t.Fatal(err)
			}
			if marks, err := h.kamajiEverScaled(ctx); err != nil || marks[k8sID] || marks[kamajiGPUMark(k8sID)] {
				t.Fatalf("fixture must start unmarked: autoscale=%t GPU=%t err=%v", marks[k8sID], marks[kamajiGPUMark(k8sID)], err)
			}
			api.apply = func(work context.Context) error {
				marks, err := h.kamajiEverScaled(ctx)
				rows, rerr := h.pveReservations.active(ctx, pgdoc.M{"projectId": projectID}, time.Now().UTC())
				if err != nil || !marks[k8sID] || !marks[kamajiGPUMark(k8sID)] || rerr != nil || len(rows) != 1 || rows[0].GPUCount != 2 {
					t.Errorf("must mark provider and hold new GPU quota before apply; marks=%v (%v), reservations=%v (%v)", marks, err, rows, rerr)
				}
				mu.Lock()
				defer mu.Unlock()
				if taken != 1 || released != 0 || work.Err() != nil || !slices.Equal(acl, []string{"before-loss"}) {
					t.Error("apply must start under the edit's lease, after the grant")
				}
				if when == "apply-ack-after-loss" {
					lose()
					return nil // the API took the apply before the lease was lost, and acknowledges it
				}
				return errors.New("fixture failure after Application apply was dispatched")
			}
			api.assertLock = func(ctx context.Context, wantTaken, wantReleased int) {
				if err := ctx.Err(); err != nil {
					t.Errorf("expected a live context for post-apply work: %v", err)
				}
				mu.Lock()
				defer mu.Unlock()
				if taken != wantTaken || released != wantReleased {
					t.Errorf("App locks = %d/%d, want %d/%d", taken, released, wantTaken, wantReleased)
				}
			}
			cr := &cloud.CloudResource{ExternalID: clusterID, ServiceID: k8sID, ProjectID: projectID, Type: cloud.TypeKubernetesCluster}
			proj := &Project{ID: projectID, Quota: map[string]any{"gpu": map[string]any{"*": 8}}}
			w := httptest.NewRecorder()
			data := map[string]any{"nodeGroups": []kamaji.NodeGroup{
				{Name: "cpu", FlavorID: cpu, Count: 1}, {Name: "gpu", FlavorID: gpu, Autoscale: true, Min: 1, Max: 2},
			}}
			if !h.kamajiAction(w, httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil), proj, es, cr, "SET_NODE_GROUPS", data) {
				t.Fatal("handler did not recognize SET_NODE_GROUPS")
			}
			marks, err := h.kamajiEverScaled(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if rows, err := h.pveReservations.active(ctx, pgdoc.M{"projectId": projectID}, time.Now().UTC()); err != nil || len(rows) != 0 {
				t.Fatalf("temporary quota hold must be removed: %v (%v)", rows, err)
			}
			if release, acquired, err := db.TryAdvisoryLock(ctx, templateupdates.NvidiaNodeImagesLock(version)); err != nil || !acquired {
				t.Fatalf("temporary driver image lock was not released: %v", err)
			} else {
				release()
			}
			mu.Lock()
			defer mu.Unlock()
			autoMark, gpuMark := marks[k8sID], marks[kamajiGPUMark(k8sID)]
			t.Logf("placement=%t leaseLost=%t requestErr=%v ACL arrivals=%v autoscaleMark=%t gpuMark=%t appApplies=%d HTTP=%d %s",
				placement, lost, ctx.Err(), acl, autoMark, gpuMark, api.applies, w.Code, w.Body)
			succeeded := when == "apply-ack-after-loss"
			wantLocks := 1
			if succeeded {
				wantLocks = 2 // the edit plus its separate prune pass
			}
			if !placement || lost != (when != "apply-error") || taken != wantLocks || released != wantLocks || ctx.Err() != nil || firstWork.Err() == nil || (w.Code < 400) != succeeded {
				t.Fatalf("fixture failed to reach the intended path: locks=%d/%d", taken, released)
			}
			// Before apply, only requests that already reached Proxmox may survive. Once apply has
			// been dispatched, keep the already-issued marks and grant regardless of its reply.
			wantApplies, wantMarks := 0, false
			var wantACL []string
			if when != "placement-read" {
				wantACL = []string{"before-loss"}
			}
			if when == "apply-error" || succeeded {
				wantApplies, wantMarks = 1, true
			}
			if !slices.Equal(acl, wantACL) || autoMark != wantMarks || gpuMark != wantMarks || api.applies != wantApplies {
				t.Errorf("want ACL arrivals=%v both marks=%t appApplies=%d", wantACL, wantMarks, wantApplies)
			}
			wantPostApply := 0
			if succeeded {
				wantPostApply = 1
			}
			if api.readbacks != wantApplies || api.prunes != wantPostApply || api.refreshes != wantPostApply {
				t.Errorf("readbacks=%d prunes=%d refreshes=%d", api.readbacks, api.prunes, api.refreshes)
			}
		})
	}
}

type groupsLeaseQAAPI struct {
	kamaji.K8sAPI
	computeID                             string
	app                                   map[string]any
	apply                                 func(context.Context) error
	assertLock                            func(ctx context.Context, taken, released int)
	applies, readbacks, prunes, refreshes int
}

func (a *groupsLeaseQAAPI) GetApplication(ctx context.Context, _, _ string) (map[string]any, error) {
	if a.applies > 0 && a.readbacks == 0 {
		a.assertLock(ctx, 1, 0) // post-apply readback uses a live context even after loss
		a.readbacks++
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b, err := json.Marshal(a.app)
	if err != nil {
		return nil, err
	}
	var cp map[string]any
	if err := json.Unmarshal(b, &cp); err != nil {
		return nil, err
	}
	return cp, nil
}

func (a *groupsLeaseQAAPI) ListApplications(ctx context.Context, ns, selector string) ([]map[string]any, error) {
	if strings.Contains(selector, kamaji.LabelProject+"=") {
		a.assertLock(ctx, 2, 2) // provider refresh must not inherit the edit or prune lock
		a.refreshes++
		return nil, ctx.Err()
	}
	app, err := a.GetApplication(ctx, ns, "")
	return []map[string]any{app}, err
}

func (a *groupsLeaseQAAPI) SecretAnnotations(context.Context, string, string) (map[string]string, error) {
	return map[string]string{"proxcloud.io/compute-service": a.computeID}, nil
}

func (a *groupsLeaseQAAPI) ListMachineDeployments(ctx context.Context, _, _ string) ([]map[string]any, error) {
	if a.applies > 0 {
		a.assertLock(ctx, 2, 1)
		a.prunes++
	}
	return nil, ctx.Err()
}

func (a *groupsLeaseQAAPI) ListCRsAllNamespaces(context.Context, string, string, string, string) ([]map[string]any, error) {
	return nil, nil
}

func (a *groupsLeaseQAAPI) ListCRs(context.Context, string, string, string, string, string) ([]map[string]any, error) {
	return nil, nil
}

func (a *groupsLeaseQAAPI) ApplyApplication(ctx context.Context, app map[string]any) error {
	a.applies++
	if err := a.apply(ctx); err != nil {
		return err
	}
	a.app = app
	return nil
}
