package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

type functionBuildFake struct {
	*fakeAPI
	denial      error
	writes      []string
	fail        string
	patch       map[string]any
	unscheduled []string
}

func (f *functionBuildFake) DryRunCreatePod(_ context.Context, ns string, obj map[string]any) error {
	if ns != BuildNamespace || dig(obj, "spec", "runtimeClassName") != nil {
		return errors.New("wrong dry-run pod")
	}
	return f.denial
}
func (f *functionBuildFake) ListNamespaces(context.Context, string) ([]map[string]any, error) {
	return nil, nil
}
func (f *functionBuildFake) CreateCoreUID(ctx context.Context, k string, o map[string]any) (string, error) {
	if err := f.CreateCore(ctx, k, o); err != nil {
		return "", err
	}
	return digStr(o, "metadata", "uid"), nil
}
func (f *functionBuildFake) CreateCore(ctx context.Context, k string, o map[string]any) error {
	f.writes = append(f.writes, k)
	if k == f.fail {
		return errors.New("untrusted error")
	}
	if old, _ := f.GetCore(ctx, k, BuildNamespace, digStr(o, "metadata", "name")); old != nil {
		return errors.New("conflict")
	}
	o["metadata"].(map[string]any)["resourceVersion"] = "2"
	return f.ApplyCore(ctx, k, o)
}
func (f *functionBuildFake) DeleteUnscheduledPod(_ context.Context, ns, name, uid, rv string) error {
	f.unscheduled = []string{ns, name, uid, rv}
	return nil
}
func (f *functionBuildFake) MergePatchCore(_ context.Context, _, _, _ string, patch map[string]any) error {
	f.patch = patch
	return nil
}
func (f *functionBuildFake) PodLogPrefix(_ context.Context, _, _, stage string, limit int) (string, bool, error) {
	if limit != BuildStageLogBytes {
		return "", false, errors.New("wrong log limit")
	}
	if stage == "run-image" || stage == "creator" {
		return stage + " failed\x1b\r\nAuthorization: Bearer sentinel\n", false, nil
	}
	return "token=fixture\x1b\r\n", false, nil
}
func setupFunctionBuild() (FunctionBuildJob, FunctionBuildSite, *Service, *functionBuildFake) {
	v := FunctionBuildSite{RegistryHost: "registry.invalid", RegistryAddress: "192.0.2.5", PlatformPrefix: "192.0.2.0/24", FetchImage: "ghcr.io/mutex-solutions/proxcloud-function-fetch@sha256:" + strings.Repeat("f", 64), Mirrors: []string{"mirror.gcr.io"}}
	j := FunctionBuildJob{ProjectID: "p", ServiceID: "sb", RegistryID: "reg", FunctionID: "fn", BuildID: "b", AttemptID: "a", Commit: strings.Repeat("1", 40), Destination: "registry.invalid/p/functions/fn:proxcloud-b-a", RootDir: "app", Dockerfile: "Dockerfile"}
	f := &functionBuildFake{fakeAPI: newFake(), denial: &kamajik8s.APIError{Status: 422, Message: "ValidatingAdmissionPolicy 'proxcloud-build-pods' with binding 'proxcloud-build-pods' denied request: build pods must use runtimeClassName gvisor"}}
	f.crs[BuildNamespace+"/build-egress"] = map[string]any{"specs": functionBuildPolicy(v)}
	f.nodes[0]["metadata"].(map[string]any)["labels"] = BuildNodeSelector()
	dig(f.nodes[0], "status", "allocatable").(map[string]any)["ephemeral-storage"] = "16Gi"
	cfg := testConfig()
	cfg.Shared = true
	cfg.Functions.Enabled = true
	ss := NewWithAPI(f, cfg, "sb")
	return j, v, ss, f
}
func TestFunctionBuildFreshFence(t *testing.T) {
	j, v, ss, f := setupFunctionBuild()
	if err := ss.FunctionBuildFence(t.Context(), v); err != nil {
		t.Fatal(err)
	}
	for _, d := range []error{nil, &kamajik8s.APIError{Status: 403, Message: "forbidden"}, errors.New("timeout")} {
		f.denial = d
		if ss.FunctionBuildFence(t.Context(), v) == nil {
			t.Fatal("accepted unrelated denial")
		}
	}
	_, _, ss, f = setupFunctionBuild()
	p := f.crs[BuildNamespace+"/build-egress"]
	delete(p["specs"].([]any)[0].(map[string]any), "ingressDeny")
	if _, err := ss.StartFunctionBuild(t.Context(), v, j, "https://codeload.github.com/fixture", []byte("test-only")); err == nil || len(f.writes) != 0 {
		t.Fatal("bad fence permitted writes")
	}
}
func TestFunctionBuildChartFence(t *testing.T) {
	_, v, _, _ := setupFunctionBuild()
	for _, enabled := range []string{"false", "true"} {
		raw := renderSandboxChart(t, "shared", "--set", "functions.builds.enabled="+enabled+",builds.enabled=true,builds.registryAddress="+v.RegistryAddress+",guardrail.extraDeny[0]="+v.PlatformPrefix)
		found := false
		for _, obj := range yamlDocs(t, raw) {
			if digStr(obj, "metadata", "name") == "build-egress" {
				found = true
				if reflect.DeepEqual(obj["specs"], functionBuildPolicy(v)) != (enabled == "true") {
					t.Fatalf("unexpected fence (%s): %v", enabled, obj["specs"])
				}
			}
		}
		if !found {
			t.Fatal("no policy")
		}
	}
}
func TestFunctionBuildLegacyPodUnchanged(t *testing.T) {
	j, site, _, _ := setupFunctionBuild()
	raw, err := json.Marshal(functionBuildPod(site, j, 10))
	if err != nil {
		t.Fatal(err)
	}
	// Fingerprint the pre-Buildpacks manifest, including Kaniko flags and mounts.
	const want = "3f3952cd3e068f8234fbaef4abbcdd2be6dd1e496dcc0c13dcd8ab9839fcf961"
	if got := fmt.Sprintf("%x", sha256.Sum256(raw)); got != want {
		t.Fatalf("legacy pod changed: sha256 %s, want %s\n%s", got, want, raw)
	}
}

