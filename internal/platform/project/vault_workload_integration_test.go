//go:build integration

package project

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// workloadKube is the management cluster: it knows the kubeconfig of pc-c-1 in the namespace of one project alone.
type workloadKube struct {
	kamaji.K8sAPI
	project    string
	kubeconfig string
	app        map[string]any
	recorded   string // the Proxmox provider that the cluster was made on
	recordErr  error
}

func (k *workloadKube) GetApplication(context.Context, string, string) (map[string]any, error) {
	return k.app, nil
}

func (k *workloadKube) SecretAnnotations(_ context.Context, ns, name string) (map[string]string, error) {
	if ns != kamaji.NamespaceFor(k.project) || name != kamaji.CloudSecretName("pc-c-1") {
		return nil, k.recordErr
	}
	return map[string]string{"proxcloud.io/compute-service": k.recorded}, k.recordErr
}

func (k *workloadKube) GetTenantControlPlane(_ context.Context, ns, name string) (map[string]any, error) {
	if ns != kamaji.NamespaceFor(k.project) || name != kamaji.ControlPlaneName("pc-c-1") {
		return nil, errors.New("another control plane")
	}
	return map[string]any{"metadata": map[string]any{"name": name}}, nil
}

func (k *workloadKube) GetSecretData(context.Context, string, string) (map[string][]byte, error) {
	return map[string][]byte{"admin.conf": []byte(k.kubeconfig)}, nil
}

