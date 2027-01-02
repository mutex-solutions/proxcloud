//go:build integration

package project

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

const (
	fnRegHost  = "registry.example.net"
	fnZotImage = "ghcr.io/project-zot/zot-minimal-linux-amd64:v2.1.24@sha256:d471b023e81a1654d0c8bc85034d6424a50186af06aeb4f3ea75b69cb75d6568"

	ociImage = "application/vnd.oci.image.manifest.v1+json"
	ociIndex = "application/vnd.oci.image.index.v1+json"
)

// fnRegistry is a site with a container registry: the real one, as the portal's HTTP client reaches it. Like the
// registry's front it lets a request pass only with a pass of the portal that names the repository and the action.
type fnRegistry struct {
	*fnEnv
	zot    string
	down   bool
	refuse string                    // what the registry fails on: a method, or "METHOD path", as far as it is given
	before func(method, path string) // runs ahead of each request
	asked  []string                  // "METHOD path" of each request
}

func newFnRegistry(t *testing.T) *fnRegistry {
	t.Helper()
	r := &fnRegistry{fnEnv: newFnEnv(t)}
	for try := 1; ; try++ {
		ctx, cancel := context.WithTimeout(r.ctx, 3*time.Minute)
		out, err := exec.CommandContext(ctx, "docker", "pull", "-q", fnZotImage).CombinedOutput()
		cancel()
		if err == nil {
			break
		}
		if try == 3 {
			t.Fatalf("docker pull %s: %v\n%s", fnZotImage, err, out)
		}
	}
	zot, err := testcontainers.GenericContainer(r.ctx, testcontainers.GenericContainerRequest{Started: true, ContainerRequest: testcontainers.ContainerRequest{
		Image: fnZotImage, ExposedPorts: []string{"5000/tcp"},
		Files: []testcontainers.ContainerFile{{Reader: strings.NewReader(`{"distSpecVersion":"1.1.1","storage":{"rootDirectory":"/tmp/registry","dedupe":false},"http":{"address":"0.0.0.0","port":"5000"}}`),
			ContainerFilePath: "/etc/zot/config.json", FileMode: 0o644}},
		WaitingFor: wait.ForHTTP("/livez").WithPort("5000/tcp").WithStartupTimeout(90 * time.Second),
	}})
	if zot != nil {
		t.Cleanup(func() { _ = zot.Terminate(context.Background()) })
	}
	if err == nil {
		r.zot, err = zot.PortEndpoint(r.ctx, "5000/tcp", "http")
	}
	if err != nil {
		t.Fatal(err)
	}
	_, key, _ := ed25519.GenerateKey(nil)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	secret := r.h.esSvc.EncryptSecret(map[string]any{"signingKey": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"pullKey": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))})
	if err := r.db.C("externalService").Upsert(r.ctx, "reg", &externalservice.ExternalService{ID: "reg", Type: externalservice.TypeCloud, Status: externalservice.StatusPublic, Secret: secret}); err != nil {
		t.Fatal(err)
	}
	r.opened(true)
	r.project(pgdoc.M{"services": []any{map[string]any{"serviceId": "svc"}, map[string]any{"serviceId": "reg"}}})
	r.h.SetRegistryHTTPForTest(&http.Client{Transport: r})
	r.cluster.pulls = r.pulls
	return r
}

// opened says whether the sandbox machines reach the registry.
func (r *fnRegistry) opened(functions bool) {
	r.t.Helper()
	if _, err := r.db.C("externalService").SetByID(r.ctx, "reg", pgdoc.M{"config": map[string]any{"provider": "registry", "region": "az1",
		"registry": map[string]any{"host": fnRegHost, "functions": functions}}}, nil); err != nil {
		r.t.Fatal(err)
	}
}

func (r *fnRegistry) RoundTrip(q *http.Request) (*http.Response, error) {
	r.asked = append(r.asked, q.Method+" "+q.URL.Path)
	if r.before != nil {
		r.before(q.Method, q.URL.Path)
	}
	if r.down {
		return nil, errors.New("connection refused")
	}
	answer := func(code int) (*http.Response, error) {
		return &http.Response{StatusCode: code, Header: http.Header{}, Body: http.NoBody, Request: q}, nil
	}
	if q.URL.Path == "/activity" {
		return answer(http.StatusNotFound)
	}
	if r.refuse != "" && strings.HasPrefix(q.Method+" "+q.URL.Path, r.refuse) || q.URL.Path == "/usage" {
		return answer(http.StatusServiceUnavailable)
	}
	var pass registry.Claims
	if parts := strings.Split(q.Header.Get("Authorization"), "."); len(parts) == 3 {
		raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
		_ = json.Unmarshal(raw, &pass)
	}
	action := map[string]string{http.MethodPut: "push", http.MethodDelete: "delete"}[q.Method]
	if action == "" {
		action = "pull"
	}
	repo := strings.TrimPrefix(q.URL.Path, "/v2/")
	for _, end := range []string{"/manifests/", "/blobs/", "/tags/"} {
		repo, _, _ = strings.Cut(repo, end)
	}
	if q.URL.Host != fnRegHost || pass.Portal.Kind != registry.KindPortal || pass.Audience != fnRegHost ||
		!slices.ContainsFunc(pass.Access, func(a registry.Access) bool { return a.Name == repo && slices.Contains(a.Actions, action) }) {
		return answer(http.StatusUnauthorized)
	}
	q = q.Clone(q.Context())
	q.URL.Scheme, q.URL.Host, _ = strings.Cut(r.zot, "://")
	return http.DefaultTransport.RoundTrip(q)
}

