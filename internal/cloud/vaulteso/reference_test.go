package vaulteso

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

func fixture() (Reference, Observation) {
	// Static synthetic fixture: no keys, tokens or network addresses in use.
	r := Reference{
		Scope: Scope{
			OrganizationID: "111111111111111111111111", InstallationID: "pi-12345678", Location: "pve-fixture", Region: "fixture",
			VaultClusterID: "bao-fixture", VaultSealID: "seal-fixture",
			Vault: vault.Binding{Intent: vault.Intent{ProjectID: "222222222222222222222222", ServiceID: "vault-fixture",
				Path: "p-222222222222222222222222-333333333333333333333333"}, ID: "vault-namespace-fixture"},
			Cluster:   Cluster{ResourceID: "row-fixture", ServiceID: "kamaji-fixture", ExternalID: "pc-c-fixture", UID: "00000000-0000-0000-0000-000000000001"},
			Namespace: "checkout", NamespaceUID: "00000000-0000-0000-0000-000000000002",
			ServiceAccount: "checkout-eso", AccountUID: "00000000-0000-0000-0000-000000000003",
			Path: "checkout/demo", ItemID: "444444444444444444444444",
		},
		Operator: Operator{Endpoint: "https://vault.example.invalid", Controller: "fixture-controller", Mount: "kubernetes",
			Role: "checkout-demo", Audience: "vault-checkout-fixture", Policy: "checkout-demo-read"},
		Name: "checkout-demo", Property: "password",
	}
	o := Observation{
		Scope: r.Scope, ProjectActive: true, VaultAttached: true, ClusterLinked: true, NamespaceReady: true, AccountPresent: true, ItemActive: true,
		ESO: ESOObservation{"external-secrets.io/v1", "external-secrets.io/v1", "fixture-controller", "https://vault.example.invalid", true},
		Auth: AuthObservation{
			Type: "kubernetes", Mount: "kubernetes", Role: "checkout-demo", Audience: "vault-checkout-fixture", AliasSource: "serviceaccount_uid",
			Cluster: r.Scope.Cluster, BoundNamespaces: []string{"checkout"}, BoundAccounts: []string{"checkout-eso"}, ReviewerTokenReviewAllowed: true,
			Policies: []string{"checkout-demo-read"}, Rules: []Rule{{"secret/data/checkout/demo", []string{"read"}}}, TokenMaxTTL: 5 * time.Minute,
		},
	}
	return r, o
}

type fakeObserver struct {
	got   Lookup
	state Observation
	err   error
	calls int
}

func (f *fakeObserver) Observe(_ context.Context, lookup Lookup) (Observation, error) {
	f.calls++
	f.got = lookup
	return f.state, f.err
}

func TestReferenceRendersExactSecretStoreAndItem(t *testing.T) {
	r, live := fixture()
	f := &fakeObserver{state: live}
	doc, err := CheckAndRender(t.Context(), f, r)
	if err != nil {
		t.Fatal(err)
	}
	want := Lookup{ProjectID: "222222222222222222222222", VaultServiceID: "vault-fixture", Location: "pve-fixture", KubeServiceID: "kamaji-fixture",
		ClusterResourceID: "row-fixture", Namespace: "checkout", ServiceAccount: "checkout-eso", Path: "checkout/demo", Mount: "kubernetes", Role: "checkout-demo"}
	if f.calls != 1 || f.got != want {
		t.Fatalf("wrong exact read selectors: %+v, calls %d", f.got, f.calls)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(doc))
	var store, sync manifest
	if err := decoder.Decode(&store); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(&sync); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		t.Fatalf("more than two objects: %v", err)
	}
	if !reflect.DeepEqual(store, manifest{"external-secrets.io/v1", "SecretStore", namespaced{"checkout-demo", "checkout"}, map[string]any{
		"controller": "fixture-controller",
		"provider": map[string]any{"vault": map[string]any{
			"server": "https://vault.example.invalid", "namespace": r.Scope.Vault.Path, "path": "secret", "version": "v2",
			"auth": map[string]any{"kubernetes": map[string]any{
				"mountPath": "kubernetes", "role": "checkout-demo",
				"serviceAccountRef": map[string]any{"name": "checkout-eso", "audiences": []any{"vault-checkout-fixture"}},
			}},
		}},
	}}) {
		t.Fatalf("unexpected SecretStore: %s", doc)
	}
	if !reflect.DeepEqual(sync, manifest{"external-secrets.io/v1", "ExternalSecret", store.Metadata, map[string]any{
		"refreshPolicy": "Periodic", "refreshInterval": "1m", "secretStoreRef": map[string]any{"kind": "SecretStore", "name": "checkout-demo"},
		"target": map[string]any{"name": "checkout-demo", "creationPolicy": "Owner", "deletionPolicy": "Retain"},
		"data":   []any{map[string]any{"secretKey": "password", "remoteRef": map[string]any{"key": "checkout/demo", "property": "password"}}},
	}}) {
		t.Fatalf("unexpected ExternalSecret: %s", doc)
	}
}

