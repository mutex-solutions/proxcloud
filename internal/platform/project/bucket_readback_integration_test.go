//go:build integration

package project

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/cephcred"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func TestBucketDetailObjectLockReadback(t *testing.T) {
	ctx := context.Background()
	db, _ := serverJobDB(ctx, t, map[string]int{"p1": 5})

	var (
		mu         sync.Mutex
		lockStatus = http.StatusOK
		lockXML    = `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`
		owned      = true
		usageBytes = int64(1024)
		onLockRead func()
	)
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		st, xmlBody, isOwned, sz, hook := lockStatus, lockXML, owned, usageBytes, onLockRead
		mu.Unlock()
		switch {
		case r.URL.Query().Has("object-lock"):
			if hook != nil {
				hook()
			}
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(st)
			_, _ = io.WriteString(w, xmlBody)
		case strings.HasSuffix(r.URL.Path, "/info-canned-policy"):
			if isOwned {
				_, _ = io.WriteString(w, `{"policy":{"Statement":[{"Effect":"Allow","Action":["s3:*"],"Resource":["arn:aws:s3:::b1"]}]}}`)
			} else {
				_, _ = io.WriteString(w, `{"policy":{"Statement":[{"Effect":"Deny","Action":["s3:CreateBucket"],"Resource":["arn:aws:s3:::*"]}]}}`)
			}
		case strings.HasSuffix(r.URL.Path, "/quota/b1"):
			_, _ = io.WriteString(w, `{"quota":null}`)
		case strings.HasSuffix(r.URL.Path, "/datausageinfo"):
			fmt.Fprintf(w, `{"buckets_usage":{"b1":{"size":%d,"objects_count":1}}}`, sz)
		default:
			t.Errorf("unexpected object-store request %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer store.Close()

	enc := textcrypt.New("test-key")
	creds := cephcred.New(db, enc)
	if err := creds.Save(ctx, &cephcred.Credential{
		ProjectID: "p1", ServiceID: "s3", RGWUID: "pc-p1", AccessKey: "pc-p1", SecretKey: "tenant-secret",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.C("externalService").InsertOne(ctx, pgdoc.M{
		"_id": "s3", "name": "S3", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "rustfs", "region": "r1", "s3Endpoint": store.URL, "adminApiUrl": store.URL},
		"secret": pgdoc.M{"adminAccessKey": enc.Encrypt("admin"), "adminSecretKey": enc.Encrypt("admin-secret")},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.C("project").SetByID(ctx, "p1", pgdoc.M{
		"services": []pgdoc.M{{"serviceId": "s3", "provider": "rustfs", "region": "r1"}},
	}, nil); err != nil {
		t.Fatal(err)
	}

	h := &Handler{
		cloud:     cloud.NewRepo(db),
		esSvc:     externalservice.NewService(externalservice.NewRepo(db), enc),
		cephCreds: creds,
	}
	powerReadHandler(t, ctx, db, h)

	row, err := h.cloud.Insert(ctx, &cloud.CloudResource{
		ProjectID: "p1", ServiceID: "s3", Region: "r1", Type: cloud.TypeBucket, ExternalID: "b1",
		Data: map[string]any{"bucketName": "b1", "sizeInBytes": 0.0, "objectCount": 0.0, "objectLockEnabled": true},
	})
	if err != nil {
		t.Fatal(err)
	}

	router := chi.NewRouter()
	router.Get("/project/{id}/cloud/{resourceId}", h.cloudGet)
	router.Post("/project/{id}/resource", h.cloudResourceList)
	router.Post("/project/{id}/cloud/{resourceId}/action", h.cloudAction)

	readToken := func() *httpx.RequestContext {
		return &httpx.RequestContext{Sub: "alice", ProjectToken: &httpx.ProjectToken{ProjectID: "p1", Level: "read", ReadRequest: true}}
	}
	getDetail := func(t *testing.T) cloud.CloudResource {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/project/p1/cloud/"+row.ID, nil)
		r = r.WithContext(httpx.WithRC(r.Context(), readToken()))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("GET detail status %d: %s", w.Code, w.Body.String())
		}
		var env struct{ Data cloud.CloudResource }
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		return env.Data
	}

	// Read token cannot use POST /action GET_SETTINGS, so detail GET is the read-level path.
	t.Run("read token cannot call GET_SETTINGS action", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/project/p1/cloud/"+row.ID+"/action", strings.NewReader(`{"action":"GET_SETTINGS"}`))
		r = r.WithContext(httpx.WithRC(r.Context(), readToken()))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Fatalf("GET_SETTINGS with read token: got %d, want 403 (%s)", w.Code, w.Body.String())
		}
	})

	t.Run("live locked bucket", func(t *testing.T) {
		got := getDetail(t)
		if got.Data["objectLockReadback"] != "live" || got.Data["objectLockEnabled"] != true {
			t.Fatalf("got data=%v; want live objectLockEnabled=true", got.Data)
		}
		stored, err := h.cloud.FindByID(ctx, row.ID)
		if err != nil || stored == nil {
			t.Fatal(stored, err)
		}
		if _, persisted := stored.Data["objectLockReadback"]; persisted {
			t.Fatalf("readback marker must not be stored in cache: %v", stored.Data)
		}
	})

	t.Run("live unlocked bucket", func(t *testing.T) {
		mu.Lock()
		lockStatus = http.StatusNotFound
		lockXML = `<Error><Code>ObjectLockConfigurationNotFoundError</Code></Error>`
		mu.Unlock()
		got := getDetail(t)
		if got.Data["objectLockReadback"] != "live" || got.Data["objectLockEnabled"] != false {
			t.Fatalf("got data=%v; want live objectLockEnabled=false", got.Data)
		}
		stored, err := h.cloud.FindByID(ctx, row.ID)
		if err != nil || stored == nil || stored.Data["objectLockEnabled"] != false {
			t.Fatalf("cache did not record live false: %v %v", stored, err)
		}
		if _, persisted := stored.Data["objectLockReadback"]; persisted {
			t.Fatalf("readback marker must not be stored in cache: %v", stored.Data)
		}
	})

	t.Run("list omits readback marker", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/project/p1/resource?type=BUCKET", nil)
		r = r.WithContext(httpx.WithRC(r.Context(), readToken()))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("list status %d: %s", w.Code, w.Body.String())
		}
		var env struct{ Data []cloud.CloudResource }
		if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil || len(env.Data) != 1 {
			t.Fatalf("list decode: %v (%s)", err, w.Body.String())
		}
		if _, has := env.Data[0].Data["objectLockReadback"]; has {
			t.Fatalf("list must omit objectLockReadback: %v", env.Data[0].Data)
		}
	})

	t.Run("cached boolean kept on S3 lock error but marked unavailable", func(t *testing.T) {
		// Seed cache with objectLockEnabled:true, then fail S3 object-lock while usage succeeds.
		cur, err := h.cloud.FindByID(ctx, row.ID)
		if err != nil || cur == nil {
			t.Fatal(cur, err)
		}
		cur.Data["objectLockEnabled"] = true
		if _, err := h.cloud.Insert(ctx, cur); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		lockStatus = http.StatusForbidden
		lockXML = `<Error><Code>AccessDenied</Code></Error>`
		usageBytes = 2048
		mu.Unlock()
		got := getDetail(t)
		if got.Data["objectLockReadback"] != "unavailable" || got.Data["objectLockEnabled"] != true || got.Data["sizeInBytes"] != 2048.0 {
			t.Fatalf("got data=%v; want unavailable with cached lock=true and refreshed size=2048", got.Data)
		}
		stored, err := h.cloud.FindByID(ctx, row.ID)
		if err != nil || stored == nil || stored.Data["objectLockEnabled"] != true {
			t.Fatalf("cache lost cached lock value on failed lock read: %v %v", stored, err)
		}
		if _, persisted := stored.Data["objectLockReadback"]; persisted {
			t.Fatalf("readback marker must not be stored in cache: %v", stored.Data)
		}
	})

	t.Run("foreign bucket ownership refusal marks unavailable", func(t *testing.T) {
		mu.Lock()
		owned = false
		lockStatus = http.StatusOK
		lockXML = `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`
		mu.Unlock()
		got := getDetail(t)
		if got.Data["objectLockReadback"] != "unavailable" || got.Data["objectLockEnabled"] != true {
			t.Fatalf("got data=%v; want unavailable with cached lock=true", got.Data)
		}
	})

	t.Run("concurrent usage update still reports live lock", func(t *testing.T) {
		cur, err := h.cloud.FindByID(ctx, row.ID)
		if err != nil || cur == nil {
			t.Fatal(cur, err)
		}
		delete(cur.Data, "objectLockEnabled")
		if _, err := h.cloud.Insert(ctx, cur); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		owned = true
		lockStatus = http.StatusOK
		lockXML = `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`
		onLockRead = func() {
			// Concurrent usage write while detail refresh is in flight causes UpdateIfUnchanged to miss.
			latest, err := h.cloud.FindByID(ctx, row.ID)
			if err != nil || latest == nil {
				return
			}
			latest.Data["sizeInBytes"] = 4096.0
			_, _ = h.cloud.Insert(ctx, latest)
		}
		mu.Unlock()
		t.Cleanup(func() {
			mu.Lock()
			onLockRead = nil
			mu.Unlock()
		})
		got := getDetail(t)
		if got.Data["objectLockReadback"] != "live" || got.Data["objectLockEnabled"] != true || got.Data["sizeInBytes"] != 4096.0 {
			t.Fatalf("got data=%v; want live lock=true with latest size=4096", got.Data)
		}
	})

	t.Run("disabled store still verifies existing bucket while reachable", func(t *testing.T) {
		if _, err := db.C("externalService").SetByID(ctx, "s3", pgdoc.M{"status": externalservice.StatusDisabled}, nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = db.C("externalService").SetByID(ctx, "s3", pgdoc.M{"status": externalservice.StatusPublic}, nil)
		})
		mu.Lock()
		owned = true
		lockStatus = http.StatusOK
		lockXML = `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`
		mu.Unlock()
		got := getDetail(t)
		if got.Data["objectLockReadback"] != "live" || got.Data["objectLockEnabled"] != true {
			t.Fatalf("got data=%v; want live lock=true on disabled store", got.Data)
		}
	})

	t.Run("ceph-s3 backend verifies live and unavailable lock", func(t *testing.T) {
		var (
			cephMu     sync.Mutex
			cephStatus = http.StatusOK
			cephXML    = `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`
			cephOwner  = "pc-p1"
		)
		rgw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cephMu.Lock()
			st, xmlBody, owner := cephStatus, cephXML, cephOwner
			cephMu.Unlock()
			switch {
			case r.URL.Query().Has("object-lock"):
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(st)
				_, _ = io.WriteString(w, xmlBody)
			case strings.HasPrefix(r.URL.Path, "/admin/bucket"):
				fmt.Fprintf(w, `{"bucket":"b-ceph","owner":%q,"usage":{"rgw.main":{"size":512,"num_objects":1}}}`, owner)
			default:
				t.Errorf("unexpected ceph request %s %s", r.Method, r.URL.String())
				w.WriteHeader(http.StatusBadRequest)
			}
		}))
		defer rgw.Close()
		if err := creds.Save(ctx, &cephcred.Credential{
			ProjectID: "p1", ServiceID: "ceph", RGWUID: "pc-p1", AccessKey: "pc-p1", SecretKey: "tenant-secret",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.C("externalService").InsertOne(ctx, pgdoc.M{
			"_id": "ceph", "name": "Ceph", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
			"config": pgdoc.M{"provider": "ceph-s3", "region": "r1", "s3Endpoint": rgw.URL, "adminApiUrl": rgw.URL + "/admin"},
			"secret": pgdoc.M{"adminAccessKey": enc.Encrypt("admin"), "adminSecretKey": enc.Encrypt("admin-secret")},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.C("project").SetByID(ctx, "p1", pgdoc.M{
			"services": []pgdoc.M{
				{"serviceId": "s3", "provider": "rustfs", "region": "r1"},
				{"serviceId": "ceph", "provider": "ceph-s3", "region": "r1"},
			},
		}, nil); err != nil {
			t.Fatal(err)
		}
		cephRow, err := h.cloud.Insert(ctx, &cloud.CloudResource{
			ProjectID: "p1", ServiceID: "ceph", Region: "r1", Type: cloud.TypeBucket, ExternalID: "b-ceph",
			Data: map[string]any{"bucketName": "b-ceph", "sizeInBytes": 0.0, "objectCount": 0.0, "objectLockEnabled": true},
		})
		if err != nil {
			t.Fatal(err)
		}
		getCeph := func() cloud.CloudResource {
			r := httptest.NewRequest(http.MethodGet, "/project/p1/cloud/"+cephRow.ID, nil)
			r = r.WithContext(httpx.WithRC(r.Context(), readToken()))
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("GET ceph detail status %d: %s", w.Code, w.Body.String())
			}
			var env struct{ Data cloud.CloudResource }
			if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
				t.Fatal(err)
			}
			return env.Data
		}
		if got := getCeph(); got.Data["objectLockReadback"] != "live" || got.Data["objectLockEnabled"] != true {
			t.Fatalf("ceph live locked: got %v", got.Data)
		}
		cephMu.Lock()
		cephStatus = http.StatusNotFound
		cephXML = `<Error><Code>NoSuchBucket</Code></Error>`
		cephMu.Unlock()
		if got := getCeph(); got.Data["objectLockReadback"] != "unavailable" || got.Data["objectLockEnabled"] != true {
			t.Fatalf("ceph missing bucket must mark unavailable while keeping cache: got %v", got.Data)
		}
		cephMu.Lock()
		cephOwner = "pc-other"
		cephStatus = http.StatusOK
		cephXML = `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`
		cephMu.Unlock()
		if got := getCeph(); got.Data["objectLockReadback"] != "unavailable" {
			t.Fatalf("ceph foreign owner must mark unavailable: got %v", got.Data)
		}
	})

	t.Run("concurrent row archival marks unavailable", func(t *testing.T) {
		mu.Lock()
		owned = true
		lockStatus = http.StatusOK
		lockXML = `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`
		onLockRead = func() {
			cur, err := h.cloud.FindByID(ctx, row.ID)
			if err == nil && cur != nil {
				_ = h.cloud.DeleteAndArchive(ctx, cur, time.Now().UTC())
			}
		}
		mu.Unlock()
		t.Cleanup(func() {
			mu.Lock()
			onLockRead = nil
			mu.Unlock()
		})
		got := getDetail(t)
		if got.Data["objectLockReadback"] != "unavailable" {
			t.Fatalf("got data=%v; want unavailable when row archived mid-read", got.Data)
		}
	})
}