func TestVaultWorkloadIsReviewedByItsOwnCluster(t *testing.T) {
	const (
		system, ns, account = "/api/v1/namespaces/kube-system", "/api/v1/namespaces/shop", "/api/v1/namespaces/shop/serviceaccounts/eso"
		review              = "/apis/authentication.k8s.io/v1/tokenreviews"
		jwt, audience       = "the-jwt", "vault-login-1"
	)
	e := newFnEnv(t)
	var objects map[string]map[string]any // by path
	var status map[string]any             // of a TokenReview
	var down string                       // the path that does not answer
	reviews, requests := 0, 0
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		obj := objects[r.URL.Path]
		if r.URL.Path == review {
			reviews++
			obj = map[string]any{"status": status}
		}
		switch {
		case r.URL.Path == down:
			w.WriteHeader(http.StatusServiceUnavailable)
		case obj == nil:
			w.WriteHeader(http.StatusNotFound)
		}
		_ = json.NewEncoder(w).Encode(obj)
	})
	srv, plain := httptest.NewTLSServer(api), httptest.NewServer(api)
	t.Cleanup(srv.Close)
	t.Cleanup(plain.Close)
	kc, err := kamajik8s.BuildKubeconfig("tenant", srv.URL, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), "admin")
	if err != nil {
		t.Fatal(err)
	}
	kube := &workloadKube{project: "p"}
	e.h.kamajiFor = func(es *externalservice.ExternalService) (*kamaji.Service, error) {
		kube.kubeconfig = kc
		return kamaji.NewWithAPI(kube, es.KamajiConfig(), es.ID), nil
	}
	service := func(id string, config pgdoc.M) {
		t.Helper()
		if err := e.db.C("externalService").Upsert(e.ctx, id, &externalservice.ExternalService{ID: id, Type: externalservice.TypeCloud,
			Status: externalservice.StatusPublic, Config: config}); err != nil {
			t.Fatal(err)
		}
	}
	provider := func(at, address string) { // "" for at: it serves every location
		service("k8s", pgdoc.M{"provider": "kamaji", "cluster": pgdoc.M{externalservice.ProxmoxServiceIDKey: at, "pveApiUrl": address}})
	}
	for _, id := range []string{"pve", "pve-2"} {
		service(id, pgdoc.M{"provider": "proxmox", "apiUrl": "https://" + id + ".example:8006"})
	}
	p := &Project{ID: "p"}
	attach := func(ids ...string) {
		p.Services = nil
		for _, id := range ids {
			p.Services = append(p.Services, map[string]any{"serviceId": id})
		}
	}
	row := func(project, service string) {
		t.Helper()
		if err := e.db.C("cloudResource").Upsert(e.ctx, "row-1", &cloud.CloudResource{ID: "row-1", ProjectID: project, ServiceID: service, ExternalID: "pc-c-1",
			Type: cloud.TypeKubernetesCluster}); err != nil {
			t.Fatal(err)
		}
	}
	object := func(uid string) map[string]any { return map[string]any{"metadata": map[string]any{"uid": uid}} }
	reset := func() {
		objects = map[string]map[string]any{system: object("uid-cluster"), ns: object("uid-ns"), account: object("uid-eso")}
		status = map[string]any{"authenticated": true, "audiences": []any{audience},
			"user": map[string]any{"username": "system:serviceaccount:shop:eso", "uid": "uid-eso"}}
		down, reviews, requests = "", 0, 0
		kube.app = map[string]any{"metadata": map[string]any{"labels": map[string]any{
			kamaji.LabelManagedBy: kamaji.ManagedByValue, kamaji.LabelService: "k8s", kamaji.LabelProject: "p"}}}
		kube.recorded, kube.recordErr = "pve", nil
		provider("", "")
		attach("k8s", "pve", "pve-2")
		row("p", "k8s")
	}
	user := func() map[string]any { return status["user"].(map[string]any) }

	reset()
	rec, err := e.h.readVaultWorkload(e.ctx, p, "pve", "row-1", "shop", "eso")
	want := vaultWorkload{ClusterID: "row-1", ServiceID: "k8s", ExternalID: "pc-c-1", ClusterUID: "uid-cluster", Namespace: "shop", NamespaceUID: "uid-ns", ServiceAccount: "eso", AccountUID: "uid-eso"}
	if err != nil || rec != want || reviews != 0 {
		t.Fatalf("enrolment read %+v, %v, %d reviews", rec, err, reviews)
	}
	if err := e.h.reviewVaultWorkload(e.ctx, p, "pve", rec, audience, jwt); err != nil || reviews != 1 {
		t.Fatalf("the recorded account: %v, %d reviews", err, reviews)
	}

	// The location is that of the cluster, not that of its Kubernetes provider, which here serves both unless it says so.
	// A cluster without a record is on the only Proxmox provider that it can be on.
	for name, tc := range map[string]struct {
		change func()
		found  bool
	}{
		"recorded here":                        {func() {}, true},
		"recorded elsewhere":                   {func() { kube.recorded = "pve-2" }, false},
		"recorded here, provider moved away":   {func() { provider("pve-2", "") }, true},
		"recorded elsewhere, provider is here": {func() { kube.recorded = "pve-2"; provider("pve", "") }, false},
		"no record, one it can be on":          {func() { kube.recorded = ""; attach("k8s", "pve") }, true},
		"no record, the provider names it":     {func() { kube.recorded = ""; provider("pve", "") }, true},
		"no record, the address tells":         {func() { kube.recorded = ""; provider("", "https://pve.example:8006") }, true},
		"no record, two it can be on":          {func() { kube.recorded = "" }, false},
		"no record, only another":              {func() { kube.recorded = ""; attach("k8s", "pve-2") }, false},
		"no record, none":                      {func() { kube.recorded = ""; attach("k8s") }, false},
		"no record, the address of another": {func() {
			kube.recorded = ""
			attach("k8s", "pve")
			provider("", "https://pve-2.example:8006")
		}, false},
	} {
		reset()
		tc.change()
		_, enrol := e.h.readVaultWorkload(e.ctx, p, "pve", "row-1", "shop", "eso")
		login := e.h.reviewVaultWorkload(e.ctx, p, "pve", rec, audience, jwt)
		if tc.found && (enrol != nil || login != nil) || !tc.found && (enrol != vault.ErrNotFound || login != vault.ErrDenied || requests != 0) {
			t.Errorf("%s: enrolment says %v, login %v, %d requests to the cluster", name, enrol, login, requests)
		}
	}

	// enrol is what the read at enrolment says, nil when it does not see the change; the login never passes.
	for name, tc := range map[string]struct {
		change  func()
		enrol   error
		login   error
		reviews int
	}{
		"cluster of another project":    {func() { row("other", "k8s") }, vault.ErrNotFound, vault.ErrDenied, 0},
		"cluster without application":   {func() { kube.app = nil }, vault.ErrNotFound, vault.ErrDenied, 0},
		"record that cannot be read":    {func() { kube.recordErr = errors.New("no answer") }, vault.ErrUnavailable, vault.ErrUnavailable, 0},
		"provider that is gone":         {func() { row("p", "gone") }, vault.ErrNotFound, vault.ErrDenied, 0},
		"namespace that is gone":        {func() { delete(objects, ns) }, vault.ErrNotFound, vault.ErrDenied, 0},
		"namespace that is terminating": {func() { objects[ns]["metadata"].(map[string]any)["deletionTimestamp"] = "2026-12-31T00:00:00Z" }, vault.ErrNotFound, vault.ErrDenied, 0},
		"account that is gone":          {func() { delete(objects, account) }, vault.ErrNotFound, vault.ErrDenied, 0},
		"cluster that was replaced":     {func() { objects[system] = object("uid-new") }, nil, vault.ErrDenied, 0},
		"namespace that was replaced":   {func() { objects[ns] = object("uid-new") }, nil, vault.ErrDenied, 0},
		"account that was replaced":     {func() { objects[account] = object("uid-new") }, nil, vault.ErrDenied, 0},
		"object without a UID":          {func() { objects[system] = object("") }, vault.ErrUnavailable, vault.ErrUnavailable, 0},
		"cluster that does not answer":  {func() { down = system }, vault.ErrUnavailable, vault.ErrUnavailable, 0},
		"review that does not answer":   {func() { down = review }, nil, vault.ErrUnavailable, 1},
		"token that is refused":         {func() { status["authenticated"] = false }, nil, vault.ErrDenied, 1},
		"review that reports an error":  {func() { status["error"] = "the-jwt" }, nil, vault.ErrDenied, 1},
		"review without a status":       {func() { status = nil }, nil, vault.ErrDenied, 1},
		"token of another account":      {func() { user()["username"] = "system:serviceaccount:shop:web" }, nil, vault.ErrDenied, 1},
		"token of another namespace":    {func() { user()["username"] = "system:serviceaccount:web:eso" }, nil, vault.ErrDenied, 1},
		"token of an earlier account":   {func() { user()["uid"] = "uid-old" }, nil, vault.ErrDenied, 1},
		"token without a UID":           {func() { delete(user(), "uid") }, nil, vault.ErrDenied, 1},
		"audience that was not checked": {func() { delete(status, "audiences") }, nil, vault.ErrDenied, 1},
		"another audience":              {func() { status["audiences"] = []any{"vault-login-2"} }, nil, vault.ErrDenied, 1},
		"one audience too many":         {func() { status["audiences"] = []any{audience, "vault-login-2"} }, nil, vault.ErrDenied, 1},
	} {
		reset()
		tc.change()
		if _, err := e.h.readVaultWorkload(e.ctx, p, "pve", "row-1", "shop", "eso"); err != tc.enrol {
			t.Errorf("%s: enrolment says %v, want %v", name, err, tc.enrol)
		}
		if err := e.h.reviewVaultWorkload(e.ctx, p, "pve", rec, audience, jwt); err != tc.login || reviews != tc.reviews {
			t.Errorf("%s: login says %v after %d reviews, want %v after %d", name, err, reviews, tc.login, tc.reviews)
		}
	}

	reset()
	for _, in := range [][2]string{{"", jwt}, {audience, ""}} {
		if err := e.h.reviewVaultWorkload(e.ctx, p, "pve", rec, in[0], in[1]); err != vault.ErrDenied {
			t.Errorf("audience %q, token %q: %v", in[0], in[1], err)
		}
	}
	for _, in := range [][2]string{{"../shop", "eso"}, {"shop", "eso/token"}, {"shop", ""}, {"*", "eso"}} {
		if _, err := e.h.readVaultWorkload(e.ctx, p, "pve", "row-1", in[0], in[1]); err != vault.ErrInvalid {
			t.Errorf("%q: %v", in, err)
		}
	}
	if reviews != 0 {
		t.Errorf("%d reviews of incomplete requests", reviews)
	}

	// A kubeconfig that does not pin the cluster's CA: nothing is sent, the admin credential and the token least of all.
	pinned, caLine := kc, regexp.MustCompile(`certificate-authority-data: \S+`)
	for name, unpinned := range map[string]string{
		"plain http":           strings.Replace(pinned, srv.URL, plain.URL, 1),
		"skipped verification": caLine.ReplaceAllString(pinned, "insecure-skip-tls-verify: true"),
	} {
		reset()
		kc, requests = unpinned, 0
		if _, err := kamajik8s.New(kc); err != nil || kc == pinned {
			t.Fatalf("%s: the client itself takes it: %v", name, err)
		}
		if _, err := e.h.readVaultWorkload(e.ctx, p, "pve", "row-1", "shop", "eso"); err != vault.ErrUnavailable {
			t.Errorf("%s: enrolment says %v", name, err)
		}
		if err := e.h.reviewVaultWorkload(e.ctx, p, "pve", rec, audience, jwt); err != vault.ErrUnavailable || requests != 0 {
			t.Errorf("%s: login says %v after %d requests", name, err, requests)
		}
	}
}