func TestLoginExample(t *testing.T) {
	r, _ := fixture()
	const role = "555555555555555555555555"
	const audience = "proxcloud-vault-" + role
	fields := []string{"username", "password"}
	doc, err := RenderLogin(r.Scope, "vault.example.invalid", role, audience, fields)
	if err != nil {
		t.Fatal(err)
	}
	example, err := os.ReadFile("../../../docs/examples/vault-kubernetes-eso.yaml")
	if err != nil || !bytes.Equal(append([]byte("# Synthetic example only. Use the download from your own login.\n"), doc...), example) {
		t.Fatalf("offline example differs (%v); rendered:\n%s", err, doc)
	}
	r.Scope.Path = "secret/data/orders"
	doc, err = RenderLogin(r.Scope, "vault.example.invalid", role, audience, fields)
	if err != nil || strings.Count(string(doc), "key: secret/data/secret/data/orders") != 2 {
		t.Fatal("a path starting with the mount would be shortened by ESO", err)
	}
	for _, host := range []string{"", "https://vault.example.invalid", "vault.example.invalid/other", "vault.example.invalid:9445"} {
		if doc, err := RenderLogin(r.Scope, host, role, audience, fields); doc != nil || err != ErrInvalid {
			t.Fatal("accepted an invalid workload host")
		}
	}
}

func TestReferenceRefusesStaleAndForeignScope(t *testing.T) {
	for name, change := range map[string]func(*Observation){
		"foreign project":       func(o *Observation) { o.Scope.Vault.ProjectID = "000000000000000000000000" },
		"transferred project":   func(o *Observation) { o.Scope.OrganizationID = "000000000000000000000000" },
		"inactive project":      func(o *Observation) { o.ProjectActive = false },
		"detached Vault":        func(o *Observation) { o.VaultAttached = false },
		"detached Kubernetes":   func(o *Observation) { o.ClusterLinked = false },
		"foreign location":      func(o *Observation) { o.Scope.Location = "another-place" },
		"foreign region":        func(o *Observation) { o.Scope.Region = "another-region" },
		"foreign installation":  func(o *Observation) { o.Scope.InstallationID = "pi-deadbeef" },
		"foreign provider":      func(o *Observation) { o.Scope.Cluster.ServiceID = "other-kamaji" },
		"new cluster row":       func(o *Observation) { o.Scope.Cluster.ResourceID = "other-row" },
		"new cluster UID":       func(o *Observation) { o.Scope.Cluster.UID = "00000000-0000-0000-0000-000000000009" },
		"foreign Vault":         func(o *Observation) { o.Scope.Vault.ServiceID = "other-vault" },
		"replaced Bao":          func(o *Observation) { o.Scope.VaultClusterID = "other-bao" },
		"changed seal":          func(o *Observation) { o.Scope.VaultSealID = "other-seal" },
		"replacement binding":   func(o *Observation) { o.Scope.Vault.ID = "other-vault-namespace" },
		"new vault generation":  func(o *Observation) { o.Scope.Vault.Path = "p-222222222222222222222222-000000000000000000000000" },
		"wrong namespace":       func(o *Observation) { o.Scope.Namespace = "default" },
		"terminating namespace": func(o *Observation) { o.NamespaceReady = false },
		"recreated namespace":   func(o *Observation) { o.Scope.NamespaceUID = "00000000-0000-0000-0000-000000000009" },
		"wrong account":         func(o *Observation) { o.Scope.ServiceAccount = "default" },
		"missing account":       func(o *Observation) { o.AccountPresent = false },
		"recreated account":     func(o *Observation) { o.Scope.AccountUID = "00000000-0000-0000-0000-000000000009" },
		"pending path":          func(o *Observation) { o.ItemActive = false },
		"sibling path":          func(o *Observation) { o.Scope.Path = "checkout/other" },
		"recreated path":        func(o *Observation) { o.Scope.ItemID = "000000000000000000000000" },
	} {
		t.Run(name, func(t *testing.T) {
			r, live := fixture()
			change(&live)
			if got, err := CheckAndRender(t.Context(), &fakeObserver{state: live}, r); got != nil || err != ErrMismatch {
				t.Fatalf("want no reference (%v), got %s / %v", ErrMismatch, got, err)
			}
		})
	}
}

