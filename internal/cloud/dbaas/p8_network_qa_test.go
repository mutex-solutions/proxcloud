package dbaas

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

const (
	p8Project = "p1"
	p8ID      = "pc-d-00000001"
	p8Sibling = "pc-d-00000002"
	p8Service = "svc-dbaas"
)

// All inventory and deletes are in memory. The fake intentionally does not
// cascade a namespace delete into Services or PVCs; tests observe each object.
type p8Inventory struct {
	*fakeAPI
	serviceReads []string
	serviceErr   error
	listErr      error
	holdClaim    bool
}

func (f *p8Inventory) GetService(ctx context.Context, ns, name string) (map[string]any, error) {
	f.serviceReads = append(f.serviceReads, name)
	if f.serviceErr != nil {
		return nil, f.serviceErr
	}
	return f.fakeAPI.GetService(ctx, ns, name)
}

func (f *p8Inventory) ListServices(ctx context.Context, ns string) ([]map[string]any, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.fakeAPI.ListServices(ctx, ns)
}

type p8ReaderWire struct {
	*p8Inventory
	client *kamajik8s.Client
}

func (f *p8ReaderWire) GetService(ctx context.Context, ns, name string) (map[string]any, error) {
	return f.client.GetService(ctx, ns, name)
}

func (f *p8ReaderWire) GetServiceForCleanup(ctx context.Context, ns, name string) (map[string]any, error) {
	return f.client.GetServiceForCleanup(ctx, ns, name)
}

func TestP8NetworkReaderWireIdentityAndJSON(t *testing.T) {
	const clusterIP = `{"apiVersion":"v1","kind":"Service","metadata":{"name":"pc-d-00000001-ro-lb","namespace":"pc-db-p1"},"spec":{"type":"ClusterIP"}}`
	for _, tc := range []struct {
		name, body        string
		status            int
		keep, expectError bool
	}{
		{"CorrectClusterIP", clusterIP, http.StatusOK, false, false},
		{"CorrectLoadBalancer", strings.Replace(clusterIP, `"ClusterIP"`, `"LoadBalancer"`, 1), http.StatusOK, true, false},
		{"Absent", "", http.StatusNotFound, false, false},
		{"Unreadable", "", http.StatusForbidden, true, true},
		{"WrongName", strings.Replace(clusterIP, p8ID, p8Sibling, 1), http.StatusOK, true, true},
		{"WrongNamespace", strings.Replace(clusterIP, "pc-db-p1", "pc-db-p2", 1), http.StatusOK, true, true},
		{"WrongKind", strings.Replace(clusterIP, `"Service"`, `"Pod"`, 1), http.StatusOK, true, true},
		{"WrongAPIVersion", strings.Replace(clusterIP, `"v1"`, `"v2"`, 1), http.StatusOK, true, true},
		{"DuplicateType", strings.Replace(clusterIP, `"type":`, `"type":"LoadBalancer","type":`, 1), http.StatusOK, true, true},
		{"MissingIdentity", `{"spec":{"type":"ClusterIP"}}`, http.StatusOK, true, true},
		{"TruncatedJSON", clusterIP[:len(clusterIP)-1], http.StatusOK, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, s := p8Fixture(t, EnginePostgreSQL, true)
			base := "/api/v1/namespaces/" + NamespaceFor(p8Project) + "/services/"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("unexpected Service method: %s", r.Method)
					http.Error(w, "method", http.StatusMethodNotAllowed)
					return
				}
				switch r.URL.Path {
				case base + LBServiceName(p8ID), base + LBServiceNameFor(EngineKafka, p8ID):
					w.WriteHeader(http.StatusNotFound)
				case base + readLBServiceName(p8ID):
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
				default:
					t.Errorf("unexpected Service path: %s", r.URL.Path)
					http.Error(w, "path", http.StatusBadRequest)
				}
			}))
			t.Cleanup(server.Close)
			client, err := kamajik8s.New(fmt.Sprintf(`
apiVersion: v1
kind: Config
current-context: fixture
clusters:
- name: fixture
  cluster:
    server: %q
contexts:
- name: fixture
  context:
    cluster: fixture
    user: fixture
users:
- name: fixture
  user:
    token: fake-reader-token
`, server.URL))
			if err != nil {
				t.Fatal(err)
			}
			s.api = &p8ReaderWire{p8Inventory: f, client: client}
			pending, err := s.FinalizeOrphans(t.Context(), p8Project)
			marker, auth, namespace := f.cleanupState()
			if (err != nil) != tc.expectError || marker != tc.keep || auth != tc.keep || namespace != tc.keep || !tc.expectError && (pending != 0) != tc.keep {
				t.Fatalf("pending=%d err=%v marker=%t auth=%t namespace=%t; want keep=%t error=%t", pending, err, marker, auth, namespace, tc.keep, tc.expectError)
			}
		})
	}
}