// vaultProject seeds one project with a Vault at one location and returns the helper that wrote it.
func vaultProject(e *fnEnv) func(table, id string, doc any) {
	t := e.t
	t.Helper()
	upsert := func(table, id string, doc any) {
		t.Helper()
		if err := e.db.C(table).Ensure(e.ctx); err != nil {
			t.Fatal(err)
		}
		if err := e.db.C(table).Upsert(e.ctx, id, doc); err != nil {
			t.Fatal(err)
		}
	}
	upsert("platformInstallation", "pi-1234abcd", pgdoc.M{"serviceId": "pve"})
	upsert("externalService", "pve", &externalservice.ExternalService{ID: "pve", Type: externalservice.TypeCloud, Status: externalservice.StatusPublic, Config: pgdoc.M{"provider": "proxmox"}})
	upsert("externalService", "store", &externalservice.ExternalService{ID: "store", Type: externalservice.TypeCloud, Status: externalservice.StatusPrivate, Config: pgdoc.M{
		"provider": "vault", "platformInstallationId": "pi-1234abcd", "region": "az1", "regions": pgdoc.M{"az1": pgdoc.M{}}, "services": pgdoc.M{"vault": pgdoc.M{"az1": true}}, externalservice.AttachPolicyKey: false}})
	upsert("project", vaultProjectID, &Project{ID: vaultProjectID, Status: StatusEnabled, OrganizationID: "org",
		Memberships: []Membership{{Sub: "vault-admin", Role: RoleOwner}}, Services: []any{
			map[string]any{"serviceId": "pve", "provider": "proxmox", "region": "az1"},
			map[string]any{"serviceId": "store", "provider": "vault", "region": "az1"}}})
	if _, err := e.db.C("organization_members").InsertOne(e.ctx, pgdoc.M{"organizationId": "org", "sub": "vault-admin", "roles": []string{"ADMIN"}}); err != nil {
		t.Fatal(err)
	}
	return upsert
}

