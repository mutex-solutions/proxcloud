package vaulteso

import (
	"bytes"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

func fixture() Scope {
	// Static synthetic fixture: no keys, tokens or network addresses in use.
	return Scope{
		OrganizationID: "111111111111111111111111", InstallationID: "pi-12345678", Location: "pve-fixture", Region: "fixture",
		VaultClusterID: "bao-fixture", VaultSealID: "seal-fixture",
		Vault: vault.Binding{Intent: vault.Intent{ProjectID: "222222222222222222222222", ServiceID: "vault-fixture",
			Path: "p-222222222222222222222222-333333333333333333333333"}, ID: "vault-namespace-fixture"},
		Cluster:   Cluster{ResourceID: "row-fixture", ServiceID: "kamaji-fixture", ExternalID: "pc-c-fixture", UID: "00000000-0000-0000-0000-000000000001"},
		Namespace: "checkout", NamespaceUID: "00000000-0000-0000-0000-000000000002",
		ServiceAccount: "checkout-eso", AccountUID: "00000000-0000-0000-0000-000000000003",
		Path: "checkout/demo", ItemID: "444444444444444444444444",
	}
}

func TestReferenceRendersExactSecretStoreAndItem(t *testing.T) {
	s := fixture()
	const role = "555555555555555555555555"
	const audience = "proxcloud-vault-" + role
	fields := []string{"username", "password"}
	doc, err := RenderLogin(s, "vault.example.invalid", role, audience, fields)
	if err != nil {
		t.Fatal(err)
	}
	example, err := os.ReadFile("../../../docs/examples/vault-kubernetes-eso.yaml")
	if err != nil || !bytes.Equal(append([]byte("# Synthetic example only. Use the download from your own login.\n"), doc...), example) {
		t.Fatalf("offline example differs (%v); rendered:\n%s", err, doc)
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
	if !reflect.DeepEqual(store, manifest{"external-secrets.io/v1", "SecretStore", namespaced{audience, s.Namespace}, map[string]any{
		"provider": map[string]any{"vault": map[string]any{
			"server": "https://vault.example.invalid", "namespace": s.Vault.Path, "path": "secret", "version": "v2",
			"auth": map[string]any{"kubernetes": map[string]any{
				"mountPath": "kubernetes", "role": role,
				"serviceAccountRef": map[string]any{"name": "checkout-eso", "audiences": []any{audience}},
			}},
		}},
	}}) {
		t.Fatalf("unexpected SecretStore: %s", doc)
	}
	if !reflect.DeepEqual(sync, manifest{"external-secrets.io/v1", "ExternalSecret", store.Metadata, map[string]any{
		"refreshPolicy": "Periodic", "refreshInterval": "1m", "secretStoreRef": map[string]any{"kind": "SecretStore", "name": audience},
		"target": map[string]any{"name": audience, "creationPolicy": "Owner", "deletionPolicy": "Retain"},
		"data":   []any{map[string]any{"secretKey": "username", "remoteRef": map[string]any{"key": "checkout/demo", "property": "username"}}, map[string]any{"secretKey": "password", "remoteRef": map[string]any{"key": "checkout/demo", "property": "password"}}},
	}}) {
		t.Fatalf("unexpected ExternalSecret: %s", doc)
	}
}

func TestLoginExample(t *testing.T) {
	s := fixture()
	const role = "555555555555555555555555"
	const audience = "proxcloud-vault-" + role
	fields := []string{"username", "password"}
	doc, err := RenderLogin(s, "vault.example.invalid", role, audience, fields)
	if err != nil {
		t.Fatal(err)
	}
	example, err := os.ReadFile("../../../docs/examples/vault-kubernetes-eso.yaml")
	if err != nil || !bytes.Equal(append([]byte("# Synthetic example only. Use the download from your own login.\n"), doc...), example) {
		t.Fatalf("offline example differs (%v); rendered:\n%s", err, doc)
	}
	s.Path = "secret/data/orders"
	doc, err = RenderLogin(s, "vault.example.invalid", role, audience, fields)
	if err != nil || strings.Count(string(doc), "key: secret/data/secret/data/orders") != 2 {
		t.Fatal("a path starting with the mount would be shortened by ESO", err)
	}
	for _, host := range []string{"", "https://vault.example.invalid", "vault.example.invalid/other", "vault.example.invalid:9445"} {
		if doc, err := RenderLogin(s, host, role, audience, fields); doc != nil || err != ErrInvalid {
			t.Fatal("accepted an invalid workload host")
		}
	}
}

func TestLoginRejectsBadInput(t *testing.T) {
	for name, change := range map[string]func(*Scope){
		"wildcard namespace": func(s *Scope) { s.Namespace = "*" },
		"path traversal":     func(s *Scope) { s.Path = "../checkout/demo" },
		"wildcard path":      func(s *Scope) { s.Path = "checkout/*" },
		"escaped path":       func(s *Scope) { s.Path = "checkout%2Fdemo" },
		"wrong vault path":   func(s *Scope) { s.Vault.Path = "root" },
		"implicit account":   func(s *Scope) { s.ServiceAccount = "" },
	} {
		t.Run(name, func(t *testing.T) {
			s := fixture()
			change(&s)
			if doc, err := RenderLogin(s, "vault.example.invalid", "555555555555555555555555", "proxcloud-vault-555555555555555555555555", []string{"password"}); doc != nil || err != ErrInvalid {
				t.Fatalf("want ErrInvalid, got %s / %v", doc, err)
			}
		})
	}
}
