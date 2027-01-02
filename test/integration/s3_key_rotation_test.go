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
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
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
	stuck     bool // the store does not delete the project's own user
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
	case r.Method == http.MethodDelete && s.stuck && uid == "pc-pa":
		w.WriteHeader(http.StatusConflict)
	case r.Method == http.MethodDelete:
		s.mu.Lock()
		_, known := s.keys[uid]
		delete(s.keys, uid)
		s.mu.Unlock()
		if !known {
			http.Error(w, `{"Code":"NoSuchUser"}`, http.StatusNotFound)
		}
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

	// Disabling the provider stops new users, not replacement or removal of an existing key.
	if _, err := f.db.C("externalService").SetByID(ctx, "s3", pgdoc.M{"status": externalservice.StatusDisabled}, nil); err != nil {
		t.Fatal(err)
	}
	if code, body := f.do(sbxA, "POST", "/project/pa/s3-keys", `{"name":"backup"}`); code != http.StatusServiceUnavailable || !strings.Contains(body, locationOff) {
		t.Fatalf("new key on disabled store: %d", code)
	}
	if code, body := f.do(sbxA, "GET", "/project/pa/s3-keys?serviceId=&secrets=false", ""); code != http.StatusOK || !strings.Contains(body, app.ID) {
		t.Fatalf("list keys on disabled store: %d", code)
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

// A deletion that cannot end yet takes the S3 keys from the customer at its start: the extra one is deleted, the
// project's own is replaced by one that only the platform has, since Ceph purges with it. In the grace time before, the
// customer still reads the key.
func TestTeardownClosesTheS3Keys(t *testing.T) {
	ctx := context.Background()
	f := newSbxFixture(t, nil)
	enc := textcrypt.New("test-key")
	creds, extra := cephcred.New(f.db, enc), cephcred.NewKeyRepo(f.db, enc)
	f.h.SetCephCreds(creds, extra)
	store := &keyStore{keys: map[string][]string{"pc-pa": {"X"}, "pc-pa-app": {"Y"}}, stuck: true}
	srv := httptest.NewServer(store)
	defer srv.Close()
	mustInsert(t, f.db, "externalService", pgdoc.M{"_id": "s3", "name": "S3", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "ceph-s3", "region": "r1", "s3Endpoint": srv.URL, "adminApiUrl": srv.URL + "/admin"},
		"secret": pgdoc.M{"adminAccessKey": enc.Encrypt("admin"), "adminSecretKey": enc.Encrypt("admin-secret")}})
	set := func(doc pgdoc.M) {
		t.Helper()
		if _, err := f.db.C("project").SetByID(ctx, "pa", doc, nil); err != nil {
			t.Fatal(err)
		}
	}
	set(pgdoc.M{"status": project.StatusScheduledForDeletion, "services": []pgdoc.M{{"serviceId": "s3", "provider": "ceph-s3", "region": "r1"}}})
	if err := creds.Save(ctx, &cephcred.Credential{ProjectID: "pa", ServiceID: "s3", RGWUID: "pc-pa", AccessKey: "X", SecretKey: "secret-X"}); err != nil {
		t.Fatal(err)
	}
	if err := extra.Save(ctx, &cephcred.S3Key{ProjectID: "pa", ServiceID: "s3", Name: "app", RGWUID: "pc-pa-app", AccessKey: "Y", SecretKey: "secret-Y"}); err != nil {
		t.Fatal(err)
	}
	if code, body := f.do(sbxA, "GET", "/project/pa/s3-credentials", ""); code != http.StatusOK || !strings.Contains(body, "secret-X") {
		t.Fatalf("in the grace time: %d %s", code, body)
	}

	set(pgdoc.M{"status": project.StatusDeleteInProgress})
	for pass := range 2 { // the second one repairs what a cut after the store's answer would leave
		if err := f.h.TeardownProject(ctx, "pa"); err == nil {
			t.Fatal("the project ended while its store user is still there")
		}
		own, err := creds.Get(ctx, "pa", "s3")
		if err != nil || own == nil {
			t.Fatal(own, err)
		}
		if at := store.of("pc-pa"); own.AccessKey == "X" || !slices.Equal(at, []string{own.AccessKey}) || own.SecretKey != "secret-"+own.AccessKey {
			t.Fatalf("pass %d: keys at the store %v, the platform has %s", pass, at, own.AccessKey)
		}
		if left, err := extra.List(ctx, "pa", "s3"); err != nil || len(left) != 0 || len(store.of("pc-pa-app")) != 0 {
			t.Fatalf("pass %d: the extra key is left: %v %v %v", pass, left, store.of("pc-pa-app"), err)
		}
	}
	if code, body := f.do(sbxA, "GET", "/project/pa/s3-credentials", ""); code != http.StatusConflict || strings.Contains(body, "secret-") {
		t.Fatalf("the platform's key while the project is being deleted: %d %s", code, body)
	}
	store.stuck = false
	if err := f.h.TeardownProject(ctx, "pa"); err != nil || len(store.of("pc-pa")) != 0 {
		t.Fatalf("the last pass: %v, left %v", err, store.of("pc-pa"))
	}
}