// pulls is the machine's pull: the token service takes the login for the image's repository, and the registry has it.
func (r *fnRegistry) pulls(image, user, password string) bool {
	name, digest, _ := strings.Cut(strings.TrimPrefix(image, fnRegHost+"/"), "@")
	repo, tag, _ := strings.Cut(name, ":")
	q := httptest.NewRequest(http.MethodGet, "/internal/registry/token?"+url.Values{"service": {fnRegHost}, "scope": {"repository:" + repo + ":pull"}}.Encode(), nil)
	q.SetBasicAuth(user, password)
	w := httptest.NewRecorder()
	r.router.ServeHTTP(w, q)
	if digest == "" {
		digest = tag
	}
	return w.Code == http.StatusOK && r.digest(repo, digest) != ""
}

// send asks the registry itself.
func (r *fnRegistry) send(method, path, kind string, body []byte) (int, http.Header) {
	r.t.Helper()
	if !strings.HasPrefix(path, "http") {
		path = r.zot + path
	}
	q, _ := http.NewRequest(method, path, bytes.NewReader(body))
	q.Header.Set("Content-Type", kind)
	q.Header.Set("Accept", ociImage+", "+ociIndex)
	res, err := http.DefaultClient.Do(q)
	if err != nil {
		r.t.Fatal(err)
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, res.Body)
	return res.StatusCode, res.Header
}

// digest is what ref names in the registry, "" when it is not there.
func (r *fnRegistry) digest(repo, ref string) string {
	code, h := r.send(http.MethodHead, "/v2/"+repo+"/manifests/"+ref, "", nil)
	if code != http.StatusOK {
		return ""
	}
	return h.Get("Docker-Content-Digest")
}

func (r *fnRegistry) manifest(repo, tag, kind, body string) string {
	r.t.Helper()
	if code, _ := r.send(http.MethodPut, "/v2/"+repo+"/manifests/"+tag, kind, []byte(body)); code != http.StatusCreated {
		r.t.Fatalf("push %s:%s: %d", repo, tag, code)
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(body)))
}

