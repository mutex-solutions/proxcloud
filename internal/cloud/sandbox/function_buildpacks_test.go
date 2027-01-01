package sandbox

import (
	"encoding/json"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func buildpacksFixture(j FunctionBuildJob, site FunctionBuildSite) (FunctionBuildJob, FunctionBuildSite) {
	j.BuildMethod, j.Dockerfile = FunctionBuildpacksMethod, ""
	const mirror = "ghcr.io/mutex-solutions/proxcloud-buildpacks-"
	site.BuildpacksBuilder = mirror + "builder:0.3.745@sha256:" + strings.Repeat("a", 64)
	site.BuildpacksRun = mirror + "run:0.1.282@sha256:" + strings.Repeat("b", 64)
	return j, site
}

func TestFunctionBuildpacksRejectsUnqualifiedStart(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*FunctionBuildJob, *FunctionBuildSite)
	}{
		{"unknown method", func(j *FunctionBuildJob, _ *FunctionBuildSite) { j.BuildMethod = "other" }},
		{"Dockerfile", func(j *FunctionBuildJob, _ *FunctionBuildSite) { j.Dockerfile = "Dockerfile" }},
		{"legacy without Dockerfile", func(j *FunctionBuildJob, _ *FunctionBuildSite) { j.BuildMethod = "" }},
		{"missing builder", func(_ *FunctionBuildJob, s *FunctionBuildSite) { s.BuildpacksBuilder = "" }},
		{"missing run", func(_ *FunctionBuildJob, s *FunctionBuildSite) { s.BuildpacksRun = "" }},
		{"swapped packages", func(_ *FunctionBuildJob, s *FunctionBuildSite) {
			s.BuildpacksBuilder, s.BuildpacksRun = s.BuildpacksRun, s.BuildpacksBuilder
		}},
		{"foreign builder", func(_ *FunctionBuildJob, s *FunctionBuildSite) {
			s.BuildpacksBuilder = strings.Replace(s.BuildpacksBuilder, "ghcr.io", "registry.invalid", 1)
		}},
		{"mutable run tag", func(_ *FunctionBuildJob, s *FunctionBuildSite) {
			s.BuildpacksRun, _, _ = strings.Cut(s.BuildpacksRun, "@")
		}},
		{"latest builder", func(_ *FunctionBuildJob, s *FunctionBuildSite) {
			s.BuildpacksBuilder = strings.Replace(s.BuildpacksBuilder, "0.3.745", "latest", 1)
		}},
		{"short digest", func(_ *FunctionBuildJob, s *FunctionBuildSite) {
			s.BuildpacksRun = s.BuildpacksRun[:len(s.BuildpacksRun)-1]
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j, site, ss, f := setupFunctionBuild()
			j, site = buildpacksFixture(j, site)
			tc.edit(&j, &site)
			if uid, err := ss.StartFunctionBuild(t.Context(), site, j, "https://codeload.github.com/fixture", []byte("writer")); uid != "" || err == nil || len(f.writes) != 0 {
				t.Fatalf("invalid build reached create: uid=%q, err=%v, writes=%v", uid, err, f.writes)
			}
		})
	}
}

