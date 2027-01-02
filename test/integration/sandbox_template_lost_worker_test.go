//go:build integration

package integration

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// holdRegistry is one ordinary repository with one image, as the portal's own client sees it.
type holdRegistry struct {
	mu       sync.Mutex
	manifest string
	tags     map[string]bool
}

func (r *holdRegistry) digest() string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(r.manifest)))
}

func (r *holdRegistry) held() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.tags)
}

func (r *holdRegistry) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	answer := func(code int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: code, Header: http.Header{"Docker-Content-Digest": {r.digest()}, "Content-Type": {ociImageType}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}
	_, ref, manifest := strings.Cut(req.URL.Path, "/manifests/")
	switch {
	case !manifest:
		return answer(http.StatusOK, `{"repositories":[]}`)
	case req.Method == http.MethodPut:
		r.tags[ref] = true
		return answer(http.StatusCreated, "")
	case ref != r.digest() && !r.tags[ref]:
		return answer(http.StatusNotFound, "")
	case req.Method == http.MethodDelete:
		delete(r.tags, ref)
		return answer(http.StatusAccepted, "")
	}
	return answer(http.StatusOK, r.manifest)
}

func pinCount(t *testing.T, f *sbxFixture, project string) (held int) {
	t.Helper()
	if err := f.db.Pool.QueryRow(t.Context(), `SELECT count(*) FROM registry_pin WHERE project_id=$1 AND state<>'released'`, project).Scan(&held); err != nil {
		t.Fatal(err)
	}
	return held
}

// A worker whose outcome nobody will ever know must not keep its template or its project. Its image pins stay.
func TestManagedLostWorkerKeepsNeitherTemplateNorProject(t *testing.T) {
	const recipe = `{"steps":[{"type":"RUN","args":["true"]}]}`
	remove := func(f *sbxFixture, key, id string) int {
		code, _ := f.e2b(key, http.MethodDelete, "/templates/"+id, "")
		return code
	}
	for _, mode := range []string{"lost", "never launched", "no digest"} {
		t.Run(mode, func(t *testing.T) {
			f, bc, key, _ := newManagedBuildFixture(t)
			f.h.SetRegistryHTTPForTest(&http.Client{Transport: &holdRegistry{}})
			if mode == "never launched" {
				if _, err := f.db.Pool.Exec(t.Context(), `CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'failpoint'; END $$;
					CREATE TRIGGER refuse BEFORE INSERT ON registry_pin FOR EACH ROW EXECUTE FUNCTION refuse()`); err != nil {
					t.Fatal(err)
				}
			}
			id, attempt := requestBuild(t, f, key, "app")
			code, body := f.e2b(key, http.MethodPost, "/v2/templates/"+id+"/builds/"+attempt, recipe)
			if (code == http.StatusAccepted) != (mode != "never launched") {
				t.Fatalf("launch: %d %s", code, body)
			}
			if mode == "no digest" {
				bc.pods["build-"+attempt]["status"] = map[string]any{"phase": "Succeeded"}
				f.h.SyncSandboxBuilds(t.Context())
			}
			delete(bc.pods, "build-"+attempt)
			if mode != "no digest" { // absence alone is no proof before the deadline
				if code := remove(f, key, id); code != http.StatusConflict {
					t.Fatalf("deleted a template whose worker can still push: %d", code)
				}
				if err := f.h.TeardownProject(t.Context(), managedProjectA); err == nil {
					t.Fatal("the teardown did not wait for a worker that can still push")
				}
			}
			editBuild(t, f, id, func(b map[string]any) {
				old := "2026-01-01T00:00:00Z"
				b["createdAt"] = old
				if b["launchStartedAt"] != nil {
					b["launchStartedAt"] = old
				}
			})
			held := pinCount(t, f, managedProjectA)
			if mode == "lost" { // by its owner; the teardown below then has nothing to settle
				f.h.SyncSandboxBuilds(t.Context())
				if code := remove(f, key, id); code != http.StatusNoContent {
					t.Fatalf("template of a lost worker cannot be deleted: %d", code)
				}
			}
			if err := f.h.TeardownProject(t.Context(), managedProjectA); err != nil {
				t.Fatal("a lost worker holds the project: ", err)
			}
			if n, err := f.db.C("sandbox_templates").Count(t.Context(), pgdoc.M{"projectId": managedProjectA}); err != nil || n != 0 {
				t.Fatalf("templates left: %d %v", n, err)
			}
			if got := pinCount(t, f, managedProjectA); got != held || mode != "never launched" && got == 0 {
				t.Fatalf("image pins: %d, want %d", got, held)
			}
		})
	}
}