// push puts an image that holds what under a tag and answers its digest.
func (r *fnRegistry) push(repo, tag, what string) string {
	r.t.Helper()
	blob := []byte(fmt.Sprintf(`{"architecture":"amd64","os":"linux","what":%q}`, what))
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(blob))
	_, h := r.send(http.MethodPost, "/v2/"+repo+"/blobs/uploads/", "", nil)
	at := h.Get("Location")
	if !strings.HasPrefix(at, "http") {
		at = r.zot + at
	}
	if code, _ := r.send(http.MethodPut, at+"?digest="+url.QueryEscape(digest), "application/octet-stream", blob); code != http.StatusCreated {
		r.t.Fatalf("upload to %s: %d", repo, code)
	}
	return r.manifest(repo, tag, ociImage, fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[]}`, ociImage, digest, len(blob)))
}

// pin is what the deployment's own tag names, "" without one.
func (r *fnRegistry) pin(dep functionDeployment) string {
	_, path, _ := strings.Cut(dep.Image, "/")
	repo, _, _ := strings.Cut(path, ":")
	return r.digest(repo, "proxcloud-"+dep.ID)
}

// patch updates the function and settles the rollout.
func (r *fnRegistry) patch(id, body string) {
	r.t.Helper()
	if code, out := r.raw("owner-p", "PATCH", "/project/p/functions/"+id, body); code != 200 || !r.settle(id, false) {
		r.t.Fatalf("patch %s: %d %s", body, code, out)
	}
}

func (r *fnRegistry) pod(id string) (secrets, policy string) {
	spec := mapAt(r.cluster.get("fn-p", id), "spec", "template", "spec")
	b, _ := json.Marshal(spec["imagePullSecrets"])
	return string(b), spec["containers"].([]any)[0].(map[string]any)["imagePullPolicy"].(string)
}

// A function runs an image of its project's registry: the tag becomes the digest it names once, the platform's login
// pulls it, and a tag of the deployment's own keeps it for as long as the deployment is on record.
func TestFunctionOwnRegistryImage(t *testing.T) {
	r := newFnRegistry(t)
	base := "/project/p/functions"
	one := r.push("p/app", "v1", "1")
	r.push("foreign/app", "v1", "2")

	refused := func(what, method, path, body string, code int, words string) {
		t.Helper()
		if got, out := r.raw("owner-p", method, path, body); got != code || !strings.Contains(out, words) {
			t.Errorf("%s: %d %s, want %d %q", what, got, out, code, words)
		}
	}
	create := func(image, more string) string {
		return `{"name":"api","image":"` + image + `"` + more + `}`
	}
	own := fnRegHost + "/p/app"
	refused("another project's image", "POST", base, create(fnRegHost+"/foreign/app:v1", ""), 400, "its own project only: "+fnRegHost+"/p/")
	refused("another project's image, the host written otherwise", "POST", base, create("Registry.Example.net:443/foreign/app:v1", ""), 400, "its own project only")
	refused("another project's image with credentials", "POST", base, create(fnRegHost+"/foreign/app:v1", `,"registryAuth":{"username":"a","password":"b"}`), 400, "its own project only")
	refused("credentials for an own image", "POST", base, create(own+":v1", `,"registryAuth":{"username":"a","password":"b"}`), 400, "registryAuth: leave it out")
	refused("a tag that is not there", "POST", base, create(own+":v9", ""), 400, "has no app v9")
	refused("a digest that is not there", "POST", base, create(own+"@sha256:"+strings.Repeat("0", 64), ""), 400, "has no app sha256:")
	refused("a digest that is none", "POST", base, create(own+"@sha256:00", ""), 400, "64 hex digits")
	r.push("p/app", "latest", "latest")
	refused("a tag and an empty digest", "POST", base, create(own+":v1@", ""), 400, "64 hex digits")
	refused("an empty digest", "POST", base, create(own+"@", ""), 400, "64 hex digits")
	r.project(pgdoc.M{"services": []any{map[string]any{"serviceId": "svc"}}})
	refused("a project without the registry", "POST", base, create(own+":v1", ""), 400, "this project has no container registry")
	r.project(pgdoc.M{"services": []any{map[string]any{"serviceId": "svc"}, map[string]any{"serviceId": "reg"}}})
	refused("a tag that is none", "POST", base, create(own+":v1:x@"+one, ""), 400, "image must be")
	r.opened(false)
	refused("the machines do not reach the registry", "POST", base, create(own+":v1", ""), 409, "cannot reach the container registry")
	r.opened(true)
	r.down = true
	refused("the registry is away", "POST", base, create(own+":v1", ""), 503, "does not answer")
	r.down = false
	if n := len(r.records()); n != 0 {
		t.Fatalf("%d functions after the refusals", n)
	}

	r.asked = nil
	id := r.create(create("Registry.Example.net:443/p/app:v1", "")) // the same registry, as it is not written in a record
	image := own + ":v1@" + one
	r.push("p/app", "v1", "moved") // before anything ran
	if !r.settle(id, false) {
		t.Fatal("not settled")
	}
	fn, dep := r.fn(id), r.deployments(id)[0]
	if fn.Image != image || dep.Image != image || dep.State != depActive || dep.RegistryID != "reg" || fn.RegistryAuth != nil || depImage(r.cluster.get("fn-p", id)) != image {
		t.Fatalf("function %+v, deployment %+v", fn.Spec, dep)
	}
	if secrets, policy := r.pod(id); secrets != `[{"name":"`+id+`-platform-registry"}]` || policy != "IfNotPresent" {
		t.Fatalf("pull secrets %s, policy %s", secrets, policy)
	}
	if r.pin(dep) != one {
		t.Fatalf("the deployment's tag names %q, want %s", r.pin(dep), one)
	}
	if heads := slices.DeleteFunc(slices.Clone(r.asked), func(q string) bool { return q != "HEAD /v2/p/app/manifests/v1" }); len(heads) != 1 {
		t.Fatalf("the tag was read %d times: %v", len(heads), r.asked)
	}

	// Another change keeps the image, although its tag has moved, and the deployment before it can be gone back to.
	r.patch(id, `{"image":"`+image+`","env":{"A":"1"}}`)
	index := r.manifest("p/app", "v1", ociIndex, fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"manifests":[{"mediaType":%q,"digest":%q,"size":%d}]}`, ociIndex, ociImage, one, r.size("p/app", one)))
	r.patch(id, `{"image":"`+own+`:v1"}`)
	deps := r.deployments(id)
	if deps[1].Image != image || deps[0].Image != own+":v1@"+index || r.pin(deps[0]) != index || r.pin(deps[1]) != one {
		t.Fatalf("deployments %+v, tags %s and %s", deps, r.pin(deps[0]), r.pin(deps[1]))
	}
	if code, out := r.raw("owner-p", "PATCH", base+"/"+id, `{"image":"`+own+`:v1"}`); code != 200 || len(r.deployments(id)) != len(deps) {
		t.Fatalf("the same image again is no deployment: %d %s", code, out)
	}
	if code, out := r.raw("owner-p", "POST", base+"/"+id+"/rollback", `{"deploymentId":"`+dep.ID+`"}`); code != 200 || !r.settle(id, false) {
		t.Fatalf("rollback: %d %s", code, out)
	}
	if back := r.deployments(id)[0]; back.State != depActive || back.Image != image || back.RollbackOf != dep.Seq || r.pin(back) != one {
		t.Fatalf("the rollback: %+v, its tag names %s", back, r.pin(back))
	}

	// The registry away: no deployment, and what serves goes on. A deployment that failed keeps nothing.
	r.down = true
	refused("a deployment while the registry is away", "PATCH", base+"/"+id, `{"env":{"A":"2"}}`, 503, "does not answer")
	r.down = false
	if fn, last := r.fn(id), r.deployments(id)[0]; fn.DeployingID != "" || fn.Env["A"] != "" || !strings.Contains(fn.LastError, "container registry does not answer") || last.State != depFailed {
		t.Fatalf("after a deployment that could not be kept: %+v, %+v", fn, last)
	}
	r.cluster.crashing = map[string]bool{id: true}
	if code, out := r.raw("owner-p", "PATCH", base+"/"+id, `{"env":{"A":"3"}}`); code != 200 || r.pin(r.deployments(id)[0]) != one {
		t.Fatalf("patch: %d %s", code, out)
	}
	r.cluster.crashing = nil
	if r.cluster.failOnce = nil; !r.settle(id, true) {
		t.Fatal("not settled")
	}

	// Ten deployments are kept. The tag of an older one goes first and then its record, which stays, unseen, for as long
	// as the registry fails.
	oldest := r.deployments(id)
	oldest = oldest[len(oldest)-2:]
	r.refuse = http.MethodDelete
	for n := len(r.deployments(id)); n < keepDeployments+2; n++ {
		r.patch(id, fmt.Sprintf(`{"env":{"N":"%d"}}`, n))
	}
	stored := func(d functionDeployment) bool {
		t.Helper()
		found, err := r.h.fnDeps.Exists(r.ctx, pgdoc.M{"_id": d.ID})
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	r.h.SyncRegistryUsage(r.ctx)
	_, list := r.raw("owner-p", "GET", base+"/"+id+"/deployments", "")
	for _, d := range oldest {
		if !stored(d) || r.pin(d) == "" || strings.Contains(list, d.ID) {
			t.Fatalf("deployment %d while the registry fails: stored %v, tag %q, shown %v", d.Seq, stored(d), r.pin(d), strings.Contains(list, d.ID))
		}
		refused("a rollback to a deployment that is no longer listed", "POST", base+"/"+id+"/rollback", `{"deploymentId":"`+d.ID+`"}`, 404, "deployment not found")
	}
	r.refuse = ""
	r.h.SyncRegistryUsage(r.ctx)
	for _, d := range oldest {
		if stored(d) || r.pin(d) != "" {
			t.Fatalf("deployment %d after the job: stored %v, tag %q", d.Seq, stored(d), r.pin(d))
		}
		refused("a rollback to a deployment that is gone", "POST", base+"/"+id+"/rollback", `{"deploymentId":"`+d.ID+`"}`, 404, "deployment not found")
	}
	for _, d := range r.deployments(id) {
		if (r.pin(d) == "") != (d.State == depFailed) {
			t.Fatalf("deployment %d of the ten is %s and has the tag %q", d.Seq, d.State, r.pin(d))
		}
	}

	// A function from before the site had this registry can still be changed, and is lent no login.
	old := r.fn(id)
	r.set(map[string]any{"maxFunctions": 5})
	legacy := r.ready(`{"name":"legacy","image":"other.example/foreign/app:v1"}`)
	if _, err := r.h.fns.SetByID(r.ctx, legacy, pgdoc.M{"image": fnRegHost + "/foreign/app:v1"}, nil); err != nil {
		t.Fatal(err)
	}
	if code, out := r.raw("owner-p", "PATCH", base+"/"+legacy, `{"idleSeconds":600}`); code != 200 || r.fn(legacy).IdleSeconds != 600 {
		t.Fatalf("a setting of a function from before: %d %s", code, out)
	}
	if l, err := r.h.functionLogin(r.ctx, &old, fnRegHost+"/foreign/app:v1"); l != nil || err != nil {
		t.Fatalf("a login for another project's image: %v %v", l, err)
	}
	if code, _ := r.raw("owner-p", "DELETE", base+"/"+legacy, ""); code != 202 {
		t.Fatalf("delete: %d", code)
	}

	// The function goes at once, its tags when the registry takes it.
	last := r.deployments(id)
	if code, _ := r.raw("owner-p", "DELETE", base+"/"+id, ""); code != 202 || len(r.records()) != 0 {
		t.Fatalf("delete: %d, functions %v", code, r.records())
	}
	if user := "fn." + id; r.pulls(image, user, r.password(id)) {
		t.Fatal("the login of a deleted function still pulls")
	}
	r.h.SyncRegistryUsage(r.ctx)
	for _, d := range last {
		if stored(d) || r.pin(d) != "" {
			t.Fatalf("deployment %d of a deleted function: stored %v, tag %q", d.Seq, stored(d), r.pin(d))
		}
	}
}