func TestFunctionBuildpacksPod(t *testing.T) {
	j, site, ss, f := setupFunctionBuild()
	j, site = buildpacksFixture(j, site)
	j.RootDir = "apps/$(literal)"
	ss.cfg.EgressMbps = 10
	uid, err := ss.StartFunctionBuild(t.Context(), site, j, "https://codeload.github.com/fixture?token=archive-sentinel", []byte("writer-sentinel"))
	if err != nil || uid == "" || !reflect.DeepEqual(f.writes, []string{"pods", "configmaps", "secrets"}) {
		t.Fatal(uid, err, f.writes)
	}
	name := buildName(j.AttemptID)
	for _, key := range []string{"configmaps/" + BuildNamespace + "/" + name, "secrets/" + BuildNamespace + "/" + name + "-push"} {
		if !reflect.DeepEqual(dig(f.core[key], "metadata", "ownerReferences"), workerOwner(j.AttemptID, uid)) {
			t.Fatal("unowned input", key)
		}
	}
	p := f.core["pods/"+BuildNamespace+"/"+name]
	raw, _ := json.Marshal(p)
	if strings.Contains(string(raw), "sentinel") || !reflect.DeepEqual(dig(p, "metadata", "labels"), functionBuildLabels(j)) {
		t.Fatal("pod includes credential material or unexpected labels")
	}
	type M = map[string]any
	spec := p["spec"].(M)
	for k, want := range (M{"runtimeClassName": "gvisor", "nodeSelector": BuildNodeSelector(), "priorityClassName": "proxcloud-build", "activeDeadlineSeconds": int64(1800),
		"automountServiceAccountToken": false, "enableServiceLinks": false, "restartPolicy": "Never", "terminationGracePeriodSeconds": int64(5)}) {
		if !reflect.DeepEqual(spec[k], want) {
			t.Errorf("spec.%s = %v, want %v", k, spec[k], want)
		}
	}
	for _, k := range []string{"hostNetwork", "hostPID", "hostIPC", "shareProcessNamespace", "imagePullSecrets"} {
		if spec[k] != nil {
			t.Errorf("unexpected spec.%s", k)
		}
	}
	if digStr(p, "metadata", "annotations", "kubernetes.io/egress-bandwidth") != "10M" || dig(spec, "securityContext", "fsGroup") != 1000 || digStr(spec, "securityContext", "seccompProfile", "type") != "RuntimeDefault" {
		t.Fatal("missing bandwidth, group, or seccomp restriction")
	}
	volumes := map[string]string{}
	for _, raw := range spec["volumes"].([]any) {
		v := raw.(M)
		n := str(v["name"])
		if len(v) != 2 || volumes[n] != "" {
			t.Fatal("unexpected volume", v)
		}
		switch n {
		case "archive":
			volumes[n] = digStr(v, "configMap", "name")
		case "writer":
			volumes[n] = digStr(v, "secret", "secretName")
		default:
			volumes[n] = digStr(v, "emptyDir", "sizeLimit")
		}
	}
	if !reflect.DeepEqual(volumes, map[string]string{"workspace": "2Gi", "out": "4Gi", "run": "2Gi", "scratch": "2032Mi", "platform": "16Mi", "archive": name, "writer": name + "-push"}) {
		t.Fatal(volumes)
	}
	init, containers := spec["initContainers"].([]any), spec["containers"].([]any)
	if len(init) != 4 || len(containers) != 1 {
		t.Fatal("wrong stage count")
	}
	stages := append(init, containers...)
	for i, tc := range []struct {
		name, image, memory string
		command, args, env  []any
		mounts              string
		uid, gid            int
	}{
		{"fetch", site.FetchImage, "128Mi", []any{"/function-fetch"}, []any{"stage-buildpacks", "apps/$$(literal)"}, nil,
			"workspace:/workspace archive:/archive:ro platform:/platform scratch:/scratch out:/out", 1001, 1000},
		{"run-image", craneImage, "512Mi", nil, []any{"pull", "--format=oci", "--platform=linux/amd64", site.BuildpacksRun, "/out/layout.invalid/run/base"}, nil,
			"run:/out/layout.invalid/run", 1001, 1000},
		{"creator", site.BuildpacksBuilder, "2Gi", []any{"/cnb/lifecycle/creator"},
			[]any{"-layout", "-layout-dir", "/out", "-run", "/platform/run.toml", "-run-image", "layout.invalid/run:base", "-app", "/workspace/source/apps/$$(literal)", "-layers", "/layers", "-platform", "/platform", "-order", "/platform/order.toml", "-skip-restore", "layout.invalid/app:result"},
			[]any{M{"name": "CNB_PLATFORM_API", "value": "0.15"}, M{"name": "CNB_EXPERIMENTAL_MODE", "value": "warn"}, M{"name": "HOME", "value": "/home/cnb"}, M{"name": "TMPDIR", "value": "/tmp"}},
			"workspace:/workspace platform:/platform:ro out:/out run:/out/layout.invalid/run:ro scratch:/layers:layers scratch:/home/cnb:home scratch:/tmp:tmp", 1001, 1000},
		{"prepare-output", site.FetchImage, "128Mi", []any{"/function-fetch"}, []any{"prepare-buildpacks-output"}, nil, "out:/out", 1001, 1000},
		{"push", craneImage, "512Mi", nil, []any{"push", "/out/image", j.Destination, "--image-refs", "/dev/termination-log"}, []any{M{"name": "DOCKER_CONFIG", "value": "/docker"}},
			"out:/out:ro writer:/docker:ro", 65532, 65532},
	} {
		c := stages[i].(M)
		command, _ := c["command"].([]any)
		env, _ := c["env"].([]any)
		if c["name"] != tc.name || c["image"] != tc.image || !reflect.DeepEqual(command, tc.command) || !reflect.DeepEqual(c["args"], tc.args) || !reflect.DeepEqual(env, tc.env) || c["envFrom"] != nil || c["volumeDevices"] != nil {
			t.Errorf("%s: unexpected invocation or inputs", tc.name)
		}
		security := M{"runAsUser": tc.uid, "runAsGroup": tc.gid, "runAsNonRoot": true, "allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "capabilities": M{"drop": []any{"ALL"}}}
		limits := M{"cpu": "1", "memory": tc.memory, "ephemeral-storage": "10Gi"}
		if !reflect.DeepEqual(c["securityContext"], security) || !reflect.DeepEqual(dig(c, "resources", "limits"), limits) {
			t.Errorf("%s: unexpected security or resource limits", tc.name)
		}
		var mounts []string
		for _, raw := range c["volumeMounts"].([]any) {
			m := raw.(M)
			at := str(m["name"]) + ":" + str(m["mountPath"])
			if m["readOnly"] == true {
				at += ":ro"
			}
			if sub := str(m["subPath"]); sub != "" {
				at += ":" + sub
			}
			mounts = append(mounts, at)
		}
		if got := strings.Join(mounts, " "); got != tc.mounts {
			t.Errorf("%s: mounts %q, want %q", tc.name, got, tc.mounts)
		}
	}
}

func TestFunctionBuildpacksObservation(t *testing.T) {
	j, site, ss, f := setupFunctionBuild()
	j, site = buildpacksFixture(j, site)
	uid, err := ss.StartFunctionBuild(t.Context(), site, j, "https://codeload.github.com/fixture", []byte("writer"))
	if err != nil || uid == "" {
		t.Fatal(uid, err)
	}
	j.PodUID = uid
	p := f.core["pods/"+BuildNamespace+"/"+buildName(j.AttemptID)]
	start := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	fetchEnd, runEnd, end := start.Add(7*time.Second), start.Add(2*time.Minute), start.Add(28*time.Minute)
	ss.SetNowForTest(func() time.Time { return end.Add(time.Minute) })
	type M = map[string]any
	terminated := func(name string, from, to time.Time, exit int, message string) M {
		return M{"name": name, "state": M{"terminated": M{"startedAt": from.Format(time.RFC3339Nano), "finishedAt": to.Format(time.RFC3339Nano), "exitCode": exit, "message": message}}}
	}
	waiting := func(name string) M { return M{"name": name, "state": M{"waiting": M{"reason": "ContainerCreating"}}} }
	fetch := terminated("fetch", start, fetchEnd, 0, "")
	run := terminated("run-image", start.Add(time.Minute), runEnd, 0, "")
	digest := "sha256:" + strings.Repeat("c", 64)
	ref := j.Destination + "@" + digest
	failed := terminated("creator", start.Add(3*time.Minute), end, 1, ref)
	creator := terminated("creator", start.Add(3*time.Minute), end, 0, ref)
	for _, tc := range []struct {
		name, phase   string
		inits, stages []any
		through       time.Time
		digest        string
	}{
		{"unstarted run pull", "Pending", []any{fetch, waiting("run-image")}, nil, fetchEnd, ""},
		{"unstarted creator pull", "Pending", []any{fetch, run, waiting("creator")}, nil, runEnd, ""},
		{"failed 25-minute creator", "Failed", []any{fetch, run, failed}, nil, end, ""},
		{"unstarted push", "Pending", []any{fetch, run, creator}, []any{waiting("push")}, end, ""},
		{"creator digest only", "Succeeded", []any{fetch, run, creator}, nil, end, ""},
		{"failed push", "Failed", []any{fetch, run, creator}, []any{terminated("push", end, end, 1, ref)}, end, ""},
		{"nonzero push in succeeded pod", "Succeeded", []any{fetch, run, creator}, []any{terminated("push", end, end, 1, ref)}, end, ""},
		{"wrong push destination", "Succeeded", []any{fetch, run, creator}, []any{terminated("push", end, end, 0, "registry.invalid/p/functions/other@"+digest)}, end, ""},
		{"verified push", "Succeeded", []any{fetch, run, creator}, []any{terminated("push", end, end, 0, ref)}, end, digest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p["status"] = M{"phase": tc.phase, "initContainerStatuses": tc.inits, "containerStatuses": tc.stages}
			o, err := ss.ObserveFunctionBuild(t.Context(), j)
			terminal := tc.phase != "Pending"
			if err != nil || o.PodUID != uid || !o.RunningSince.Equal(start) || !o.VerifiedThrough.Equal(tc.through) || o.Digest != tc.digest || o.Failed != (terminal && tc.digest == "") || terminal && !o.EndedAt.Equal(tc.through) || !terminal && !o.EndedAt.IsZero() {
				t.Fatal(o, err)
			}
		})
	}
	// An unrelated container cannot extend the charge or contribute logs.
	other := terminated("kaniko", end, end.Add(time.Minute), 0, "")
	p["status"] = M{"phase": "Failed", "initContainerStatuses": []any{fetch, run, failed, other}}
	if o, err := ss.ObserveFunctionBuild(t.Context(), j); err != nil || !o.VerifiedThrough.Equal(end) {
		t.Fatalf("unexpected billing interval: %v, %v", o, err)
	}
	logs, err := ss.FunctionBuildLogs(t.Context(), j)
	if err != nil || len(logs) != 3 {
		t.Fatal(logs, err)
	}
	for _, stage := range []BuildLogStage{logs[1], logs[2]} {
		if want := []string{stage.Phase + " failed", "Authorization: Bearer [REDACTED]"}; !reflect.DeepEqual(stage.Lines, want) {
			t.Fatal(stage)
		}
	}
	if logs[1].Phase != "run-image" || logs[2].Phase != "creator" {
		t.Fatal(logs)
	}
	wrong := j
	wrong.PodUID = "replaced"
	if o, err := ss.ObserveFunctionBuild(t.Context(), wrong); err == nil || o.Digest != "" {
		t.Fatal("observed wrong UID", o, err)
	}
	if logs, err := ss.FunctionBuildLogs(t.Context(), wrong); err == nil || logs != nil {
		t.Fatal("read logs from wrong UID")
	}
	if err := ss.CleanupFunctionBuild(t.Context(), j); err != nil {
		t.Fatal(err)
	}
}