func (f *p8Inventory) DeleteCoreUID(ctx context.Context, plural, ns, name, uid string) error {
	if f.holdClaim && plural == "persistentvolumeclaims" {
		// Model an accepted delete with finalizers still holding the claim.
		f.pvcs[key(ns, name)]["metadata"].(map[string]any)["deletionTimestamp"] = "2000-01-02T00:00:00Z"
		return nil
	}
	return f.fakeAPI.DeleteCoreUID(ctx, plural, ns, name, uid)
}

func p8Fixture(t *testing.T, engine string, deleteAsked bool) (*p8Inventory, *Service) {
	t.Helper()
	f := &p8Inventory{fakeAPI: newFakeAPI()}
	ns := NamespaceFor(p8Project)
	ctx := t.Context()
	if err := f.EnsureNamespace(ctx, ns, map[string]string{LabelManagedBy: ManagedByValue}, nil); err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{LabelManagedBy: ManagedByValue, LabelProject: p8Project, LabelService: p8Service}
	annotations := map[string]string{AnnotationEngine: engine}
	if deleteAsked {
		annotations[AnnotationDeleteRequested] = "2000-01-01T00:00:00Z"
	}
	if err := f.ApplySecret(ctx, ns, MarkerSecretName(p8ID), nil, labels, annotations); err != nil {
		t.Fatal(err)
	}
	if err := f.ApplySecret(ctx, ns, AuthSecretName(p8ID), nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	s := NewWithAPI(f, testConfig(), p8Service)
	s.finalizeGrace = 0 // deterministic, and the Application is already absent
	return f, s
}

func (f *p8Inventory) putService(id, suffix, typ string, strimzi bool) string {
	ns, name := NamespaceFor(p8Project), id+suffix
	labels := map[string]any{"app.kubernetes.io/instance": id, LabelProject: p8Project, LabelManagedBy: ManagedByValue}
	if strimzi {
		labels = map[string]any{"strimzi.io/cluster": id}
	}
	f.services[key(ns, name)] = map[string]any{
		"metadata": map[string]any{"name": name, "namespace": ns, "labels": labels},
		"spec":     map[string]any{"type": typ},
	}
	return name
}

func (f *p8Inventory) cleanupState() (marker, auth, namespace bool) {
	ns := NamespaceFor(p8Project)
	return f.secrets[key(ns, MarkerSecretName(p8ID))] != nil,
		f.secrets[key(ns, AuthSecretName(p8ID))] != nil, f.namespaces[ns] != nil
}

// The writer/bootstrap controls hold the marker, and after their removal the
// reader/broker LoadBalancer must independently hold it until gone.
func TestP8NetworkRegressionHeldUntilLastOwnedService(t *testing.T) {
	for _, tc := range []struct {
		name, engine, first, remaining string
		strimzi                        bool
	}{
		{"PostgreSQLReader", EnginePostgreSQL, "-lb", "-ro-lb", false},
		{"KafkaBroker", EngineKafka, "-kafka-external-bootstrap", "-pool-external-7", true},
		{"LegacyKafkaMarker", "", "-kafka-external-bootstrap", "-pool-external-7", true},
		{"UnknownEngineReader", "postgres", "-lb", "-ro-lb", false},
		{"UnknownEngineBroker", "unexpected", "-kafka-external-bootstrap", "-pool-external-7", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, s := p8Fixture(t, tc.engine, true)
			ns := NamespaceFor(p8Project)
			first := f.putService(p8ID, tc.first, "LoadBalancer", tc.strimzi)
			remaining := f.putService(p8ID, tc.remaining, "LoadBalancer", tc.strimzi)
			// No ingress or pods are needed for existence to hold the marker.
			f.services[key(ns, remaining)]["metadata"].(map[string]any)["deletionTimestamp"] = "2000-01-02T00:00:00Z"
			pending, err := s.FinalizeOrphans(t.Context(), p8Project)
			marker, auth, namespace := f.cleanupState()
			if pending != 1 || err != nil || !marker || !auth || !namespace {
				t.Fatalf("writer/bootstrap control: pending=%d err=%v marker=%t auth=%t namespace=%t", pending, err, marker, auth, namespace)
			}
			t.Logf("writer/bootstrap control: %s present; pending=1, marker/auth/namespace kept", first)
			delete(f.services, key(ns, first)) // only the fake inventory moves forward
			f.serviceReads = nil
			pending, err = s.FinalizeOrphans(t.Context(), p8Project)
			marker, auth, namespace = f.cleanupState()
			if f.services[key(ns, remaining)] == nil {
				t.Fatalf("test fixture lost remaining Service %s", remaining)
			}
			if pending != 1 || err != nil || !marker || !auth || !namespace {
				t.Fatalf("%s still present: pending=%d err=%v marker=%t auth=%t namespace=%t; exact Service GETs=%v; want pending=1 and all kept", remaining, pending, err, marker, auth, namespace, f.serviceReads)
			}
			t.Logf("%s still terminating: pending=1 and marker/auth/namespace kept", remaining)
			delete(f.services, key(ns, remaining))
			pending, err = s.FinalizeOrphans(t.Context(), p8Project)
			marker, auth, namespace = f.cleanupState()
			if pending != 0 || err != nil || marker || auth || namespace {
				t.Errorf("all-gone retry: pending=%d err=%v marker=%t auth=%t namespace=%t", pending, err, marker, auth, namespace)
			}
			t.Logf("all-gone retry: pending=%d err=%v marker=%t auth=%t namespace=%t", pending, err, marker, auth, namespace)
		})
	}
}