func (r *fnRegistry) size(repo, digest string) int64 {
	_, h := r.send(http.MethodHead, "/v2/"+repo+"/manifests/"+digest, "", nil)
	var n int64
	_, _ = fmt.Sscan(h.Get("Content-Length"), &n)
	return n
}

// password is the function's as it stands in its pull Secret, or stood: it is derived, so it never changes.
func (r *fnRegistry) password(id string) string {
	r.t.Helper()
	l, err := r.h.functionLogin(r.ctx, &functionDoc{ID: id, ProjectID: "p"}, fnRegHost+"/p/app:v1")
	if err != nil || l == nil {
		r.t.Fatalf("login: %v %v", l, err)
	}
	return l.Password
}

// Nothing of a deployment is applied before its image is kept, also when the portal ends on the way: the deploy sync
// goes through the same step.
func TestFunctionOwnRegistryImageSurvivesRestart(t *testing.T) {
	r := newFnRegistry(t)
	one := r.push("p/app", "v1", "1")
	two := r.push("p/app", "v2", "2")
	id := r.ready(`{"name":"api","image":"` + fnRegHost + `/p/app:v1"}`)
	path := "/project/p/functions/" + id
	for what, c := range map[string]struct {
		image, digest string
		die           func(func())
		pinned        bool
	}{
		"between the record and the tag": {"v2", two, func(f func()) {
			r.before = func(method, _ string) {
				if method == http.MethodPut {
					r.before = nil
					panic(errPortalDied)
				}
			}
			defer func() {
				if e := recover(); e != errPortalDied {
					t.Fatalf("the portal did not end: %v", e)
				}
			}()
			f()
		}, false},
		"between the tag and the apply": {"v1", one, func(f func()) { r.dies("ApplyCR", f) }, true},
	} {
		c.die(func() {
			r.call("owner-p", "PATCH", path, `{"image":"`+fnRegHost+`/p/app:`+c.image+`","env":{"WHAT":"`+what+`"}}`)
		})
		dep := r.deployments(id)[0]
		if dep.State != depDeploying || (r.pin(dep) != "") != c.pinned || strings.Contains(depImage(r.cluster.get("fn-p", id)), dep.Image) && r.fn(id).Image != dep.Image {
			t.Fatalf("%s: deployment %+v, tag %q", what, dep, r.pin(dep))
		}
		r.backstop(id)
		r.backstop(id)
		if dep = r.deployments(id)[0]; dep.State != depActive || r.pin(dep) != c.digest || depImage(r.cluster.get("fn-p", id)) != dep.Image {
			t.Fatalf("%s, after the sync: deployment %+v, tag %q", what, dep, r.pin(dep))
		}
	}
	// The platform's own tag is on record as a push that may still end, and a deletion that began gets none, whatever its
	// caller read before.
	var p Project
	if _, err := r.db.C("project").Get(r.ctx, "p", &p); err != nil || p.RegistryPushesUntil == nil || time.Until(*p.RegistryPushesUntil) < registryDrain-time.Minute {
		t.Fatalf("the tag of a deployment is not on record: %v %v", p.RegistryPushesUntil, err)
	}
	if _, err := r.db.C("project").SetByID(r.ctx, "p", pgdoc.M{"status": StatusDeleteInProgress}, []string{"registryPushesUntil"}); err != nil {
		t.Fatal(err)
	}
	p.RegistryPushesUntil = nil
	if err := r.h.notePushRight(r.ctx, &p); !errors.Is(err, ErrProjectDeleting) {
		t.Fatalf("a right to push after the deletion began: %v", err)
	}
	if _, err := r.db.C("project").SetByID(r.ctx, "p", pgdoc.M{"status": p.Status}, nil); err != nil {
		t.Fatal(err)
	}
	// A deployment that was settled or forgotten meanwhile gets no tag that nobody would take away again.
	for _, set := range []pgdoc.M{{"state": depFailed}, {"state": depDeploying, "unpin": true}} {
		dep := functionDeployment{ID: pgdoc.NewID(), FunctionID: "fn-gone", ProjectID: "p", RegistryID: "reg", State: depDeploying, Snapshot: function.Snapshot{Image: fnRegHost + "/p/app:v1@" + one}}
		if err := r.h.fnDeps.Upsert(r.ctx, dep.ID, &dep); err != nil {
			t.Fatal(err)
		}
		if _, err := r.h.fnDeps.SetByID(r.ctx, dep.ID, set, nil); err != nil {
			t.Fatal(err)
		}
		if err := r.h.ensurePin(r.ctx, &dep); !errors.Is(err, function.ErrNotFound) || r.pin(dep) != "" {
			t.Fatalf("a deployment with %v: %v, tag %q", set, err, r.pin(dep))
		}
	}
}

