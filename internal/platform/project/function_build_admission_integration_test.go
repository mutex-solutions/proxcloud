//go:build integration

package project

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

func TestFunctionBuildpacksAdmission(t *testing.T) {
	e, in, api := newBuildpacksEnv(t)
	h, ctx := e.h, e.ctx
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const projects = "p,foreign,outside"
	installBuildGrant(t, h, ctx, projects)
	must(h.ConfigureFunctionBuilds(projects))
	services := []any{pgdoc.M{"serviceId": "s", "region": "east"}, pgdoc.M{"serviceId": "r", "region": "east"}, pgdoc.M{"serviceId": "svc", "region": "west"}}
	e.project(pgdoc.M{"services": services})
	must(e.db.C("roleDefinition").Ensure(ctx))
	_, err := e.db.C("roleDefinition").InsertOne(ctx, pgdoc.M{"organizationId": "org", "name": "VIEWER", "permissions": []string{"project:cloud_resource:read"}})
	must(err)
	_, err = e.db.C("organization_members").InsertOne(ctx, pgdoc.M{"organizationId": "org", "sub": "viewer", "roles": []string{"VIEWER"}})
	must(err)
	e.project(pgdoc.M{"memberships": []Membership{{Sub: "owner-p", Role: RoleOwner}, {Sub: "reader", Role: RoleMember}, {Sub: "viewer", Role: RoleMember}}})

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("admission contacted GitHub: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(500)
	})
	before := http.DefaultTransport
	http.DefaultTransport = fakeGitHubHost{mux, before}
	t.Cleanup(func() { http.DefaultTransport = before })

	var deployedImage string // The authorized function view may show its own image reference.
	request := func(sub, method, path, body string, status int) string {
		t.Helper()
		w := consoleSessionRequest(e.router, ctx, sub, method, path, body)
		if w.Code != status {
			t.Fatalf("%s %s as %s: got %d %s, want %d", method, path, sub, w.Code, w.Body, status)
		}
		if strings.Contains(path, "/builds") && w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s missing no-store", method, path)
		}
		out := w.Body.String()
		if strings.Contains(out, "client-secret") || strings.Contains(out, "PRIVATE KEY") || strings.Contains(strings.ReplaceAll(out, deployedImage, ""), in.Spec.Registry.Host) {
			t.Fatal("admission response exposed private build configuration")
		}
		return out
	}
	owner := func(method, path, body string, status int) string {
		t.Helper()
		return request("owner-p", method, path, body, status)
	}
	checkOffer := func(sub string, offered bool) {
		t.Helper()
		var response struct {
			Data []struct {
				ID        string
				Functions map[string]any
			}
		}
		must(json.Unmarshal([]byte(request(sub, "GET", "/project/p/service", "", 200)), &response))
		if len(response.Data) != len(services) {
			t.Fatal("service list lost an attached provider")
		}
		for _, service := range response.Data {
			value, present := service.Functions["buildpacks"]
			if want := service.ID == "s" && offered; present != want || present && value != true {
				t.Errorf("%s on %s: buildpacks %v (present %t), want %t", sub, service.ID, value, present, want)
			}
		}
	}
	checkOffer("owner-p", true)
	checkOffer("viewer", true)
	checkOffer("reader", false)
	request("owner-foreign", "GET", "/project/p/service", "", 404)
	if body := request("owner-foreign", "GET", "/project/foreign/service", "", 200); strings.Contains(body, `"buildpacks"`) {
		t.Fatal("unqualified project advertised Buildpacks")
	}

	const base = "/project/p/functions"
	const createBody = `{"name":"buildpack-app","source":` + testBuildpacksSource + `}`
	const patchBody = `{"source":` + testBuildpacksSource + `}`
	unavailable := func(method, path, body string) {
		t.Helper()
		if got := owner(method, path, body, 409); !strings.Contains(got, "Buildpacks are not available at this location.") {
			t.Fatal(got)
		}
	}
	unavailable("POST", base+"?serviceId=svc", createBody)
	unavailable("POST", base+"?serviceId=r", createBody)
	owner("POST", base+"?serviceId=s", `{"name":"bad-launcher","source":`+testBuildpacksSource+`,"command":["custom"]}`, 400)
	request("viewer", "POST", base+"?serviceId=s", createBody, 403)
	request("owner-foreign", "GET", base, "", 404)
	request("owner-foreign", "POST", base+"?serviceId=s", createBody, 404)
	_, err = e.db.C("project").SetByID(ctx, "foreign", pgdoc.M{"services": services}, nil)
	must(err)

	probe := in.Status.Sandbox.Functions.BuildProbe
	in.Status.BOM.SHA256, probe.BOMSHA = "old", "old"
	saveBuildpacksSite(e, in)
	unavailable("POST", base+"?serviceId=s", createBody)
	in.Status.BOM.SHA256, probe.BOMSHA = "bom", "bom"
	saveBuildpacksSite(e, in)
	e.project(pgdoc.M{"services": []any{services[0], services[2]}})
	unavailable("POST", base+"?serviceId=s", createBody)
	e.project(pgdoc.M{"services": services})
	h.SetFunctionScheduler(false)
	unavailable("POST", base+"?serviceId=s", createBody)
	h.SetFunctionScheduler(true)
	e.project(pgdoc.M{"status": StatusDisabled})
	if got := owner("POST", base+"?serviceId=s", createBody, 409); !strings.Contains(got, "This project is suspended or not active") {
		t.Fatal(got)
	}
	e.project(pgdoc.M{"status": StatusEnabled})
	if len(e.records()) != 0 || len(e.cluster.calls) != 0 || api.reads != 0 {
		t.Fatal("refused create wrote a function or contacted the worker")
	}

	created := owner("POST", base+"?serviceId=s", createBody, 200)
	fn := e.records()[0]
	if !strings.Contains(created, `"buildMethod":"buildpacks"`) || fn.ServiceID != "s" || fn.SourceBuild.Repository != "org/repo" || !fn.SourceBuild.Manual || fn.SourceBuild.AutoDeploy {
		t.Fatalf("unexpected saved Buildpacks source: %s", created)
	}
	path := base + "/" + fn.ID
	builds := path + "/builds"
	revision := fn.SourceBuild.Revision
	if got := owner("POST", builds, "", 200); !strings.Contains(got, `"requested":true`) || e.fn(fn.ID).SourceBuild.Revision == revision {
		t.Fatalf("manual request did not reset the source: %s", got)
	}
	fn = e.fn(fn.ID)
	if n, err := h.buildStore().Count(ctx, pgdoc.M{}); err != nil || n != 0 || api.reads != 0 {
		t.Fatalf("manual request did more than queue a poll: %d records, %d worker checks, %v", n, api.reads, err)
	}

	// Opt-out can happen before the first poll, or while GitHub is answering.
	// Neither consumes the request; a later poll queues it once.
	polls := 0
	mux.HandleFunc("POST /app/installations/12/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		polls++
		w.WriteHeader(201)
		fmt.Fprintf(w, `{"expires_at":%q,"token":"repo-token","permissions":{"contents":"read"},"repositories":[{"id":34,"full_name":"org/repo"}]}`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	})
	mux.HandleFunc("GET /repos/org/repo/commits/{ref}", func(w http.ResponseWriter, r *http.Request) {
		if polls == 1 {
			in.Spec.Sandbox.Functions.Builds.Buildpacks = false
			saveBuildpacksSite(e, in)
		}
		fmt.Fprint(w, strings.Repeat("a", 40))
	})
	for _, on := range []bool{true, false, true} {
		in.Spec.Sandbox.Functions.Builds.Buildpacks = on
		saveBuildpacksSite(e, in)
		_, err = h.fns.SetByID(ctx, fn.ID, pgdoc.M{"sourceBuild.nextPoll": 0}, nil)
		must(err)
		must(h.pollFunction(ctx, &fn))
		fn = e.fn(fn.ID)
		if !in.Spec.Sandbox.Functions.Builds.Buildpacks && (polls != 1 || !fn.SourceBuild.Manual || fn.SourceBuild.BuildID != "") {
			t.Fatal("withdrawn offer polled GitHub or consumed the pending request")
		}
	}
	var build buildRecord
	if ok, err := h.buildStore().Get(ctx, fn.SourceBuild.BuildID, &build); err != nil || !ok || polls != 2 || build.BuildMethod != "buildpacks" {
		t.Fatalf("poll did not queue the selected method after reactivation: %v", err)
	}
	if got := request("viewer", "GET", builds, "", 200); !strings.Contains(got, `"buildMethod":"buildpacks"`) {
		t.Fatal(got)
	}
	logPath := builds + "/" + build.ID + "/log"
	request("viewer", "GET", logPath, "", 200)
	request("viewer", "POST", builds, "", 403)
	request("viewer", "PATCH", path, patchBody, 403)
	e.project(pgdoc.M{"status": StatusDisabled})
	owner("POST", builds, "", 409)
	e.project(pgdoc.M{"status": StatusEnabled})
	// Both owners can use their own project on the same site, neither can borrow p's grant or function.
	must(e.db.C("project").Upsert(ctx, "outside", &Project{ID: "outside", OrganizationID: "other", Status: StatusEnabled, Services: services, Memberships: []Membership{{Sub: "owner-outside", Role: RoleOwner}}}))
	_, err = e.db.C("organization_members").InsertOne(ctx, pgdoc.M{"organizationId": "other", "sub": "owner-outside", "roles": []string{"MEMBER"}})
	must(err)
	for _, project := range []string{"foreign", "outside"} {
		sub, own := "owner-"+project, "/project/"+project+"/functions"
		request(sub, "GET", own, "", 200)
		request(sub, "POST", own+"?serviceId=s", createBody, 400)
		request(sub, "GET", logPath, "", 404)
		foreignPath := own + "/" + fn.ID
		request(sub, "PATCH", foreignPath, patchBody, 404)
		request(sub, "GET", foreignPath+"/builds", "", 404)
		request(sub, "POST", foreignPath+"/builds", "", 404)
		request(sub, "GET", foreignPath+"/builds/"+build.ID+"/log", "", 404)
		request(sub, "POST", foreignPath+"/rollback", `{"deploymentId":"another"}`, 404)
		request(sub, "DELETE", foreignPath, "", 404)
	}

	in.Spec.Sandbox.Functions.Builds.Buildpacks = false
	saveBuildpacksSite(e, in)
	checkOffer("owner-p", false)
	unavailable("POST", base+"?serviceId=s", strings.Replace(createBody, "buildpack-app", "second-app", 1))
	unavailable("PATCH", path, patchBody)
	unavailable("POST", builds, "")
	owner("GET", path, "", 200)
	owner("GET", builds, "", 200)
	owner("GET", logPath, "", 200)
	if got := e.fn(fn.ID); !reflect.DeepEqual(got, fn) {
		t.Fatal("refused requests changed the saved function")
	}
	var saved buildRecord
	if found, err := h.buildStore().Get(ctx, build.ID, &saved); err != nil || !found || saved.State != functionBuildQueued || len(saved.Attempts) != 0 {
		t.Fatalf("refused requests changed build history: %s %v", saved.State, err)
	}
	scan := fnLeakScan{t: t, e: e}
	events := scan.audited(2) // only the successful create and Build latest
	auditJSON, err := json.Marshal(events)
	must(err)
	if len(events) != 2 || !strings.Contains(string(auditJSON), `"verb":"BUILD_LATEST"`) {
		t.Fatal("unexpected admission audit actions")
	}
	for _, private := range []string{"org/repo", "client-secret", "PRIVATE KEY", in.Spec.Registry.Host} {
		if strings.Contains(string(auditJSON), private) {
			t.Fatal("admission audit included repository or credential data")
		}
	}
	owner("PATCH", path, `{"idleSeconds":120}`, 200)
	owner("PATCH", path, `{"source":null}`, 400) // no serving image yet
	owner("DELETE", path, "", 202)

	legacy := owner("POST", base+"?serviceId=s", `{"name":"legacy","command":["custom"],"args":["arg"],"source":`+testBuildSource+`}`, 200)
	legacyPath := base + "/" + e.records()[0].ID
	if !strings.Contains(legacy, `"dockerfile":"Dockerfile"`) || strings.Contains(legacy, `"buildMethod"`) {
		t.Fatal(legacy)
	}
	owner("POST", legacyPath+"/builds", "", 200)
	owner("GET", legacyPath+"/builds/"+build.ID+"/log", "", 404)
	in.Spec.Sandbox.Functions.Builds.Buildpacks = true
	saveBuildpacksSite(e, in)
	owner("PATCH", legacyPath, patchBody, 400)
	owner("PATCH", legacyPath, `{"source":`+testBuildpacksSource+`,"command":[],"args":["left"]}`, 400)
	if got := owner("PATCH", legacyPath, `{"source":`+testBuildpacksSource+`,"command":[],"args":[]}`, 200); !strings.Contains(got, `"buildMethod":"buildpacks"`) {
		t.Fatal(got)
	}
	var serving struct {
		Data struct{ ID string }
	}
	must(json.Unmarshal([]byte(owner("POST", base+"?serviceId=s", `{"name":"serving","image":"nginx:1","command":["custom"],"args":["arg"]}`, 200)), &serving))
	servingPath := base + "/" + serving.Data.ID
	_, fs, err := h.functionSvc(ctx, "s")
	must(err)
	settle := func() string {
		t.Helper()
		id := e.fn(serving.Data.ID).DeployingID
		var dep functionDeployment
		if found, err := h.fnDeps.Get(ctx, id, &dep); err != nil || !found || !h.settleDeployment(ctx, fs, &dep, false) {
			t.Fatalf("deployment did not settle: %s %v", id, err)
		}
		return id
	}
	first := settle()
	servingDeployments := e.deployments(serving.Data.ID)
	wantImage := rollbackImage(&servingDeployments[0])
	owner("PATCH", servingPath, `{"image":"nginx:2"}`, 200)
	second := settle()
	owner("PATCH", servingPath, patchBody, 400)
	const clearLauncher = `{"source":` + testBuildpacksSource + `,"command":[],"args":[]}`
	in.Spec.Sandbox.Functions.Builds.Buildpacks = false
	saveBuildpacksSite(e, in)
	unavailable("PATCH", servingPath, clearLauncher)
	if got := e.fn(serving.Data.ID); got.SourceBuild != nil || got.DeployingID != "" || len(got.Command) != 1 {
		t.Fatal("unavailable source changed a serving function")
	}
	in.Spec.Sandbox.Functions.Builds.Buildpacks = true
	saveBuildpacksSite(e, in)
	owner("PATCH", servingPath, clearLauncher, 200)
	current := e.fn(serving.Data.ID)
	if current.DeployingID != "" || current.CurrentDeploymentID != second || !current.SourceBuild.usesBuildpacks() || len(current.Command) != 1 || len(current.Args) != 1 {
		t.Fatal("switching source disturbed the current image's launcher")
	}

	// Freeze a completed build and serve its digest to the rollout's pin request.
	now := time.Now().UTC()
	built, ok := current.SourceBuild.applyHead(&current, *current.SourceBuild, strings.Repeat("a", 40), "", nil, now)
	if !ok || built == nil {
		t.Fatal("source switch did not queue a poll")
	}
	built.RegistryID, built.RegistryHost = "r", in.Spec.Registry.Host
	if !built.admit(&current, nil, 1, now.Add(-time.Minute)) {
		t.Fatal("build was not admitted")
	}
	const manifest = `{"schemaVersion":2}`
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(manifest)))
	obs, err := (fakeBuildWorker{now: now}).Observe(ctx, built.job())
	must(err)
	obs.Digest = digest
	if !built.observe(obs, now) || built.State != functionBuildBuilt {
		t.Fatal("build did not finish")
	}
	must(h.buildStore().Upsert(ctx, built.ID, built))
	_, err = h.fns.SetByID(ctx, current.ID, pgdoc.M{"sourceBuild": current.SourceBuild}, nil)
	must(err)
	prefix := "/v2/" + built.repository() + "/manifests/"
	h.SetRegistryHTTPForTest(&http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == prefix+digest:
			w.Header().Set("Content-Type", ociImage)
			_, _ = w.WriteString(manifest)
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, prefix):
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
		return w.Result(), nil
	})})
	must(h.deployBuild(ctx, &current, built))
	settle()
	deployedImage = built.digestImage()
	if got := e.fn(current.ID); got.Image != deployedImage || len(got.Command) != 0 || len(got.Args) != 0 {
		t.Fatal("Buildpacks rollout did not adopt its digest and image launcher")
	}

	in.Spec.Sandbox.Functions.Builds.Buildpacks = false
	saveBuildpacksSite(e, in)
	rollback := `{"deploymentId":"` + first + `"}`
	owner("POST", legacyPath+"/rollback", rollback, 404)
	request("owner-foreign", "POST", "/project/foreign/functions/"+serving.Data.ID+"/rollback", rollback, 404)
	owner("POST", servingPath+"/rollback", rollback, 200)
	rolledBack := settle()
	owner("PATCH", servingPath, `{"idleSeconds":120}`, 200)
	if got := e.fn(serving.Data.ID); got.CurrentDeploymentID != rolledBack || got.DeployingID != "" || got.IdleSeconds != 120 || len(got.Command) != 1 || len(got.Args) != 1 || !got.SourceBuild.usesBuildpacks() || !got.SourceBuild.Paused {
		t.Fatal("unrelated update disturbed the rollback or saved source")
	}
	owner("PATCH", servingPath, `{"command":["another"]}`, 400)
	in.Spec.Sandbox.Functions.Builds.Buildpacks = true
	saveBuildpacksSite(e, in)
	if got := owner("POST", servingPath+"/builds", "", 200); !strings.Contains(got, `"requested":true`) {
		t.Fatal(got)
	}
	in.Spec.Sandbox.Functions.Builds.Buildpacks = false
	saveBuildpacksSite(e, in)
	owner("PATCH", servingPath, `{"source":null}`, 200)
	if got := e.fn(serving.Data.ID); got.SourceBuild != nil || got.Image != wantImage {
		t.Fatal("opt-out blocked rollback or disconnect")
	}
}
