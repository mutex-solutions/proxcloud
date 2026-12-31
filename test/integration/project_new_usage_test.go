//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbcerttest"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// A suspended project and one that is being deleted take no new certificate and no new sandbox key, and warm no image.
// Reading stays open.
func TestSuspendedProjectTakesNothingNew(t *testing.T) {
	ctx := context.Background()
	f, _, key := newTemplateFixture(t)
	keys, err := textcrypt.NewBlobKeys("default-v1", map[string]string{"default-v1": strings.Repeat("k", 32)})
	if err != nil {
		t.Fatal(err)
	}
	f.h.SetLBCertificates(f.db.C("lb_certificates"), keys)
	cert := lbcerttest.New(t, lbcerttest.RSA(t, 2048), time.Now().Add(72*time.Hour), "www.example.org")
	upload, _ := json.Marshal(map[string]string{"name": "www", "certificate": cert.Chain, "privateKey": cert.Key})
	tid, bid := requestBuild(t, f, key, "app")
	var doc map[string]any
	if _, err := f.db.C("sandbox_templates").Get(ctx, tid, &doc); err != nil {
		t.Fatal(err)
	}
	b := doc["builds"].([]any)[0].(map[string]any)
	b["status"], b["image"], b["finishedAt"] = sandbox.BuildReady, "192.0.2.226/t/pa/"+tid+"@sha256:"+strings.Repeat("a", 64), time.Now().UTC()
	doc["tags"] = map[string]any{"default": bid}
	if _, err := f.db.C("sandbox_templates").Replace(ctx, tid, doc); err != nil {
		t.Fatal(err)
	}
	count := func(table string) int64 {
		t.Helper()
		n, err := f.db.C(table).Count(ctx, pgdoc.M{"projectId": "pa"})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	tries := map[string]func() (int, string){
		"certificate": func() (int, string) { return f.do(sbxA, http.MethodPost, "/project/pa/certificates", string(upload)) },
		"sandbox key": func() (int, string) {
			return f.do(sbxA, http.MethodPost, "/project/pa/sandbox-api-keys", `{"name":"late"}`)
		},
		"image warming": func() (int, string) { return f.e2b(key, http.MethodPost, "/templates/"+tid+"/prepare", "") },
	}
	had := count("sandbox_api_keys")
	for state, status := range map[string]string{"suspended": project.StatusDisabled, "deleting": project.StatusDeleteInProgress} {
		if _, err := f.db.C("project").SetByID(ctx, "pa", pgdoc.M{"status": status}, nil); err != nil {
			t.Fatal(err)
		}
		for what, try := range tries {
			if code, body := try(); code != http.StatusConflict {
				t.Errorf("%s in a %s project: %d %s, want 409", what, state, code, body)
			}
		}
		if state == "suspended" {
			if code, body := f.e2b(key, http.MethodGet, "/templates/"+tid+"/prepare", ""); code != http.StatusOK {
				t.Errorf("read of the warming: %d %s", code, body)
			}
		}
	}
	if n, m := count("lb_certificates"), count("sandbox_api_keys"); n != 0 || m != had {
		t.Fatalf("%d certificates and %d sandbox keys stored, want 0 and %d", n, m, had)
	}
	if _, err := f.db.C("project").SetByID(ctx, "pa", pgdoc.M{"status": project.StatusEnabled}, nil); err != nil {
		t.Fatal(err)
	}
	f.setProvider(externalservice.StatusDisabled)
	if code, body := tries["image warming"](); code != http.StatusServiceUnavailable || !strings.Contains(body, "takes no new work") {
		t.Errorf("image warming on a DISABLED provider: %d %s, want 503", code, body)
	}
	f.setProvider(externalservice.StatusPublic)
	for what, try := range tries {
		if code, body := try(); code != http.StatusOK {
			t.Errorf("%s in an active project: %d %s", what, code, body)
		}
	}
}

// refusedAssembly: the cluster refuses the pod that assembles a snapshot.
type refusedAssembly struct{ *pauseCluster }

func (c refusedAssembly) ApplyCore(ctx context.Context, plural string, obj map[string]any) error {
	if plural == "pods" {
		return &kamajik8s.APIError{Status: http.StatusForbidden, Message: `pods is forbidden: User "system:serviceaccount:ns:name" cannot create`}
	}
	return c.pauseCluster.ApplyCore(ctx, plural, obj)
}

// A named snapshot that is taken again and fails keeps its record: its reason, over the E2B API and in the console, is
// a public text, not the cluster's answer.
func TestSnapshotFailureReasonIsPublic(t *testing.T) {
	ctx := context.Background()
	f, pc, key, _ := newPauseFixture(t)
	id := f.e2bCreate(key)
	take := func() (int, string) {
		return f.e2b(key, http.MethodPost, "/sandboxes/"+id+"/snapshots", `{"name":"keep1"}`)
	}
	if code, body := take(); code != http.StatusCreated {
		t.Fatal(code, body)
	}
	type record struct {
		ID     string                                     `json:"id"`
		Builds []struct{ BuildID, Status, Reason string } `json:"builds"`
	}
	read := func(status string) (r record) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			f.h.SyncSandboxBuilds(ctx)
			if _, err := f.db.C("sandbox_templates").FindOne(ctx, pgdoc.M{"name": "keep1"}, &r); err != nil {
				t.Fatal(err)
			}
			if n := len(r.Builds); n > 0 && r.Builds[n-1].Status == status {
				return r
			}
			if time.Now().After(deadline) {
				t.Fatalf("the snapshot is not %s: %+v", status, r)
			}
		}
	}
	read(sandbox.BuildReady)
	f.h.SetSandbox(func(es *externalservice.ExternalService) (*sandbox.Service, error) {
		return sandbox.NewWithAPI(refusedAssembly{pc}, es.SandboxConfig(), es.ID), nil
	})
	if code, body := take(); code != http.StatusServiceUnavailable {
		t.Fatalf("a refused assembly: %d %s", code, body)
	}
	r := read(sandbox.BuildError)
	last := r.Builds[len(r.Builds)-1]
	if last.Reason != "sandboxes are not available" {
		t.Errorf("stored reason %q", last.Reason)
	}
	_, status := f.e2b(key, http.MethodGet, "/templates/"+r.ID+"/builds/"+last.BuildID+"/status", "")
	_, list := f.do(sbxA, http.MethodGet, "/project/pa/sandbox-templates", "")
	for what, body := range map[string]string{"build status": status, "template list": list} {
		if !strings.Contains(body, last.BuildID) || strings.Contains(body, "serviceaccount") || strings.Contains(body, "kubernetes api") {
			t.Errorf("%s: %s", what, body)
		}
	}
}