// From the customer's login to the platform's and back: the serving deployment keeps the login it pulls with until the
// new one serves, and gets it back when that fails.
func TestFunctionChangeOfRegistryLogin(t *testing.T) {
	r := newFnRegistry(t)
	r.push("p/app", "v1", "1")
	r.cluster.registry = map[string]string{"private.example": "right"}
	const auth = `{"username":"bot","password":"right"}`
	own := fnRegHost + "/p/app:v1"
	id := r.ready(`{"name":"api","image":"private.example/acme/api:1","registryAuth":` + auth + `}`)
	path := "/project/p/functions/" + id
	external := r.deployments(id)[0]
	customers := func() bool {
		_, v := r.cluster.secret("fn-p", id+"-registry")
		return strings.Contains(v[".dockerconfigjson"], "right")
	}
	call := func(what, method, path, body string, code int, words string) {
		t.Helper()
		if got, out := r.raw("owner-p", method, path, body); got != code || !strings.Contains(out, words) {
			t.Fatalf("%s: %d %s, want %d %q", what, got, out, code, words)
		}
	}
	serves := func(what, image, version string, secret bool) {
		t.Helper()
		if fn := r.fn(id); fn.DeployingID != "" || !strings.HasPrefix(fn.Image, image) || registryVersion(fn.RegistryAuth) != version || (fn.RegistryPassword != nil) != (version != "") ||
			customers() != secret || !strings.HasPrefix(depImage(r.cluster.get("fn-p", id)), image) || r.cluster.get("fn-p", id)["status"].(map[string]any)["readyReplicas"] != float64(1) {
			t.Fatalf("%s: function %+v, credentials %+v, the customer's Secret has them: %v", what, fn.Spec, fn.RegistryAuth, customers())
		}
	}
	v1 := external.RegistryAuth.Version

	// To an own image, which fails.
	r.cluster.crashing = map[string]bool{id: true}
	call("to an own image", "PATCH", path, `{"image":"`+own+`"}`, 200, "")
	if fn := r.fn(id); !customers() || fn.RegistryAuth == nil || fn.RegistryPassword == nil || r.deployments(id)[0].RegistryAuth != nil {
		t.Fatalf("during the rollout: %+v, the customer's Secret has its login: %v", fn, customers())
	}
	r.cluster.crashing = nil
	call("the credentials for it", "PATCH", path, `{"image":"`+own+`","registryAuth":`+auth+`}`, 400, "registryAuth: leave it out")
	r.mark(id, "status", map[string]any{"replicas": float64(1), "conditions": []any{map[string]any{"type": "Progressing", "status": "False", "reason": "ProgressDeadlineExceeded"}}})
	if !r.settle(id, true) {
		t.Fatal("not settled")
	}
	serves("after the failure", "private.example/", v1, true)
	r.h.SyncRegistryUsage(r.ctx)
	if dep := r.deployments(id)[0]; dep.State != depFailed || r.pin(dep) != "" {
		t.Fatalf("the failed deployment %+v keeps %q", dep, r.pin(dep))
	}

	// To an own image, which works. The cluster fails to empty the Secret: it is tried again before the claim goes.
	call("to an own image", "PATCH", path, `{"image":"`+own+`"}`, 200, "")
	r.cluster.failOnce = map[string]error{"MergePatchCore": &kamajik8s.APIError{Status: http.StatusServiceUnavailable}}
	r.settle(id, false)
	if fn := r.fn(id); fn.DeployingID == "" || fn.RegistryAuth == nil || !customers() {
		t.Fatalf("released with the customer's login on the cluster: %+v", fn)
	}
	r.backstop(id)
	serves("after the success", own, "", false)
	platform := r.deployments(id)[0]

	// Back to the external one: its credentials are gone.
	back := `{"deploymentId":"` + external.ID + `"`
	call("rollback without credentials", "POST", path+"/rollback", back+`}`, 400, "private.example with credentials that are not kept")
	call("rollback with credentials", "POST", path+"/rollback", back+`,"registryAuth":`+auth+`}`, 200, "")
	r.settle(id, false)
	v2 := registryVersion(r.fn(id).RegistryAuth)
	if v2 == "" || v2 == v1 {
		t.Fatalf("version %q after %q", v2, v1)
	}
	serves("after the rollback", "private.example/", v2, true)

	// And to the own one, with credentials for another registry on record.
	back = `{"deploymentId":"` + platform.ID + `"`
	call("rollback to an own image with credentials", "POST", path+"/rollback", back+`,"registryAuth":`+auth+`}`, 400, "registryAuth: leave it out")
	call("rollback to an own image", "POST", path+"/rollback", back+`}`, 200, "")
	if !customers() {
		t.Fatal("the serving deployment has lost its login during the rollout")
	}
	r.settle(id, false)
	serves("after the rollback to an own image", own, "", false)
	call("rollback with null", "POST", path+"/rollback", `{"deploymentId":"`+external.ID+`","registryAuth":null}`, 200, "")
	r.settle(id, true)

	// From a public image that rollback needs nothing said, as before: no image of the project's own took the login away.
	r.cluster.registry = nil
	r.patch(id, `{"image":"nginx:1"}`)
	call("rollback from a public image", "POST", path+"/rollback", `{"deploymentId":"`+external.ID+`"}`, 200, "")
}