// The tag that holds an ordinary source goes once no worker can read it any more.
func TestManagedLostImportReleasesItsSource(t *testing.T) {
	f, bc, key, _ := newManagedBuildFixture(t)
	reg := &holdRegistry{manifest: `{"schemaVersion":2}`, tags: map[string]bool{}}
	f.h.SetRegistryHTTPForTest(&http.Client{Transport: reg})
	if _, err := f.db.C("platformInstallation").SetByID(t.Context(), "site", pgdoc.M{"spec.sandbox.templates.imports": pgdoc.M{"enabled": true}, "status.sandbox.imports.ready": true}, nil); err != nil {
		t.Fatal(err)
	}
	source := regHost + "/" + managedProjectA + "/app@" + reg.digest()
	code, body := f.do(sbxA, http.MethodPost, "/project/"+managedProjectA+"/sandbox-templates/import?serviceId=sbx", `{"name":"copy","source":"`+source+`"}`)
	var out struct {
		Data struct{ TemplateID, BuildID string }
	}
	if code != http.StatusAccepted || json.Unmarshal([]byte(body), &out) != nil || reg.held() != 1 {
		t.Fatalf("import: %d %s, holds %d", code, body, reg.held())
	}
	id := out.Data.TemplateID
	delete(bc.pods, "build-"+out.Data.BuildID)
	f.h.SyncSandboxBuilds(t.Context())
	if code, _ := f.e2b(key, http.MethodDelete, "/templates/"+id, ""); code != http.StatusConflict || reg.held() != 1 {
		t.Fatalf("released the source of a worker that can still read it: %d, holds %d", code, reg.held())
	}
	ageBuild(t, f, id, 2*sandbox.BuildTimeout)
	f.h.SyncSandboxBuilds(t.Context())
	if reg.held() != 0 {
		t.Fatal("the source stays held")
	}
	if code, body := f.e2b(key, http.MethodDelete, "/templates/"+id, ""); code != http.StatusNoContent {
		t.Fatalf("template of a lost import cannot be deleted: %d %s", code, body)
	}
	if pinCount(t, f, managedProjectA) == 0 {
		t.Fatal("the copy lost its image pin")
	}
	// The layers the lost copy may have left are retained-only, not billed.
	if n, err := f.db.C("registry_template_retirement").Count(t.Context(), pgdoc.M{"projectId": managedProjectA, "repository": id}); err != nil || n != 1 {
		t.Fatalf("retirement notices: %d %v", n, err)
	}
}

// An installer-built site: its own builds, and "on" as the installer used to set it.
func TestInstallerSiteLostBuildAndPruneOnDoNotHoldProject(t *testing.T) {
	f, c, key, _ := newPinnedBuildFixture(t)
	if _, err := f.db.C("externalService").SetByID(t.Context(), "sbx", pgdoc.M{"config.sandbox.registryPrune": "on"}, nil); err != nil {
		t.Fatal(err)
	}
	c.fail = true
	id, attempt := requestBuild(t, f, key, "app")
	if code, _ := f.e2b(key, http.MethodPost, "/v2/templates/"+id+"/builds/"+attempt, `{"fromTemplate":"base"}`); code == http.StatusAccepted {
		t.Fatal("fixture: the launch must be ambiguous")
	}
	f.h.SyncSandboxBuilds(t.Context())
	if code, _ := f.e2b(key, http.MethodDelete, "/templates/"+id, ""); code != http.StatusConflict {
		t.Fatalf("deleted a template whose worker can still push: %d", code)
	}
	ageBuild(t, f, id, 2*sandbox.BuildTimeout)
	f.h.SyncSandboxBuilds(t.Context())
	if err := f.h.TeardownProject(t.Context(), "pa"); err != nil {
		t.Fatal(err)
	}
	if n, err := f.db.C("sandbox_templates").Count(t.Context(), pgdoc.M{"projectId": "pa"}); err != nil || n != 0 || pinCount(t, f, "pa") == 0 {
		t.Fatalf("templates left: %d %v, pins %d", n, err, pinCount(t, f, "pa"))
	}
}

