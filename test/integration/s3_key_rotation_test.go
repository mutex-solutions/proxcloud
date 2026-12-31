//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/cephcred"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// keyStore is the user part of the RGW Admin API: the access keys of each user. With hold set, a generate reports on
// generated and waits for hold to close before it answers.
type keyStore struct {
	mu        sync.Mutex
	n         int
	keys      map[string][]string
	generated chan struct{}
	hold      chan struct{}
}

func (s *keyStore) of(uid string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.keys[uid])
}

func (s *keyStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	uid := q.Get("uid")
	if r.URL.Path != "/admin/user" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	type key struct {
		AccessKey string `json:"access_key"`
		SecretKey string `json:"secret_key"`
	}
	answer := func() []key {
		out := []key{}
		for _, k := range s.of(uid) {
			out = append(out, key{k, "secret-" + k})
		}
		return out
	}
	switch {
	case r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{"user_id": uid, "keys": answer()})
	case r.Method == http.MethodPut && q.Has("generate-key"):
		s.mu.Lock()
		s.n++
		s.keys[uid] = append(s.keys[uid], fmt.Sprintf("NEW%d", s.n))
		hold := s.hold
		s.mu.Unlock()
		out := answer()
		if hold != nil {
			s.generated <- struct{}{}
			<-hold
		}
		_ = json.NewEncoder(w).Encode(out)
	case r.Method == http.MethodDelete && q.Has("access-key"):
		s.mu.Lock()
		s.keys[uid] = slices.DeleteFunc(s.keys[uid], func(k string) bool { return k == q.Get("access-key") })
		s.mu.Unlock()
	case r.Method == http.MethodDelete:
		s.mu.Lock()
		delete(s.keys, uid)
		s.mu.Unlock()
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

// One change of an S3 key at a time: a rotation or a delete beside a running rotation is refused, and afterwards the
// store has one key, the one the portal shows.
func TestS3KeyChangesOneAtATime(t *testing.T) {
	ctx := context.Background()
	f := newSbxFixture(t, nil)
	enc := textcrypt.New("test-key")
	creds, extra := cephcred.New(f.db, enc), cephcred.NewKeyRepo(f.db, enc)
	f.h.SetCephCreds(creds, extra)
	store := &keyStore{keys: map[string][]string{"pc-pa": {"X"}, "pc-pa-app": {"Y"}}, generated: make(chan struct{}, 4)}
	srv := httptest.NewServer(store)
	defer srv.Close()
	mustInsert(t, f.db, "externalService", pgdoc.M{"_id": "s3", "name": "S3", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "ceph-s3", "region": "r1", "s3Endpoint": srv.URL, "adminApiUrl": srv.URL + "/admin"},
		"secret": pgdoc.M{"adminAccessKey": enc.Encrypt("admin"), "adminSecretKey": enc.Encrypt("admin-secret")}})
	if _, err := f.db.C("project").SetByID(ctx, "pa", pgdoc.M{"services": []pgdoc.M{{"serviceId": "s3", "provider": "ceph-s3", "region": "r1"}}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := creds.Save(ctx, &cephcred.Credential{ProjectID: "pa", ServiceID: "s3", RGWUID: "pc-pa", AccessKey: "X", SecretKey: "secret-X"}); err != nil {
		t.Fatal(err)
	}
	app := &cephcred.S3Key{ProjectID: "pa", ServiceID: "s3", Name: "app", RGWUID: "pc-pa-app", AccessKey: "Y", SecretKey: "secret-Y"}
	if err := extra.Save(ctx, app); err != nil {
		t.Fatal(err)
	}

	type call struct{ method, path string }
	own, one := call{"POST", "/project/pa/s3-credentials/rotate"}, call{"POST", "/project/pa/s3-keys/" + app.ID + "/rotate"}
	for _, c := range []struct {
		name          string
		first, second call
		uid           string
		stored        func() (access, secret string)
	}{
		{"the project's own key", own, own, "pc-pa", func() (string, string) {
			got, err := creds.Get(ctx, "pa", "s3")
			if err != nil || got == nil {
				t.Fatal(got, err)
			}
			return got.AccessKey, got.SecretKey
		}},
		{"an extra key", one, one, "pc-pa-app", func() (string, string) {
			got, err := extra.Get(ctx, app.ID)
			if err != nil || got == nil {
				t.Fatal(got, err)
			}
			return got.AccessKey, got.SecretKey
		}},
		{"a delete beside a rotation", one, call{"DELETE", "/project/pa/s3-keys/" + app.ID}, "pc-pa-app", func() (string, string) {
			got, err := extra.Get(ctx, app.ID)
			if err != nil || got == nil {
				t.Fatal(got, err)
			}
			return got.AccessKey, got.SecretKey
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			hold := make(chan struct{})
			release := sync.OnceFunc(func() { close(hold) })
			defer release()
			store.mu.Lock()
			store.hold = hold
			store.mu.Unlock()
			first := make(chan string, 1)
			go func() {
				code, body := f.do(sbxA, c.first.method, c.first.path, "")
				first <- fmt.Sprint(code, " ", body)
			}()
			<-store.generated
			second := make(chan string, 1)
			go func() {
				code, body := f.do(sbxA, c.second.method, c.second.path, "")
				second <- fmt.Sprint(code, " ", body)
			}()
			select {
			case got := <-second:
				if !strings.HasPrefix(got, "409 ") {
					t.Errorf("the second change: %s, want 409", got)
				}
			case <-store.generated:
				t.Error("the second rotation made a key too")
			}
			release()
			if got := <-first; !strings.HasPrefix(got, "200 ") {
				t.Fatalf("the first rotation: %s", got)
			}
			access, secret := c.stored()
			if at := store.of(c.uid); !slices.Equal(at, []string{access}) || secret != "secret-"+access {
				t.Fatalf("keys at the store %v, the portal has %s/%s", at, access, secret)
			}
		})
	}
	store.mu.Lock()
	store.hold = nil
	store.mu.Unlock()
	if code, body := f.do(sbxA, "DELETE", "/project/pa/s3-keys/"+app.ID, ""); code != http.StatusAccepted || len(store.of("pc-pa-app")) != 0 {
		t.Fatalf("delete: %d %s, left %v", code, body, store.of("pc-pa-app"))
	}
	if code, body := f.do(sbxA, one.method, one.path, ""); code != http.StatusNotFound {
		t.Fatalf("rotate a deleted key: %d %s", code, body)
	}
}
