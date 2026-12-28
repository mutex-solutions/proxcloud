//go:build integration

package integration

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

type registryKeyAPI struct {
	kamaji.K8sAPI
	keys  map[string][]byte
	reads int
}

func (a *registryKeyAPI) GetSecretData(_ context.Context, ns, name string) (map[string][]byte, error) {
	a.reads++
	return map[string][]byte{"sa.pub": a.keys[ns+"/"+name]}, nil
}

func TestRegistryClusterIdentity(t *testing.T) {
	f := newClusterFixture(t)
	ctx := t.Context()
	keys := &registryKeyAPI{keys: map[string][]byte{}}
	f.h.SetKamaji(func(es *externalservice.ExternalService) (*kamaji.Service, error) {
		return kamaji.NewWithAPI(keys, es.KamajiConfig(), es.ID), nil
	})
	now := time.Now()
	f.h.SetRegistryClockForTest(func() time.Time { return now })
	newKey := func(path string) *rsa.PrivateKey {
		t.Helper()
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		keys.keys[path] = pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
		return key
	}
	const pathA = "pc-pa/pc-c-a-kamaji-cp-sa-certificate"
	const pathB = "pc-pb/pc-c-b-kamaji-cp-sa-certificate"
	const userA, userB = "cluster.k8s.pc-c-a", "cluster.k8s.pc-c-b"
	const pull, other = "repository:pa/app:pull", "repository:pb/app:pull"
	const id = "reg/k8s/pc-c-a"
	keyA, keyB := newKey(pathA), newKey(pathB)
	binding := func(ns string) pgdoc.M {
		return pgdoc.M{"namespace": ns, "serviceaccount": pgdoc.M{"name": "default", "uid": "sa-uid"}, "pod": pgdoc.M{"name": "shop", "uid": "pod-uid"}}
	}
	sign := func(key *rsa.PrivateKey, alg jose.SignatureAlgorithm, ns string, replace pgdoc.M) string {
		t.Helper()
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: alg, Key: key}, nil)
		if err != nil {
			t.Fatal(err)
		}
		body := pgdoc.M{"iss": "https://kubernetes.default.svc.cluster.local", "aud": []string{"registry.proxcloud.io"},
			"sub": "system:serviceaccount:" + ns + ":default", "kubernetes.io": binding(ns),
			"iat": time.Now().Unix(), "nbf": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()}
		maps.Copy(body, replace)
		token, err := jwt.Signed(signer).Claims(body).Serialize()
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	ask := func(want int, user, token string, scopes ...string) *registry.Claims {
		t.Helper()
		code, pass, msg, claims := f.pass(user, token, regHost, scopes...)
		if code != want || (want != 200 && (pass != "" || claims != nil)) || strings.Contains(msg, token) {
			t.Fatalf("%s %v: got %d, want %d", user, scopes, code, want)
		}
		return claims
	}
	token := sign(keyA, jose.RS256, "shop", nil)
	ask(401, "cluster.k8s.absent", token, pull)
	ask(401, "cluster.unknown.pc-c-a", token, pull)
	ask(401, userA, sign(keyA, jose.RS512, "shop", nil), pull)
	ask(401, userA, token+strings.Repeat("x", 4096), pull)
	if keys.reads != 0 {
		t.Fatal("read a key for a malformed login or unknown cluster")
	}
	ask(403, userA, token, pull)
	attach := func() {
		mustInsert(t, f.db, "registry_attachments", pgdoc.M{"_id": id, "projectId": "pa", "registryId": "reg", "serviceId": "k8s",
			"refId": "pc-c-a", "clusterProjectId": "pa", "scope": "namespaces", "namespaces": []string{"shop"}})
	}
	attach()
	mustInsert(t, f.db, "registry_attachments", pgdoc.M{"_id": "reg/k8s/pc-c-b", "projectId": "pb", "registryId": "reg", "serviceId": "k8s",
		"refId": "pc-c-b", "clusterProjectId": "pb", "scope": "cluster"})
	c := ask(200, userA, token, pull)
	if c.Portal.Kind != registry.KindCluster || c.Portal.Project != "pa" || c.Subject != userA || len(c.Access) != 1 ||
		c.Access[0].Name != "pa/app" || !slices.Equal(c.Access[0].Actions, []string{"pull"}) || c.Expires < time.Now().Add(4*time.Minute).Unix() {
		t.Fatalf("wrong cluster pass: %+v", c)
	}
	rows := f.db.C("registry_attachments")
	waitFor(t, "attachment last use", func() bool {
		var row struct{ LastUsedAt *time.Time }
		ok, err := rows.Get(ctx, id, &row)
		return err == nil && ok && row.LastUsedAt != nil
	})
	end := time.Now().Add(45 * time.Second).Unix()
	// The cluster's clock is a little ahead of the portal's.
	ask(200, userA, sign(keyA, jose.RS256, "shop", pgdoc.M{"iat": time.Now().Unix() + 10, "nbf": time.Now().Unix() + 10}), pull)
	if c = ask(200, userA, sign(keyA, jose.RS256, "shop", pgdoc.M{"exp": end}), pull); c.Expires != end {
		t.Fatal("pass outlives the ServiceAccount token")
	}
	ask(403, userA, token, other)
	ask(403, userA, token, pull, other)
	ask(403, userA, token, other+" "+pull)
	ask(403, userA, token, "repository:pa/app:pull,push")
	ask(403, userA, token, "repository:t/pa/12345678901234567890:pull")
	ask(403, userA, sign(keyA, jose.RS256, "web", nil), pull)
	f.addSecondRegistry(t)
	if code, _, _, _ := f.pass(userA, token, "second.example.org", pull); code != 403 {
		t.Fatalf("another registry: %d", code)
	}
	unbound := binding("shop")
	delete(unbound, "pod")
	noUID := binding("shop")
	delete(noUID["serviceaccount"].(pgdoc.M), "uid")
	for name, bad := range map[string]pgdoc.M{
		"issuer":              {"iss": "https://another.example.org"},
		"audience":            {"aud": "another"},
		"several audiences":   {"aud": []string{"registry.proxcloud.io", "another"}},
		"expired":             {"exp": time.Now().Unix() - 1},
		"no expiry":           {"exp": nil},
		"not yet":             {"nbf": time.Now().Unix() + 60},
		"not issued":          {"iat": time.Now().Unix() + 60},
		"unbound":             {"kubernetes.io": unbound},
		"missing account UID": {"kubernetes.io": noUID},
		"different namespace": {"kubernetes.io": binding("web")},
		"different account":   {"sub": "system:serviceaccount:shop:other"},
	} {
		t.Run(name, func(t *testing.T) {
			if code, _, _, _ := f.pass(userA, sign(keyA, jose.RS256, "shop", bad), regHost, pull); code != 401 {
				t.Errorf("got %d, want 401", code)
			}
		})
	}
	if keys.reads != 1 {
		t.Fatalf("%d public key reads for valid signatures, want 1", keys.reads)
	}
	ask(401, userB, token, other)
	ask(200, userB, sign(keyB, jose.RS256, "later", nil), other)
	set := func(table, row string, fields pgdoc.M) {
		t.Helper()
		if ok, err := f.db.C(table).SetByID(ctx, row, fields, nil); !ok || err != nil {
			t.Fatal(table, row, err)
		}
	}
	set("registry_attachments", id, pgdoc.M{"scope": "cluster"})
	ask(200, userA, sign(keyA, jose.RS256, "later", nil), pull)
	ask(401, userA, sign(keyA, jose.RS256, "bad.name", nil), pull)
	for field, original := range map[string]string{"clusterProjectId": "pa", "projectId": "pa", "registryId": "reg", "serviceId": "k8s", "refId": "pc-c-a", "scope": "cluster"} {
		set("registry_attachments", id, pgdoc.M{field: "wrong"})
		ask(403, userA, token, pull)
		set("registry_attachments", id, pgdoc.M{field: original})
	}
	if ok, err := rows.DeleteByID(ctx, id); err != nil || !ok {
		t.Fatal(err)
	}
	ask(403, userA, token, pull)
	attach()

	// Rotation on the first failed signature. Further failures cannot keep reading the Secret.
	before := keys.reads
	rotated := sign(newKey(pathA), jose.RS256, "shop", nil)
	ask(200, userA, rotated, pull)
	for range 5 {
		ask(401, userA, token, pull)
	}
	if keys.reads != before+1 {
		t.Fatalf("%d key reads during rotation, want 1", keys.reads-before)
	}
	now = now.Add(time.Minute)
	keys.keys[pathA] = []byte("unreadable")
	ask(503, userA, token, pull)
	ask(503, userA, rotated, pull) // even the formerly valid key no longer grants
	now = now.Add(time.Minute)
	fresh := sign(newKey(pathA), jose.RS256, "shop", nil)
	ask(200, userA, fresh, pull)
	now = now.Add(10 * time.Minute)
	delete(keys.keys, pathA)
	ask(503, userA, fresh, pull)
	if _, err := f.db.C("cloudResource").DeleteByID(ctx, "c-a"); err != nil {
		t.Fatal(err)
	}
	ask(401, userA, fresh, pull)
	set("project", "pb", pgdoc.M{"status": project.StatusScheduledForDeletion})
	ask(403, userB, sign(keyB, jose.RS256, "shop", nil), other)
}
