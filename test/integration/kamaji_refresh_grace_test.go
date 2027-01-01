//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// createKube is offerKube with the writes a cluster create makes besides its Application.
type createKube struct {
	*offerKube
	onApply func() // runs once, right after the next Application is applied: what happens inside a create
	key     string
	secrets int
}

func (k *createKube) GetNamespace(_ context.Context, name string) (map[string]any, error) {
	return map[string]any{"kind": "Namespace", "apiVersion": "v1", "metadata": map[string]any{"name": name, "uid": "namespace-uid"}}, nil
}
func (k *createKube) ClusterObjectsLeft(context.Context, string, string) (bool, error) {
	return false, nil
}
func (k *createKube) CreateManagedObject(ctx context.Context, obj map[string]any) (map[string]any, error) {
	meta := obj["metadata"].(map[string]any)
	meta["uid"], meta["resourceVersion"] = pgdoc.NewID(), "1"
	if obj["kind"] == "Secret" {
		k.secrets++
		return obj, nil
	}
	return obj, k.ApplyApplication(ctx, obj)
}

func (k *createKube) EnsureNamespace(context.Context, string, map[string]string, map[string]string) error {
	return nil
}
func (k *createKube) ApplySecret(context.Context, string, string, map[string]string, map[string]string, map[string]string) error {
	k.secrets++
	return nil
}
func (k *createKube) DeleteSecret(context.Context, string, string) error { return nil }
func (k *createKube) ApplyApplication(ctx context.Context, app map[string]any) error {
	err := k.offerKube.ApplyApplication(ctx, app)
	if then := k.onApply; then != nil {
		k.onApply = nil
		then()
	}
	return err
}

// clusterRow is a cluster as the list answers it: its resource id and its id on the management cluster.
type clusterRow struct {
	ID         string `json:"id"`
	ExternalID string `json:"externalId"`
}

