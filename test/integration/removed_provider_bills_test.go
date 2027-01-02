//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/cloud/cephcred"
	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaascred"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/billingjob"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

var errPlatformAway = errors.New("connection refused")

type awayKamaji struct{ kamaji.K8sAPI }

func (awayKamaji) ListApplications(context.Context, string, string) ([]map[string]any, error) {
	return nil, errPlatformAway
}

func (awayKamaji) ListSecrets(context.Context, string, string) ([]map[string]any, error) {
	return nil, errPlatformAway
}

func (awayKamaji) GetApplication(context.Context, string, string) (map[string]any, error) {
	return nil, errPlatformAway
}

type awayDatabases struct{ dbaas.K8sAPI }

func (awayDatabases) ListApplications(context.Context, string, string) ([]map[string]any, error) {
	return nil, errPlatformAway
}

func (awayDatabases) GetApplication(context.Context, string, string) (map[string]any, error) {
	return nil, errPlatformAway
}

func (awayDatabases) ListSecrets(context.Context, string, string) ([]map[string]any, error) {
	return nil, errPlatformAway
}

// The connection that the installation of removedSite gave its providers.
const (
	platformAPI   = "https://192.0.2.9:6443"
	platformStore = "https://s3.example.test"
)

// clusterAt is a kubeconfig of the cluster at that address.
func clusterAt(server string) string {
	return "current-context: c\ncontexts: [{name: c, context: {cluster: c, user: c}}]\nclusters: [{name: c, cluster: {server: '" + server + "'}}]\nusers: [{name: c, user: {token: t}}]\n"
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// removedSite is a site of managed services on which nothing answers: whether that is an outage or the end of them, only
// the run that deleted them says. Project pa pays 1.00 an hour for each thing it holds there, by the provider's id, and
// 1.00 for a bucket in a store of the operator's own ("own").
type removedSite struct {
	*regFixture
	in     *platformlife.Installation
	sec    *platformlife.Secrets
	store  *platformlife.Store
	admin  *admin.Handler
	driver *billingjob.Service
	sync   *syncjob.Job
	asked  map[string]int // calls to each provider since the last pass
	now    time.Time
	rowOf  map[string]string // the provider of each row
}

func newRemovedSite(t *testing.T) *removedSite {
	t.Helper()
	ctx := t.Context()
	s := &removedSite{regFixture: newRegFixture(t), asked: map[string]int{}, rowOf: map[string]string{},
		now: time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)}
	enc := textcrypt.New("test-key")
	provider := func(id, kind, slug, marker string) {
		t.Helper()
		cfg := pgdoc.M{"provider": kind, "region": "az1", "services": pgdoc.M{slug: pgdoc.M{"az1": true}}, "s3Endpoint": platformStore, "adminApiUrl": platformStore + ":9443"}
		if marker != "" {
			cfg["platformInstallationId"] = marker
		}
		mustInsert(t, s.db, "externalService", pgdoc.M{"_id": id, "name": id, "type": externalservice.TypeCloud, "status": externalservice.StatusPublic, "config": cfg,
			"secret": enc.EncryptObject(map[string]any{"adminAccessKey": "root", "adminSecretKey": "s", "kubeconfig": clusterAt(platformAPI)})})
	}
	provider("s3", "rustfs", "object-store", "pi-1")
	provider("k8s", "kamaji", "kubernetes", "pi-1")
	provider("db", "dbaas", "database", "pi-1")
	provider("own", "ceph-s3", "object-store", "")
	if _, err := s.db.C("externalService").SetByID(ctx, "reg", pgdoc.M{"config.platformInstallationId": "pi-1"}, nil); err != nil {
		t.Fatal(err)
	}
	s.in = &platformlife.Installation{ID: "pi-1", Name: "lab", ServiceID: "svc-pve"}
	s.in.Spec.Clusters = []platformlife.ClusterSpec{{Endpoint: "192.0.2.9"}}
	s.in.Spec.ObjectStore, s.in.Spec.Registry = &platformlife.ObjectStoreSpec{Enabled: true, Host: "s3.example.test"}, &platformlife.RegistrySpec{Enabled: true, Host: regHost}
	s.built()
	s.store = platformlife.NewStore(s.db, enc)
	if err := s.store.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	mustInsert(t, s.db, platformlife.InstallationCollection, s.in)
	reg, err := s.es.Get(ctx, "reg")
	if err != nil {
		t.Fatal(err)
	}
	s.sec = &platformlife.Secrets{Registry: &platformlife.RegistrySecrets{SigningKey: reg.Secret.(map[string]any)["signingKey"].(string)}, ID: "pi-1", CAPI: &platformlife.TokenCredential{TokenID: "capmox@pve!capi", Secret: "c"}, SeedKubeconfig: &platformlife.SeedKubeconfig{Server: "https://192.0.2.8:6443", Token: "t"},
		StoreRoots: &platformlife.StoreRoots{Tenant: &platformlife.S3Key{AccessKey: "root", SecretKey: "s"}, Internal: &platformlife.S3Key{AccessKey: "internal", SecretKey: "s"}}}
	mustInsert(t, s.db, platformlife.SecretCollection, s.sec)
	s.admin = admin.NewHandler(admin.NewRepo(s.db), nil, nil, nil, nil, nil, s.rows, nil, audit.NewService(audit.NewRepo(s.db), slog.Default()), s.es, "", "test-iss", "test-cid")
	s.admin.SetPlatform(s.store)

	services := []any{}
	for _, id := range []string{"reg", "s3", "k8s", "db", "own"} {
		services = append(services, pgdoc.M{"serviceId": id, "region": "az1"})
	}
	for _, id := range []string{"pa", "pb"} {
		if _, err := s.db.C("project").SetByID(ctx, id, pgdoc.M{"services": services}, nil); err != nil {
			t.Fatal(err)
		}
	}
	const stored = 100 << 30
	s.hold("reg", cloud.TypeRegistry, "pa", map[string]any{"usedBytes": stored})
	s.hold("s3", cloud.TypeBucket, "photos", map[string]any{"bucketName": "photos", "sizeInBytes": stored})
	s.hold("own", cloud.TypeBucket, "backups", map[string]any{"bucketName": "backups", "sizeInBytes": stored})
	s.hold("k8s", cloud.TypeKubernetesCluster, "c1", map[string]any{"cluster": map[string]any{"name": "c1", "endpoint": "192.0.2.1"}})
	s.hold("db", cloud.TypeDatabaseCluster, "d1", map[string]any{"database": map[string]any{"name": "d1", "endpoint": "192.0.2.2", "replicas": 1, "storage_gib": 100}})

	mustInsert(t, s.db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD"})
	mustInsert(t, s.db, "pricePlan", pricing.PricePlan{ID: "pp", Enabled: true, AccessMode: pricing.AccessPublic})
	for typ, price := range map[string][2]string{"registry": {"size_gb", "0.01"}, "bucket": {"size_gb", "0.01"}, "kubernetes_cluster": {"existence", "1"}, "database_cluster": {"storage_gb_total", "0.01"}} {
		mustInsert(t, s.db, "pricePlanRule", pricing.PricePlanRule{ID: "r-" + typ, PricePlanID: "pp", TimeUnit: pricing.TimeUnitHour, ResourceType: typ,
			Prices: []pricing.PricePlanRulePrice{{AttributeName: price[0], Tiers: []pricing.PriceTier{{Value: dptr(price[1])}}}}})
	}
	if _, err := s.db.C("billingProfile").SetByID(ctx, "bpa", pgdoc.M{"currency": "USD", "pricePlanConfig": pgdoc.M{"includePublicPricePlans": true}}, nil); err != nil {
		t.Fatal(err)
	}
	s.driver = billingjob.New(billingjob.Deps{DB: s.db, Billing: billing.NewRepo(s.db), ExternalServices: s.es,
		Projects: s.projs, Orgs: org.NewRepo(s.db), Pricing: pricing.NewRepo(s.db), Engine: pricing.NewEngine(pricing.SystemClock()), Cloud: s.rows,
		Registry: map[string]billingresource.Provider{cloud.TypeRegistry: billingresource.NewRegistryProvider(), cloud.TypeBucket: billingresource.NewBucketProvider(),
			cloud.TypeKubernetesCluster: billingresource.NewKubernetesClusterProvider(), cloud.TypeDatabaseCluster: billingresource.NewDatabaseClusterProvider()}})

	s.h.SetRegistryHTTPForTest(&http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		s.asked["reg"]++
		return nil, errPlatformAway
	})})
	kamajiAway := func(es *externalservice.ExternalService) (*kamaji.Service, error) {
		s.asked[es.ID]++
		return kamaji.NewWithAPI(awayKamaji{}, es.KamajiConfig(), es.ID), nil
	}
	databasesAway := func(es *externalservice.ExternalService) (*dbaas.Service, error) {
		s.asked[es.ID]++
		return dbaas.NewWithAPI(awayDatabases{}, es.DbaasConfig(), es.ID), nil
	}
	s.h.SetKamaji(kamajiAway)
	s.h.SetDbaas(databasesAway)
	s.sync = syncjob.New(s.projs, s.es, s.rows, slog.Default()).WithNow(func() time.Time { return s.now }).
		WithCephClientFactory(func(_ context.Context, es *externalservice.ExternalService, _ string, _ *project.Project) (*client.Client, error) {
			s.asked[es.ID]++
			return nil, errPlatformAway
		}).
		WithKamajiFactory(func(es *externalservice.ExternalService) (*kamaji.Service, error) {
			s.asked[es.ID]++
			return nil, errPlatformAway
		}).
		WithDbaasFactory(func(es *externalservice.ExternalService) (*dbaas.Service, error) {
			s.asked[es.ID]++
			return nil, errPlatformAway
		})
	return s
}

func (s *removedSite) hold(service, typ, ext string, data map[string]any) {
	s.t.Helper()
	at := s.now
	row, err := s.rows.Insert(s.t.Context(), &cloud.CloudResource{Type: typ, ExternalID: ext, Region: "az1", ProjectID: "pa", ServiceID: service, Data: data, CreatedAt: &at, UpdatedAt: &at})
	if err != nil {
		s.t.Fatal(err)
	}
	s.rowOf[row.ID] = service
}

// built is the record of a platform that runs, with both stores and the registry.
func (s *removedSite) built() {
	s.in.Status = platformlife.Status{Phase: platformlife.PhaseReady, Seed: &platformlife.SeedStatus{VMID: 120},
		Clusters:    []platformlife.ClusterStatus{{Name: "pc-platform"}},
		Components:  []platformlife.ComponentStatus{{Name: "cilium"}, {Name: "objectstore"}, {Name: "objectstore-internal"}, {Name: "registry"}},
		Volumes:     []platformlife.Volume{{Component: "kamaji-etcd"}, {Component: "objectstore"}, {Component: "objectstore-internal"}, {Component: "registry"}},
		StoreClaims: &platformlife.StoreClaimJournal{}, StoreBootstrapDone: true, ObjectStore: &platformlife.ObjectStoreStatus{},
		Registry:  &platformlife.RegistryStatus{Applied: true},
		Providers: &platformlife.ProviderIDs{Kubernetes: "k8s", Database: "db", ObjectStorage: "s3", Registry: "reg"}}
}

