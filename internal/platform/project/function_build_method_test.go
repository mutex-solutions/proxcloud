package project

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// builtFixture is a build whose image waits for its deployment.
func builtFixture(t *testing.T, method string) (*functionDoc, *buildRecord) {
	t.Helper()
	now := time.Unix(10000, 0).UTC()
	_, fn := buildFixture(t)
	fn.SourceBuild.BuildMethod = method
	if method != "" {
		fn.SourceBuild.Dockerfile = ""
	}
	b, ok := fn.SourceBuild.applyHead(fn, *fn.SourceBuild, strings.Repeat("a", 40), "", nil, now.Add(-time.Minute))
	if !ok || b == nil {
		t.Fatal("head did not queue")
	}
	b.RegistryID, b.RegistryHost = "reg", "registry.example.invalid"
	if !b.admit(fn, nil, 1, now.Add(-time.Minute)) {
		t.Fatal("not admitted")
	}
	o, _ := fakeBuildWorker{now: now}.Observe(t.Context(), b.job())
	if !b.observe(o, now) || b.State != functionBuildBuilt {
		t.Fatal("not built", b)
	}
	return fn, b
}

func TestFunctionBuildMethodLegacyRecords(t *testing.T) {
	const choice = `"linkId":"12","repositoryId":34,"branch":"main","rootDir":"","dockerfile":"Dockerfile","autoDeploy":true`
	var fn functionDoc
	if err := pgdoc.Unmarshal([]byte(`{"sourceBuild":{`+choice+`,"repository":"org/repo","paused":false,"revision":"r","nextPoll":0,"manual":false}}`), "fn", &fn); err != nil || fn.SourceBuild == nil {
		t.Fatal(err)
	}
	var b buildRecord
	if err := pgdoc.Unmarshal([]byte(`{`+choice+`,"state":"queued","trigger":"push","repository":"org/repo","commit":"c"}`), "b", &b); err != nil {
		t.Fatal(err)
	}
	if b.sourceChoice != fn.SourceBuild.sourceChoice || b.Dockerfile != "Dockerfile" || b.BuildMethod != "" || b.job().BuildMethod != "" {
		t.Fatal(b.sourceChoice, fn.SourceBuild.sourceChoice)
	}
	for _, doc := range []any{&fn, &b} {
		if body, _, err := pgdoc.Marshal(doc); err != nil || strings.Contains(string(body), "buildMethod") {
			t.Fatal(string(body), err)
		}
	}
	for _, view := range []any{fn.SourceBuild.view(), b.buildView} {
		if body, err := json.Marshal(view); err != nil || strings.Contains(string(body), "buildMethod") {
			t.Fatal(string(body), err)
		}
	}
}

func TestFunctionBuildMethodReachesJobAndClaim(t *testing.T) {
	fn, b := builtFixture(t, sandbox.FunctionBuildpacksMethod)
	body, id, err := pgdoc.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	var stored buildRecord
	if err := pgdoc.Unmarshal(body, id, &stored); err != nil {
		t.Fatal(err)
	}
	if job := stored.job(); job.BuildMethod != sandbox.FunctionBuildpacksMethod || job.Dockerfile != "" || job != b.job() {
		t.Fatal(job)
	}
	dep := &functionDeployment{ID: "dep", ProjectID: fn.ProjectID, FunctionID: fn.ID, RegistryID: b.RegistryID, State: depDeploying, Pinning: true, Snapshot: function.Snapshot{Image: b.digestImage()}}
	// The same revision and commit with another method is not this build.
	stale, source := *fn, *fn.SourceBuild
	source.BuildMethod = ""
	stale.SourceBuild = &source
	if stored.matches(&stale) || stored.bindDeployment(&stale, fn, dep) || stored.State != functionBuildBuilt || dep.BuildID != "" {
		t.Fatal("claimed for another build method")
	}
	source.reset(false)
	kept := *fn.SourceBuild
	kept.reset(false)
	if source.BuildMethod != "" || kept.BuildMethod != sandbox.FunctionBuildpacksMethod {
		t.Fatal("reset changed the build method")
	}
	dep.Args = []string{"override"}
	if stored.bindDeployment(fn, fn, dep) || stored.State != functionBuildBuilt || dep.BuildID != "" {
		t.Fatal("claimed a Buildpacks deployment with an overridden launcher")
	}
	dep.Args = nil
	if !stored.bindDeployment(fn, fn, dep) || dep.BuildID != b.ID {
		t.Fatal("current build not claimed")
	}
}

func TestFunctionBuildLauncher(t *testing.T) {
	for _, tc := range []struct {
		name, method  string
		command, args []string
		refused       bool
	}{
		{"buildpacks launcher", sandbox.FunctionBuildpacksMethod, nil, []string{}, false},
		{"buildpacks command", sandbox.FunctionBuildpacksMethod, []string{"node"}, nil, true},
		{"buildpacks args", sandbox.FunctionBuildpacksMethod, nil, []string{"server.js"}, true},
		{"dockerfile command and args", "", []string{"node"}, []string{"server.js"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fn := &functionDoc{SourceBuild: &buildSource{sourceView: sourceView{sourceChoice: sourceChoice{BuildMethod: tc.method}}}}
			fn.Command, fn.Args = tc.command, tc.args
			err := validateFunctionBuildLauncher(fn.SourceBuild, fn.Spec)
			var bad *httpx.HTTPError
			if tc.refused && !errors.As(err, &bad) || !tc.refused && err != nil {
				t.Fatal(err)
			}
			if err := validateFunctionBuildLauncher(nil, fn.Spec); err != nil {
				t.Fatal("no source", err)
			}
		})
	}
}