// The process or the database that served a build request can end between its first record and its launch. Nobody goes on
// with such a build: past the longest build time it ends, and holds neither its template nor its project nor a build slot.
// A launch that comes later finds its record closed.
func TestBuildThatNeverLaunchedEnds(t *testing.T) {
	for _, site := range []string{"managed", "installer"} {
		for _, state := range []string{"preparing", "pinned", "pinned with a dispatch"} {
			t.Run(site+"/"+state, func(t *testing.T) {
				project, recipe := "pa", `{"fromTemplate":"base"}`
				var f *sbxFixture
				var key string
				if site == "managed" {
					project, recipe = managedProjectA, `{"steps":[{"type":"RUN","args":["true"]}]}`
					f, _, key, _ = newManagedBuildFixture(t)
					f.h.SetRegistryHTTPForTest(&http.Client{Transport: &holdRegistry{}})
				} else {
					f, _, key, _ = newPinnedBuildFixture(t)
				}
				id, attempt := requestBuild(t, f, key, "app")
				// No write of the build request after this state is saved, its compensation neither: the database is gone for it.
				stop := `NEW.doc->'builds'->0->'registryOperation'->>'state' IS DISTINCT FROM 'preparing'`
				if state != "preparing" {
					stop = `OLD.doc->'builds'->0->'registryOperation'->>'state'='pinned'`
				}
				if _, err := f.db.Pool.Exec(t.Context(), `CREATE FUNCTION cut() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'failpoint'; END $$;
					CREATE TRIGGER cut BEFORE UPDATE ON sandbox_templates FOR EACH ROW WHEN (`+stop+`) EXECUTE FUNCTION cut()`); err != nil {
					t.Fatal(err)
				}
				if code, body := f.e2b(key, http.MethodPost, "/v2/templates/"+id+"/builds/"+attempt, recipe); code == http.StatusAccepted {
					t.Fatalf("fixture: the launch must be cut off: %s", body)
				}
				if _, err := f.db.Pool.Exec(t.Context(), `DROP TRIGGER cut ON sandbox_templates`); err != nil {
					t.Fatal(err)
				}
				want, _, dispatch := strings.Cut(state, " with")
				var saved string
				editBuild(t, f, id, func(b map[string]any) {
					op := b["registryOperation"].(map[string]any)
					saved = fmt.Sprint(op["state"])
					if op["preparedAt"] == nil || b["launchStartedAt"] != nil {
						t.Errorf("fixture: %v", b)
					}
				})
				if saved != want {
					t.Fatalf("fixture: state %q, want %q", saved, want)
				}
				if dispatch { // authorized, and then the process ended before the owner's record said so
					if _, err := f.db.Pool.Exec(t.Context(), `INSERT INTO registry_build_dispatch(operation,project_id,owner,generation,host,base_ref,destination_ref,pins_hash,state)
						SELECT operation,project_id,owner,generation,host,$2,requested_ref,'x','authorized' FROM registry_pin WHERE project_id=$1 AND requested_ref LIKE '%'||$3`,
						project, buildBaseOf(t, f, id), attempt); err != nil {
						t.Fatal(err)
					}
				}

				f.h.SyncSandboxBuilds(t.Context())
				if code, _ := f.e2b(key, http.MethodDelete, "/templates/"+id, ""); code != http.StatusConflict {
					t.Fatalf("deleted a template whose build can still start: %d", code)
				}
				// A template that is older than its build is not enough.
				editBuild(t, f, id, func(b map[string]any) { b["createdAt"] = "2026-01-01T00:00:00Z" })
				f.h.SyncSandboxBuilds(t.Context())
				if code, _ := f.e2b(key, http.MethodDelete, "/templates/"+id, ""); code != http.StatusConflict {
					t.Fatalf("deleted a template whose build has only just begun: %d", code)
				}
				editBuild(t, f, id, func(b map[string]any) { // as a record of an earlier version
					delete(b["registryOperation"].(map[string]any), "preparedAt")
				})
				f.h.SyncSandboxBuilds(t.Context())
				editBuild(t, f, id, func(b map[string]any) {
					if b["status"] != sandbox.BuildError || b["registryOperation"].(map[string]any)["state"] != "pre_dispatch_failed" {
						t.Errorf("not ended: %v", b)
					}
				})
				if n := pinCount(t, f, project); n != 0 {
					t.Errorf("%d image pins of a build that never started are left", n)
				}
				if dispatch {
					var open int
					if err := f.db.Pool.QueryRow(t.Context(), `SELECT count(*) FROM registry_build_dispatch WHERE project_id=$1 AND state='authorized'`, project).Scan(&open); err != nil || open != 0 {
						t.Errorf("a late launch is still authorized: %d %v", open, err)
					}
				}
				if code, body := f.e2b(key, http.MethodDelete, "/templates/"+id, ""); code != http.StatusNoContent {
					t.Fatalf("template cannot be deleted: %d %s", code, body)
				}
				if err := f.h.TeardownProject(t.Context(), project); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

// buildBaseOf is the base the template's first build was recorded with.
func buildBaseOf(t *testing.T, f *sbxFixture, id string) (base string) {
	t.Helper()
	editBuild(t, f, id, func(b map[string]any) { base = fmt.Sprint(b["registryOperation"].(map[string]any)["Base"]) })
	return base
}