// charged is the size in vCPU that the meter reads for the function now.
func (r *fnRegistry) charged(id string) any {
	r.t.Helper()
	rs, err := billingresource.NewFunctionProvider().GetBillingInformation(r.ctx, billingapi.BillingContext{}, r.row(id))
	if err != nil || len(rs) != 1 || rs[0].NotEligibleForBilling {
		r.t.Fatalf("the meter reads %+v: %v", rs, err)
	}
	return rs[0].Values["vcpus"]
}

// The larger of the two sizes is billed while both may run: not before the image is kept, when nothing of the new
// deployment was applied, nor once the new one serves, however long the rest takes. The quota holds the larger one all along.
func TestFunctionOwnRegistryBilledSize(t *testing.T) {
	r := newFnRegistry(t)
	r.push("p/app", "v1", "1")
	r.cluster.registry = map[string]string{"private.example": "right"}
	id := r.ready(`{"name":"api","image":"private.example/acme/api:1","cpuMillis":1000,"registryAuth":{"username":"bot","password":"right"}}`)
	path := "/project/p/functions/" + id
	size := func(when string, charged, held float64) {
		t.Helper()
		u, err := r.h.functionUsage(r.ctx, "p", "svc", "")
		if got := r.charged(id); err != nil || got != charged || u.CPUMillis != int(held*1000) {
			t.Fatalf("%s: %v vCPU charged, %d m held (%v), want %v and %v", when, got, u.CPUMillis, err, charged, held)
		}
	}
	own := `{"image":"` + fnRegHost + `/p/app:v1","cpuMillis":`
	puts := 0
	r.before = func(method, _ string) {
		if method == http.MethodPut {
			puts++
			r.h.reconcileFunctions(r.ctx, time.Now().UTC())
			size("while the image is being kept", 1, 2)
			if _, list := r.raw("owner-p", "GET", path+"/deployments", ""); strings.Contains(list, "pinning") {
				t.Errorf("the list shows a mark of the portal's own: %s", list)
			}
		}
	}
	r.refuse = http.MethodPut
	if code, out := r.raw("owner-p", "PATCH", path, own+`2000}`); code != 503 || puts != 1 {
		t.Fatalf("a deployment that cannot be kept: %d %s, %d tries", code, out, puts)
	}
	size("after it", 1, 1)
	r.refuse = ""
	if code, out := r.raw("owner-p", "PATCH", path, own+`2000}`); code != 200 || puts != 2 {
		t.Fatalf("a larger size: %d %s", code, out)
	}
	size("while both run", 2, 2)
	r.mark(id, "status", map[string]any{"replicas": float64(1), "conditions": []any{map[string]any{"type": "Progressing", "status": "False", "reason": "ProgressDeadlineExceeded"}}})
	r.settle(id, true)
	size("after it failed", 1, 1)

	r.before = nil
	if code, out := r.raw("owner-p", "PATCH", path, own+`250}`); code != 200 {
		t.Fatalf("a smaller size: %d %s", code, out)
	}
	size("while both run, the new one smaller", 1, 1)
	r.cluster.failOnce = map[string]error{"MergePatchCore": &kamajik8s.APIError{Status: http.StatusServiceUnavailable}}
	r.settle(id, false)
	if r.fn(id).DeployingID == "" {
		t.Fatal("the claim is gone with the customer's login on the cluster")
	}
	size("once the new one serves, with the claim still held", 0.25, 1)
	r.sync()
	size("after the sync", 0.25, 1)
	r.backstop(id)
	size("after the claim", 0.25, 0.25)
}

// Two callers can end the same deployment (its poller and the deploy sync). One that is late does nothing to the
// function's next deployment.
func TestFunctionDeploymentFinishedByOne(t *testing.T) {
	r := newFnRegistry(t)
	r.push("p/app", "v1", "1")
	r.cluster.registry = map[string]string{"private.example": "right"}
	external := func(tag, password string) string {
		return `"image":"private.example/acme/api:` + tag + `","registryAuth":{"username":"bot","password":"` + password + `"}`
	}
	id := r.ready(`{"name":"api",` + external("1", "right") + `}`)
	path := "/project/p/functions/" + id
	if code, out := r.raw("owner-p", "PATCH", path, `{"image":"`+fnRegHost+`/p/app:v1"}`); code != 200 {
		t.Fatalf("to an own image: %d %s", code, out)
	}
	late := r.deployments(id)[0]
	other, fs := late, r.fs()
	arrived, goOn, done, ended := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	r.cluster.beforeSecretPatch = func() { close(arrived); <-goOn }
	go func() { defer close(done); r.h.settleDeployment(r.ctx, fs, &late, false) }()
	<-arrived
	go func() { defer close(ended); r.h.settleDeployment(r.ctx, fs, &other, false) }()
	r.waits(ended)
	code, _ := r.raw("owner-p", "PATCH", path, `{`+external("2", "right")+`}`)
	if code == 200 {
		r.settle(id, false)
	}
	close(goOn)
	<-done
	<-ended
	if code == 409 {
		r.patch(id, `{`+external("2", "right")+`}`)
	}
	fn, dep := r.fn(id), r.deployments(id)[0]
	_, login := r.cluster.secret("fn-p", id+"-registry")
	if code != 409 || fn.CurrentDeploymentID != dep.ID || dep.State != depActive || dep.Seq != 3 || !strings.Contains(login[".dockerconfigjson"], "right") {
		t.Fatalf("the next deployment answered %d and is %+v; the customer's Secret: %v", code, dep, login)
	}
}