// clusterRig is project p1 with a Kubernetes service on a fake management cluster and the Proxmox it builds on, behind
// the project routes. call makes a request as the project's owner. The Proxmox is the fake of
// TestKubernetesCreateRefusedMint, with the ACL write accepted.
func clusterRig(t *testing.T) (call func(method, path, body string) (int, string), kube *createKube, rows *cloud.Repo) {
	t.Helper()
	db := freshPG(t)
	var mu sync.Mutex
	proxmox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		path := strings.TrimPrefix(r.URL.Path, "/api2/json")
		data := map[string]string{
			"/cluster/sdn/vnets":            `[{"vnet":"v1","zone":"pc"}]`,
			"/cluster/sdn/zones":            `[{"zone":"pc","type":"evpn"}]`,
			"/cluster/sdn/vnets/v1/subnets": `[{"cidr":"10.100.0.0/24","gateway":"10.100.0.1"}]`,
			"/storage":                      `[{"storage":"local","type":"dir","content":"iso,import"},{"storage":"nvme-u2","type":"zfspool","content":"images"}]`,
			"/cluster/resources": `[{"type":"storage","storage":"local","node":"pve1","status":"available"},
				{"type":"storage","storage":"nvme-u2","node":"pve1","status":"available"}]`,
			"/access/acl":              `[{"path":"/storage/local","type":"user","ugid":"capmox@pve","roleid":"PVEDatastoreAdmin","propagate":0}]`,
			"/access/users/capmox@pve": `{"groups":["proxcloud-kube"]}`,
			"/access/roles":            `[{"roleid":"PVEDatastoreAdmin","privs":"Datastore.Allocate,Datastore.AllocateSpace,Datastore.AllocateTemplate,Datastore.Audit"}]`,
			"/cluster/status":          `[{"type":"node","name":"pve1","online":1}]`,
			"/nodes":                   `[{"node":"pve1","status":"online"}]`,
		}
		switch body, ok := data[path]; {
		case r.Method == http.MethodGet && ok:
			fmt.Fprintf(w, `{"data":%s}`, body)
		case r.Method == http.MethodPost && strings.HasPrefix(path, "/access/users/capmox@pve/token/"):
			fmt.Fprintf(w, `{"data":{"full-tokenid":"capmox@pve!%s","value":"secret"}}`, path[strings.LastIndex(path, "/")+1:])
		case r.Method == http.MethodDelete && strings.Contains(path, "/token/"), r.Method == http.MethodPut && path == "/access/acl":
			fmt.Fprint(w, `{"data":null}`)
		default:
			t.Logf("the fake Proxmox has no answer for %s %s", r.Method, path)
			http.Error(w, "no fake for "+r.Method+" "+path, http.StatusNotImplemented)
		}
	}))
	t.Cleanup(proxmox.Close)

	kube = &createKube{offerKube: &offerKube{apps: map[string]map[string]any{}}}
	orgRepo, billingRepo, users := org.NewRepo(db), billing.NewRepo(db), user.NewRepo(db)
	rows = cloud.NewRepo(db)
	esSvc := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test-key"))
	h := project.NewHandler(project.NewService(project.NewRepo(db), orgRepo, billingRepo, users, nil), project.NewPolicy(org.NewPolicy(orgRepo)),
		org.NewService(orgRepo, billingRepo, nil), users, audit.NewService(audit.NewRepo(db), slog.Default()), billingRepo, rows, esSvc, nil, nil, "r1")
	h.SetProxmox(func(*externalservice.ExternalService) (*pve.Service, error) {
		return pve.NewService(pve.Config{APIURL: proxmox.URL, TokenID: pve.DefaultPlatformTokenID, Secret: "s"}, "pve", "pc-")
	})
	h.SetIdempotency(db.C("cloudIdempotency"), "a-fixture-key")
	h.SetKamaji(func(es *externalservice.ExternalService) (*kamaji.Service, error) {
		ks := kamaji.NewWithAPI(kube, es.KamajiConfig(), es.ID)
		ks.LifecycleStore = rows
		return ks, nil
	})
	flavors := pveflavor.New(db)
	if err := flavors.Save(context.Background(), &pveflavor.Flavor{Slug: "s2-medium", VCPUs: 2, RAMMb: 4096, DiskGb: 30, Active: true}); err != nil {
		t.Fatal(err)
	}
	h.SetPVEFlavors(flavors)
	h.SetPublicIPs(project.NewPublicIPRepo(db))
	router := chi.NewRouter()
	h.Routes(router)

	const owner = "owner-sub"
	for coll, docs := range map[string][]pgdoc.M{
		"users":                {{"sub": owner, "email": "o@example.org"}},
		"organization":         {{"_id": "o1", "name": "o", "billingProfileId": "bp1"}},
		"organization_members": {{"organizationId": "o1", "sub": owner, "roles": []string{"OWNER"}}},
		"externalService": {
			{"_id": "pve", "name": "pve", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic, "config": pgdoc.M{
				"provider": "proxmox", "regions": pgdoc.M{"r1": pgdoc.M{}},
				"storageProfiles": pgdoc.M{"fast": pgdoc.M{"storages": pgdoc.M{"*": "nvme-u2"}}}, "defaultStorageProfile": "fast",
				"network": pgdoc.M{"zones": pgdoc.M{"pc": pgdoc.M{}}}}},
			// A chart from before placement: the create goes straight to the grants.
			{"_id": "k8s", "name": "k8s", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic, "config": pgdoc.M{
				"provider": "kamaji", "region": "r1", "argocd": pgdoc.M{"chartVersion": "0.1.0"},
				"cluster": pgdoc.M{"versions": pgdoc.M{"1.35.10": "pve1=9200"}}}},
		},
		"project": {{"_id": "p1", "name": "p", "status": project.StatusEnabled, "organizationId": "o1",
			"memberships": []pgdoc.M{{"sub": owner, "role": project.RoleOwner}},
			"services": []any{
				pgdoc.M{"serviceId": "pve", "provider": "proxmox", "region": "r1", "pool": "pc-p1"},
				pgdoc.M{"serviceId": "k8s", "provider": "kamaji", "region": "r1"},
			}}},
		"cloudResource": {{"_id": "net1", "serviceId": "pve", "projectId": "p1", "type": cloud.TypeNetwork, "externalId": "v1",
			"data": pgdoc.M{"network": pgdoc.M{"vnet": "v1", "zone": "pc"}}}},
	} {
		for _, d := range docs {
			mustInsert(t, db, coll, d)
		}
	}
	call = func(method, path, body string) (int, string) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("x-service-id", "k8s")
		req.Header.Set("x-region-id", "r1")
		if kube.key != "" {
			req.Header.Set(project.IdempotencyKeyHeader, kube.key)
		}
		req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: owner}))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w.Code, strings.TrimSpace(w.Body.String())
	}
	return call, kube, rows
}

