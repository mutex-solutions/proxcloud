//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/registrypins"
)

// buildCluster adds the build pods of sbx-build to the in-memory cluster.
type buildCluster struct {
	*sbxCluster
	pmu  sync.Mutex
	pods map[string]map[string]any
}

func (c *buildCluster) DeleteCore(context.Context, string, string, string) error { return nil }

func (c *buildCluster) ListPods(_ context.Context, ns, _ string) ([]map[string]any, error) {
	if ns != sandbox.BuildNamespace {
		return nil, nil
	}
	time.Sleep(150 * time.Millisecond) // a real list is a round trip to the API server
	c.pmu.Lock()
	defer c.pmu.Unlock()
	var out []map[string]any
	for _, p := range c.pods {
		out = append(out, p)
	}
	return out, nil
}
func (c *buildCluster) ApplyCore(_ context.Context, plural string, obj map[string]any) error {
	if plural == "pods" {
		c.pmu.Lock()
		defer c.pmu.Unlock()
		c.pods[obj["metadata"].(map[string]any)["name"].(string)] = obj
	}
	return nil
}
func (c *buildCluster) GetCore(ctx context.Context, plural, ns, name string) (map[string]any, error) {
	if plural == "pods" && strings.HasPrefix(ns, "sb-") {
		return c.sbxCluster.GetCore(ctx, plural, ns, name)
	}
	c.pmu.Lock()
	defer c.pmu.Unlock()
	if plural == "pods" {
		return c.pods[name], nil
	}
	return nil, nil
}

func newTemplateFixture(t *testing.T) (*sbxFixture, *buildCluster, string) {
	f, keyA, _ := newE2BFixture(t, gatesHold)
	bc := &buildCluster{sbxCluster: f.cluster, pods: map[string]map[string]any{}}
	f.h.SetSandbox(func(es *externalservice.ExternalService) (*sandbox.Service, error) {
		return sandbox.NewWithAPI(bc, es.SandboxConfig(), es.ID), nil
	})
	if _, err := f.db.C("externalService").SetByID(context.Background(), "sbx", pgdoc.M{
		"config": pgdoc.M{"provider": "sandbox", "region": "az1", "services": pgdoc.M{"sandbox": pgdoc.M{"az1": true}},
			"sandbox": pgdoc.M{"envd": true, "domain": "sbx.example.org", "templateRegistry": "192.0.2.226/t",
				"buildStorage": pgdoc.M{"endpoint": "http://192.0.2.10:9000", "bucket": "b", "region": "us-east-1"},
				"templates":    pgdoc.M{"base": pgdoc.M{"image": "base:1", "cpu": 1, "memoryGiB": 1}}}},
		"secret": pgdoc.M{"buildStorageAccessKey": "a", "buildStorageSecretKey": "s"}}, nil); err != nil {
		t.Fatal(err)
	}
	f.h.SetSandboxTemplates(f.db.C("sandbox_templates"))
	wireRuntimeCreateFixture(t, f)
	return f, bc, keyA
}

func requestBuild(t *testing.T, f *sbxFixture, key, name string) (tid, bid string) {
	t.Helper()
	code, body := f.e2b(key, http.MethodPost, "/v3/templates", `{"name":"`+name+`"}`)
	var out struct{ TemplateID, BuildID string }
	if code != http.StatusAccepted || json.Unmarshal([]byte(body), &out) != nil {
		t.Fatalf("v3/templates: %d %s", code, body)
	}
	return out.TemplateID, out.BuildID
}

// A template's ready, tagged build must survive later builds: ten more build requests (failed CI retries, or requests
// never started) must not trim away the build "default" points at. Otherwise the template stops resolving and the
// prune's live set loses its image.
func TestTemplateTaggedBuildSurvivesTrim(t *testing.T) {
	f, _, key := newTemplateFixture(t)
	tid, bid := requestBuild(t, f, key, "app")
	ctx := context.Background()
	var doc map[string]any
	if _, err := f.db.C("sandbox_templates").Get(ctx, tid, &doc); err != nil {
		t.Fatal(err)
	}
	b := doc["builds"].([]any)[0].(map[string]any)
	b["status"], b["image"] = sandbox.BuildReady, "192.0.2.226/t/pa/"+tid+"@sha256:"+strings.Repeat("a", 64)
	b["finishedAt"] = time.Now().UTC()
	doc["tags"] = map[string]any{"default": bid}
	if _, err := f.db.C("sandbox_templates").Replace(ctx, tid, doc); err != nil {
		t.Fatal(err)
	}
	if code, body := f.e2b(key, http.MethodPost, "/sandboxes", `{"templateID":"app","timeout":60}`); code != http.StatusCreated {
		t.Fatalf("before: create from app: %d %s", code, body)
	}
	for i := 0; i < 10; i++ {
		requestBuild(t, f, key, "app")
	}
	if code, body := f.e2b(key, http.MethodPost, "/sandboxes", `{"templateID":"app","timeout":60}`); code != http.StatusCreated {
		t.Fatalf("after 10 more build requests the tagged ready build is gone: %d %s", code, body)
	}
}