// waits returns once something waits for a lock of the database, or ended is closed.
func (r *fnRegistry) waits(ended <-chan struct{}) {
	r.t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); {
		waiting := 0
		if err := r.db.Pool.QueryRow(r.ctx, "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").Scan(&waiting); err != nil {
			r.t.Fatal(err)
		}
		if waiting > 0 {
			return
		}
		select {
		case <-ended:
			return
		case <-time.After(20 * time.Millisecond):
		}
	}
	r.t.Fatal("nothing waits for a lock")
}

// A delete takes the deployment of a claim that was a moment earlier with it, and its tag. A claim that comes later finds
// no function and leaves no deployment.
func TestFunctionDeleteDuringClaim(t *testing.T) {
	r := newFnRegistry(t)
	one := r.push("p/app", "v1", "1")
	id := r.ready(`{"name":"api","image":"` + fnRegHost + `/p/app:v1"}`)
	path := "/project/p/functions/" + id
	dep := functionDeployment{ID: pgdoc.NewID(), FunctionID: id, ProjectID: "p", Seq: 2, RegistryID: "reg", State: depDeploying, Snapshot: function.Snapshot{Image: fnRegHost + "/p/app:v1@" + one}}
	r.manifestCopy("p/app", one, "proxcloud-"+dep.ID)
	deleted, code := make(chan struct{}), 0
	if err := r.db.WithTx(r.ctx, func(tc context.Context) error { // what startDeployment writes
		if won, err := r.h.fns.SetFieldsOne(tc, pgdoc.M{"_id": id, "deployingId": nil}, pgdoc.M{"deployingId": dep.ID}, nil); err != nil || !won {
			return fmt.Errorf("claim: %v %w", won, err)
		}
		if _, err := r.h.fnDeps.InsertOne(tc, &dep); err != nil {
			return err
		}
		go func() {
			defer close(deleted)
			code = consoleSessionRequest(r.router, r.ctx, "owner-p", "DELETE", path, "").Code
		}()
		r.waits(deleted)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if <-deleted; code != 202 || len(r.records()) != 0 {
		t.Fatalf("delete: %d, functions %v", code, r.records())
	}
	r.h.SyncRegistryUsage(r.ctx)
	if left := r.deployments(id); len(left) != 0 || r.pin(dep) != "" {
		t.Fatalf("a deleted function leaves %+v, tag %q", left, r.pin(dep))
	}

	// The claim that comes second.
	id = r.ready(`{"name":"api","image":"` + fnRegHost + `/p/app:v1"}`)
	fn := r.fn(id)
	if code, _ := r.raw("owner-p", "DELETE", "/project/p/functions/"+id, ""); code != 202 {
		t.Fatalf("delete: %d", code)
	}
	snap := fn.Snapshot
	snap.Env = map[string]string{"A": "1"}
	if err := r.h.startDeployment(r.ctx, r.fs(), &fn, snap, 0, nil, nil, nil); !errors.Is(err, function.ErrNotFound) {
		t.Fatalf("a claim on a deleted function: %v", err)
	}
	r.h.SyncRegistryUsage(r.ctx)
	if left := r.deployments(id); len(left) != 0 {
		t.Fatalf("a claim on a deleted function leaves %+v", left)
	}
}

// manifestCopy puts tag on the image with this digest, as a deployment's own tag is put.
func (r *fnRegistry) manifestCopy(repo, digest, tag string) {
	r.t.Helper()
	es, err := r.h.esSvc.Get(r.ctx, "reg")
	if err != nil {
		r.t.Fatal(err)
	}
	reg, _, err := r.h.registryClient(es, registryAccess(repo, "pull", "push"))
	if err == nil {
		err = reg.tagImage(r.ctx, repo, digest, tag)
	}
	if err != nil {
		r.t.Fatal(err)
	}
}

// Failures do not pile up, neither in the list nor in the registry: ten deployments are kept, whatever they came to, and
// the tag of a failed one is taken away by the job, for as long as that takes. The record stays in the list.
func TestFunctionFailedDeployments(t *testing.T) {
	r := newFnRegistry(t)
	one := r.push("p/app", "v1", "1")
	id := r.ready(`{"name":"api","image":"` + fnRegHost + `/p/app:v1"}`)
	path := "/project/p/functions/" + id
	serving := r.deployments(id)[0]

	r.cluster.crashing = map[string]bool{id: true}
	if code, out := r.raw("owner-p", "PATCH", path, `{"env":{"A":"1"}}`); code != 200 {
		t.Fatalf("patch: %d %s", code, out)
	}
	r.cluster.crashing = nil
	r.refuse = http.MethodDelete
	r.settle(id, true)
	failed := r.deployments(id)[0]
	r.sync()
	r.h.SyncRegistryUsage(r.ctx)
	if failed.State != depFailed || r.pin(failed) != one || r.fn(id).DeployingID != "" {
		t.Fatalf("while the registry fails: %+v, tag %q", failed, r.pin(failed))
	}
	r.refuse = ""
	r.h.SyncRegistryUsage(r.ctx)
	r.asked = nil
	r.h.SyncRegistryUsage(r.ctx)
	if again := slices.ContainsFunc(r.asked, func(q string) bool { return strings.HasPrefix(q, "DELETE ") }); again || r.pin(failed) != "" || r.pin(serving) != one {
		t.Fatalf("after the job: tags %q and %q, asked again: %v", r.pin(failed), r.pin(serving), again)
	}
	if _, list := r.raw("owner-p", "GET", path+"/deployments", ""); !strings.Contains(list, failed.ID) {
		t.Fatalf("the failed deployment is not listed: %s", list)
	}

	r.refuse = http.MethodPut
	for n := range keepDeployments + 2 {
		if code, out := r.raw("owner-p", "PATCH", path, fmt.Sprintf(`{"env":{"N":"%d"}}`, n)); code != 503 {
			t.Fatalf("patch %d: %d %s", n, code, out)
		}
	}
	r.sync()
	_, list := r.raw("owner-p", "GET", path+"/deployments", "")
	var shown struct{ Data []functionDeployment }
	if err := json.Unmarshal([]byte(list), &shown); err != nil || len(shown.Data) != keepDeployments+1 || shown.Data[keepDeployments].ID != serving.ID {
		t.Fatalf("%d deployments listed (%v), want the newest %d and the one that serves: %s", len(shown.Data), err, keepDeployments, list)
	}

	// An image that only a deployment out of the list ran is the customer's to delete.
	r.refuse = ""
	old := functionDeployment{ID: pgdoc.NewID(), FunctionID: id, ProjectID: "p", RegistryID: "reg", State: depSuperseded, Snapshot: function.Snapshot{Image: fnRegHost + "/p/old:v1@" + r.push("p/old", "v1", "2")}}
	if err := r.h.fnDeps.Upsert(r.ctx, old.ID, &old); err != nil {
		t.Fatal(err)
	}
	const tag = "/project/p/registry/tags?repository=old&tag=v1"
	if code, out := r.raw("owner-p", "DELETE", tag, ""); code != 409 {
		t.Fatalf("delete an image to roll back to: %d %s", code, out)
	}
	if _, err := r.h.fnDeps.SetByID(r.ctx, old.ID, pgdoc.M{"unpin": true}, nil); err != nil {
		t.Fatal(err)
	}
	if code, out := r.raw("owner-p", "DELETE", tag, ""); code != 200 {
		t.Fatalf("delete an image that nothing goes back to: %d %s", code, out)
	}

	// A tag that the registry never lets go holds up its own project and no other.
	mark := func(project string) functionDeployment {
		t.Helper()
		d := functionDeployment{ID: pgdoc.NewID(), FunctionID: "gone", ProjectID: project, RegistryID: "reg", Unpin: true, State: depSuperseded,
			Snapshot: function.Snapshot{Image: fnRegHost + "/" + project + "/app:v1@" + r.push(project+"/app", "v1", project)}}
		if err := r.h.fnDeps.Upsert(r.ctx, d.ID, &d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	mark("stuck")
	other := mark("free")
	r.refuse = http.MethodDelete + " /v2/stuck/"
	r.h.SyncRegistryUsage(r.ctx)
	if left := r.deployments("gone"); len(left) != 1 || left[0].ProjectID != "stuck" {
		t.Fatalf("beside a tag that stays, %s of another project is left too: %+v", other.ID, left)
	}
	r.refuse = ""

	// A registry that is no provider any more keeps no record.
	if code, _ := r.raw("owner-p", "DELETE", path, ""); code != 202 || len(r.deployments(id)) == 0 {
		t.Fatalf("delete: %d", code)
	}
	if _, err := r.db.C("externalService").DeleteByID(r.ctx, "reg"); err != nil {
		t.Fatal(err)
	}
	r.h.SyncRegistryUsage(r.ctx)
	if left := r.deployments(id); len(left) != 0 {
		t.Fatalf("without the registry's provider these stay: %+v", left)
	}
}

// A rollback whose image cannot be kept can be asked for again, also to the oldest deployment that is listed: neither its
// record nor the tag on its image is given up before another deployment follows.
func TestFunctionOwnRegistryRollbackAgain(t *testing.T) {
	r := newFnRegistry(t)
	one := r.push("p/app", "v1", "1")
	id := r.ready(`{"name":"api","image":"` + fnRegHost + `/p/app:v1"}`)
	for n := range keepDeployments {
		r.patch(id, fmt.Sprintf(`{"env":{"N":"%d"}}`, n))
	}
	deps := r.deployments(id)
	target := deps[keepDeployments-1]
	back := func() (int, string) {
		return r.raw("owner-p", "POST", "/project/p/functions/"+id+"/rollback", `{"deploymentId":"`+target.ID+`"}`)
	}
	r.refuse = http.MethodPut
	for range 2 {
		if code, out := back(); code != 503 || !strings.Contains(out, "Try again") {
			t.Fatalf("a rollback that cannot be kept: %d %s", code, out)
		}
		r.h.SyncRegistryUsage(r.ctx)
	}
	r.refuse = ""
	if r.pin(target) != one {
		t.Fatal("the job took the tag of the deployment to go back to")
	}
	if code, out := back(); code != 200 || !r.settle(id, false) || r.fn(id).Env["N"] != "0" {
		t.Fatalf("the rollback asked for again: %d %s", code, out)
	}
}

// mark sets a field of the function's Deployment, as the cluster would.
func (r *fnRegistry) mark(id, field string, v any) {
	r.cluster.mu.Lock()
	defer r.cluster.mu.Unlock()
	r.cluster.deps["fn-p/"+id][field] = v
}