func TestClusterKeyAfterAddressShortage(t *testing.T) {
	for _, mode := range []string{"legacy", "registered"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			call, kube, rows := clusterRig(t)
			db := rows.DB()
			if mode == "registered" {
				if _, err := db.C("externalService").SetByID(ctx, "k8s", pgdoc.M{"config.cluster.lifecycle": pgdoc.M{
					"target": "mgmt", "epoch": "epoch", "argoNamespaceUid": "namespace-uid"}}, nil); err != nil {
					t.Fatal(err)
				}
			}
			ips := project.NewPublicIPRepo(db)
			pool := externalservice.PVEPublicNetwork{ID: "v1", CIDR: "10.100.0.0/24", Ranges: []string{"10.100.0.10-10.100.0.254"}}
			if _, err := ips.Reserve(ctx, "pve", "p1", "other", pool, 221); err != nil {
				t.Fatal(err)
			}
			if _, err := ips.Reserve(ctx, "pve", "p1", "last", pool, 1); err != nil {
				t.Fatal(err)
			}
			kube.key = "key-subnet"
			create := func(method, path, body string) (int, string) {
				code, answer := call(method, path, body)
				if code != 409 || !strings.Contains(answer, "23 free addresses, a cluster needs 24") || kube.secrets != 0 || len(kube.apps) != 0 {
					t.Fatalf("%d %s, secrets %d", code, answer, kube.secrets)
				}
				if got, err := rows.FindByServiceProjectAndType(ctx, "k8s", "p1", cloud.TypeKubernetesCluster); err != nil || len(got) != 0 {
					t.Fatal("cluster rows", len(got), err)
				}
				if got, err := ips.ForProject(ctx, "pve", "p1"); err != nil || len(got) != 222 {
					t.Fatal("leases", len(got), err)
				}
				if err := ips.ReleaseServer(ctx, "pve", "last"); err != nil {
					t.Fatal(err)
				}
				return call(method, path, body)
			}
			made := clusterCreate(t, create, "subnet")
			reg, err := rows.LookupClusterLifecycle(ctx, "k8s", "p1", made.ExternalID)
			if err != nil || (reg != nil && reg.Confirmed()) != (mode == "registered") {
				t.Fatal("registration", err)
			}
		})
	}
}