func TestP8NetworkControls(t *testing.T) {
	t.Run("NoOwnedLoadBalancerDespiteSibling", func(t *testing.T) {
		f, s := p8Fixture(t, EngineKafka, true)
		ns := NamespaceFor(p8Project)
		// An active sibling legitimately keeps the shared namespace, but none
		// of its LBs is a dependency of the deleted database.
		f.apps[key("argocd", p8Sibling)] = map[string]any{"metadata": map[string]any{
			"name": p8Sibling, "labels": map[string]any{LabelManagedBy: ManagedByValue, LabelProject: p8Project},
		}}
		reader := f.putService(p8Sibling, "-ro-lb", "LoadBalancer", false)
		broker := f.putService(p8Sibling, "-pool-external-7", "LoadBalancer", true)
		internal := f.putService(p8ID, "-kafka-brokers", "ClusterIP", true)
		pending, err := s.FinalizeOrphans(t.Context(), p8Project)
		marker, auth, namespace := f.cleanupState()
		if pending != 0 || err != nil || marker || auth || !namespace || f.apps[key("argocd", p8Sibling)] == nil {
			t.Fatalf("sibling isolation: pending=%d err=%v marker=%t auth=%t namespace=%t services=%d", pending, err, marker, auth, namespace, len(f.services))
		}
		for _, name := range []string{reader, broker, internal} {
			if f.services[key(ns, name)] == nil {
				t.Errorf("unrelated/internal Service lost: %s", name)
			}
		}
		t.Log("pending=0; target secrets reaped; sibling Application, namespace, and all unrelated/internal Services unchanged")
	})

	t.Run("UnreadableNamedServiceInventory", func(t *testing.T) {
		f, s := p8Fixture(t, EnginePostgreSQL, true)
		// Existing GetService denial (the baseline has no Service list API).
		f.serviceErr = &kamajik8s.APIError{Status: http.StatusForbidden}
		pending, err := s.FinalizeOrphans(t.Context(), p8Project)
		marker, auth, namespace := f.cleanupState()
		if !kamajik8s.Forbidden(err) || !marker || !auth || !namespace {
			t.Fatalf("unreadable inventory: pending=%d err=%v marker=%t auth=%t namespace=%t", pending, err, marker, auth, namespace)
		}
		t.Logf("first Service GET forbidden: pending=%d, non-nil error, marker/auth/namespace kept", pending)
		f.serviceErr = nil
		pending, err = s.FinalizeOrphans(t.Context(), p8Project)
		marker, auth, namespace = f.cleanupState()
		if pending != 0 || err != nil || marker || auth || namespace {
			t.Fatalf("inventory recovered and no owned LBs: pending=%d err=%v marker=%t auth=%t namespace=%t", pending, err, marker, auth, namespace)
		}
		t.Log("clean all-gone control after readable inventory: pending=0, marker/auth/namespace reaped")
	})

	t.Run("UnreadableBrokerList", func(t *testing.T) {
		f, s := p8Fixture(t, EngineKafka, true)
		f.listErr = &kamajik8s.APIError{Status: http.StatusForbidden}
		pending, err := s.FinalizeAllOrphans(t.Context())
		marker, auth, namespace := f.cleanupState()
		if !kamajik8s.Forbidden(err) || !marker || !auth || !namespace {
			t.Fatalf("unreadable broker list: pending=%d err=%v marker=%t auth=%t namespace=%t", pending, err, marker, auth, namespace)
		}
		f.listErr = nil
		pending, err = s.FinalizeAllOrphans(t.Context())
		marker, auth, namespace = f.cleanupState()
		if pending != 0 || err != nil || marker || auth || namespace {
			t.Fatalf("broker inventory recovered: pending=%d err=%v marker=%t auth=%t namespace=%t", pending, err, marker, auth, namespace)
		}
	})

	for _, tc := range []struct{ name, engine, typ, owner string }{
		{"BrokerMissingOwner", EngineKafka, "LoadBalancer", ""},
		{"BrokerUnexpectedOwner", EngineKafka, "LoadBalancer", p8Sibling},
		{"BrokerMissingType", EngineKafka, "", p8ID},
		{"ReaderMissingType", EnginePostgreSQL, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, s := p8Fixture(t, tc.engine, true)
			ns := NamespaceFor(p8Project)
			name := f.putService(p8ID, "-ro-lb", tc.typ, false)
			if tc.engine == EngineKafka {
				delete(f.services, key(ns, name))
				name = f.putService(p8ID, "-pool-external-7", tc.typ, true)
				labels := f.services[key(ns, name)]["metadata"].(map[string]any)["labels"].(map[string]any)
				if tc.owner == "" {
					delete(labels, "strimzi.io/cluster")
				} else {
					labels["strimzi.io/cluster"] = tc.owner
				}
			}
			pending, err := s.FinalizeOrphans(t.Context(), p8Project)
			marker, auth, namespace := f.cleanupState()
			if err == nil || !marker || !auth || !namespace {
				t.Fatalf("ambiguous Service: pending=%d err=%v marker=%t auth=%t namespace=%t", pending, err, marker, auth, namespace)
			}
		})
	}
}