// Preparing a template puts its image on the sandbox nodes: a suspended project is refused, as at a create. The coverage stays readable.
func TestTemplatePrepareNeedsUsage(t *testing.T) {
	f, _, key := newTemplateFixture(t)
	tid, bid := requestBuild(t, f, key, "app")
	ctx := context.Background()
	var doc map[string]any
	if _, err := f.db.C("sandbox_templates").Get(ctx, tid, &doc); err != nil {
		t.Fatal(err)
	}
	b := doc["builds"].([]any)[0].(map[string]any)
	b["status"], b["image"] = sandbox.BuildReady, "192.0.2.226/t/pa/"+tid+"@sha256:"+strings.Repeat("a", 64)
	b["finishedAt"], doc["tags"] = time.Now().UTC(), map[string]any{"default": bid}
	if _, err := f.db.C("sandbox_templates").Replace(ctx, tid, doc); err != nil {
		t.Fatal(err)
	}
	prepare := func(method string, want int) {
		t.Helper()
		if code, body := f.e2b(key, method, "/templates/"+tid+"/prepare", ""); code != want {
			t.Fatalf("%s prepare: %d %s, want %d", method, code, body, want)
		}
	}
	prepare(http.MethodPost, http.StatusOK)
	if _, err := f.db.C("billingProfile").SetByID(ctx, "bpa", pgdoc.M{"status": billing.StatusSuspended}, nil); err != nil {
		t.Fatal(err)
	}
	prepare(http.MethodPost, http.StatusForbidden)
	prepare(http.MethodGet, http.StatusOK)
}

// maxConcurrentBuilds (2) must hold under concurrent starts, not only sequential ones: the count and the start are not
// serialised.
func TestTemplateConcurrentBuildLimit(t *testing.T) {
	f, bc, key := newTemplateFixture(t)
	type tb struct{ tid, bid string }
	var bs []tb
	for i := 0; i < 6; i++ {
		tid, bid := requestBuild(t, f, key, "app"+string(rune('a'+i)))
		bs = append(bs, tb{tid, bid})
	}
	var wg sync.WaitGroup
	for _, b := range bs {
		wg.Add(1)
		go func(b tb) {
			defer wg.Done()
			f.e2b(key, http.MethodPost, "/v2/templates/"+b.tid+"/builds/"+b.bid, `{"fromImage":"docker.io/library/alpine:3.20","steps":[]}`)
		}(b)
	}
	wg.Wait()
	bc.pmu.Lock()
	n := len(bc.pods)
	bc.pmu.Unlock()
	if n > 2 {
		t.Fatalf("%d build pods started concurrently for one project, limit is 2", n)
	}
}

type managedBuildCluster struct {
	*buildCluster
	secrets                    map[string]string
	reject, replace, failInput bool
	createTimeout, readError   bool
}

func (c *managedBuildCluster) GetSecretData(ctx context.Context, ns, name string) (map[string][]byte, error) {
	if name == "sandbox-import-worker" {
		return map[string][]byte{"image": []byte("ghcr.io/example/worker@sha256:" + strings.Repeat("d", 64))}, nil
	}
	return c.sbxCluster.GetSecretData(ctx, ns, name)
}

func (c *managedBuildCluster) GetCore(ctx context.Context, plural, ns, name string) (map[string]any, error) {
	if c.readError && plural == "pods" && ns == sandbox.BuildNamespace {
		return nil, &kamajik8s.APIError{Status: 503}
	}
	return c.buildCluster.GetCore(ctx, plural, ns, name)
}

func (c *managedBuildCluster) ListNamespaces(context.Context, string) ([]map[string]any, error) {
	return nil, nil
}
func (c *managedBuildCluster) GetCR(ctx context.Context, g, v, p, ns, name string) (map[string]any, error) {
	if name != "build-egress" {
		return c.sbxCluster.GetCR(ctx, g, v, p, ns, name)
	}
	return map[string]any{"specs": []any{
		map[string]any{"egress": []any{
			map[string]any{"toEndpoints": []any{map[string]any{"matchLabels": map[string]any{"k8s:io.kubernetes.pod.namespace": "kube-system", "k8s:k8s-app": "kube-dns"}}}, "toPorts": []any{map[string]any{"ports": []any{map[string]any{"port": "53", "protocol": "ANY"}}}}},
			map[string]any{"toCIDR": []any{"192.0.2.4/32"}, "toPorts": []any{map[string]any{"ports": []any{map[string]any{"port": "443", "protocol": "TCP"}}}}},
			map[string]any{"toEndpoints": []any{map[string]any{"matchLabels": map[string]any{"k8s:io.kubernetes.pod.namespace": "registry", "k8s:app": "proxcloud-registry"}}}, "toPorts": []any{map[string]any{"ports": []any{map[string]any{"port": "8443", "protocol": "TCP"}}}}},
		}, "egressDeny": []any{map[string]any{"toEntities": []any{"host", "remote-node", "kube-apiserver"}}, map[string]any{}}},
		map[string]any{"egress": []any{map[string]any{"toCIDRSet": []any{map[string]any{"cidr": "0.0.0.0/0", "except": []any{"192.0.2.0/24", "192.0.2.4/32", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "169.254.0.0/16"}}}}}},
	}}, nil
}
func (c *managedBuildCluster) CreateCoreUID(ctx context.Context, kind string, obj map[string]any) (string, error) {
	if c.reject {
		return "", &kamajik8s.APIError{Status: 403}
	}
	if c.createTimeout {
		return "", context.DeadlineExceeded
	}
	err := c.CreateCore(ctx, kind, obj)
	if c.replace {
		return "original-worker", err
	}
	return obj["metadata"].(map[string]any)["uid"].(string), err
}
func (c *managedBuildCluster) CreateCore(ctx context.Context, kind string, obj map[string]any) error {
	meta := obj["metadata"].(map[string]any)
	name := meta["name"].(string)
	if kind == "pods" {
		meta["uid"] = "uid-" + name
		meta["resourceVersion"] = "1"
		obj["status"] = map[string]any{"phase": "Pending"}
		return c.ApplyCore(ctx, kind, obj)
	}
	if c.failInput {
		return context.Canceled
	}
	owner := meta["ownerReferences"].([]any)[0].(map[string]any)
	if kind == "secrets" {
		c.pmu.Lock()
		defer c.pmu.Unlock()
		c.secrets[name] = owner["uid"].(string)
	}
	return nil
}
func (c *managedBuildCluster) DeleteCore(_ context.Context, kind, _, name string) error {
	if kind == "pods" {
		delete(c.pods, name)
	}
	return nil
}
func (c *managedBuildCluster) DeleteCoreUID(_ context.Context, kind, _, name, uid string) error {
	if kind != "pods" || c.pods[name] == nil {
		return nil
	}
	if c.pods[name]["metadata"].(map[string]any)["uid"] != uid {
		return fmt.Errorf("another %s has the name", kind)
	}
	delete(c.pods, name)
	return nil
}
func (c *managedBuildCluster) MergePatchCore(context.Context, string, string, string, map[string]any) error {
	return nil
}
func (c *managedBuildCluster) DeleteUnscheduledPod(_ context.Context, _, name, uid, rev string) error {
	c.pmu.Lock()
	defer c.pmu.Unlock()
	if c.pods[name] == nil || uid != "uid-"+name || rev != "1" {
		return sandbox.ErrNotFound
	}
	delete(c.pods, name)
	return nil
}
func (c *managedBuildCluster) PodLogPrefix(context.Context, string, string, string, int) (string, bool, error) {
	return "build output\n", false, nil
}

