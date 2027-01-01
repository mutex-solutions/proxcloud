//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
)

// audited waits for the audit events of project pa on the resource id, and a moment longer for one too many, and compares
// them with want ("<action> <verb>", in any order: they are written in the background).
func (f *sbxFixture) audited(id string, want ...string) {
	f.t.Helper()
	var got []string
	var raw []byte
	read := func() int {
		var evs []audit.AuditEvent
		if err := f.db.C("auditEvent").Find(f.t.Context(), pgdoc.M{"projectId": "pa", "resourceId": id}, &evs); err != nil {
			f.t.Fatal(err)
		}
		got, raw = nil, nil
		for _, ev := range evs {
			verb, _ := ev.ResourceMetadata["verb"].(string)
			got = append(got, strings.TrimSpace(strings.TrimPrefix(ev.Action, "CLOUD_RESOURCE_")+" "+verb))
			if ev.Actor == nil || ev.Actor.ID != sbxA || ev.OrganizationID != "oa" || ev.Outcome != audit.OutcomeSuccess {
				f.t.Errorf("event %+v", ev)
			}
		}
		raw, _ = json.Marshal(evs)
		return len(evs)
	}
	for deadline := time.Now().Add(10 * time.Second); read() < len(want) && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	read()
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		f.t.Errorf("audit events of %s: %v, want %v", id, got, want)
	}
	if strings.Contains(string(raw), "ccessToken") {
		f.t.Errorf("an event holds a token: %s", raw)
	}
}

// What a member does to a sandbox through the E2B API is in the audit log as it is for the native actions: one event for
// each request that changed it or took its access tokens, none for a refused or an unchanged one.
func TestE2BSandboxAuditEvents(t *testing.T) {
	f, _, key, keyB := newPauseFixture(t)
	call := func(key, method, path, body string, want int) string {
		t.Helper()
		code, answer := f.e2b(key, method, path, body)
		if code != want {
			t.Fatalf("%s %s %s: %d %s, want %d", method, path, body, code, answer, want)
		}
		return answer
	}
	id := f.e2bCreate(key)
	created := "CREATE E2B_CREATE"
	f.audited(id, created)

	var sb struct{ EnvdAccessToken string }
	if err := json.Unmarshal([]byte(call(key, "GET", "/sandboxes/"+id, "", 200)), &sb); err != nil || sb.EnvdAccessToken == "" {
		t.Fatalf("no token in the answer: %v", err)
	}
	f.audited(id, created, "ACTION GET_ACCESS")
	call(key, "POST", "/sandboxes/"+id+"/connect", `{"timeout":1}`, 200) // extends nothing
	f.audited(id, created, "ACTION GET_ACCESS", "ACTION GET_ACCESS")
	call(key, "POST", "/sandboxes/"+id+"/timeout", `{"timeout":900}`, 204)
	call(key, "PUT", "/sandboxes/"+id+"/network", `{"denyOut":["1.1.1.1"]}`, 204)
	want := []string{created, "ACTION GET_ACCESS", "ACTION GET_ACCESS", "ACTION SET_TIMEOUT", "ACTION SET_NETWORK"}
	f.audited(id, slices.Clone(want)...)

	call(key, "POST", "/sandboxes/"+id+"/refreshes", `{"duration":1}`, 204) // moves nothing
	call(key, "POST", "/sandboxes/"+id+"/timeout", `{"timeout":-5}`, 400)
	call(key, "PUT", "/sandboxes/"+id+"/network", `{"httpsPorts":[1]}`, 400)
	call(keyB, "GET", "/sandboxes/"+id, "", 404)
	call(keyB, "DELETE", "/sandboxes/"+id, "", 404)
	call(key, "GET", "/sandboxes", "", 200)
	call(key, "GET", "/sandboxes/"+id+"/logs", "", 200)
	f.audited(id, slices.Clone(want)...)

	call(key, "DELETE", "/sandboxes/"+id, "", 204)
	call(key, "DELETE", "/sandboxes/"+id, "", 404)
	f.audited(id, append(want, "DELETE E2B_KILL")...)

	// A sandbox without a row, and one paused by an older release, are named by their id.
	id = f.e2bCreate(key)
	if n, err := f.db.C("cloudResource").DeleteMany(t.Context(), pgdoc.M{"externalId": id}); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	call(key, "DELETE", "/sandboxes/"+id, "", 204)
	f.audited(id, created, "DELETE E2B_KILL")
	mustInsert(t, f.db, "sandbox_paused", pgdoc.M{"_id": "sbx-0000000b", "projectId": "pa", "serviceId": "sbx", "saved": pgdoc.M{}})
	call(key, "DELETE", "/sandboxes/sbx-0000000b", "", 204)
	f.audited("sbx-0000000b", "DELETE E2B_KILL")
}