func TestP8NetworkMariaDBCurrentPendingSemantics(t *testing.T) {
	for _, mode := range []string{"NoDeleteIntent", "PVCReadForbidden", "PVCDeleteForbidden", "PVCDeletionAcceptedButTerminating"} {
		t.Run(mode, func(t *testing.T) {
			f, s := p8Fixture(t, EngineMariaDB, mode != "NoDeleteIntent")
			ns := NamespaceFor(p8Project)
			claim := "storage-" + p8ID + "-0"
			claimKey := key(ns, claim)
			f.pvcs = map[string]map[string]any{claimKey: {"metadata": map[string]any{"name": claim, "uid": "fake-claim"}}}
			switch mode {
			case "PVCReadForbidden":
				f.refuseRead = &kamajik8s.APIError{Status: http.StatusForbidden}
			case "PVCDeleteForbidden":
				f.refuse = &kamajik8s.APIError{Status: http.StatusForbidden}
			case "PVCDeletionAcceptedButTerminating":
				f.holdClaim = true
				// Keep the namespace independently of this database, so the fake
				// does not rely on modeling namespace cascade behavior.
				f.apps[key("argocd", p8Sibling)] = map[string]any{"metadata": map[string]any{
					"name": p8Sibling, "labels": map[string]any{LabelManagedBy: ManagedByValue, LabelProject: p8Project},
				}}
			}
			pending, err := s.FinalizeOrphans(t.Context(), p8Project)
			marker, auth, namespace := f.cleanupState()
			kept := !f.holdClaim
			if pending != 0 || err != nil || marker != kept || auth != kept || !namespace || f.pvcs[claimKey] == nil {
				t.Fatalf("pending=%d err=%v marker=%t auth=%t namespace=%t PVC present=%t", pending, err, marker, auth, namespace, f.pvcs[claimKey] != nil)
			}
			if f.holdClaim && digStr(f.pvcs[claimKey], "metadata", "deletionTimestamp") == "" {
				t.Fatal("expected accepted but still terminating PVC")
			}
			t.Logf("current contract: pending=0, no error, PVC present; marker=%t auth=%t namespace=%t", marker, auth, namespace)
		})
	}
}