// A provider that cannot be read in the middle of a pass is not one without data: here it is the second store of the
// project, which cannot be read from the purge of the first one until the purge of the third.
func TestTeardownStopsWhenAProviderCannotBeReadMeanwhile(t *testing.T) {
	ctx := context.Background()
	f := newSbxFixture(t, nil)
	enc := textcrypt.New("test-key")
	creds := cephcred.New(f.db, enc)
	f.h.SetCephCreds(creds, cephcred.NewKeyRepo(f.db, enc))
	store := &keyStore{keys: map[string][]string{"pc-pa": {"X"}}}
	other := &keyStore{keys: map[string][]string{"pc-pa": {"Y"}}}
	breaks := true
	atPurge := func(of *keyStore, status any) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if breaks && r.Method == http.MethodDelete && !r.URL.Query().Has("access-key") {
				if _, err := f.db.C("externalService").SetByID(ctx, "s3-b", pgdoc.M{"status": status}, nil); err != nil {
					t.Error(err)
				}
			}
			of.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	first := atPurge(store, 5)
	third := atPurge(&keyStore{keys: map[string][]string{"pc-pa": {"Z"}}}, externalservice.StatusPublic)
	second := httptest.NewServer(other)
	defer second.Close()
	var bindings []pgdoc.M
	for id, url := range map[string]string{"s3-a": first.URL, "s3-b": second.URL, "s3-c": third.URL} {
		mustInsert(t, f.db, "externalService", pgdoc.M{"_id": id, "name": id, "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
			"config": pgdoc.M{"provider": "ceph-s3", "region": "r1", "s3Endpoint": url, "adminApiUrl": url + "/admin"},
			"secret": pgdoc.M{"adminAccessKey": enc.Encrypt("admin"), "adminSecretKey": enc.Encrypt("admin-secret")}})
		if err := creds.Save(ctx, &cephcred.Credential{ProjectID: "pa", ServiceID: id, RGWUID: "pc-pa", AccessKey: "X", SecretKey: "secret-X"}); err != nil {
			t.Fatal(err)
		}
		bindings = append(bindings, pgdoc.M{"serviceId": id, "provider": "ceph-s3", "region": "r1"})
	}
	slices.SortFunc(bindings, func(a, b pgdoc.M) int { return strings.Compare(a["serviceId"].(string), b["serviceId"].(string)) })
	if _, err := f.db.C("project").SetByID(ctx, "pa", pgdoc.M{"status": project.StatusDeleteInProgress, "services": bindings}, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.h.TeardownProject(ctx, "pa"); err == nil {
		t.Fatal("the teardown skipped a provider and says it is clean")
	}
	if left := other.of("pc-pa"); len(left) == 0 {
		t.Fatal("the test did not reach the second store in time")
	}
	breaks = false
	if _, err := f.db.C("externalService").SetByID(ctx, "s3-b", pgdoc.M{"status": externalservice.StatusPublic}, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.h.TeardownProject(ctx, "pa"); err != nil || len(other.of("pc-pa")) != 0 {
		t.Fatalf("the next pass: %v, left %v", err, other.of("pc-pa"))
	}
}