// clusterCreate creates a cluster of p1 through the create route and answers it as the create did.
func clusterCreate(t *testing.T, call func(method, path, body string) (int, string), name string) clusterRow {
	t.Helper()
	code, body := call(http.MethodPost, "/project/p1/cloud", fmt.Sprintf(`{"type":"KUBERNETES_CLUSTER","data":{"name":%q,"version":"1.35.10",
		"ha":false,"nodeGroups":[{"name":"workers","flavorId":"s2-medium","count":2,"rootVolumeGiB":30}],"networkId":"v1"}}`, name))
	var made struct {
		Data clusterRow `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &made); err != nil || code != http.StatusOK || made.Data.ID == "" {
		t.Fatalf("create %s: %d %s (%v)", name, code, body, err)
	}
	return made.Data
}

// clusterList is the list of p1's clusters, which refreshes the rows from the management cluster first, in the
// order of clusterRows.
func clusterList(t *testing.T, call func(method, path, body string) (int, string)) []clusterRow {
	t.Helper()
	code, body := call(http.MethodPost, "/project/p1/resource?type="+cloud.TypeKubernetesCluster, "")
	var list struct {
		Data []clusterRow `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil || code != http.StatusOK {
		t.Fatalf("the list of clusters: %d %s (%v)", code, body, err)
	}
	return clusterRows(list.Data...)
}

// clusterRows puts rows in the order of their ids on the management cluster: the list's own order is not defined.
func clusterRows(rows ...clusterRow) []clusterRow {
	slices.SortFunc(rows, func(a, b clusterRow) int { return strings.Compare(a.ExternalID, b.ExternalID) })
	return rows
}

// clusterSeed is the row of a cluster of the Kubernetes service that is not on the management cluster, created at
// the given time.
func clusterSeed(t *testing.T, rows *cloud.Repo, projectID, externalID string, created time.Time) *cloud.CloudResource {
	t.Helper()
	row, err := rows.Insert(context.Background(), &cloud.CloudResource{ServiceID: "k8s", Region: "r1", ProjectID: projectID,
		Type: cloud.TypeKubernetesCluster, ExternalID: externalID, CreatedAt: &created, UpdatedAt: &created,
		Data: map[string]any{"cluster": map[string]any{"id": externalID, "status": "PROGRESSING"}}})
	if err != nil {
		t.Fatal(err)
	}
	return row
}

// The refresh behind a list of clusters reads the management cluster first and the project's rows afterwards. A
// cluster whose create falls between the two has a row and is not in what the management cluster answered, and the
// refresh archived that row as a cluster that is gone: the id the create answered then answered 404, and the next
// list showed the cluster under a new id. Such a row is kept now. A row that is old and not on the management
// cluster is archived as before, and a row of another project is not touched.
func TestClusterCreatedDuringARefreshKeepsItsRow(t *testing.T) {
	call, kube, rows := clusterRig(t)
	gone := clusterSeed(t, rows, "p1", "pc-c-gone", longAgo)
	other := clusterSeed(t, rows, "p2", "pc-c-other", longAgo)

	var made clusterRow
	kube.mu.Lock()
	kube.onList = func() { made = clusterCreate(t, call, "new") }
	kube.mu.Unlock()
	clusterList(t, call) // the management cluster answers this refresh, then the create runs, then the refresh reads the rows

	if made.ID == "" {
		t.Fatal("the list did not ask the management cluster, so no cluster was created during its refresh")
	}
	if code, body := call(http.MethodGet, "/project/p1/cloud/"+made.ID, ""); code != http.StatusOK {
		t.Errorf("the read of the cluster created during a refresh: %d %s, want 200", code, body)
	}
	if list := clusterList(t, call); !slices.Equal(list, []clusterRow{made}) {
		t.Errorf("the list afterwards: %+v, want the one cluster under the id its create answered: %+v", list, made)
	}
	if code, body := call(http.MethodGet, "/project/p1/cloud/"+gone.ID, ""); code != http.StatusNotFound {
		t.Errorf("the read of an old cluster that is not on the management cluster: %d %s, want 404", code, body)
	}
	if row, err := rows.FindByID(context.Background(), other.ID); err != nil || row == nil {
		t.Errorf("the row of another project's cluster after p1's refreshes: %v (%v), want it kept", row, err)
	}

	// The other order: a whole refresh runs between the create's apply and its insert. It finds a cluster with no row
	// and inserts one; the create's insert then lands on that row (it is an upsert on the service and the cluster's
	// id), so the cluster has one row, under the id the create answers. The read of one cluster is what refreshes here:
	// a list within two seconds of the last one answers from the rows.
	var during []clusterRow
	kube.onApply = func() {
		if code, body := call(http.MethodGet, "/project/p1/cloud/"+made.ID, ""); code != http.StatusOK {
			t.Errorf("the read of the first cluster inside the second create: %d %s", code, body)
		}
		during = clusterList(t, call)
	}
	next := clusterCreate(t, call, "next")
	if want := clusterRows(made, next); !slices.Equal(during, want) || !slices.Equal(clusterList(t, call), want) {
		t.Errorf("the lists inside and after the second create: %+v, then %+v, want both: %+v", during, clusterList(t, call), want)
	}
}

// The grace of a new row is two minutes, the figure the API reference and the guides give. Neither cluster is on the
// management cluster: the row one minute old is kept and listed, the row three minutes old is archived and its read
// answers 404. The refresh reads the wall clock, so the rows are dated from it, a minute away from the figure on
// either side.
func TestClusterRowGraceIsTwoMinutes(t *testing.T) {
	call, _, rows := clusterRig(t)
	now := time.Now().UTC()
	young := clusterSeed(t, rows, "p1", "pc-c-young", now.Add(-time.Minute))
	old := clusterSeed(t, rows, "p1", "pc-c-old", now.Add(-3*time.Minute))

	if list := clusterList(t, call); !slices.Equal(list, []clusterRow{{ID: young.ID, ExternalID: "pc-c-young"}}) {
		t.Errorf("the list: %+v, want the one cluster whose row is one minute old, %s", list, young.ID)
	}
	if code, body := call(http.MethodGet, "/project/p1/cloud/"+young.ID, ""); code != http.StatusOK {
		t.Errorf("the read of a cluster whose row is one minute old: %d %s, want 200", code, body)
	}
	if code, body := call(http.MethodGet, "/project/p1/cloud/"+old.ID, ""); code != http.StatusNotFound {
		t.Errorf("the read of a cluster whose row is three minutes old: %d %s, want 404", code, body)
	}
}