// An operator who deletes a pod by hand compares it with the database (docs/github-app-registration.md). The line read
// from the pod must have the words of the recorded one, in its order (TestFunctionBuildpacksDowngradeQuery).
func TestFunctionBuildManualCleanupIdentity(t *testing.T) {
	doc, err := os.ReadFile("../../../docs/github-app-registration.md")
	if err != nil {
		t.Fatal(err)
	}
	_, steps, _ := strings.Cut(string(doc), "#### Remove a build pod the portal gave up on")
	_, filter, _ := strings.Cut(steps, "| [.name, .uid, ")
	filter, _, ok := strings.Cut(filter, "| join")
	if !ok {
		t.Fatal("the steps do not read the pod's identity")
	}
	j, site, _, _ := setupFunctionBuild()
	j, site = buildpacksFixture(j, site)
	pod := functionBuildPod(site, j, 50)
	var got []string
	for _, m := range regexp.MustCompile(`\.(labels|annotations)\["([^"]+)"\]`).FindAllStringSubmatch(filter, -1) {
		got = append(got, digStr(pod, "metadata", m[1], m[2]))
	}
	if want := []string{j.ServiceID, j.ProjectID, j.FunctionID, j.RegistryID, j.BuildID, j.Commit}; !slices.Equal(got, want) {
		t.Fatalf("identity %q, want %q", got, want)
	}
	if !strings.Contains(steps, "preconditions: {uid: $uid}") || strings.Contains(steps, "\n   kubectl delete pod") {
		t.Fatal("the deletion is not bound to the recorded UID")
	}
}