func TestReferenceRefusesIncompleteOrBroadOperatorAuthority(t *testing.T) {
	for name, change := range map[string]func(*Observation){
		"missing CRD":            func(o *Observation) { o.ESO.StoreAPI = "" },
		"old CRD":                func(o *Observation) { o.ESO.ExternalSecretAPI = "external-secrets.io/v1beta1" },
		"wrong controller":       func(o *Observation) { o.ESO.Controller = "default" },
		"unapproved host":        func(o *Observation) { o.ESO.Endpoint = "https://other.example.invalid" },
		"TokenRequest denied":    func(o *Observation) { o.ESO.TokenRequestAllowed = false },
		"AppRole mode":           func(o *Observation) { o.Auth.Type = "approle" },
		"wrong cluster reviewer": func(o *Observation) { o.Auth.Cluster.ServiceID = "another-service" },
		"TokenReview denied":     func(o *Observation) { o.Auth.ReviewerTokenReviewAllowed = false },
		"wrong role":             func(o *Observation) { o.Auth.Role = "another-role" },
		"wrong mount":            func(o *Observation) { o.Auth.Mount = "another-mount" },
		"empty audience":         func(o *Observation) { o.Auth.Audience = "" },
		"wrong audience":         func(o *Observation) { o.Auth.Audience = "other" },
		"name alias":             func(o *Observation) { o.Auth.AliasSource = "serviceaccount_name" },
		"all namespaces":         func(o *Observation) { o.Auth.BoundNamespaces = []string{"*"} },
		"namespace selector":     func(o *Observation) { o.Auth.UsesNamespaceSelector = true },
		"all accounts":           func(o *Observation) { o.Auth.BoundAccounts = []string{"*"} },
		"extra account":          func(o *Observation) { o.Auth.BoundAccounts = append(o.Auth.BoundAccounts, "default") },
		"default policy":         func(o *Observation) { o.Auth.IncludesDefaultPolicy = true },
		"extra policy":           func(o *Observation) { o.Auth.Policies = append(o.Auth.Policies, "extra") },
		"prefix read":            func(o *Observation) { o.Auth.Rules[0].Path = "secret/data/checkout/*" },
		"metadata read":          func(o *Observation) { o.Auth.Rules[0].Path = "secret/metadata/checkout/demo" },
		"sibling read":           func(o *Observation) { o.Auth.Rules[0].Path = "secret/data/checkout/sibling" },
		"write permission":       func(o *Observation) { o.Auth.Rules[0].Capabilities = []string{"read", "write"} },
		"directory listing": func(o *Observation) {
			o.Auth.Rules = append(o.Auth.Rules, Rule{"secret/metadata/checkout", []string{"list"}})
		},
		"unknown lifetime": func(o *Observation) { o.Auth.TokenMaxTTL = 0 },
		"long lifetime":    func(o *Observation) { o.Auth.TokenMaxTTL = 6 * time.Minute },
	} {
		t.Run(name, func(t *testing.T) {
			r, live := fixture()
			change(&live)
			if got, err := CheckAndRender(t.Context(), &fakeObserver{state: live}, r); got != nil || err != ErrPrerequisite {
				t.Fatalf("want no reference (%v), got %s / %v", ErrPrerequisite, got, err)
			}
		})
	}
}

func TestReferenceRejectsBadInputBeforeReadingAndRedactsObserverErrors(t *testing.T) {
	for name, change := range map[string]func(*Reference){
		"no location":         func(r *Reference) { r.Scope.Location = "" },
		"no cluster provider": func(r *Reference) { r.Scope.Cluster.ServiceID = "" },
		"implicit account":    func(r *Reference) { r.Scope.ServiceAccount = "" },
		"wildcard namespace":  func(r *Reference) { r.Scope.Namespace = "*" },
		"path traversal":      func(r *Reference) { r.Scope.Path = "../checkout/demo" },
		"wildcard path":       func(r *Reference) { r.Scope.Path = "checkout/*" },
		"escaped path":        func(r *Reference) { r.Scope.Path = "checkout%2Fdemo" },
		"write in field name": func(r *Reference) { r.Property = "value\n---\nkind: Secret" },
		"plaintext endpoint":  func(r *Reference) { r.Operator.Endpoint = "http://vault.example.invalid" },
		"arbitrary path":      func(r *Reference) { r.Operator.Endpoint += "/v1" },
		"alternate port":      func(r *Reference) { r.Operator.Endpoint += ":9445" },
		"username and secret": func(r *Reference) { r.Operator.Endpoint = "https://test:test@vault.example.invalid" },
		"implicit audience":   func(r *Reference) { r.Operator.Audience = "" },
		"wrong vault path":    func(r *Reference) { r.Scope.Vault.Path = "root" },
	} {
		t.Run(name, func(t *testing.T) {
			r, live := fixture()
			change(&r)
			f := &fakeObserver{state: live}
			if got, err := CheckAndRender(t.Context(), f, r); got != nil || err != ErrInvalid || f.calls != 0 {
				t.Fatalf("want invalid input before reads; got %s / %v, calls %d", got, err, f.calls)
			}
		})
	}
	r, live := fixture()
	f := &fakeObserver{state: live, err: errors.New("private details from a fixture")}
	if got, err := CheckAndRender(t.Context(), f, r); got != nil || err != ErrUnavailable {
		t.Fatalf("want no manifest or raw observer error, got %s / %v", got, err)
	}
	ctx, done := context.WithCancel(t.Context())
	done()
	if got, err := CheckAndRender(ctx, f, r); got != nil || err != ErrUnavailable || f.calls != 1 {
		t.Fatalf("want cancellation without reading; got %s / %v, calls %d", got, err, f.calls)
	}
}