const managedProjectA = "aaaaaaaaaaaaaaaaaaaaaaaa"
const managedProjectB = "bbbbbbbbbbbbbbbbbbbbbbbb"

func newManagedBuildFixture(t *testing.T) (*sbxFixture, *managedBuildCluster, string, string) {
	r := newRegFixture(t)
	f := r.sbxFixture
	f.enableE2B()
	wireRuntimeCreateFixture(t, f)
	f.h.SetSandboxTemplates(f.db.C("sandbox_templates"))
	f.h.SetSandboxBuildPins(f.db)
	f.h.SetSandboxGates(gatesHold)
	bc := &managedBuildCluster{buildCluster: &buildCluster{sbxCluster: f.cluster, pods: map[string]map[string]any{}}, secrets: map[string]string{}}
	bc.nodes = []map[string]any{{"metadata": map[string]any{"name": "worker", "labels": sandbox.BuildNodeSelector()}, "status": map[string]any{"allocatable": map[string]any{"cpu": "4", "memory": "8Gi", "ephemeral-storage": "20Gi"}, "conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}}}
	f.h.SetSandbox(func(es *externalservice.ExternalService) (*sandbox.Service, error) {
		return sandbox.NewWithAPI(bc, es.SandboxConfig(), es.ID), nil
	})
	worker := "ghcr.io/example/worker@sha256:" + strings.Repeat("d", 64)
	mustInsert(t, f.db, "platformInstallation", pgdoc.M{"_id": "site", "status": pgdoc.M{"providers": pgdoc.M{"registry": "reg", "sandbox": "sbx"}, "sandbox": pgdoc.M{"imports": pgdoc.M{"worker": worker, "buildsReady": true}}}, "spec": pgdoc.M{"registry": pgdoc.M{"address": "192.0.2.4"}, "network": pgdoc.M{"prefix": "192.0.2.0/24"}, "sandbox": pgdoc.M{"templates": pgdoc.M{"builds": pgdoc.M{"enabled": true}}}}})
	for id, fields := range map[string]pgdoc.M{
		"reg": {"config.registry.templateSandboxId": "sbx"},
		"sbx": {"config.sandbox.mode": "shared", "config.sandbox.templateRegistry": regHost + "/t", "config.sandbox.templateRegistryId": "reg", "config.sandbox.importWorkerImage": worker, "config.sandbox.templates.base.image": "ghcr.io/example/base:v1@sha256:" + strings.Repeat("e", 64)},
	} {
		fields["config.platformInstallationId"] = "site"
		if ok, err := f.db.C("externalService").SetByID(t.Context(), id, fields, nil); err != nil || !ok {
			t.Fatal(err)
		}
	}
	// The managed template policy requires real project IDs, not fixture aliases.
	for short, id := range map[string]string{"pa": managedProjectA, "pb": managedProjectB} {
		var doc pgdoc.M
		if ok, err := f.db.C("project").Get(t.Context(), short, &doc); err != nil || !ok {
			t.Fatal(err)
		}
		doc["_id"] = id
		mustInsert(t, f.db, "project", doc)
	}
	return f, bc, f.mintKey(sbxA, managedProjectA), f.mintKey(sbxB, managedProjectB)
}

func TestManagedRunFirstBuildAndChild(t *testing.T) {
	f, bc, key, _ := newManagedBuildFixture(t)
	const root = "/project/" + managedProjectA + "/sandbox-templates"
	const recipe = `{"name":"first","steps":[{"type":"RUN","args":["echo ready"]}]}`
	if code, body := f.do(sbxA, "GET", root+"/capabilities?serviceId=sbx", ""); code != 200 || !strings.Contains(body, `"buildEnabled":true`) || !strings.Contains(body, `"importEnabled":false`) || !strings.Contains(body, `"snapshotCaptureEnabled":false`) {
		t.Fatalf("capabilities: %d %s", code, body)
	}
	if code, _ := f.do(sbxA, "POST", root+"/builds?serviceId=reg", recipe); code != 400 {
		t.Fatal("wrong service accepted", code)
	}
	for args, want := range map[string]string{`["id","a b"]`: "invalid user", `["id","root\nFROM scratch"]`: "invalid user", `["  "]`: "command is required"} {
		bad := `{"name":"first","steps":[{"type":"RUN","args":` + args + `}]}`
		if code, body := f.do(sbxA, "POST", root+"/builds?serviceId=sbx", bad); code != 400 || !strings.Contains(body, want) {
			t.Fatalf("RUN %s: %d %s", args, code, body)
		}
	}
	code, body := f.do(sbxA, "POST", root+"/builds?serviceId=sbx", recipe)
	var response struct {
		Data struct{ TemplateID, BuildID string }
	}
	if code != 202 || json.Unmarshal([]byte(body), &response) != nil {
		t.Fatalf("first build: %d %s", code, body)
	}
	id, b := response.Data.TemplateID, response.Data.BuildID
	if code, _ := f.do(sbxA, "POST", root+"/builds?serviceId=sbx", recipe); code != 409 {
		t.Fatal("overwrote existing template", code)
	}
	if code, body := f.do(sbxA, "POST", root+"/"+id+"/builds", strings.Replace(recipe, "first", "early", 1)); code != 400 || !strings.Contains(body, "has no ready build") {
		t.Fatalf("build on a template that is not ready: %d %s", code, body)
	}
	if len(bc.secrets) != 1 || bc.secrets["build-"+b+"-push"] != "uid-build-"+b {
		t.Fatalf("wrong public-base secrets: %v", bc.secrets)
	}
	status := func(id, b string) string {
		code, body := f.e2b(key, "GET", "/templates/"+id+"/builds/"+b+"/status", "")
		if code != 200 {
			t.Fatalf("status: %d %s", code, body)
		}
		return body
	}
	bc.pods["build-"+b]["status"] = map[string]any{"phase": "Succeeded", "containerStatuses": []any{map[string]any{"name": "push", "state": map[string]any{"terminated": map[string]any{"message": "sha256:" + strings.Repeat("a", 64), "exitCode": 0}}}}}
	if got := status(id, b); !strings.Contains(got, `"status":"ready"`) || !strings.Contains(got, "build output") {
		t.Fatal(got)
	}
	if n, err := f.db.C("registry_tokens").Count(t.Context(), pgdoc.M{"refId": b}); err != nil || n != 0 {
		t.Fatalf("attempt tokens after settlement: %d %v", n, err)
	}
	if _, err := f.db.C("platformInstallation").SetByID(t.Context(), "site", pgdoc.M{"spec.sandbox.templates.builds.enabled": false}, nil); err != nil {
		t.Fatal(err)
	}
	if code, body := f.e2b(key, "POST", "/sandboxes", `{"templateID":"first","timeout":60}`); code != 201 {
		t.Fatalf("cold start after opt-out: %d %s", code, body)
	}
	if code, body := f.do(sbxA, "GET", root+"/"+id+"/builds/"+b+"/logs", ""); code != 200 || !strings.Contains(body, "build output") {
		t.Fatalf("logs after opt-out: %d %s", code, body)
	}
	if _, err := f.db.C("platformInstallation").SetByID(t.Context(), "site", pgdoc.M{"spec.sandbox.templates.builds.enabled": true}, nil); err != nil {
		t.Fatal(err)
	}
	child, attempt := requestBuild(t, f, key, "child")
	launch := "/v2/templates/" + child + "/builds/" + attempt
	if code, body := f.e2b(key, "GET", "/templates/"+child+"/files/abcdefgh", ""); code != 503 || !strings.Contains(body, "COPY") {
		t.Fatal(code, body)
	}
	for _, bad := range []string{`{"steps":[{"type":"COPY"}]}`, `{"steps":[{"type":"RUN","args":["true"],"filesHash":"abcdefgh"}]}`, `{"fromImage":"private.example.org/app:latest"}`, `{"fromTemplate":"first","fromImageRegistry":{}}`} {
		if code, body := f.e2b(key, "POST", launch, bad); code != 400 {
			t.Fatal(code, body)
		}
	}
	if code, body := f.e2b(key, "POST", launch, `{"fromTemplate":"first","steps":[{"type":"RUN","args":["true"]}]}`); code != 202 {
		t.Fatalf("child: %d %s", code, body)
	}
	for _, suffix := range []string{"base", "push"} {
		if bc.secrets["build-"+attempt+"-"+suffix] != "uid-build-"+attempt {
			t.Fatal("missing dedicated " + suffix + " secret")
		}
	}
	bc.pods["build-"+attempt]["status"] = map[string]any{"phase": "Failed", "reason": "DeadlineExceeded"}
	if got := status(child, attempt); !strings.Contains(got, "DeadlineExceeded") {
		t.Fatal(got)
	}
	if n, err := f.db.C("registry_tokens").Count(t.Context(), pgdoc.M{"refId": attempt}); err != nil || n != 0 {
		t.Fatalf("tokens after deadline: %d %v", n, err)
	}
	id, b = requestBuild(t, f, key, "next")
	if code, body := f.e2b(key, "POST", "/v2/templates/"+id+"/builds/"+b, `{"fromImage":"e2bdev/base:latest","steps":[{"type":"RUN","args":["true"]}]}`); code != 202 {
		t.Fatal("slot not released", code, body)
	}
}

func TestManagedRunSiteReservation(t *testing.T) {
	f, bc, a, b := newManagedBuildFixture(t)
	start := make(chan struct{})
	done := make(chan int, 2)
	for _, key := range []string{a, b} {
		id, attempt := requestBuild(t, f, key, "app")
		go func() {
			<-start
			code, _ := f.e2b(key, "POST", "/v2/templates/"+id+"/builds/"+attempt, `{"fromImage":"e2bdev/base","steps":[{"type":"RUN","args":["echo test"]}]}`)
			done <- code
		}()
	}
	close(start)
	one, two := <-done, <-done
	if len(bc.pods) != 1 || (one == 202) == (two == 202) {
		t.Fatalf("concurrent projects: %d %d workers=%d", one, two, len(bc.pods))
	}
}

func TestManagedRunRefusalsAndCancellation(t *testing.T) {
	f, bc, key, _ := newManagedBuildFixture(t)
	set := func(on bool) {
		t.Helper()
		if ok, err := f.db.C("platformInstallation").SetByID(t.Context(), "site", pgdoc.M{"spec.sandbox.templates.builds.enabled": on}, nil); err != nil || !ok {
			t.Fatal(err)
		}
	}
	launch := func(id, b string) int {
		code, _ := f.e2b(key, "POST", "/v2/templates/"+id+"/builds/"+b, `{"steps":[{"type":"RUN","args":["true"]}]}`)
		return code
	}
	id, b := requestBuild(t, f, key, "off")
	set(false)
	if code := launch(id, b); code != 503 || len(bc.pods) != 0 {
		t.Fatal("started after opt-out", code)
	}
	if code, _ := f.e2b(key, "POST", "/v3/templates", `{"name":"closed"}`); code != 503 {
		t.Fatal("reserved after opt-out", code)
	}
	set(true)
	bc.reject = true
	if code := launch(id, b); code != 503 {
		t.Fatal("cluster admission rejection", code)
	}
	bc.reject = false
	bc.failInput = true
	id, b = requestBuild(t, f, key, "cancel")
	if code := launch(id, b); code == 202 || len(bc.pods) != 1 {
		t.Fatal("expected interrupted worker setup", code)
	}
	bc.failInput = false
	f.h.SyncSandboxBuilds(t.Context())
	if len(bc.pods) != 0 {
		t.Fatal("unscheduled cancellation was not reconciled")
	}
	if n, err := f.db.C("registry_tokens").Count(t.Context(), pgdoc.M{}); err != nil || n != 0 {
		t.Fatalf("tokens after cancellation: %d %v", n, err)
	}
	bc.replace = true
	id, b = requestBuild(t, f, key, "replacement")
	if code := launch(id, b); code == 202 || len(bc.pods) != 1 || len(bc.secrets) != 0 {
		t.Fatal("credentials reached a replacement worker or stale slot blocked a new attempt", code)
	}
	f.h.SyncSandboxBuilds(t.Context())
	if len(bc.pods) != 1 {
		t.Fatal("removed a replacement worker")
	}
}

func TestManagedRunCreateTimeout(t *testing.T) {
	f, bc, a, b := newManagedBuildFixture(t)
	id, attempt := requestBuild(t, f, a, "first")
	const recipe = `{"steps":[{"type":"RUN","args":["true"]}]}`
	launch := "/v2/templates/" + id + "/builds/" + attempt
	bc.createTimeout = true
	if code, body := f.e2b(a, "POST", launch, recipe); code < 400 || len(bc.pods) != 0 {
		t.Fatalf("expected a timeout before worker creation: %d %s", code, body)
	}
	bc.createTimeout = false
	reconcileExpired := func(id string) {
		t.Helper()
		ageBuild(t, f, id, 2*sandbox.BuildTimeout)
		f.h.SyncSandboxBuilds(t.Context())
		f.h.SyncSandboxBuilds(t.Context())
	}
	reconcileExpired(id)
	var dispatch, pin string
	err := f.db.Pool.QueryRow(t.Context(), `SELECT d.state, p.state FROM registry_build_dispatch d
		JOIN registry_pin p USING (operation) WHERE d.project_id=$1`, managedProjectA).Scan(&dispatch, &pin)
	if err != nil || dispatch != "known_no_effect" || pin != "released" {
		t.Fatalf("timeout settlement: dispatch=%q pin=%q err=%v", dispatch, pin, err)
	}
	if code, _ := f.e2b(a, "POST", launch, recipe); code != 409 || len(bc.pods) != 0 {
		t.Fatal("timed-out attempt could be replayed", code)
	}
	if n, err := f.db.C("registry_tokens").Count(t.Context(), pgdoc.M{"refId": attempt}); err != nil || n != 0 {
		t.Fatalf("tokens after timeout: %d %v", n, err)
	}
	id, attempt = requestBuild(t, f, b, "next")
	if code, body := f.e2b(b, "POST", "/v2/templates/"+id+"/builds/"+attempt, recipe); code != 202 {
		t.Fatalf("next project blocked: %d %s", code, body)
	}
	f.h.SetRegistryHTTPForTest(&http.Client{Transport: registryStub(func(string) string { return `{"repositories":[]}` })})
	if err := f.h.TeardownProject(t.Context(), managedProjectA); err != nil {
		t.Fatal("teardown after timeout", err)
	}

	// The same absence after inputs were supplied cannot prove non-execution.
	delete(bc.pods, "build-"+attempt)
	reconcileExpired(id)
	if got := loadBuildPinDoc(t, f, id).Builds[0].Registry.State; got != "unknown" {
		t.Fatalf("lost an observed worker: got %q, want a hold", got)
	}
}

func editBuild(t *testing.T, f *sbxFixture, id string, edit func(map[string]any)) {
	t.Helper()
	var doc pgdoc.M
	templates := f.db.C("sandbox_templates")
	if ok, err := templates.Get(t.Context(), id, &doc); err != nil || !ok {
		t.Fatal("load build", err)
	}
	edit(doc["builds"].([]any)[0].(map[string]any))
	if ok, err := templates.Replace(t.Context(), id, doc); err != nil || !ok {
		t.Fatal("save build", err)
	}
}

func ageBuild(t *testing.T, f *sbxFixture, id string, age time.Duration) {
	t.Helper()
	editBuild(t, f, id, func(b map[string]any) {
		b["createdAt"], b["launchStartedAt"] = time.Now().Add(-age), time.Now().Add(-age)
	})
}

// Every way to lose an attempt must give the installation's one place back to the other projects.
func TestManagedRunLostAttemptReleasesSlot(t *testing.T) {
	const recipe = `{"steps":[{"type":"RUN","args":["true"]}]}`
	launch := func(t *testing.T, f *sbxFixture, key, name string) (id, attempt string, code int) {
		t.Helper()
		id, attempt = requestBuild(t, f, key, name)
		code, _ = f.e2b(key, "POST", "/v2/templates/"+id+"/builds/"+attempt, recipe)
		return id, attempt, code
	}
	exec := func(t *testing.T, f *sbxFixture, sql string) {
		t.Helper()
		if _, err := f.db.Pool.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	pins := func(t *testing.T, f *sbxFixture) (states string) {
		t.Helper()
		if err := f.db.Pool.QueryRow(t.Context(), `SELECT string_agg(DISTINCT state, ',') FROM registry_pin WHERE project_id=$1`, managedProjectA).Scan(&states); err != nil {
			t.Fatal(err)
		}
		return states
	}
	const refuse = `CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'failpoint'; END $$;`

	t.Run("stopped before dispatch", func(t *testing.T) {
		f, bc, a, b := newManagedBuildFixture(t)
		id, attempt := requestBuild(t, f, a, "stopped")
		// Neither the dispatch nor the refusal is saved: what a stop of the portal after the reservation leaves.
		exec(t, f, refuse+`CREATE TRIGGER refuse BEFORE INSERT ON registry_build_dispatch FOR EACH ROW EXECUTE FUNCTION refuse();
			CREATE TRIGGER refuse BEFORE UPDATE ON sandbox_templates FOR EACH ROW WHEN (NEW.doc->'builds'->0->'registryOperation'->>'state'='pre_dispatch_failed') EXECUTE FUNCTION refuse()`)
		code, _ := f.e2b(a, "POST", "/v2/templates/"+id+"/builds/"+attempt, recipe)
		exec(t, f, `DROP FUNCTION refuse CASCADE`)
		f.h.SyncSandboxBuilds(t.Context())
		op := loadBuildPinDoc(t, f, id).Builds[0].Registry
		if code == 202 || len(bc.pods) != 0 || op.State != "pinned" {
			t.Fatalf("fixture: %d %s", code, op.State)
		}
		if _, _, code := launch(t, f, b, "early"); code == 202 {
			t.Fatal("a fresh reservation did not hold the place")
		}
		ageBuild(t, f, id, 2*time.Minute)
		f.h.SyncSandboxBuilds(t.Context())
		if got := pins(t, f); got != "released" {
			t.Errorf("pins of an attempt that never started: %s", got)
		}
		store, err := registrypins.New(f.db, regHost)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.AuthorizeBuildDispatch(t.Context(), op.Operation, op.Base, op.Destination); err == nil {
			t.Error("a delayed request could still dispatch the attempt")
		}
		if _, _, code := launch(t, f, b, "next"); code != 202 {
			t.Fatal("place still taken", code)
		}
	})
	t.Run("pins failed", func(t *testing.T) {
		f, _, a, b := newManagedBuildFixture(t)
		exec(t, f, refuse+`CREATE TRIGGER refuse BEFORE INSERT ON registry_pin FOR EACH ROW EXECUTE FUNCTION refuse()`)
		id, _, code := launch(t, f, a, "pins")
		exec(t, f, `DROP FUNCTION refuse CASCADE`)
		if got := loadBuildPinDoc(t, f, id).Builds[0].Registry.State; code == 202 || got != "unknown" {
			t.Fatalf("fixture: %d %s", code, got)
		}
		if _, _, code := launch(t, f, b, "next"); code != 202 {
			t.Fatal("an attempt without a reservation took the place", code)
		}
	})
	t.Run("no digest", func(t *testing.T) {
		f, bc, a, b := newManagedBuildFixture(t)
		id, attempt, code := launch(t, f, a, "no-digest")
		if code != 202 {
			t.Fatal(code)
		}
		bc.pods["build-"+attempt]["status"] = map[string]any{"phase": "Succeeded"}
		f.h.SyncSandboxBuilds(t.Context())
		delete(bc.pods, "build-"+attempt)
		f.h.SyncSandboxBuilds(t.Context())
		if code, body := f.e2b(a, "GET", "/templates/"+id+"/builds/"+attempt+"/status", ""); code != 200 || !strings.Contains(body, `"status":"error"`) || !strings.Contains(body, "digest was not reported") {
			t.Errorf("status: %d %s", code, body)
		}
		if got := pins(t, f); got != "pending" {
			t.Errorf("the image that may exist lost its pin: %s", got)
		}
		if _, _, code := launch(t, f, b, "next"); code != 202 {
			t.Fatal("place still taken", code)
		}
	})
	t.Run("import", func(t *testing.T) {
		f, bc, _, b := newManagedBuildFixture(t)
		if _, err := f.db.C("platformInstallation").SetByID(t.Context(), "site", pgdoc.M{"spec.sandbox.templates.imports": pgdoc.M{"enabled": true}, "status.sandbox.imports.ready": true}, nil); err != nil {
			t.Fatal(err)
		}
		source := regHost + "/t/" + managedProjectA + "/" + strings.Repeat("c", 20) + "@sha256:" + strings.Repeat("d", 64)
		code, body := f.do(sbxA, "POST", "/project/"+managedProjectA+"/sandbox-templates/import?serviceId=sbx", `{"name":"lost","source":"`+source+`"}`)
		var out struct {
			Data struct{ TemplateID, BuildID string }
		}
		if code != 202 || json.Unmarshal([]byte(body), &out) != nil {
			t.Fatalf("import: %d %s", code, body)
		}
		name := "build-" + out.Data.BuildID
		pod := bc.pods[name]
		held := func(why string) {
			t.Helper()
			f.h.SyncSandboxBuilds(t.Context())
			if _, _, code := launch(t, f, b, why); code == 202 {
				t.Fatal("admitted another project: " + why)
			}
		}
		delete(bc.pods, name)
		held("early")
		ageBuild(t, f, out.Data.TemplateID, 2*sandbox.BuildTimeout)
		bc.readError = true
		held("api-unavailable")
		bc.readError = false
		f.h.SyncSandboxBuilds(t.Context())
		if got := pins(t, f); got != "unknown" {
			t.Errorf("a lost import must keep its image pin: %s", got)
		}
		bc.pods[name] = pod // its create comes through after all, and no node takes it
		if _, _, code := launch(t, f, b, "late"); code == 202 {
			t.Fatal("live late worker did not block admission")
		}
		f.h.SyncSandboxBuilds(t.Context())
		if _, _, code := launch(t, f, b, "next"); code != 202 {
			t.Fatal("place still taken", code)
		}
	})
}

func TestManagedRunMissingObservedWorkerReleasesSlot(t *testing.T) {
	f, bc, a, b := newManagedBuildFixture(t)
	const recipe = `{"steps":[{"type":"RUN","args":["true"]}]}`
	id, attempt := requestBuild(t, f, a, "missing")
	launch := "/v2/templates/" + id + "/builds/" + attempt
	if code, body := f.e2b(a, "POST", launch, recipe); code != 202 {
		t.Fatalf("launch: %d %s", code, body)
	}
	name := "build-" + attempt
	pod := bc.pods[name]
	delete(bc.pods, name) // worker removed before a terminal observation could be saved
	launchOther := func(template string) (int, string) {
		t.Helper()
		otherID, other := requestBuild(t, f, b, template)
		return f.e2b(b, "POST", "/v2/templates/"+otherID+"/builds/"+other, recipe)
	}
	assertHeld := func(template, state string) {
		t.Helper()
		f.h.SyncSandboxBuilds(t.Context())
		if got := loadBuildPinDoc(t, f, id).Builds[0].Registry.State; got != state {
			t.Fatalf("changed %s without proof: %s", state, got)
		}
		if code, _ := launchOther(template); code == 202 {
			t.Fatal("admitted another project without proof")
		}
	}
	assertHeld("early", "dispatching")
	ageBuild(t, f, id, 2*sandbox.BuildTimeout)
	// Old reconciles could mark pins unknown and diagnostics could set FinishedAt,
	// neither of which proves that the slot can be released.
	editBuild(t, f, id, func(b map[string]any) {
		b["registryOperation"].(map[string]any)["state"] = "unknown"
		b["status"], b["finishedAt"] = sandbox.BuildError, time.Now()
	})
	bc.readError = true
	assertHeld("api-unavailable", "unknown")
	bc.readError = false
	f.h.SyncSandboxBuilds(t.Context())
	if code, body := f.e2b(a, "GET", "/templates/"+id+"/builds/"+attempt+"/status", ""); code != 200 || !strings.Contains(body, `"status":"error"`) || !strings.Contains(body, "worker disappeared") {
		t.Errorf("missing worker status: %d %s", code, body)
	}
	if n, err := f.db.C("registry_tokens").Count(t.Context(), pgdoc.M{"refId": attempt}); err != nil || n != 0 {
		t.Errorf("attempt logins were not revoked: %d %v", n, err)
	}
	var pin string
	if err := f.db.Pool.QueryRow(t.Context(), `SELECT state FROM registry_pin WHERE project_id=$1`, managedProjectA).Scan(&pin); err != nil || pin != "unknown" {
		t.Fatalf("missing worker must keep its image pin: %q %v", pin, err)
	}
	if code, _ := f.e2b(a, "POST", launch, recipe); code != 409 || len(bc.pods) != 0 {
		t.Fatal("old attempt could be replayed", code)
	}
	bc.pods[name] = pod
	if code, _ := launchOther("late"); code == 202 {
		t.Fatal("live late worker did not block admission")
	}
	f.h.SyncSandboxBuilds(t.Context())
	if bc.pods[name] != nil {
		t.Error("late worker was not stopped")
		delete(bc.pods, name)
	}
	if code, body := launchOther("next"); code != 202 {
		t.Fatalf("another project could not use the slot: %d %s", code, body)
	}
}

func TestManagedRunMissingBaseAndReadiness(t *testing.T) {
	f, bc, key, _ := newManagedBuildFixture(t)
	const root = "/project/" + managedProjectA + "/sandbox-templates"
	if _, err := f.db.C("externalService").SetByID(t.Context(), "sbx", pgdoc.M{"config.sandbox.templates.base.image": "example.org/base:latest"}, nil); err != nil {
		t.Fatal(err)
	}
	if code, body := f.do(sbxA, "GET", root+"/capabilities?serviceId=sbx", ""); code != 200 || !strings.Contains(body, "base_missing") || !strings.Contains(body, `"buildEnabled":true`) {
		t.Fatal(code, body)
	}
	const recipe = `{"name":"new-app","steps":[{"type":"RUN","args":["true"]}]}`
	if code, body := f.do(sbxA, "POST", root+"/builds?serviceId=sbx", recipe); code != 400 || !strings.Contains(body, "pinned by digest") {
		t.Fatal(code, body)
	}
	if _, err := f.db.C("platformInstallation").SetByID(t.Context(), "site", pgdoc.M{"status.sandbox.imports.buildsReady": false, "status.sandbox.imports.ready": true}, nil); err != nil {
		t.Fatal(err)
	}
	code, body := f.do(sbxA, "GET", root+"/capabilities?serviceId=sbx", "")
	var caps struct {
		Data struct{ BuildReason struct{ Message string } }
	}
	if code != 200 || json.Unmarshal([]byte(body), &caps) != nil || caps.Data.BuildReason.Message == "" {
		t.Fatal(code, body)
	}
	if code, body := f.e2b(key, "POST", "/v3/templates", `{"name":"new-app"}`); code != 503 || !strings.Contains(body, caps.Data.BuildReason.Message) {
		t.Fatal(code, body)
	}
	if len(bc.pods) != 0 {
		t.Fatal("import readiness admitted a build")
	}
}

// The worker's create times out, the attempt is settled, and then the worker appears after all.
type lateBuildCluster struct {
	*managedBuildCluster
	pending map[string]any
	late    bool
}

func (c *lateBuildCluster) CreateCoreUID(ctx context.Context, kind string, obj map[string]any) (string, error) {
	if c.late && kind == "pods" {
		c.pending = obj
		return "", context.DeadlineExceeded
	}
	return c.managedBuildCluster.CreateCoreUID(ctx, kind, obj)
}

func TestManagedRunLateWorkerReleasesSlot(t *testing.T) {
	f, bc, a, b := newManagedBuildFixture(t)
	cluster := &lateBuildCluster{managedBuildCluster: bc, late: true}
	f.h.SetSandbox(func(es *externalservice.ExternalService) (*sandbox.Service, error) {
		return sandbox.NewWithAPI(cluster, es.SandboxConfig(), es.ID), nil
	})
	id, attempt := requestBuild(t, f, a, "first")
	const recipe = `{"steps":[{"type":"RUN","args":["true"]}]}`
	launch := "/v2/templates/" + id + "/builds/" + attempt
	if code, body := f.e2b(a, "POST", launch, recipe); code < 400 || cluster.pending == nil || len(bc.pods) != 0 {
		t.Fatalf("expected create timeout: %d %s", code, body)
	}
	ageBuild(t, f, id, 2*sandbox.BuildTimeout)
	f.h.SyncSandboxBuilds(t.Context())
	if got := loadBuildPinDoc(t, f, id).Builds[0].Registry.State; got != "pre_dispatch_failed" {
		t.Fatalf("expected first reconcile to fence and settle build: %q", got)
	}
	// The apiserver publishes the original create after the timeout and after
	// the application fenced the recipe. No containers start on this pending pod.
	if err := bc.CreateCore(t.Context(), "pods", cluster.pending); err != nil {
		t.Fatal(err)
	}
	cluster.late = false
	// The reconcile may itself have been away for longer than a day.
	ageBuild(t, f, id, 25*time.Hour)
	f.h.SyncSandboxBuilds(t.Context())
	f.h.SyncSandboxBuilds(t.Context())
	id, attempt = requestBuild(t, f, b, "next")
	if code, body := f.e2b(b, "POST", "/v2/templates/"+id+"/builds/"+attempt, recipe); code != 202 {
		t.Fatalf("another project cannot build after a fenced late pod remained pending: %d %s; pods=%d secrets=%d", code, body, len(bc.pods), len(bc.secrets))
	}
}