func (s *removedSite) record(change func(*platformlife.Status)) {
	s.t.Helper()
	change(&s.in.Status)
	if _, err := s.db.C(platformlife.InstallationCollection).Replace(s.t.Context(), s.in.ID, s.in); err != nil {
		s.t.Fatal(err)
	}
}

func (s *removedSite) provider(id string) pgdoc.M {
	s.t.Helper()
	var doc pgdoc.M
	if ok, err := s.db.C("externalService").Get(s.t.Context(), id, &doc); err != nil || !ok {
		s.t.Fatalf("provider %s: %v %v", id, ok, err)
	}
	return doc
}

func (s *removedSite) disable(kinds ...string) map[string]string {
	s.t.Helper()
	took, err := s.admin.PlatformDisable(s.t.Context(), s.in, s.sec, kinds...)
	if err != nil {
		s.t.Fatal(err)
	}
	return took
}

// halfRemoved is a Remove that stopped once the cluster and its volumes were gone, removed the record a finished one leaves.
func halfRemoved(st *platformlife.Status) {
	st.Phase, st.Clusters, st.Volumes = platformlife.PhaseFailed, nil, nil
}

func removed(st *platformlife.Status) {
	*st = platformlife.Status{Phase: platformlife.PhaseRemoved, Providers: st.Providers}
}

// wiped is the site after a Remove: with the secrets the keys are gone that tell whose a provider is.
func (s *removedSite) wiped() {
	s.t.Helper()
	s.secrets(&platformlife.Secrets{ID: "pi-1"})
	s.record(removed)
}

func (s *removedSite) secrets(sec *platformlife.Secrets) {
	s.t.Helper()
	s.sec = sec
	if _, err := s.db.C(platformlife.SecretCollection).Replace(s.t.Context(), "pi-1", s.sec); err != nil {
		s.t.Fatal(err)
	}
}

// pass is one run of the two jobs that read the platform, half an hour after the last charge.
func (s *removedSite) pass() {
	s.t.Helper()
	ctx := s.t.Context()
	clear(s.asked)
	last := s.now
	s.now = last.Add(30 * time.Minute)
	defer func() { s.now = last }()
	s.h.SyncRegistryUsage(ctx)
	if _, err := s.sync.Run(ctx); err != nil {
		s.t.Fatal(err)
	}
}

func (s *removedSite) charge(hours int) {
	s.t.Helper()
	for range hours {
		s.now = s.now.Add(time.Hour)
		if err := s.driver.Charge(s.t.Context(), pricing.TimeUnitHour, s.now); err != nil {
			s.t.Fatal(err)
		}
	}
}

// bill is what project pa paid so far, by provider.
func (s *removedSite) bill() map[string]decimal.Decimal {
	s.t.Helper()
	var bills []pricing.Bill
	if err := s.db.C("bill").Find(s.t.Context(), pgdoc.M{"billingProfileId": "bpa"}, &bills); err != nil {
		s.t.Fatal(err)
	}
	out := map[string]decimal.Decimal{}
	for _, b := range bills {
		for _, it := range b.Items {
			id := s.rowOf[it.ResourceID]
			out[id] = out[id].Add(it.NetAmount)
		}
	}
	return out
}

// want compares the bill, and says which providers still have rows.
func (s *removedSite) want(what, amounts string, rows ...string) {
	s.t.Helper()
	bill := s.bill()
	var got []string
	for _, id := range slices.Sorted(maps.Keys(bill)) {
		got = append(got, id+" "+bill[id].StringFixed(2))
	}
	if g := strings.Join(got, ", "); g != amounts {
		s.t.Errorf("%s: billed %s, want %s", what, g, amounts)
	}
	left, err := s.rows.FindAllByProjectID(s.t.Context(), "pa")
	if err != nil {
		s.t.Fatal(err)
	}
	var have []string
	for i := range left {
		have = append(have, left[i].ServiceID)
	}
	slices.Sort(have)
	if !slices.Equal(have, rows) {
		s.t.Errorf("%s: rows at %v, want %v", what, have, rows)
	}
}

// What a Remove deleted is billed to the hour in which it ended and not longer, whenever a job runs after it. What still runs
// goes on, and an outage or a Remove that stopped half way ends nothing. The same for the buckets when object storage alone is
// switched off with its data.
func TestBillsEndWithWhatWasRemoved(t *testing.T) {
	all := []string{"db", "k8s", "own", "reg", "s3"}
	each := func(v string) string { return fmt.Sprintf("db %[1]s, k8s %[1]s, own %[1]s, reg %[1]s, s3 %[1]s", v) }
	for name, tc := range map[string]struct {
		kinds   []string
		half    func(*platformlife.Status)
		ended   []string
		hour    time.Duration // how long after the last charge it ended
		hundred string        // the bill a hundred hours later
	}{
		"Remove, a minute before the hour": {nil, halfRemoved, []string{"db", "k8s", "reg", "s3"}, 59 * time.Minute, "db 5.00, k8s 5.00, own 104.00, reg 5.00, s3 5.00"},
		"Remove, a second after the hour":  {nil, halfRemoved, []string{"db", "k8s", "reg", "s3"}, time.Hour + time.Second, "db 6.00, k8s 6.00, own 104.00, reg 6.00, s3 6.00"},
		"object storage switched off": {[]string{platformlife.StoreProvider},
			func(st *platformlife.Status) { st.Phase = platformlife.PhaseFailed }, // its Applications and volumes went, its records did not
			[]string{"s3"}, 59 * time.Minute, "db 104.00, k8s 104.00, own 104.00, reg 104.00, s3 5.00"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newRemovedSite(t)
			ctx := t.Context()
			// pb is not rated and the walk does not visit it: its bucket is as gone as the others.
			if _, err := s.db.C("project").SetByID(ctx, "pb", pgdoc.M{"status": project.StatusDisabled}, nil); err != nil {
				t.Fatal(err)
			}
			other, err := s.rows.Insert(ctx, &cloud.CloudResource{Type: cloud.TypeBucket, ExternalID: "pb-files", ProjectID: "pb", ServiceID: "s3", Data: map[string]any{}})
			if err != nil {
				t.Fatal(err)
			}
			// What waits for the registry: the rest of a tag's delete, and the tag that kept a forgotten deployment's image.
			mustInsert(t, s.db, "registry_cleanups", pgdoc.M{"_id": "reg/pa/app@sha256:1", "projectId": "pa", "serviceId": "reg", "repository": "pa/app", "digests": []string{"sha256:1"}})
			mustInsert(t, s.db, registry.TeardownCleanups, pgdoc.M{"_id": "reg/pa/app@sha256:2", "projectId": "pa", "serviceId": "reg", "repository": "pa/app", "digests": []string{"sha256:2"}})
			mustInsert(t, s.db, "function_deployments", pgdoc.M{"_id": "dep-1", "projectId": "pa", "functionId": "fn-1", "registryId": "reg", "unpin": true, "image": regHost + "/pa/app@sha256:1"})
			waits := func(what string, want int64) {
				t.Helper()
				for _, col := range []string{"registry_cleanups", registry.TeardownCleanups, "function_deployments"} {
					if n, err := s.db.C(col).Count(ctx, pgdoc.M{}); err != nil || n != want {
						t.Errorf("%s: %d in %s (%v), want %d", what, n, col, err, want)
					}
				}
			}
			s.charge(2)
			s.want("two charges before", each("2.00"), all...)
			s.pass()
			for _, id := range all {
				if s.asked[id] == 0 {
					t.Errorf("in an outage %s is not asked", id)
				}
			}
			s.charge(1)
			s.want("in an outage", each("3.00"), all...)

			if tc.kinds != nil {
				s.in.Spec.ObjectStore = &platformlife.ObjectStoreSpec{} // as a save that switches it off leaves the settings: without the host
			}
			took := s.disable(tc.kinds...)
			s.record(tc.half)
			s.pass()
			s.charge(1)
			s.want("stopped half way", each("4.00"), all...)
			waits("stopped half way", 1)

			// It ends. No job runs for a hundred hours, and the next install has begun, has failed, and comes to no provider.
			at := s.now.Add(tc.hour)
			s.charge(int(tc.hour / time.Hour))
			if err := s.admin.PlatformDataGone(ctx, "pi-1", at, took); err != nil {
				t.Fatal(err)
			}
			left := slices.DeleteFunc(slices.Clone(all), func(id string) bool { return slices.Contains(tc.ended, id) })
			if tc.kinds == nil {
				s.record(func(st *platformlife.Status) {
					*st = platformlife.Status{Phase: platformlife.PhaseFailed, Seed: &platformlife.SeedStatus{VMID: 121}}
				})
			}
			s.charge(100 - int(tc.hour/time.Hour))
			s.want("a hundred hours later", tc.hundred, left...)

			late := func() { // a request that was under way writes its row
				s.hold("s3", cloud.TypeBucket, "late", map[string]any{})
			}
			late()
			s.pass()
			for _, id := range all {
				if gone := slices.Contains(tc.ended, id); gone != (s.asked[id] == 0) {
					t.Errorf("after the end: %d calls to %s", s.asked[id], id)
				}
				_, marked := s.provider(id)["config"].(map[string]any)["platformDataGoneAt"]
				if gone := slices.Contains(tc.ended, id); gone != marked || gone != (s.provider(id)["status"] == externalservice.StatusDisabled) {
					t.Errorf("after the end %s is %v, marked: %v", id, s.provider(id)["status"], marked)
				}
			}
			if slices.Contains(tc.ended, "reg") {
				waits("after the Remove", 0)
			} else {
				waits("the registry is only away", 1)
			}
			s.want("the late row", tc.hundred, left...)
			if row, err := s.rows.FindByID(ctx, other.ID); err != nil || row != nil {
				t.Errorf("the bucket of a disabled project: %+v %v", row, err)
			}

			// An install that comes to a provider builds its service again: from then on that one is asked, and its rows stay.
			mustInsert(t, s.db, "externalService", pgdoc.M{"_id": "svc-pve", "name": "pve", "type": "CLOUD", "status": "PUBLIC", "config": pgdoc.M{"provider": "proxmox", "region": "az1"}})
			cur, err := platformlife.Current()
			if err != nil {
				t.Fatal(err)
			}
			_, database := platformlife.ProviderBodies(cur.BOM, platformlife.RenderInput{ID: "pi-1", ServiceID: "svc-pve", Name: "lab", Region: "az1", RegionName: "AZ1", PVEAPIURL: "https://192.0.2.8:8006"}, "kubeconfig-0123456789")
			if id, err := s.admin.PlatformRegister(ctx, database); err != nil || id != "db" {
				t.Fatalf("the install registers its databases as %s: %v", id, err)
			}
			s.hold("db", cloud.TypeDatabaseCluster, "again", map[string]any{"database": map[string]any{"name": "again"}})
			s.pass()
			if row, err := s.rows.FindByServiceIDAndExternalID(ctx, "db", "again"); s.asked["db"] == 0 || s.provider("db")["status"] != externalservice.StatusPublic || err != nil || row == nil {
				t.Errorf("after a new install: %d calls, %v, the new row %v %v", s.asked["db"], s.provider("db")["status"], row, err)
			}
			if s.asked["s3"] != 0 {
				t.Error("an install without object storage has the old store asked")
			}
		})
	}
}