func TestFunctionBuildDispatch(t *testing.T) {
	j, v, ss, f := setupFunctionBuild()
	const link = "https://codeload.github.com/fixture?token=private-fixture"
	uid, err := ss.StartFunctionBuild(t.Context(), v, j, link, []byte("writer-fixture"))
	if err != nil || uid == "" {
		t.Fatal(uid, err)
	}
	if !reflect.DeepEqual(f.writes, []string{"pods", "configmaps", "secrets"}) {
		t.Fatal(f.writes)
	}
	p := f.core["pods/sbx-build/build-a"]
	for _, k := range []string{"secrets/sbx-build/build-a-push", "configmaps/sbx-build/build-a"} {
		if !reflect.DeepEqual(dig(f.core[k], "metadata", "ownerReferences"), workerOwner("a", uid)) {
			t.Fatal(k)
		}
	}
	raw, _ := json.Marshal(p)
	if strings.Contains(string(raw), "fixture") || strings.Contains(string(raw), "base-cache") || strings.Contains(string(raw), "registry-ca") {
		t.Fatal("untrusted pod shape")
	}
	if dig(p, "spec", "automountServiceAccountToken") != false || digStr(p, "spec", "runtimeClassName") != "gvisor" {
		t.Fatal("isolation missing")
	}
	inits := dig(p, "spec", "initContainers").([]any)
	want := map[string][]string{"fetch": {"workspace", "archive"}, "kaniko": {"workspace", "out"}, "prepare-output": {"out"}, "push": {"out", "writer"}}
	for _, c := range append(inits, dig(p, "spec", "containers").([]any)...) {
		var got []string
		for _, m := range dig(c.(map[string]any), "volumeMounts").([]any) {
			got = append(got, digStr(m.(map[string]any), "name"))
		}
		if !reflect.DeepEqual(got, want[digStr(c.(map[string]any), "name")]) {
			t.Fatal(c)
		}
	}
	if _, err = ss.StartFunctionBuild(t.Context(), v, j, link, []byte("writer-fixture")); err == nil || len(f.writes) != 4 {
		t.Fatal("duplicate created inputs")
	}
	j, v, ss, f = setupFunctionBuild()
	f.fail = "configmaps"
	if uid, err := ss.StartFunctionBuild(t.Context(), v, j, link, []byte("writer")); err == nil || uid == "" || len(f.writes) != 2 {
		t.Fatal("partial failure lost identity or wrote secret")
	}
}
func TestFunctionBuildWatchStopCleanup(t *testing.T) {
	j, v, ss, f := setupFunctionBuild()
	ctx := t.Context()
	uid, err := ss.StartFunctionBuild(ctx, v, j, "https://codeload.github.com/fixture", []byte("writer"))
	if err != nil {
		t.Fatal(err)
	}
	j.PodUID = uid
	p := f.core["pods/sbx-build/build-a"]
	if err := ss.StopFunctionBuild(ctx, j); err != nil || !reflect.DeepEqual(f.unscheduled, []string{BuildNamespace, "build-a", uid, "2"}) {
		t.Fatal(f.unscheduled, err)
	}
	p["spec"].(map[string]any)["nodeName"] = "worker"
	if err := ss.StopFunctionBuild(ctx, j); err != nil || dig(f.patch, "spec", "activeDeadlineSeconds") != int64(1) || digStr(f.patch, "metadata", "uid") != uid || digStr(f.patch, "metadata", "resourceVersion") != "2" {
		t.Fatal(f.patch, err)
	}
	if ss.CleanupFunctionBuild(ctx, j) == nil {
		t.Fatal("removed running pod")
	}
	type M = map[string]any
	digest := "sha256:" + strings.Repeat("a", 64)
	end := "2026-01-01T00:10:00Z"
	start := "2026-01-01T00:02:00Z"
	push := M{"message": j.Destination + "@" + digest, "exitCode": 0, "finishedAt": end}
	p["status"] = M{"phase": "Succeeded", "startTime": "2026-01-01T00:00:00Z", "containerStatuses": []any{M{"name": "push", "state": M{"terminated": push}}}, "initContainerStatuses": []any{M{"name": "fetch", "state": M{"terminated": M{"startedAt": start, "finishedAt": start, "message": "not a digest"}}}}}
	o, err := ss.ObserveFunctionBuild(ctx, j)
	if err != nil || o.Digest != digest || o.RunningSince.Format(time.RFC3339) != start || o.EndedAt.Format(time.RFC3339) != end {
		t.Fatal(o, err)
	}
	push["message"] = "alien.invalid/p@" + digest
	o, err = ss.ObserveFunctionBuild(ctx, j)
	if err != nil || !o.Failed || o.Digest != "" {
		t.Fatal(o, err)
	}
	logs, err := ss.FunctionBuildLogs(ctx, j)
	if err != nil || len(logs) != 2 || logs[0].Lines[0] != "token=[REDACTED]" {
		t.Fatal(logs, err)
	}
	alien := j
	alien.PodUID = "other"
	if _, err := ss.ObserveFunctionBuild(ctx, alien); err == nil || ss.StopFunctionBuild(ctx, alien) == nil || ss.CleanupFunctionBuild(ctx, alien) == nil {
		t.Fatal("wrong UID accepted")
	}
	if err := ss.CleanupFunctionBuild(ctx, j); err != nil {
		t.Fatal(err)
	}
	o, err = ss.ObserveFunctionBuild(ctx, j)
	if err != nil || !o.Missing || o.AttemptID != j.AttemptID || o.Destination != j.Destination {
		t.Fatal(o, err)
	}
}