// The templates and snapshots of a project: the start of a build, a snapshot, the names and tags, and the delete.
func TestSandboxTemplateAuditEvents(t *testing.T) {
	f, _, key := newTemplateFixture(t)
	bucket := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { // the delete looks for the build contexts of the template
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("<Error><Code>NoSuchBucket</Code></Error>"))
	}))
	defer bucket.Close()
	if _, err := f.db.C("externalService").SetByID(t.Context(), "sbx", pgdoc.M{"config.sandbox.buildStorage.endpoint": bucket.URL}, nil); err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string, want int) {
		t.Helper()
		if code, answer := f.e2b(key, method, path, body); code != want {
			t.Fatalf("%s %s %s: %d %s, want %d", method, path, body, code, answer, want)
		}
	}
	id, build := requestBuild(t, f, key, "app")
	call("POST", "/v2/templates/"+id+"/builds/"+build, `{"fromTemplate":"no-such-base"}`, 400)
	call("POST", "/v2/templates/"+id+"/builds/"+build, `{"fromTemplate":"base","steps":[]}`, 202)
	f.audited(id, "ACTION BUILD_TEMPLATE")

	mustInsert(t, f.db, "sandbox_templates", pgdoc.M{"_id": "ready", "projectId": "pa", "serviceId": "sbx", "name": "done", "cpu": 1, "memoryGiB": 1,
		"tags": pgdoc.M{"default": "b1"}, "builds": []pgdoc.M{{"buildId": "b1", "status": sandbox.BuildReady, "image": "192.0.2.226/t/pa/ready@sha256:" + strings.Repeat("a", 64)}}})
	call("POST", "/templates/done/aliases", `{"aliases":["base"]}`, 409)
	call("POST", "/templates/done/aliases", `{"aliases":["other"]}`, 200)
	call("POST", "/templates/tags", `{"target":"done","tags":["v1"]}`, 201)
	call("DELETE", "/templates/tags", `{"name":"done","tags":["v1"]}`, 204)
	call("GET", "/templates/done", "", 200)
	call("DELETE", "/templates/other", "", 200) // the alias alone
	want := []string{"ACTION SET_TEMPLATE_ALIASES", "ACTION SET_TEMPLATE_TAGS", "ACTION SET_TEMPLATE_TAGS", "ACTION SET_TEMPLATE_ALIASES"}
	f.audited("ready", slices.Clone(want)...)
	call("DELETE", "/templates/done", "", 204)
	call("DELETE", "/templates/done", "", 404)
	f.audited("ready", append(want, "DELETE")...)
}

func TestSandboxSnapshotAuditEvents(t *testing.T) {
	f, _, key, _ := newPauseFixture(t)
	code, body := f.e2b(key, http.MethodPost, "/sandboxes/"+f.e2bCreate(key)+"/snapshots", `{"name":"keep"}`)
	var snap struct{ SnapshotID string }
	if code != http.StatusCreated || json.Unmarshal([]byte(body), &snap) != nil {
		t.Fatal(code, body)
	}
	f.audited(snap.SnapshotID, "CREATE")
	var ev audit.AuditEvent
	if found, err := f.db.C("auditEvent").FindOne(t.Context(), pgdoc.M{"resourceId": snap.SnapshotID}, &ev); err != nil || !found ||
		ev.ResourceType != cloud.TypeSandboxSnapshot || ev.ResourceDisplayName != "keep" {
		t.Errorf("event %s %v", fmt.Sprintf("%+v", ev), err)
	}
}
