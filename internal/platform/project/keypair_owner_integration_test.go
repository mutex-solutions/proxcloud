//go:build integration

package project

import (
	"crypto/ed25519"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
)

// The key selected by name goes into cloud-init even when its row lives on another provider.
func TestServerPlanUsesTheUsersKeyAcrossProviders(t *testing.T) {
	g := newGPUPortal(t.Context(), t, &gpuFake{cards: []string{"85 1"}})
	u := &user.User{ID: "u1", Sub: "owner"}
	data := map[string]any{"name": "web", "imageId": "debian", "flavorId": "g1", "networkIds": []any{"net"}, "keyName": "laptop"}
	publicKey := func() string {
		t.Helper()
		pub, _, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		key, err := ssh.NewPublicKey(pub)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	}
	put := func(service, uid, project, key string) {
		t.Helper()
		_, err := g.h.cloud.Insert(t.Context(), &cloud.CloudResource{ServiceID: service, ProjectID: project, UserID: uid,
			Type: cloud.TypeKeypair, ExternalID: "laptop_u1", Data: map[string]any{"keypair": map[string]any{"name": "laptop", "public_key": key, "fingerprint": sshFingerprint(key)}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	check := func(want string, status int) {
		t.Helper()
		plan, _, release, err := g.h.pvePlanServer(t.Context(), u, g.proj, g.es, data, nil)
		if err == nil {
			defer release()
			if status != 0 || plan.Req.SSHKeys != want {
				t.Errorf("got key %q, want %q (status %d)", plan.Req.SSHKeys, want, status)
			}
		} else if status == 0 || errStatus(err) != status || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want %d %q", err, status, want)
		}
	}
	put("svc", "u2", "", "another user")
	check("Keypair not found", http.StatusBadRequest)
	put("svc", "u1", "p2", "another project")
	check("Keypair not found", http.StatusBadRequest)
	one, two, three := publicKey(), publicKey(), publicKey()
	put("other", "u1", "", one)
	check(one, 0)
	put("third", "u1", "", one)
	check(one, 0)

	// A duplicate create cannot rotate any of the user's keys, even from a different location.
	w := httptest.NewRecorder()
	g.h.pveCreateKeypair(w, httptest.NewRequest(http.MethodPost, "/", nil), u, g.proj, g.es, map[string]any{"name": "laptop", "publicKey": two})
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "laptop") {
		t.Fatalf("duplicate key: got %d %s, want 409 naming the key", w.Code, w.Body.String())
	}
	check(one, 0)
	for _, service := range []string{"other", "third"} {
		row, err := g.h.cloud.FindByServiceIDAndExternalID(t.Context(), service, "laptop_u1")
		if err != nil || row == nil || row.Data["keypair"].(map[string]any)["public_key"] != one {
			t.Errorf("key changed on %s: %v", service, err)
		}
	}

	// The fingerprint covers the first line, but cloud-init receives both.
	put("other", "u1", "", one+"\n"+two)
	put("third", "u1", "", one+"\n"+three)
	check(sshFingerprint(one), http.StatusConflict)
	put("svc", "u1", "", "local")
	check("local", 0)
}