// After an old switch-off the settings name no host. Even at the same addresses another store has a different key.
func TestBillsAfterAnEarlierStoreSwitchOff(t *testing.T) {
	for _, key := range []string{"root", "another", "new secret"} {
		t.Run(key, func(t *testing.T) {
			s := newRemovedSite(t)
			s.in.Spec.ObjectStore = &platformlife.ObjectStoreSpec{}
			s.record(func(st *platformlife.Status) {
				*st = platformlife.Status{Phase: platformlife.PhaseReady, Seed: st.Seed, Clusters: st.Clusters, Registry: st.Registry}
			})
			field := "secret.adminAccessKey"
			if key == "new secret" {
				field = "secret.adminSecretKey"
			}
			if _, err := s.db.C("externalService").SetByID(t.Context(), "s3", pgdoc.M{field: textcrypt.New("test-key").Encrypt(key)}, nil); err != nil {
				t.Fatal(err)
			}
			s.charge(1)
			took := s.disable(platformlife.StoreProvider)
			if err := s.admin.PlatformDataGone(t.Context(), s.in.ID, s.now.Add(time.Minute), took); err != nil {
				t.Fatal(err)
			}
			if again := s.disable(platformlife.StoreProvider); len(again) != 0 {
				t.Fatalf("another apply took %v", again)
			}
			s.charge(3)
			if key == "root" {
				s.want("the old store", "db 4.00, k8s 4.00, own 4.00, reg 4.00, s3 2.00", "db", "k8s", "own", "reg")
			} else {
				s.want("another store", "db 4.00, k8s 4.00, own 4.00, reg 4.00, s3 4.00", "db", "k8s", "own", "reg", "s3")
			}
		})
	}
}