// The route reads the account in a cluster of this project, with the rights of the caller, before it asks for a grant.
func TestVaultKubernetesEnrolmentReadsTheOwnCluster(t *testing.T) {
	e := newFnEnv(t)
	v, g, _, _ := runtimeFixture()
	journal := &fakeGrantGate{runtimeGateFixture: g}
	v.db, v.access = e.db, journal
	e.h.vaultProvider = &v
	e.h.vaultGuard = func(context.Context, *httpx.RequestContext) error { return nil }
	upsert := vaultProject(e)
	upsert("externalService", "k8s", &externalservice.ExternalService{ID: "k8s", Type: externalservice.TypeCloud, Status: externalservice.StatusPublic, Config: pgdoc.M{"provider": "kamaji"}})
	for id, project := range map[string]string{"row-own": vaultProjectID, "row-other": "p"} {
		upsert("cloudResource", id, &cloud.CloudResource{ID: id, ProjectID: project, ServiceID: "k8s", ExternalID: "pc-" + id, Type: cloud.TypeKubernetesCluster})
	}
	opened := 0
	e.h.kamajiFor = func(*externalservice.ExternalService) (*kamaji.Service, error) {
		opened++
		return nil, errors.New("this cluster does not answer")
	}
	for _, tc := range []struct {
		cluster      string
		code, opened int
	}{
		{"row-own", 503, 1},
		{"row-other", 404, 0},
		{"row-none", 404, 0},
	} {
		opened = 0
		r := httptest.NewRequest("POST", "/project/"+vaultProjectID+"/vault/approles?serviceId=store&location=pve",
			strings.NewReader(`{"name":"eso","path":"orders/db","kubernetes":{"clusterId":"`+tc.cluster+`","namespace":"shop","serviceAccount":"eso"}}`))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		e.router.ServeHTTP(w, r.WithContext(httpx.WithRC(e.ctx, &httpx.RequestContext{Sub: "vault-admin"})))
		if w.Code != tc.code || journal.entry.Action != "" || opened != tc.opened || strings.Contains(w.Body.String(), "does not answer") {
			t.Errorf("%s: %d %s, cluster opened %d times", tc.cluster, w.Code, w.Body, opened)
		}
	}
}