// remover is the runner of a site of which only the records are left to remove: Proxmox lists nothing.
func (s *removedSite) remover() (*platformlife.Runner, *durablejobs.Store) {
	s.t.Helper()
	pveAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			s.t.Errorf("the Remove writes %s %s", r.Method, r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"data":[]}`)
	}))
	s.t.Cleanup(pveAPI.Close)
	jobs := durablejobs.New(s.db)
	if err := jobs.Ensure(s.t.Context()); err != nil {
		s.t.Fatal(err)
	}
	es := &externalservice.ExternalService{ID: "svc-pve", Type: externalservice.TypeCloud, Secret: map[string]any{"tokenSecret": "secret-0123456789"},
		Config: map[string]any{"provider": "proxmox", "apiUrl": pveAPI.URL, "tokenId": "proxcloud@pve!platform"}}
	return &platformlife.Runner{Jobs: jobs, State: s.store, Log: slog.Default(), Disable: s.admin.PlatformDisable, DataGone: s.admin.PlatformDataGone,
		Provider: func(context.Context, string) (*externalservice.ExternalService, error) { return es, nil }}, jobs
}

// The end of the rows and of the run's record are one write: a run that is cancelled, or whose write fails, has ended nothing. The
// providers are the rows of the installation, also when no run came to record them.
func TestARemoveEndsTheRowsWithItsRecord(t *testing.T) {
	s := newRemovedSite(t)
	ctx := t.Context()
	all := []string{"db", "k8s", "own", "reg", "s3"}
	s.record(func(st *platformlife.Status) { halfRemoved(st); st.Seed, st.Providers = nil, nil })
	r, jobs := s.remover()
	start := func() *platformlife.Run {
		t.Helper()
		run, err := s.store.StartRun(ctx, jobs, "pi-1", platformlife.RunRemove, "admin-sub", "", "", "", platformlife.SeedBackup{}, platformlife.RollRead{}, false, true, nil)
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	once := func(id, state, phase string) *platformlife.Run {
		t.Helper()
		if did, err := r.RunOnce(ctx); !did || err != nil {
			t.Fatalf("no run: %v", err)
		}
		run, err := s.store.Run(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		in, err := s.store.Get(ctx, "pi-1")
		if err != nil || run.State != state || in.Status.Phase != phase {
			t.Fatalf("the run is %s (%s %s), the phase %s, want %s and %s (%v)", run.State, run.Code, run.Message, in.Status.Phase, state, phase, err)
		}
		return run
	}

	run := start()
	if _, err := s.store.CancelRun(ctx, jobs, "pi-1", run.ID); err != nil {
		t.Fatal(err)
	}
	once(run.ID, platformlife.RunCancelled, platformlife.PhaseFailed)
	s.want("cancelled", "", all...)

	run = start()
	gone, away := r.DataGone, errors.New("the database is away")
	r.DataGone = func(ctx context.Context, id string, at time.Time, took map[string]string) error {
		return errors.Join(gone(ctx, id, at, took), away)
	}
	once(run.ID, platformlife.RunRunning, platformlife.PhaseRemoving)
	s.want("the write failed", "", all...)
	if cfg := s.provider("s3")["config"].(map[string]any); cfg["platformDataGoneAt"] != nil {
		t.Fatalf("the write failed, and the provider says %v", cfg["platformDataGoneAt"])
	}

	r.DataGone = gone
	if _, err := s.db.Pool.Exec(ctx, `UPDATE durable_job SET next_at=now()`); err != nil {
		t.Fatal(err)
	}
	run = once(run.ID, platformlife.RunSucceeded, platformlife.PhaseRemoved)
	s.want("removed", "", "own")
	var ended []cloud.History
	if err := s.db.C("cloudResourceHistory").Find(ctx, pgdoc.M{}, &ended); err != nil || len(ended) != 4 {
		t.Fatalf("%d rows ended (%v)", len(ended), err)
	}
	for _, h := range ended {
		if !endedWith(h, run) {
			t.Errorf("%s ended at %v, the run at %v", h.Type, h.DeletedAt, run.FinishedAt)
		}
	}
}

// endedWith reports a row that ended when the run wiped its record, which is the last thing it does.
func endedWith(h cloud.History, run *platformlife.Run) bool {
	last := run.Stages[len(run.Stages)-1]
	return h.DeletedAt != nil && !h.DeletedAt.Before(*last.StartedAt) && !h.DeletedAt.After(*run.FinishedAt)
}

// remove runs a Remove of what is left on record to its end.
func (s *removedSite) remove() *platformlife.Run {
	s.t.Helper()
	ctx := s.t.Context()
	if s.in.Status.Phase != platformlife.PhaseRemoved {
		s.record(func(st *platformlife.Status) { halfRemoved(st); st.Seed = nil })
	}
	r, jobs := s.remover()
	run, err := s.store.StartRun(ctx, jobs, "pi-1", platformlife.RunRemove, "admin-sub", "", "", "", platformlife.SeedBackup{}, platformlife.RollRead{}, false, true, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	if did, err := r.RunOnce(ctx); !did || err != nil {
		s.t.Fatalf("no run: %v", err)
	}
	if run, err = s.store.Run(ctx, run.ID); err != nil || run.State != platformlife.RunSucceeded {
		s.t.Fatalf("the Remove is %+v (%v)", run, err)
	}
	return run
}

// The write that ends the rows is over within the lease of its run, however many resources the site has had: the history has no
// index on their ids. Read once for each row this takes over half a minute, and the run would come back to it for ever.
func TestTheEndOfManyRowsReadsTheHistoryOnce(t *testing.T) {
	s := newRemovedSite(t)
	ctx := t.Context()
	for _, sql := range []string{
		`INSERT INTO "cloudResourceHistory" (id, doc) SELECT 'old-' || n, jsonb_build_object('cloudResourceId', 'sbx-' || n, 'type', 'SANDBOX', 'serviceId', 'sbx',
			'deletedAt', '2026-09-01T00:00:00Z', 'data', jsonb_build_object('sandbox', jsonb_build_object('name', 'sbx-' || n, 'labels', repeat('x', 400)))) FROM generate_series(1, 200000) n`,
		`INSERT INTO "cloudResource" (id, doc) SELECT 'many-' || n, jsonb_build_object('type', 'BUCKET', 'externalId', 'many-' || n, 'projectId', 'pb', 'serviceId', 's3', 'region', 'az1',
			'createdAt', '2026-10-01T00:00:00Z', 'updatedAt', '2026-10-01T00:00:00Z', 'data', jsonb_build_object('sizeInBytes', 12345678901234567, 'name', 'it''s ' || n)) FROM generate_series(1, 300) n`,
		`INSERT INTO "cloudResourceHistory" (id, doc) VALUES ('twice', '{"cloudResourceId": "many-7", "deletedAt": "2026-09-02T00:00:00Z"}')`, // archived already
	} {
		if err := s.rows.Ensure(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	began := time.Now()
	run := s.remove()
	if took := time.Since(began); took > 20*time.Second {
		t.Errorf("the Remove took %s of a lease of a minute", took)
	}
	s.want("removed", "", "own")
	var ended []cloud.History
	if err := s.db.C("cloudResourceHistory").Find(ctx, pgdoc.M{"serviceId": "s3"}, &ended); err != nil || len(ended) != 300 { // photos, and all but the seventh
		t.Fatalf("%d buckets ended (%v)", len(ended), err)
	}
	for _, h := range ended {
		if h.ProjectID == "pb" && (h.Type != cloud.TypeBucket || h.ExternalID != h.CloudResourceID || h.Region != "az1" || h.CreatedAt == nil || !endedWith(h, run) ||
			h.Data["name"] != "it's "+strings.TrimPrefix(h.ExternalID, "many-") || h.ID == "") {
			t.Fatalf("archived as %+v", h)
		}
	}
	if n, err := s.db.C("cloudResourceHistory").Count(ctx, pgdoc.M{"cloudResourceId": "many-7"}); err != nil || n != 1 {
		t.Errorf("a row that was archived before is there %d times (%v)", n, err)
	}
	if n, err := s.db.C("cloudResource").Count(ctx, pgdoc.M{"serviceId": "s3"}); err != nil || n != 0 {
		t.Errorf("%d rows are left (%v)", n, err)
	}
}

// goesOn checks what the project pays from now on, whatever was billed before: each of these providers for one resource of 1.00 an
// hour, and nothing for the others.
func (s *removedSite) goesOn(what string, ids ...string) {
	s.t.Helper()
	// A run ends at the time of the clock on the wall. The hours are those of the month after it: late in a month of 31 days
	// what the project holds has paid the 720 hours of a month, and costs nothing more until the next.
	wall := time.Now().UTC()
	s.now = time.Date(wall.Year(), wall.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	s.charge(1)
	before := s.bill()
	s.charge(10)
	after := s.bill()
	for _, id := range ids {
		if _, ok := after[id]; !ok {
			s.t.Errorf("%s: no bill for %s", what, id)
		}
	}
	for id, now := range after {
		want := "0.00"
		if slices.Contains(ids, id) {
			want = "10.00"
		}
		if got := now.Sub(before[id]).StringFixed(2); got != want {
			s.t.Errorf("%s: %s is billed %s in ten hours, want %s", what, id, got, want)
		}
	}
}

// call asks the operator's API. The body is read once the handler has read the provider: meanwhile runs then.
func (s *removedSite) call(method, path, body string, meanwhile func()) (int, string) {
	s.t.Helper()
	router := chi.NewRouter()
	s.admin.Routes(router)
	req := httptest.NewRequest(method, path, io.MultiReader(readerFunc(func([]byte) (int, error) {
		if meanwhile != nil {
			meanwhile()
		}
		return 0, io.EOF
	}), strings.NewReader(body)))
	req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "admin-sub", Issuer: "test-iss", Azp: "test-cid"}))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// A run and the operator change a provider at the same time: neither takes back what the other wrote.
func TestAProviderSavedWhileARunDisablesIt(t *testing.T) {
	s := newRemovedSite(t)
	ctx := t.Context()
	is := func(what, name, status string, marks ...string) {
		t.Helper()
		doc := s.provider("k8s")
		cfg := doc["config"].(map[string]any)
		var have []string
		for _, k := range []string{"platformStatusBeforeRemove", "platformDataGoneAt"} {
			if cfg[k] != nil {
				have = append(have, k)
			}
		}
		if doc["name"] != name || doc["status"] != status || !slices.Equal(have, marks) {
			t.Fatalf("%s: %v %v %v, want %s %s %v", what, doc["name"], doc["status"], have, name, status, marks)
		}
	}
	save := func(body string, want int, meanwhile func()) {
		t.Helper()
		if code, out := s.call(http.MethodPut, "/admin/service/k8s", body, meanwhile); code != want {
			t.Fatalf("save %s: %d %s", body, code, out)
		}
	}
	save(`{"name":"one"}`, http.StatusOK, func() { s.disable() })
	is("a new name", "one", externalservice.StatusDisabled, "platformStatusBeforeRemove")

	// The run waits for a save that has the row.
	disabled := make(chan error, 1)
	if _, err := s.db.C("externalService").SetByID(ctx, "k8s", pgdoc.M{"status": externalservice.StatusPublic}, []string{"config.platformStatusBeforeRemove"}); err != nil {
		t.Fatal(err)
	}
	if err := s.db.WithTx(ctx, func(tx context.Context) error {
		if _, err := s.db.C("externalService").SetByID(tx, "k8s", pgdoc.M{"name": "two"}, nil); err != nil {
			return err
		}
		go func() {
			_, err := s.admin.PlatformDisable(ctx, s.in, s.sec)
			disabled <- err
		}()
		time.Sleep(300 * time.Millisecond) // it has listed the providers, or waits for this one
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-disabled; err != nil {
		t.Fatal(err)
	}
	is("a run after a save", "two", externalservice.StatusDisabled, "platformStatusBeforeRemove")

	gone := func() {
		if err := s.admin.PlatformDataGone(ctx, "pi-1", s.now, s.disable("kamaji")); err != nil {
			t.Error(err)
		}
	}
	save(`{"name":"three","status":"PUBLIC"}`, http.StatusConflict, gone)
	is("switched on while the data went", "two", externalservice.StatusDisabled, "platformStatusBeforeRemove", "platformDataGoneAt")
	save(`{"name":"three","config":{"platformDataGoneAt":"","platformStatusBeforeRemove":""}}`, http.StatusOK, nil)
	is("a new name of what is gone", "three", externalservice.StatusDisabled, "platformStatusBeforeRemove", "platformDataGoneAt")
}

func TestStaleSaveAcrossProviderHandover(t *testing.T) {
	s := newRemovedSite(t)
	own := clusterAt("https://192.0.2.77:6443")
	for id, kind := range map[string]string{"k8s": "kamaji", "db": "dbaas"} {
		path := "/admin/service/" + id
		code, out := s.call(http.MethodPut, path, `{"name":"renamed"}`, func() {
			if code, out := s.call(http.MethodPut, path, fmt.Sprintf(`{"secret":{"kubeconfig":%q}}`, own), nil); code != http.StatusOK {
				t.Fatalf("replace %s: %d %s", id, code, out)
			}
			s.disable(kind)
		})
		if code != http.StatusConflict {
			t.Errorf("stale save of %s: %d %s", id, code, out)
		}
		es, err := s.es.Get(t.Context(), id)
		if err != nil || es.OwningInstallation() != "" || es.Secret.(pgdoc.M)["kubeconfig"] != own {
			t.Errorf("%s did not keep the operator's connection: %v", id, err)
		}
	}
}

func TestReplacedDatabaseCanDropAnInstalledEngine(t *testing.T) {
	s := newRemovedSite(t)
	s.record(func(st *platformlife.Status) { st.DatabaseEngines = []string{"mariadb"} })
	engines := pgdoc.M{"mariadb": pgdoc.M{"versions": []string{"11.8"}, "closed": false}}
	if _, err := s.db.C("externalService").SetByID(t.Context(), "db", pgdoc.M{
		"config.database": pgdoc.M{"engines": engines}, "config.argocd": pgdoc.M{"chartVersion": "0.7.0"},
	}, nil); err != nil {
		t.Fatal(err)
	}
	const drop = `{"config":{"database":{"engines":{}}}}`
	const chart = `{"config":{"argocd":{"chartVersion":"0.6.4"}}}`
	save := func(body string, want int, meanwhile func()) {
		t.Helper()
		if code, out := s.call(http.MethodPut, "/admin/service/db", body, meanwhile); code != want {
			t.Errorf("save %s: %d %s, want %d", body, code, out, want)
		}
	}
	hasMariaDB := func() bool {
		db := s.provider("db")["config"].(pgdoc.M)["database"].(pgdoc.M)
		return db["engines"].(pgdoc.M)["mariadb"] != nil
	}
	save(drop, http.StatusOK, nil)
	if !hasMariaDB() {
		t.Fatal("lost an engine still managed by the installation")
	}
	save(chart, http.StatusConflict, nil)
	save(`{"secret":{"kubeconfig":"another"}}`, http.StatusOK, nil)
	// The form predates MariaDB. Only ownership changes during this request, not the connection.
	save(drop, http.StatusConflict, func() { s.disable("dbaas") })
	if !hasMariaDB() {
		t.Fatal("a stale form removed MariaDB during handover")
	}
	save(chart, http.StatusOK, nil)
	save(drop, http.StatusOK, nil)
	if hasMariaDB() {
		t.Error("the old installation restored the operator's removed engine")
	}
}

// repointed gives the platform's Kubernetes, database and object storage providers clusters and a store of the operator's own, by his
// API. The store has the platform's name, so that customers keep their addresses, and keys of its own.
func (s *removedSite) repointed() {
	s.t.Helper()
	for id, body := range map[string]string{"k8s": `{"secret":{"kubeconfig":%q}}`, "db": `{"secret":{"kubeconfig":%q}}`} {
		if code, out := s.call(http.MethodPut, "/admin/service/"+id, fmt.Sprintf(body, clusterAt("https://192.0.2.77:6443")), nil); code != http.StatusOK {
			s.t.Fatalf("%s at another cluster: %d %s", id, code, out)
		}
	}
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/list-canned-policies") {
			_, _ = io.WriteString(w, `{}`)
			return
		}
		_, _ = io.WriteString(w, `<ListAllMyBucketsResult><Buckets/></ListAllMyBucketsResult>`)
	}))
	s.t.Cleanup(store.Close)
	if code, out := s.call(http.MethodPut, "/admin/service/s3", fmt.Sprintf(`{"config":{"s3Endpoint":%[1]q,"adminApiUrl":%[1]q},"secret":{"adminAccessKey":"own","adminSecretKey":"s"}}`, store.URL), nil); code != http.StatusOK {
		s.t.Fatalf("another store: %d %s", code, out)
	}
}

// The operator points the platform's providers at clusters and a store of his own, customers work there, and then he removes managed
// services, or switches object storage off with its data: what is there was never the platform's, and goes on.
func TestWhatTheOperatorHasOfHisOwnStays(t *testing.T) {
	for name, tc := range map[string]struct {
		end  func(*removedSite)
		ends []string
	}{
		"Remove": {func(s *removedSite) { s.remove() }, []string{"reg"}},
		"object storage switched off": {func(s *removedSite) {
			s.in.Spec.ObjectStore = &platformlife.ObjectStoreSpec{}
			if err := s.admin.PlatformDataGone(s.t.Context(), "pi-1", s.now, s.disable(platformlife.StoreProvider)); err != nil {
				s.t.Fatal(err)
			}
		}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			s := newRemovedSite(t)
			ctx := t.Context()
			// The databases' backups were in the platform's internal store, where the project had a user.
			if _, err := s.db.C("externalService").SetByID(ctx, "db", pgdoc.M{"config.database": pgdoc.M{"lbAddressPool": "services", "backup": pgdoc.M{"platformManaged": true, "bucket": "b"}}}, nil); err != nil {
				t.Fatal(err)
			}
			creds := dbaascred.New(s.db, textcrypt.New("test-key"))
			if err := creds.Save(ctx, &dbaascred.Credential{ProjectID: "pa", ServiceID: "db", AccessKey: "a", SecretKey: "s"}); err != nil {
				t.Fatal(err)
			}
			s.repointed()
			s.charge(1)
			s.pass()
			tc.end(s)

			left := []string{"db", "k8s", "own", "reg", "s3"}
			left = slices.DeleteFunc(left, func(id string) bool { return slices.Contains(tc.ends, id) })
			s.want("after the run", "db 1.00, k8s 1.00, own 1.00, reg 1.00, s3 1.00", left...)
			s.pass()
			for _, id := range []string{"k8s", "db", "s3"} {
				doc := s.provider(id)
				if cfg := doc["config"].(map[string]any); doc["status"] != externalservice.StatusPublic || cfg["platformStatusBeforeRemove"] != nil || cfg["platformDataGoneAt"] != nil || s.asked[id] == 0 {
					t.Errorf("%s: %v, %d calls, %v", id, doc["status"], s.asked[id], cfg)
				}
			}
			s.goesOn("after the run", left...)
			// A project that is deleted would wait for its user there to go, and that store is gone.
			db := s.provider("db")["config"].(map[string]any)["database"].(map[string]any)
			if cred, err := creds.Get(ctx, "pa", "db"); err != nil || cred != nil || db["backup"] != nil || db["lbAddressPool"] != "services" {
				t.Errorf("the backup store that went with the platform: %v, the project's user there %v (%v)", db, cred, err)
			}
			for _, id := range []string{"k8s", "db", "s3"} {
				for _, body := range []string{`{"status":"DISABLED"}`, `{"status":"PUBLIC"}`, `{"config":{"platformReplaced":false},"secret":{"kubeconfig":"another"}}`} {
					if code, out := s.call(http.MethodPut, "/admin/service/"+id, body, nil); code != http.StatusOK {
						t.Errorf("%s: %s: %d %s", id, body, code, out)
					}
				}
			}
			// Another run finds them as little as this one did.
			replaced := func(id string) bool { return s.provider(id)["config"].(map[string]any)["platformReplaced"] == true }
			if !replaced("s3") || name == "Remove" && !(replaced("k8s") && replaced("db")) {
				t.Error("a save has given a provider back to the installation")
			}

			// Its deletion asks them, and waits as long as they do not answer.
			if _, err := s.db.C("project").SetByID(ctx, "pa", pgdoc.M{"status": project.StatusScheduledForDeletion, "scheduledForDeletionAt": time.Now().Add(-time.Hour)}, nil); err != nil {
				t.Fatal(err)
			}
			clear(s.asked)
			if n, err := project.NewDeletionJob(s.projs, teardownDeleter(s.h.TeardownProject), slog.Default()).ExecuteAll(ctx); err != nil || n != 0 || s.asked["k8s"] == 0 || s.asked["db"] == 0 {
				t.Errorf("the project is deleted (%d, %v) with these calls: %v", n, err, s.asked)
			}
			if row, err := s.rows.FindByServiceIDAndExternalID(ctx, "s3", "photos"); err != nil || row == nil {
				t.Errorf("the bucket at his store was forgotten (%v)", err)
			}
		})
	}
}

// Another registry at the managed host has its own signing key. A Remove ends the store's bill but not the registry's.
func TestRemoveKeepsBillingAnotherRegistry(t *testing.T) {
	s := newRemovedSite(t)
	s.sec.Registry = &platformlife.RegistrySecrets{SigningKey: "original"}
	s.secrets(s.sec)
	s.charge(1)
	s.remove()
	s.want("after the Remove", "db 1.00, k8s 1.00, own 1.00, reg 1.00, s3 1.00", "own", "reg")
	s.goesOn("after the Remove", "own", "reg")
}

// A repeated Remove keeps billing unverified storage. A provider reactivated after the old Remove stays on.
func TestARemoveStartedAgainEndsWhatAnEarlierReleaseLeft(t *testing.T) {
	s := newRemovedSite(t)
	ctx := t.Context()
	s.charge(2)
	mustInsert(t, s.db, "externalService", pgdoc.M{"_id": "sbx-1", "name": "sbx-1", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "sandbox", "region": "az1", "platformInstallationId": "pi-1", "sandbox": pgdoc.M{"offSince": "2026-10-05T02:00:00Z"}}, "secret": pgdoc.M{}})
	s.disable()
	s.wiped()
	set := func(id string, fields pgdoc.M, unset ...string) {
		t.Helper()
		if _, err := s.db.C("externalService").SetByID(ctx, id, fields, unset); err != nil {
			t.Fatal(err)
		}
	}
	set("db", pgdoc.M{}, "config.platformStatusBeforeRemove") // that release left no note on a provider the operator had disabled
	set("reg", pgdoc.M{"status": externalservice.StatusPublic})
	s.reconcile("reg", "end billing for reg", http.StatusConflict)
	set("k8s", pgdoc.M{"status": externalservice.StatusPublic})
	s.charge(1)
	for _, id := range []string{"k8s", "sbx-1"} { // of a sandbox provider the kubeconfig says that it has a cluster again
		if code, out := s.call(http.MethodPut, "/admin/service/"+id, fmt.Sprintf(`{"secret":{"kubeconfig":%q}}`, clusterAt("https://192.0.2.77:6443")), nil); code != http.StatusOK {
			t.Errorf("new keys for %s: %d %s", id, code, out)
		}
	}
	set("sbx-1", pgdoc.M{"status": externalservice.StatusPublic})
	s.want("as the earlier release left it", "db 3.00, k8s 3.00, own 3.00, reg 3.00, s3 3.00", "db", "k8s", "own", "reg", "s3")
	s.remove()
	if sbx := s.provider("sbx-1"); sbx["status"] != externalservice.StatusPublic || sbx["config"].(map[string]any)["platformReplaced"] != nil {
		t.Errorf("another Remove changed the sandbox provider: %v %v", sbx["status"], sbx["config"])
	}
	s.want("before confirming the old store", "db 3.00, k8s 3.00, own 3.00, reg 3.00, s3 3.00", "k8s", "own", "reg", "s3")
	s.reconcile("s3", "end billing for s3", http.StatusOK)
	s.want("after confirming the old store", "db 3.00, k8s 3.00, own 3.00, reg 3.00, s3 3.00", "k8s", "own", "reg")
	s.goesOn("after another Remove", "k8s", "own", "reg")

	// The next install makes new keys and stops before it comes to the providers: what is gone stays known by its mark.
	s.sec.SeedKubeconfig, s.sec.StoreRoots = &platformlife.SeedKubeconfig{}, &platformlife.StoreRoots{Tenant: &platformlife.S3Key{AccessKey: "new"}}
	s.disable()
	if cfg := s.provider("s3")["config"].(map[string]any); cfg["platformDataGoneAt"] == nil || cfg["platformReplaced"] != nil {
		t.Errorf("the store that is gone after a Remove of the next install: %v", cfg)
	}
}

// A disabled store or registry left by an older Remove needs confirmation even at the original address.
// After confirmation a new installation can take over the original provider ids.
func TestAProviderThatAnEarlierRemoveLeftIsNotTakenForTheOperators(t *testing.T) {
	reinstalled := func(s *removedSite) { // and stopped
		s.wiped()
		s.secrets(&platformlife.Secrets{ID: "pi-1", CAPI: &platformlife.TokenCredential{TokenID: "capmox@pve!capi", Secret: "c"},
			SeedKubeconfig: &platformlife.SeedKubeconfig{Server: "https://192.0.2.8:6443", Token: "new"},
			StoreRoots:     &platformlife.StoreRoots{Tenant: &platformlife.S3Key{AccessKey: "new", SecretKey: "s"}, Internal: &platformlife.S3Key{AccessKey: "new-internal", SecretKey: "s"}},
			Registry:       &platformlife.RegistrySecrets{SigningKey: "new", PullKey: "new"}})
		s.record(func(st *platformlife.Status) { st.Phase = platformlife.PhaseFailed })
	}
	moved := func(s *removedSite) {
		s.in.Spec.Clusters[0].Endpoint, s.in.Spec.ObjectStore.Host, s.in.Spec.Registry.Host = "192.0.2.10", "s3.new.test", "registry.new.test"
		s.record(func(*platformlife.Status) {})
	}
	all := []string{"db", "k8s", "own", "reg", "s3"}
	for name, tc := range map[string]struct {
		since func(*removedSite)
		left  []string
	}{
		"new keys":                  {reinstalled, []string{"own", "reg", "s3"}},
		"other addresses":           {func(s *removedSite) { s.wiped(); moved(s) }, all},
		"new keys, other addresses": {func(s *removedSite) { reinstalled(s); moved(s) }, all},
		// The release that switched it off left the provider in use, and the Remove after it disabled it.
		"object storage was switched off before": {func(s *removedSite) {
			s.wiped()
			s.in.Spec.ObjectStore = &platformlife.ObjectStoreSpec{}
			s.record(func(*platformlife.Status) {})
		}, []string{"own", "reg", "s3"}},
		// This Remove had stopped.
		"at a cluster of the operator's own, and off again": {func(s *removedSite) {
			for _, body := range []string{`{"status":"PUBLIC"}`, fmt.Sprintf(`{"secret":{"kubeconfig":%q}}`, clusterAt("https://192.0.2.77:6443")), `{"status":"DISABLED"}`} {
				if code, out := s.call(http.MethodPut, "/admin/service/k8s", body, nil); code != http.StatusOK {
					s.t.Fatalf("%s: %d %s", body, code, out)
				}
			}
		}, []string{"k8s", "own"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newRemovedSite(t)
			ctx := t.Context()
			s.charge(2)
			s.disable()
			tc.since(s)
			s.remove()
			s.want("after another Remove", "db 2.00, k8s 2.00, own 2.00, reg 2.00, s3 2.00", tc.left...)
			s.goesOn("after another Remove", tc.left...)
			for _, id := range []string{"s3", "reg"} {
				if slices.Contains(tc.left, id) {
					s.reconcile(id, "end billing for "+id, http.StatusOK)
				}
			}

			mustInsert(t, s.db, "externalService", pgdoc.M{"_id": "svc-pve", "name": "pve", "type": "CLOUD", "status": "PUBLIC", "config": pgdoc.M{"provider": "proxmox", "region": "az1"}})
			cur, err := platformlife.Current()
			if err != nil {
				t.Fatal(err)
			}
			in := platformlife.RenderInput{ID: "pi-1", ServiceID: "svc-pve", Name: "lab", Region: "az1", RegionName: "AZ1", PVEAPIURL: "https://192.0.2.8:8006",
				Registry: &platformlife.RenderRegistry{RegistryStatus: platformlife.RegistryStatus{Host: s.in.Spec.Registry.Host}}}
			k8s, db := platformlife.ProviderBodies(cur.BOM, in, clusterAt("https://192.0.2.10:6443"))
			for id, body := range map[string]map[string]any{"k8s": k8s, "db": db,
				"s3":  platformlife.ObjectStoreProviderBody(cur.BOM, in, &platformlife.ObjectStoreSpec{Enabled: true, Host: "s3.new.test"}, "new", "s"),
				"reg": platformlife.RegistryProviderBody(in, &platformlife.RegistrySecrets{SigningKey: "new", PullKey: "new"}, false)} {
				if got, err := s.admin.PlatformRegister(ctx, body); err != nil || got != id {
					t.Errorf("the next install registers %s as %q: %v", id, got, err)
				}
				if cfg := s.provider(id)["config"].(map[string]any); s.provider(id)["status"] == externalservice.StatusDisabled || cfg["platformDataGoneAt"] != nil || cfg["platformStatusBeforeRemove"] != nil {
					t.Errorf("%s after the next install: %v %v", id, s.provider(id)["status"], cfg)
				}
			}
		})
	}
}

// A provider whose data is gone cannot be given another store: the projects have no user there, and the next install would take the
// row over. A store of the operator's own is a new provider.
func TestARemovedStoreIsNotReplacedInPlace(t *testing.T) {
	for _, status := range []string{externalservice.StatusPublic, externalservice.StatusDisabled} { // before the run, by the operator
		t.Run(status, func(t *testing.T) { removedStoreIsNotReplaced(t, status) })
	}
}

func removedStoreIsNotReplaced(t *testing.T, status string) {
	s := newRemovedSite(t)
	ctx := t.Context()
	checks := 0
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checks++
		if strings.HasPrefix(r.URL.Path, "/admin/user") {
			_, _ = io.WriteString(w, `{"caps":[{"type":"users","perm":"*"},{"type":"buckets","perm":"*"},{"type":"usage","perm":"*"}]}`)
			return
		}
		_, _ = io.WriteString(w, `<ListAllMyBucketsResult><Buckets/></ListAllMyBucketsResult>`)
	}))
	t.Cleanup(other.Close)
	set := func(fields pgdoc.M) {
		t.Helper()
		if _, err := s.db.C("externalService").SetByID(ctx, "s3", fields, nil); err != nil {
			t.Fatal(err)
		}
	}
	set(pgdoc.M{"status": status})
	connection := fmt.Sprintf(`"config":{"s3Endpoint":%q,"adminApiUrl":%q}`, other.URL, other.URL+"/admin")
	refused := func(when, body string) {
		t.Helper()
		checks = 0
		if code, out := s.call(http.MethodPut, "/admin/service/s3", body, nil); code != http.StatusConflict || checks == 0 || !strings.Contains(out, "add a new provider") {
			t.Errorf("%s: %s: %d after %d calls to the store: %s", when, body, code, checks, out)
		}
	}
	// A run that began to delete and stopped goes on later: what was made at another store meanwhile would end with the rest.
	took := s.disable()
	connection = `"config":{"provider":"ceph-s3",` + strings.TrimPrefix(connection, `"config":{`)
	refused("while it goes", `{`+connection+`}`)
	refused("while it goes", `{"status":"PUBLIC",`+connection+`}`)
	if err := s.admin.PlatformDataGone(ctx, "pi-1", s.now, took); err != nil {
		t.Fatal(err)
	}
	refused("when it is gone", `{"status":"PUBLIC",`+connection+`}`)
	refused("when it is gone", `{`+connection+`}`)
	doc := s.provider("s3")
	if cfg := doc["config"].(map[string]any); doc["status"] != externalservice.StatusDisabled || cfg["s3Endpoint"] != platformStore || cfg["platformDataGoneAt"] == nil {
		t.Errorf("the provider after the refused saves: %v", doc)
	}
	if code, out := s.call(http.MethodPut, "/admin/service/own", `{"status":"PUBLIC",`+connection+`}`, nil); code != http.StatusOK {
		t.Errorf("a store of the operator's own: %d %s", code, out)
	}
}

// While a run switches object storage off the store may still answer: nobody makes a bucket there that the run then deletes.
func TestNoBucketIsMadeOnADisabledStore(t *testing.T) {
	s := newRemovedSite(t)
	ctx := t.Context()
	var writes int
	rustfs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writes++
		}
		if r.Method == http.MethodPut && r.URL.Path == "/during" {
			// The create succeeded on the old store. The provider now points to a replacement at the same address.
			if _, err := s.db.C("externalService").SetByID(ctx, "s3", pgdoc.M{"secret.adminAccessKey": textcrypt.New("test-key").Encrypt("new")}, nil); err != nil {
				t.Error(err)
			}
		}
		if r.Method == http.MethodHead { // no such bucket yet
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, `{"policy":{"Statement":[{"Effect":"Deny","Action":["s3:CreateBucket"],"Resource":["arn:aws:s3:::*"]}]}}`)
	}))
	t.Cleanup(rustfs.Close)
	if _, err := s.db.C("externalService").SetByID(ctx, "s3", pgdoc.M{"config.s3Endpoint": rustfs.URL, "config.adminApiUrl": rustfs.URL}, nil); err != nil {
		t.Fatal(err)
	}
	enc := textcrypt.New("test-key")
	creds := cephcred.New(s.db, enc)
	s.h.SetCephCreds(creds, cephcred.NewKeyRepo(s.db, enc))
	if err := creds.Save(ctx, &cephcred.Credential{ProjectID: "pa", ServiceID: "s3", RGWUID: "pa", AccessKey: "a", SecretKey: "s"}); err != nil {
		t.Fatal(err)
	}
	make := func(name string) (int, string) {
		writes = 0
		return s.do(sbxA, http.MethodPost, "/project/pa/cloud?serviceId=s3", `{"type":"BUCKET","data":{"bucketName":"`+name+`"}}`)
	}
	if code, out := make("before"); code != http.StatusOK || writes == 0 {
		t.Fatalf("a store that is on: %d %s, %d writes", code, out, writes)
	}
	if code, out := make("during"); code != http.StatusConflict || writes == 0 {
		t.Errorf("a store replaced during creation: %d %s, %d writes", code, out, writes)
	}
	if row, err := s.rows.FindByServiceIDAndExternalID(ctx, "s3", "during"); err != nil || row != nil {
		t.Errorf("cached a bucket on the old store: %v %v", row, err)
	}
	if _, err := s.db.C("externalService").SetByID(ctx, "s3", pgdoc.M{"status": externalservice.StatusDisabled}, nil); err != nil {
		t.Fatal(err)
	}
	if code, out := make("after"); code != http.StatusServiceUnavailable || !strings.Contains(out, "takes no new work") || writes != 0 {
		t.Fatalf("a store that is off: %d %s, %d writes", code, out, writes)
	}
	var env struct{ Data []json.RawMessage }
	if code, out := s.do(sbxA, http.MethodPost, "/project/pa/resource?type=BUCKET", ""); code != http.StatusOK || json.Unmarshal([]byte(out), &env) != nil || len(env.Data) != 3 {
		t.Fatalf("what is there is not listed any more: %d %s", code, out)
	}
}

// A project can be deleted after a Remove, and pays to the hour it stopped in. While the platform is only away, its deletion
// waits.
func TestDeleteAProjectAfterARemove(t *testing.T) {
	s := newRemovedSite(t)
	ctx := t.Context()
	enc := textcrypt.New("test-key")
	creds, keys, dbCreds := cephcred.New(s.db, enc), cephcred.NewKeyRepo(s.db, enc), dbaascred.New(s.db, enc)
	s.h.SetCephCreds(creds, keys)
	s.h.SetDbaasCreds(dbCreds)
	// The operator's own store is not what this is about: nothing answers there either.
	for id, service := range s.rowOf {
		if service == "own" {
			if _, err := s.db.C("cloudResource").DeleteByID(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, id := range []string{"pa", "pb"} {
		if _, err := s.db.C("project").PullFromArray(ctx, pgdoc.M{"_id": id}, "services", pgdoc.M{"serviceId": "own"}); err != nil {
			t.Fatal(err)
		}
		if err := creds.Save(ctx, &cephcred.Credential{ProjectID: id, ServiceID: "s3", RGWUID: id, AccessKey: "a", SecretKey: "s"}); err != nil {
			t.Fatal(err)
		}
		if err := keys.Save(ctx, &cephcred.S3Key{ProjectID: id, ServiceID: "s3", Name: "ci", RGWUID: id + "-ci", AccessKey: "a", SecretKey: "s"}); err != nil {
			t.Fatal(err)
		}
		if err := dbCreds.Save(ctx, &dbaascred.Credential{ProjectID: id, ServiceID: "db", AccessKey: "a", SecretKey: "s"}); err != nil {
			t.Fatal(err)
		}
	}
	s.charge(2)
	stop := func(id string) {
		t.Helper()
		if _, err := s.db.C("project").SetByID(ctx, id, pgdoc.M{"status": project.StatusScheduledForDeletion, "scheduledForDeletionAt": time.Now().Add(-time.Hour),
			"billingStoppedAt": s.now.Add(30 * time.Minute)}, nil); err != nil {
			t.Fatal(err)
		}
	}
	job := project.NewDeletionJob(s.projs, teardownDeleter(s.h.TeardownProject), slog.Default())
	job.SetFinalCharger(s.driver.ChargeStoppedProject)
	sweep := func(what string, want int) {
		t.Helper()
		clear(s.asked)
		if n, err := job.ExecuteAll(ctx); err != nil || n != want {
			t.Fatalf("%s: %d deleted (%v), want %d", what, n, err, want)
		}
	}

	stop("pb") // holds nothing, but its keys and namespaces may still be there
	pb, err := s.projs.FindByID(ctx, "pb")
	if err != nil {
		t.Fatal(err)
	}
	for what, record := range map[string]func(*platformlife.Status){"in an outage": func(*platformlife.Status) {}, "stopped half way": halfRemoved} {
		s.record(record)
		// What clusters may still need while they are released stays until Kubernetes has answered.
		sweep(what, 0)
		if s.asked["k8s"] == 0 || s.asked["reg"] != 0 || s.asked["s3"] != 0 {
			t.Errorf("%s Kubernetes is not asked first: %v", what, s.asked)
		}
		// A project without Kubernetes waits for the others.
		if _, err := s.db.C("project").PullFromArray(ctx, pgdoc.M{"_id": "pb"}, "services", pgdoc.M{"serviceId": "k8s"}); err != nil {
			t.Fatal(err)
		}
		sweep(what, 0)
		if s.asked["reg"] == 0 || s.asked["k8s"] != 0 || s.asked["db"] == 0 {
			t.Errorf("%s the providers are not asked: %v", what, s.asked)
		}
		if _, err := s.db.C("project").SetByID(ctx, "pb", pgdoc.M{"services": pb.Services}, nil); err != nil {
			t.Fatal(err)
		}
		if c, err := creds.Get(ctx, "pb", "s3"); err != nil || c == nil {
			t.Errorf("%s the key that is still to be revoked was dropped (%v)", what, err)
		}
	}

	stop("pa")
	took := s.disable()
	s.record(removed)
	if err := s.admin.PlatformDataGone(ctx, "pi-1", s.now.Add(59*time.Minute), took); err != nil {
		t.Fatal(err)
	}
	sweep("after the Remove", 2)
	if len(s.asked) != 0 {
		t.Errorf("after the Remove the providers are asked: %v", s.asked)
	}
	s.charge(3)
	s.want("the project is gone", "db 3.00, k8s 3.00, reg 3.00, s3 3.00")
	for _, id := range []string{"pa", "pb"} {
		p, err := s.projs.FindByID(ctx, id)
		c, cerr := creds.Get(ctx, id, "s3")
		k, kerr := keys.List(ctx, id, "s3")
		d, derr := dbCreds.Get(ctx, id, "db")
		if p != nil || c != nil || len(k) != 0 || d != nil || errors.Join(err, cerr, kerr, derr) != nil {
			t.Errorf("%s: project %v, credential %v, %d keys, database credential %v (%v)", id, p != nil, c != nil, len(k), d != nil, errors.Join(err, cerr, kerr, derr))
		}
	}
}

func (s *removedSite) reconcile(id, confirm string, want int) {
	s.t.Helper()
	path := "/admin/platform/installations/pi-1/removed-provider/" + id
	if code, out := s.call(http.MethodPost, path, fmt.Sprintf(`{"confirm":%q}`, confirm), nil); code != want {
		s.t.Fatalf("%s: %d %s, want %d", path, code, out, want)
	}
}

// Neither an old status note nor a disabled provider proves that the old connection is still there.
func TestBillForReplacementStoreAndRegistry(t *testing.T) {
	for _, state := range []string{"old Remove", "old Remove without a note", "interrupted Remove"} {
		t.Run(state, func(t *testing.T) {
			s := newRemovedSite(t)
			s.disable()
			if state != "interrupted Remove" {
				s.wiped()
			}
			var unset []string
			if state == "old Remove without a note" {
				unset = []string{"config.platformStatusBeforeRemove"}
			}
			for id, key := range map[string]string{"s3": "adminAccessKey", "reg": "signingKey"} {
				if _, err := s.db.C("externalService").SetByID(t.Context(), id, pgdoc.M{"secret." + key: textcrypt.New("test-key").Encrypt("other")}, unset); err != nil {
					t.Fatal(err)
				}
			}
			s.remove()
			s.want("the same names, different keys", "", "own", "reg", "s3")
			for _, id := range []string{"reg", "s3"} {
				s.reconcile(id, "keep "+id, http.StatusOK)
				if s.provider(id)["config"].(pgdoc.M)[platformlife.ProviderReplaced] != true {
					t.Fatalf("%s still belongs to the installation", id)
				}
				s.reconcile(id, "end billing for "+id, http.StatusNotFound)
			}
			s.goesOn("the replacement providers", "own", "reg", "s3")
		})
	}
}

func TestBillAfterOldStoreSwitchOffAndRemove(t *testing.T) {
	s := newRemovedSite(t)
	ctx := t.Context()
	s.disable()
	s.reconcile("s3", "end billing for s3", http.StatusConflict)
	s.in.Spec.ObjectStore = &platformlife.ObjectStoreSpec{}
	if _, err := s.db.C("externalService").SetByID(ctx, "s3", pgdoc.M{}, []string{"config.platformStatusBeforeRemove"}); err != nil {
		t.Fatal(err)
	}
	s.wiped() // no host, no key, no previous-status note
	s.remove()
	if cfg := s.provider("s3")["config"].(map[string]any); cfg[platformlife.ProviderReplaced] != nil || cfg[externalservice.DataGoneKey] != nil {
		t.Fatalf("unproven store: %v", cfg)
	}
	s.goesOn("until confirmed", "own", "reg", "s3")
	s.reconcile("own", "end billing for own", http.StatusNotFound)
	s.reconcile("s3", "end billing for reg", http.StatusBadRequest)
	cur, err := platformlife.Current()
	if err != nil {
		t.Fatal(err)
	}
	body := platformlife.ObjectStoreProviderBody(cur.BOM, platformlife.RenderInput{ID: "pi-1", Name: "lab", Region: "az1"}, &platformlife.ObjectStoreSpec{Enabled: true, Host: "s3.example.test"}, "new", "s")
	if _, err := s.admin.PlatformRegister(ctx, body); !errors.Is(err, platformlife.ErrProviderConflict) {
		t.Fatalf("adopted before confirmation: %v", err)
	}
	s.reconcile("s3", "end billing for s3", http.StatusOK)
	if s.provider("s3")["config"].(pgdoc.M)[externalservice.DataGoneKey] == nil {
		t.Fatal("no removal time on the old provider")
	}
	s.reconcile("s3", "end billing for s3", http.StatusConflict)
	before := s.bill()
	s.charge(2)
	after := s.bill()
	if !before["s3"].Equal(after["s3"]) || before["reg"].Equal(after["reg"]) {
		t.Fatalf("billing after confirmation: %v -> %v", before, after)
	}
	if id, err := s.admin.PlatformRegister(ctx, body); err != nil || id != "s3" || s.provider(id)["status"] != externalservice.StatusDisabled {
		t.Fatalf("adopted %q: %v", id, err)
	}
}

func TestRegistrySaveWhileTaken(t *testing.T) {
	s := newRemovedSite(t)
	took := s.disable()
	for _, body := range []string{`{"status":"PUBLIC"}`, `{"config":{"registry":{"host":"other.example.test"}}}`} {
		if code, out := s.call(http.MethodPut, "/admin/service/reg", body, nil); code != http.StatusConflict {
			t.Errorf("while taken: %s: %d %s", body, code, out)
		}
	}
	if err := s.admin.PlatformDataGone(t.Context(), s.in.ID, s.now, took); err != nil {
		t.Fatal(err)
	}
	if code, out := s.call(http.MethodPut, "/admin/service/reg", `{"config":{"registry":{"host":"other.example.test"}}}`, nil); code != http.StatusConflict {
		t.Errorf("after removal: %d %s", code, out)
	}
	s.want("removed", "", "own")
	// A save that read the disabled provider cannot restore the deleted connection after registration.
	if code, out := s.call(http.MethodPut, "/admin/service/reg", `{"name":"renamed"}`, func() {
		in := platformlife.RenderInput{ID: "pi-1", Name: "lab", Region: "az1", Registry: &platformlife.RenderRegistry{RegistryStatus: platformlife.RegistryStatus{Host: regHost}}}
		if id, err := s.admin.PlatformRegister(t.Context(), platformlife.RegistryProviderBody(in, &platformlife.RegistrySecrets{SigningKey: "new", PullKey: "new"}, false)); err != nil || id != "reg" {
			t.Fatalf("register: %q %v", id, err)
		}
	}); code != http.StatusConflict {
		t.Errorf("stale save: %d %s", code, out)
	}
}

func TestBillIfTakenConnectionChanged(t *testing.T) {
	s := newRemovedSite(t)
	ctx := t.Context()
	took := s.disable(platformlife.StoreProvider, "registry")
	for id, change := range map[string]pgdoc.M{"reg": {"config.registry.host": "other.example.test"}, "s3": {"secret.adminSecretKey": textcrypt.New("test-key").Encrypt("other")}} {
		if _, err := s.db.C("externalService").SetByID(ctx, id, change, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.admin.PlatformDataGone(ctx, s.in.ID, s.now, took); err != nil {
		t.Fatal(err)
	}
	s.charge(2)
	s.want("not the connection the run took", "db 2.00, k8s 2.00, own 2.00, reg 2.00, s3 2.00", "db", "k8s", "own", "reg", "s3")
}

func TestStoreOffDuringDatabaseSave(t *testing.T) {
	s := newRemovedSite(t)
	ctx := t.Context()
	enc := textcrypt.New("test-key")
	if _, err := s.db.C("externalService").SetByID(ctx, "db", pgdoc.M{"config.database": pgdoc.M{"backup": pgdoc.M{"platformManaged": true}}, "secret.backupAdminAccessKey": enc.Encrypt("a"), "secret.backupAdminSecretKey": enc.Encrypt("s")}, nil); err != nil {
		t.Fatal(err)
	}
	if code, out := s.call(http.MethodPut, "/admin/service/db", `{"name":"renamed"}`, func() {
		if err := s.admin.PlatformDataGone(ctx, s.in.ID, s.now, s.disable(platformlife.StoreProvider)); err != nil {
			t.Fatal(err)
		}
	}); code != http.StatusOK {
		t.Fatalf("save: %d %s", code, out)
	}
	row := s.provider("db")
	db := row["config"].(map[string]any)["database"].(map[string]any)
	secret := row["secret"].(map[string]any)
	if row["name"] != "renamed" || db["backup"] != nil || secret["backupAdminAccessKey"] != nil || secret["backupAdminSecretKey"] != nil || secret["kubeconfig"] == nil {
		t.Fatal("save undid the backup cleanup or lost unrelated fields")
	}
	// The database provider is still managed, but it no longer has an internal backup destination.
	if code, out := s.call(http.MethodPut, "/admin/service/db", `{"config":{"database":{"egressFence":false,"backup":{"endpoint":"https://backup.example.test","bucket":"external"}}},"secret":{"backupAccessKey":"a","backupSecretKey":"s"}}`, nil); code != http.StatusOK {
		t.Fatalf("external backup: %d %s", code, out)
	}
	checkBackup := func(when string) {
		t.Helper()
		es, err := s.es.Get(ctx, "db")
		if err != nil {
			t.Fatal(err)
		}
		backup := es.DbaasConfig().Backup
		if backup.PlatformManaged || backup.AdminAccessKey != "" || backup.AdminSecretKey != "" {
			t.Fatalf("kept the internal backup settings after %s", when)
		}
		if backup.Endpoint != "https://backup.example.test" || backup.Bucket != "external" || backup.AccessKey != "a" || backup.SecretKey != "s" {
			t.Fatalf("lost the external backup destination or keys after %s", when)
		}
		// With the fence on, the provider is refused: it admits the internal store only.
		if p := es.DbaasConfig().BackupFenceProblem(); p != "" {
			t.Fatalf("%s: %s", when, p)
		}
	}
	checkBackup("save")
	// The same apply registers the database provider after store cleanup.
	cur, err := platformlife.Current()
	if err != nil {
		t.Fatal(err)
	}
	_, off := platformlife.ProviderBodies(cur.BOM, platformlife.RenderInput{ID: s.in.ID, Name: s.in.Name, Region: "az1"}, clusterAt(platformAPI))
	if id, err := s.admin.PlatformRegister(ctx, off); err != nil || id != "db" {
		t.Fatalf("register without object storage: %q %v", id, err)
	}
	checkBackup("registration")
	// Backup settings on a replacement database provider belong to its operator.
	if _, err := s.db.C("externalService").SetByID(ctx, "db", pgdoc.M{"config.platformReplaced": true}, nil); err != nil {
		t.Fatal(err)
	}
	if code, out := s.call(http.MethodPut, "/admin/service/db", `{"config":{"database":{"backup":{"bucket":"own"}}}}`, nil); code != http.StatusOK {
		t.Fatalf("operator backup: %d %s", code, out)
	}
	db = s.provider("db")["config"].(pgdoc.M)["database"].(pgdoc.M)
	if backup, _ := db["backup"].(pgdoc.M); backup["bucket"] != "own" {
		t.Fatal("lost the operator's backup settings")
	}
}

func TestStoreOffConflictsWithBackupEdit(t *testing.T) {
	for edit, body := range map[string]string{
		"destination": `{"config":{"database":{"backup":{"bucket":"external"}}}}`,
		"keys":        `{"secret":{"backupAccessKey":"a","backupSecretKey":"s"}}`,
	} {
		t.Run(edit, func(t *testing.T) {
			s := newRemovedSite(t)
			ctx := t.Context()
			if _, err := s.db.C("externalService").SetByID(ctx, "db", pgdoc.M{"config.database": pgdoc.M{"backup": pgdoc.M{"platformManaged": true}}}, nil); err != nil {
				t.Fatal(err)
			}
			if code, out := s.call(http.MethodPut, "/admin/service/db", body, func() {
				if err := s.admin.PlatformDataGone(ctx, s.in.ID, s.now, s.disable(platformlife.StoreProvider)); err != nil {
					t.Fatal(err)
				}
			}); code != http.StatusConflict {
				t.Errorf("concurrent backup edit: %d %s", code, out)
			}
			row := s.provider("db")
			if row["config"].(pgdoc.M)["database"].(pgdoc.M)["backup"] != nil || row["secret"].(pgdoc.M)["backupAccessKey"] != nil {
				t.Fatal("the conflicting save wrote backup settings")
			}
		})
	}
}

func TestStoreSyncAcrossReinstall(t *testing.T) {
	s := newRemovedSite(t)
	ctx := t.Context()
	if err := s.admin.PlatformDataGone(ctx, s.in.ID, s.now, s.disable(platformlife.StoreProvider)); err != nil {
		t.Fatal(err)
	}
	s.charge(1)
	cur, err := platformlife.Current()
	if err != nil {
		t.Fatal(err)
	}
	first := ""
	s.sync.WithCephClientFactory(func(_ context.Context, es *externalservice.ExternalService, _ string, p *project.Project) (*client.Client, error) {
		if es.ID == "own" && first == "" { // the first project has already cached and used the old mark
			first = p.ID
			body := platformlife.ObjectStoreProviderBody(cur.BOM, platformlife.RenderInput{ID: "pi-1", Name: "lab", Region: "az1"}, s.in.Spec.ObjectStore, "new", "s")
			if id, err := s.admin.PlatformRegister(ctx, body); err != nil || id != "s3" {
				t.Fatalf("register: %q %v", id, err)
			}
			s.hold("s3", cloud.TypeBucket, "new-a", pgdoc.M{"sizeInBytes": 100 << 30})
			if _, err := s.rows.Insert(ctx, &cloud.CloudResource{ProjectID: "pb", ServiceID: "s3", Type: cloud.TypeBucket, ExternalID: "new-b", CreatedAt: &s.now}); err != nil {
				t.Fatal(err)
			}
		}
		return nil, errPlatformAway
	})
	if _, err := s.sync.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.rows.FindByServiceAndType(ctx, "s3", cloud.TypeBucket); first == "" || err != nil || len(rows) != 2 {
		t.Fatalf("first project %s, %d new buckets left: %v", first, len(rows), err)
	}
	s.charge(2)
	if paid := s.bill()["s3"].StringFixed(2); paid != "2.00" {
		t.Errorf("new bucket billed %s", paid)
	}
}

// A bucket missing from the cache has no history to guard it against a late inventory response.
func TestStoreInventoryAcrossRemoval(t *testing.T) {
	for _, state := range []string{"removed", "reinstalled", "still there"} {
		t.Run(state, func(t *testing.T) {
			s := newRemovedSite(t)
			ctx := t.Context()
			s.charge(1)
			reading, release := make(chan struct{}), make(chan struct{})
			store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/rustfs/admin/v3/info-canned-policy":
					fmt.Fprint(w, `{"policy":{"Statement":[{"Effect":"Allow","Action":["s3:*"],"Resource":["arn:aws:s3:::unseen"]}]}}`)
				case "/rustfs/admin/v3/datausageinfo":
					close(reading)
					<-release
					fmt.Fprint(w, `{"buckets_usage":{"unseen":{"size":107374182400}}}`)
				default:
					fmt.Fprint(w, `{}`)
				}
			}))
			t.Cleanup(store.Close)
			s.sync.WithCephClientFactory(func(ctx context.Context, es *externalservice.ExternalService, region string, p *project.Project) (*client.Client, error) {
				cfg := es.CephConfig(region, "", "", p.ID)
				cfg.AdminURL = store.URL
				return client.NewRustFS(ctx, cfg)
			})
			done := make(chan error, 1)
			go func() { done <- s.sync.SyncOne(ctx, "pa", "s3") }()
			func() {
				defer close(release)
				select {
				case <-reading:
				case err := <-done:
					t.Fatalf("store was not read: %v", err)
				}
				if state == "still there" {
					return
				}
				if err := s.admin.PlatformDataGone(ctx, s.in.ID, s.now, s.disable(platformlife.StoreProvider)); err != nil {
					t.Fatal(err)
				}
				if state == "reinstalled" {
					cur, err := platformlife.Current()
					if err != nil {
						t.Fatal(err)
					}
					body := platformlife.ObjectStoreProviderBody(cur.BOM, platformlife.RenderInput{ID: s.in.ID, Name: s.in.Name, Region: "az1"}, s.in.Spec.ObjectStore, "new", "s")
					if id, err := s.admin.PlatformRegister(ctx, body); err != nil || id != "s3" {
						t.Fatalf("register: %q %v", id, err)
					}
					s.hold("s3", cloud.TypeBucket, "replacement", pgdoc.M{"sizeInBytes": 200 << 30})
				}
			}()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			rows, err := s.rows.FindByServiceAndType(ctx, "s3", cloud.TypeBucket)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, row := range rows {
				s.rowOf[row.ID] = "s3"
				names = append(names, row.ExternalID)
			}
			if want := map[string]string{"removed": "", "reinstalled": "replacement", "still there": "unseen"}[state]; strings.Join(names, ",") != want {
				t.Errorf("buckets %v, want %q", names, want)
			}
			s.charge(2)
			if got, want := s.bill()["s3"].StringFixed(2), map[string]string{"removed": "1.00", "reinstalled": "5.00", "still there": "3.00"}[state]; got != want {
				t.Errorf("store billed %s, want %s", got, want)
			}
		})
	}
}

type usageBody struct {
	io.Reader
	after func()
}

func (r usageBody) Close() error { r.after(); return nil }

func TestRegistryUsageAcrossRemoval(t *testing.T) {
	for _, state := range []string{"removed", "reinstalled", "still there"} {
		t.Run(state, func(t *testing.T) {
			s := newRemovedSite(t)
			ctx := t.Context()
			s.charge(1)
			called := false
			s.h.SetRegistryClockForTest(func() time.Time { return s.now })
			s.h.SetRegistryHTTPForTest(&http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/usage" {
					return nil, errPlatformAway
				}
				body := usageBody{strings.NewReader(`{"measuredAt":"2026-10-05T00:59:00Z","projects":{"pa":214748364800,"pb":42}}`), func() {
					called = true
					if state == "still there" {
						return
					}
					if err := s.admin.PlatformDataGone(ctx, s.in.ID, s.now, s.disable("registry")); err != nil {
						t.Fatal(err)
					}
					if state == "reinstalled" {
						in := platformlife.RenderInput{ID: "pi-1", Name: "lab", Region: "az1", Registry: &platformlife.RenderRegistry{RegistryStatus: platformlife.RegistryStatus{Host: regHost}}}
						if id, err := s.admin.PlatformRegister(ctx, platformlife.RegistryProviderBody(in, &platformlife.RegistrySecrets{SigningKey: "new", PullKey: "new"}, false)); err != nil || id != "reg" {
							t.Fatalf("register: %q %v", id, err)
						}
						s.hold("reg", cloud.TypeRegistry, "pa", pgdoc.M{"usedBytes": 100 << 30})
					}
				}}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: body, Request: r}, nil
			})})
			s.h.SyncRegistryUsage(ctx)
			rows, err := s.rows.FindByServiceAndType(ctx, "reg", cloud.TypeRegistry)
			if want := map[string]int{"removed": 0, "reinstalled": 1, "still there": 2}[state]; !called || err != nil || len(rows) != want {
				t.Errorf("usage read: %v, %d rows (%v), want %d", called, len(rows), err, want)
			}
			s.charge(2)
			if got, want := s.bill()["reg"].StringFixed(2), map[string]string{"removed": "1.00", "reinstalled": "3.00", "still there": "5.00"}[state]; got != want {
				t.Errorf("registry billed %s, want %s", got, want)
			}
		})
	}
}

// An ordinary apply can register the existing store even if the operator changed unrelated settings.
func TestStoreReapplyKeepsBills(t *testing.T) {
	s := newRemovedSite(t)
	cur, err := platformlife.Current()
	if err != nil {
		t.Fatal(err)
	}
	body := platformlife.ObjectStoreProviderBody(cur.BOM, platformlife.RenderInput{ID: s.in.ID, Name: "lab", Region: "az1"}, s.in.Spec.ObjectStore, "root", "s")
	if id, err := s.admin.PlatformRegister(t.Context(), body); err != nil || id != "s3" {
		t.Fatalf("reapply: %q %v", id, err)
	}
	s.charge(1)
	s.want("same store", "db 1.00, k8s 1.00, own 1.00, reg 1.00, s3 1.00", "db", "k8s", "own", "reg", "s3")
}

func TestRemovedStoreTeardownWithoutKeys(t *testing.T) {
	s := newRemovedSite(t)
	ctx := t.Context()
	enc := textcrypt.New("test-key")
	s.h.SetCephCreds(cephcred.New(s.db, enc), cephcred.NewKeyRepo(s.db, enc))
	if _, err := s.db.C("project").SetByID(ctx, "pb", pgdoc.M{"status": project.StatusDeleteInProgress, "services": []pgdoc.M{{"serviceId": "s3", "region": "az1"}}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.admin.PlatformDataGone(ctx, s.in.ID, s.now, s.disable(platformlife.StoreProvider)); err != nil {
		t.Fatal(err)
	}
	if err := s.h.TeardownProject(ctx, "pb"); err != nil {
		t.Fatal(err)
	}
}
