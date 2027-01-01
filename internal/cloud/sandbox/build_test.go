package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

func TestRenderDockerfile(t *testing.T) {
	steps := []BuildStep{
		{Type: "RUN", Args: []string{"apt-get update && apt-get install -y curl"}},
		{Type: "ENV", Args: []string{"A", "1", "B", `has "quotes" and spaces`}},
		{Type: "COPY", Args: []string{"app/", "/home/user/app", "user", "0755"}, FilesHash: "abc12345"},
		{Type: "COPY", Args: []string{"app/main.py", "/srv/"}, FilesHash: "abc12345"},
		{Type: "WORKDIR", Args: []string{"/home/user/app"}},
		{Type: "RUN", Args: []string{"pip install -r requirements.txt", "user"}},
		{Type: "USER", Args: []string{"user"}},
	}
	res, err := RenderDockerfile("python:3.12-slim", "", steps)
	if err != nil {
		t.Fatal(err)
	}
	want := `FROM python:3.12-slim
RUN ["/bin/sh", "-c", "apt-get update && apt-get install -y curl"]
ENV A="1" B="has \"quotes\" and spaces"
COPY --chown=user:user --chmod=0755 ["files/abc12345/app", "/home/user/app"]
COPY ["files/abc12345/app/main.py", "/srv/"]
WORKDIR "/home/user/app"
USER user
RUN ["/bin/sh", "-c", "pip install -r requirements.txt"]
USER root
USER user
USER root
`
	if res.Dockerfile != want {
		t.Errorf("Dockerfile:\n%s\nwant:\n%s", res.Dockerfile, want)
	}
	if len(res.Hashes) != 1 || res.User != "user" || res.Workdir != "/home/user/app" {
		t.Errorf("result = %+v", res)
	}

	// Nothing a caller sends may start a new instruction or escape the context.
	for name, st := range map[string]BuildStep{
		"newline in workdir": {Type: "WORKDIR", Args: []string{"/x\nRUN evil"}},
		"newline in env":     {Type: "ENV", Args: []string{"A", "1\nRUN evil"}},
		"bad env key":        {Type: "ENV", Args: []string{"A B", "1"}},
		"bad user":           {Type: "USER", Args: []string{"root\nRUN evil"}},
		"copy escape":        {Type: "COPY", Args: []string{"../etc/passwd", "/x"}, FilesHash: "abc12345"},
		"copy absolute":      {Type: "COPY", Args: []string{"/etc/passwd", "/x"}, FilesHash: "abc12345"},
		"copy no hash":       {Type: "COPY", Args: []string{"a", "/x"}},
		"bad mode":           {Type: "COPY", Args: []string{"a", "/x", "", "9999"}, FilesHash: "abc12345"},
		"unknown":            {Type: "ADD", Args: []string{"x"}},
		"empty run":          {Type: "RUN", Args: []string{" "}},
	} {
		if _, err := RenderDockerfile("python:3.12", "", []BuildStep{st}); !errors.Is(err, ErrBadBuild) {
			t.Errorf("%s: err = %v, want ErrBadBuild", name, err)
		}
	}
	if _, err := RenderDockerfile("python:3.12\nRUN evil", "", nil); !errors.Is(err, ErrBadBuild) {
		t.Error("base image with a newline must be rejected")
	}
}

func TestRenderDockerfileResolvesWorkdir(t *testing.T) {
	for _, tc := range []struct {
		base string
		env  [][]string
		dirs []string
		want string
		line string
	}{
		{"", nil, []string{"/srv", "api"}, "/srv/api", `"api"`},
		{"/srv", nil, []string{"api"}, "/srv/api", `"/srv/api"`},
		{"/srv", nil, []string{`a "quote" 'and' \slash`}, `/srv/a "quote" 'and' \slash`, `"/srv/a \"quote\" 'and' \\slash"`},
		{"/srv/$APP", nil, []string{"api"}, ".", `"api"`}, // parent saved by an older build
		{`/srv/my\ app`, nil, []string{"api"}, ".", `"api"`},
		{"/srv", nil, []string{"api", "/opt", "web"}, "/opt/web", `"web"`},
		{"", nil, []string{"api"}, "", ""},
		{"old-relative", nil, []string{"api"}, "", ""},
		{"", [][]string{{"APP", "app"}}, []string{"/srv/$APP"}, "/srv/app", `"/srv/$APP"`},
		{"", [][]string{{"APP_HOME", "/app"}}, []string{"$APP_HOME"}, "/app", `"$APP_HOME"`},
		{"/parent", [][]string{{"APP_HOME", "/app"}}, []string{"${APP_HOME}/api"}, "/app/api", `"${APP_HOME}/api"`},
		{"", [][]string{{"APP", "one/two"}, {"APP", "other", "DIR", "$APP"}}, []string{"/srv/$DIR/../api"}, "/srv/one/api", `"/srv/$DIR/../api"`},
		{"/parent", nil, []string{"$IMAGE_HOME"}, ".", `"$IMAGE_HOME"`},
		{"", nil, []string{"/srv/$BASE_APP", "api"}, ".", `"api"`},
		{".", nil, []string{"api"}, ".", `"api"`},
		{"", nil, []string{"$IMAGE_HOME", "/new"}, "/new", `"/new"`},
		{"", [][]string{{"APP", strings.Repeat("a", 3000)}, {"APP", "$APP$APP"}}, []string{"/srv/$APP"}, ".", `"/srv/$APP"`},
	} {
		var steps []BuildStep
		for _, assignments := range tc.env {
			steps = append(steps, BuildStep{Type: "ENV", Args: assignments})
		}
		for _, dir := range tc.dirs {
			steps = append(steps, BuildStep{Type: "WORKDIR", Args: []string{dir}})
		}
		res, err := RenderDockerfile("example.org/app", tc.base, steps)
		if tc.want == "" {
			if !errors.Is(err, ErrBadBuild) || !strings.Contains(err.Error(), "use an absolute path") {
				t.Errorf("base %q, dirs %q: want an absolute-path error, got %v", tc.base, tc.dirs, err)
			}
			continue
		}
		if err != nil || res.Workdir != tc.want || !strings.HasSuffix(res.Dockerfile, "WORKDIR "+tc.line+"\n") {
			t.Errorf("base %q, dirs %q: got %+v, %v; want %q and %s", tc.base, tc.dirs, res, err, tc.want, tc.line)
		}
	}
}

func TestBuildObjects(t *testing.T) {
	res, _ := RenderDockerfile("python:3.12", "", []BuildStep{{Type: "COPY", Args: []string{"a", "/a"}, FilesHash: "abc12345"}})
	cm, pod := BuildObjects(Config{}, BuildRequest{
		ProjectID: "p1", TemplateID: "t1", BuildID: "b1", Image: testRegistry + "/p1/t1:b1",
		Result: res, CPU: 2, MemoryGiB: 4, FetchURL: func(h string) string { return "https://api/fetch/" + h },
	})
	if !strings.Contains(digStr(cm, "data", "fetch.list"), "abc12345 https://api/fetch/abc12345") {
		t.Errorf("fetch list: %v", cm["data"])
	}
	b, _ := json.Marshal(pod)
	js := string(b)
	for _, want := range []string{`"runtimeClassName":"gvisor"`, `"automountServiceAccountToken":false`, `"--no-push"`, `"activeDeadlineSeconds":1800`} {
		if !strings.Contains(js, want) {
			t.Errorf("pod lacks %s", want)
		}
	}
	// The push secret is mounted ONLY in the push container: user code (kaniko) never sees it.
	inits, _ := dig(pod, "spec", "initContainers").([]any)
	for _, c := range inits {
		cb, _ := json.Marshal(c)
		if strings.Contains(string(cb), "push-secret") {
			t.Errorf("init container %s mounts the push secret", digStr(c.(map[string]any), "name"))
		}
	}
}

// Both flags matter: an OCI layout can contain a Docker manifest, and crane's tar
// loader reconstructs Docker schema 2 even when kaniko built an OCI image.
func TestBuildObjectsOCIOutput(t *testing.T) {
	for _, base := range []string{"scratch", "python:3.12", "registry.example.org/base@sha256:" + strings.Repeat("a", 64)} {
		t.Run(base, func(t *testing.T) {
			res, err := RenderDockerfile(base, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			image := testRegistry + "/p1/t1:b1"
			_, pod := BuildObjects(Config{}, BuildRequest{
				ProjectID: "p1", TemplateID: "t1", BuildID: "b1", Base: base, Image: image,
				Result: res, CPU: 1, MemoryGiB: 1, FetchURL: func(string) string { return "" },
			})
			kaniko := firstInitContainer(pod, "kaniko")
			args := kaniko["args"].([]any)
			for _, want := range []any{"--no-push", "--image-format=oci", "--oci-layout-path=/out/image", "--destination=" + image} {
				if !slices.Contains(args, want) {
					t.Errorf("kaniko args lack %s: %v", want, args)
				}
			}
			for _, arg := range args {
				if strings.HasPrefix(str(arg), "--tar-path") || strings.HasPrefix(str(arg), "--tarPath") {
					t.Errorf("tar output would lose OCI manifest types on crane load: %v", args)
				}
			}
			push := dig(pod, "spec", "containers").([]any)[0].(map[string]any)
			wantPush := []any{"push", "/out/image", image, "--image-refs", "/dev/termination-log"}
			if !slices.Equal(push["args"].([]any), wantPush) {
				t.Errorf("push must load the OCI directory and report its digest: %v", push["args"])
			}
			if kaniko["image"] != kanikoImage || push["image"] != craneImage {
				t.Error("the output format fix must keep the pinned build tools")
			}
		})
	}
}

func TestBuildState(t *testing.T) {
	pod := func(phase string, status map[string]any) map[string]any {
		st := map[string]any{"phase": phase, "startTime": "2026-11-06T06:00:00Z"}
		for k, v := range status {
			st[k] = v
		}
		return map[string]any{
			"metadata": map[string]any{"labels": map[string]any{LabelTemplateID: "t1"}},
			"spec":     map[string]any{"initContainers": []any{map[string]any{"name": "kaniko", "resources": map[string]any{"limits": map[string]any{"cpu": "2", "memory": "4Gi"}}}}},
			"status":   st,
		}
	}
	ok := pod("Succeeded", map[string]any{"containerStatuses": []any{map[string]any{"name": "push", "state": map[string]any{"terminated": map[string]any{
		"exitCode": 0, "startedAt": "2026-11-06T06:00:00Z", "finishedAt": "2026-11-06T06:02:00Z", "message": testRegistry + "/p1/t1:b1@sha256:abcd\n"}}}}})
	if s := buildStateOf(ok); s.Status != BuildReady || s.Digest != "sha256:abcd" {
		t.Errorf("ready: %+v", s)
	}
	if d := buildData(ok); d["status"] != StatusDeleted || d["endedAt"] != "2026-11-06T06:02:00Z" || d["cpu"] != 2 || d["kind"] != "build" {
		t.Errorf("finished build payload: %v", d)
	}
	failed := pod("Failed", map[string]any{"initContainerStatuses": []any{
		map[string]any{"name": "fetch", "state": map[string]any{"terminated": map[string]any{"exitCode": 0}}},
		map[string]any{"name": "kaniko", "state": map[string]any{"terminated": map[string]any{"exitCode": 1, "finishedAt": "2026-11-06T06:01:00Z"}}},
	}})
	if s := buildStateOf(failed); s.Status != BuildError || s.Step != "kaniko" || !strings.Contains(s.Reason, "build step") {
		t.Errorf("failed: %+v", s)
	}
	if s := buildStateOf(pod("Running", nil)); s.Status != BuildBuilding {
		t.Errorf("running: %+v", s)
	}
	if d := buildData(pod("Running", map[string]any{"containerStatuses": []any{map[string]any{"name": "push", "state": map[string]any{"running": map[string]any{"startedAt": "2026-11-06T06:00:00Z"}}}}})); d["status"] != StatusRunning || d["runningSince"] != "2026-11-06T06:00:00Z" {
		t.Errorf("running payload: %v", d)
	}
}

func TestBuildPollingWaitsForTerminalPodPhase(t *testing.T) {
	ctx := t.Context()
	f := newFake()
	s := NewWithAPI(f, testConfig(), "svc")
	const startedAt, finishedAt = "2026-11-06T06:00:00Z", "2026-11-06T06:02:00Z"
	digest := "sha256:" + strings.Repeat("a", 64)
	pod := map[string]any{"metadata": map[string]any{
		"name": "build-b1", "namespace": BuildNamespace, "labels": map[string]any{LabelProject: "p1"},
	}}
	for i, step := range []struct {
		phase, build, usage string
	}{
		{"", BuildWaiting, StatusPending},
		{"Running", BuildBuilding, StatusRunning},
		{"Unknown", BuildBuilding, StatusPending},
		{"Running", BuildBuilding, StatusRunning},
		{"Succeeded", BuildReady, StatusDeleted},
	} {
		status := map[string]any{"phase": step.phase}
		if step.phase != "" {
			state := map[string]any{"running": map[string]any{"startedAt": startedAt}}
			if step.phase == "Succeeded" {
				state = map[string]any{"terminated": map[string]any{"startedAt": startedAt, "finishedAt": finishedAt, "message": digest}}
			}
			status["containerStatuses"] = []any{map[string]any{"name": "push", "state": state}}
		}
		pod["status"] = status
		if err := f.ApplyCore(ctx, "pods", pod); err != nil {
			t.Fatal(err)
		}
		st, err := s.BuildPodState(ctx, "p1", "b1")
		if err != nil || st == nil {
			t.Fatalf("poll %d: build state %v, err %v", i, st, err)
		}
		if st.Status != step.build {
			t.Errorf("poll %d: pod phase %q reported build %q, want %q", i, step.phase, st.Status, step.build)
		}
		data, err := s.BuildData(ctx, "b1")
		if err != nil {
			t.Fatal(err)
		}
		wantEnd := ""
		if step.phase == "Succeeded" {
			wantEnd = finishedAt
			if st.Digest != digest {
				t.Errorf("poll %d: digest %q, want %q", i, st.Digest, digest)
			}
		}
		if data["status"] != step.usage || str(data["endedAt"]) != wantEnd {
			t.Errorf("poll %d: usage status %v, endedAt %v; want %q, %q", i, data["status"], data["endedAt"], step.usage, wantEnd)
		}
	}
}

func TestBuildUsageWaitsForConfirmedPhase(t *testing.T) {
	// A late poll sees a terminated container before Kubernetes reports the pod's final phase.
	start := time.Date(2026, 11, 6, 6, 0, 0, 0, time.UTC)
	end := start.Add(2 * time.Minute)
	push := map[string]any{"name": "push", "state": map[string]any{"terminated": map[string]any{
		"startedAt": start.Format(time.RFC3339), "finishedAt": end.Format(time.RFC3339), "message": "sha256:" + strings.Repeat("a", 64),
	}}}
	provider := billingresource.NewSandboxProvider()
	for _, phase := range []string{"Unknown", "", "Succeeded"} {
		pod := map[string]any{"status": map[string]any{"phase": phase, "containerStatuses": []any{push}}}
		row := &cloud.CloudResource{ID: "b1", Data: buildData(pod)}
		resources, err := provider.GetBillingInformation(t.Context(), billingapi.BillingContext{}, row)
		if err != nil {
			t.Fatal(err)
		}
		if phase != "Succeeded" {
			if len(resources) != 0 || row.Data["endedAt"] != nil {
				t.Errorf("phase %q must not advance billing or end usage: %+v", phase, row.Data)
			}
		} else if len(resources) != 1 || resources[0].DeletedAt == nil || !resources[0].DeletedAt.Equal(end) || row.Info == nil || row.Info.CreatedAt == nil || !row.Info.CreatedAt.Equal(start) {
			t.Errorf("recovered build must be billable for exactly its two confirmed minutes: %+v", row)
		}
	}
}

// Listing never deletes a terminal worker before the platform durably archives its diagnostics.
func TestListBuildsRetainsForArchive(t *testing.T) {
	f := newFake()
	s := NewWithAPI(f, Config{TemplateRegistry: "registry.example.org/sandbox-templates", Templates: map[string]Template{"py": {Image: "x"}}}, "svc")
	s.now = func() time.Time { return time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC) }
	pod := map[string]any{
		"metadata": map[string]any{"name": "build-b1", "namespace": BuildNamespace, "labels": map[string]any{LabelBuild: "b1", LabelProject: "p1", LabelTemplateID: "t1"}},
		"status": map[string]any{"phase": "Succeeded", "startTime": "2026-11-06T07:00:00Z", "containerStatuses": []any{map[string]any{"name": "push",
			"state": map[string]any{"terminated": map[string]any{"exitCode": 0, "startedAt": "2026-11-06T07:00:00Z", "finishedAt": "2026-11-06T07:05:00Z", "message": "r@sha256:1"}}}}},
	}
	_ = f.ApplyCore(context.Background(), "pods", pod)
	got, err := s.ListBuilds(context.Background(), "p1")
	if err != nil || got["build-b1"]["status"] != StatusDeleted {
		t.Fatalf("finished build must still be reported: %v %v", got, err)
	}
	if p, _ := f.GetCore(context.Background(), "pods", BuildNamespace, "build-b1"); p == nil {
		t.Error("a finished build must survive until its durable archive is confirmed")
	}
}

func TestCloneSaved(t *testing.T) {
	cfg := Config{Envd: true, Templates: map[string]Template{"py": {Image: "python:3.12", CPU: 1, MemoryGiB: 2}}}
	pub := false
	cr := BuildCR(cfg, "svc", Spec{ID: "sbx-00000001", ProjectID: "p1", Template: "py", CPU: 1, MemoryGiB: 2,
		Env: map[string]string{"A": "1"}, AllowPublicTraffic: &pub, envdToken: "tok", trafficToken: "ttok"}, time.Unix(0, 0))
	clone, id := CloneSaved(cr)
	if id == "sbx-00000001" || digStr(clone, "metadata", "name") != id || digStr(clone, "spec", "podTemplate", "metadata", "labels", LabelSandboxID) != id {
		t.Fatalf("clone id not applied: %s", id)
	}
	b, _ := json.Marshal(clone)
	if strings.Contains(string(b), `"tok"`) || strings.Contains(string(b), `"ttok"`) {
		t.Error("a fork must not share the source's tokens")
	}
	if !strings.Contains(string(b), `"name":"A","value":"1"`) {
		t.Error("a fork keeps the source's env")
	}
	if digStr(cr, "metadata", "name") != "sbx-00000001" {
		t.Error("CloneSaved must not modify its input")
	}
}

func TestAutoPauseLifecycle(t *testing.T) {
	f := newFake()
	s := NewWithAPI(f, Config{Templates: map[string]Template{"py": {Image: "python:3.12", CPU: 1, MemoryGiB: 2}}}, "svc")
	now := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	sp := Spec{ProjectID: "p1", Template: "py", TimeoutSeconds: 600, AutoPause: true}
	if _, err := s.CreateSandbox(context.Background(), &sp); err != nil {
		t.Fatal(err)
	}
	cr := f.crs[NamespaceFor("p1")+"/"+sp.ID]
	cr["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True", "lastTransitionTime": now.Format(time.RFC3339)}}}
	if _, err := s.GetSandbox(context.Background(), "p1", sp.ID); err != nil {
		t.Fatal(err)
	}
	if digStr(cr, "metadata", "annotations", AnnotationEndAt) != "2026-11-06T10:10:00Z" || digStr(cr, "spec", "shutdownTime") != "2026-11-06T10:25:00Z" {
		t.Fatalf("auto-pause end/shutdown: %v / %v", digStr(cr, "metadata", "annotations", AnnotationEndAt), digStr(cr, "spec", "shutdownTime"))
	}
	if d := sandboxData(cr); d["shutdownTime"] != "2026-11-06T10:10:00Z" {
		t.Errorf("the customer-facing end is end-at: %v", d["shutdownTime"])
	}
	if due, _ := s.DueForAutoPause(context.Background()); len(due) != 0 {
		t.Errorf("not due yet: %v", due)
	}
	now = now.Add(11 * time.Minute)
	if due, _ := s.DueForAutoPause(context.Background()); len(due) != 1 || due[0].ID != sp.ID || due[0].ProjectID != "p1" {
		t.Errorf("due after end-at: %v", due)
	}
}

func TestSavedResumeOnlyCurrentCuratedLibraryGetsPullSecret(t *testing.T) {
	f := newFake()
	cfg := Config{TemplateRegistry: "registry.example/t", Templates: map[string]Template{"py": {Image: "external.example/library/python:3.12", CPU: 1, MemoryGiB: 2}, "library": {Image: "registry.example/library/python:3.12", CPU: 1, MemoryGiB: 2}}}
	for _, name := range []string{"py", "library"} {
		s := NewWithAPI(f, cfg, "svc")
		cr := BuildCR(cfg, "svc", Spec{ID: "sbx-00000001", ProjectID: "p1", Template: name, CPU: 1, MemoryGiB: 2}, time.Now().Add(time.Hour))
		if e := s.ResumeSandbox(context.Background(), "p1", cr, cfg.Templates[name].Image, time.Now().Add(time.Hour), nil); e != nil {
			t.Fatal(e)
		}
		got := f.crs[NamespaceFor("p1")+"/sbx-00000001"]
		private := dig(got, "spec", "podTemplate", "spec", "imagePullSecrets") != nil
		if private != (name == "library") || firstContainer(got)["image"] != cfg.Templates[name].Image {
			t.Fatal("curated pull-secret/source mismatch")
		}
	}
}

// A built-in image mirrored to the registry (library/**) needs the project's pull Secret too: the kubelet checks it
// even for an image the prepull pod already pulled. The portal never writes that Secret itself any more (the
// registry's account sync does, one account per project), so a shared source in sandbox-system is not copied.
func TestRegistryImagesGetTheProjectPullSecret(t *testing.T) {
	cfg := Config{TemplateRegistry: "192.0.2.10/t", Templates: map[string]Template{
		"base": {Image: "192.0.2.10/library/sandbox-base:1@sha256:" + strings.Repeat("b", 64), CPU: 1, MemoryGiB: 1},
		"py":   {Image: "docker.io/library/python:3.12", CPU: 1, MemoryGiB: 1},
		"evil": {Image: "192.0.2.100/library/x:1", CPU: 1, MemoryGiB: 1},
	}}
	for tpl, want := range map[string]bool{"base": true, "py": false, "evil": false} {
		cr := BuildCR(cfg, "svc", Spec{ID: "sbx-00000001", ProjectID: "p1", Template: tpl, CPU: 1, MemoryGiB: 1}, time.Unix(0, 0))
		got := dig(cr, "spec", "podTemplate", "spec", "imagePullSecrets")
		if (got != nil) != want {
			t.Errorf("%s: imagePullSecrets %v, want present=%v", tpl, got, want)
		}
	}
	f := newFake()
	f.secrets["sandbox-system/"+TemplatePullSecret] = map[string][]byte{".dockerconfigjson": []byte(`{"auths":{}}`)}
	if err := NewWithAPI(f, cfg, "svc").EnsureProjectNamespace(context.Background(), "p1", nil); err != nil {
		t.Fatal(err)
	}
	if sec, _ := f.GetCore(context.Background(), "secrets", NamespaceFor("p1"), TemplatePullSecret); sec != nil {
		t.Error("the shared sandbox-system pull secret was copied into the project namespace")
	}
}

// TestBuildBaseCredentials: only the `base` init container ever mounts a registry credential, and
// only when the build needs one; kaniko (user RUN steps) builds offline from base's cache.
func TestBuildBaseCredentials(t *testing.T) {
	res, _ := RenderDockerfile("python:3.12", "", []BuildStep{{Type: "RUN", Args: []string{"echo hi"}}})
	containers := func(pod map[string]any) map[string]map[string]any {
		out := map[string]map[string]any{}
		for _, k := range []string{"initContainers", "containers"} {
			cs, _ := dig(pod, "spec", k).([]any)
			for _, c := range cs {
				m := c.(map[string]any)
				out[str(m["name"])] = m
			}
		}
		return out
	}
	mounts := func(c map[string]any) string { b, _ := json.Marshal(c["volumeMounts"]); return string(b) }
	for auth, secret := range map[BaseAuth]string{BaseAuthNone: "", BaseAuthRegistry: "registry-build-p1", BaseAuthUser: "build-b1-base"} {
		_, pod := BuildObjects(Config{}, BuildRequest{ProjectID: "p1", TemplateID: "t1", BuildID: "b1", Image: testRegistry + "/p1/t1:b1",
			Result: res, Base: "python:3.12", BaseAuth: auth, FetchURL: func(string) string { return "" }})
		cs := containers(pod)
		order := []string{}
		for _, c := range dig(pod, "spec", "initContainers").([]any) {
			order = append(order, str(c.(map[string]any)["name"]))
		}
		if strings.Join(order, ",") != "fetch,base,kaniko,prepare-output" {
			t.Fatalf("init order = %v", order)
		}
		for _, name := range []string{"fetch", "kaniko", "prepare-output"} {
			if m := mounts(cs[name]); strings.Contains(m, "secret") || strings.Contains(m, "/docker") {
				t.Errorf("auth %d: %s mounts a credential: %s", auth, name, m)
			}
		}
		vols, _ := json.Marshal(dig(pod, "spec", "volumes"))
		hasBase := strings.Contains(mounts(cs["base"]), "base-secret")
		if (secret != "") != hasBase || (secret != "" && !strings.Contains(string(vols), `"secretName":"`+secret+`"`)) {
			t.Errorf("auth %d: base secret mount=%v, volumes=%s", auth, hasBase, vols)
		}
		args, _ := json.Marshal(cs["kaniko"]["args"])
		for _, want := range []string{`"--dockerfile=/pinned/Dockerfile"`, `"--cache=true"`, `"--cache-dir=/cache"`, `"--credential-helpers="`} {
			if !strings.Contains(string(args), want) {
				t.Errorf("kaniko args lack %s: %s", want, args)
			}
		}
		if env, _ := json.Marshal(cs["base"]["env"]); !strings.Contains(string(env), `"name":"SRC","value":"python:3.12"`) {
			t.Errorf("base env = %s", env)
		}
	}
}

func TestStartBuildUserSecretOwnedByPod(t *testing.T) {
	f := newFake()
	s := NewWithAPI(f, Config{}, "svc")
	res, _ := RenderDockerfile("ghcr.io/acme/app:1", "", nil)
	err := s.StartBuild(context.Background(), BuildRequest{ProjectID: "p1", TemplateID: "t1", BuildID: "b1", Image: testRegistry + "/p1/t1:b1",
		Result: res, Base: "ghcr.io/acme/app:1", BaseAuth: BaseAuthUser, BaseDockerConfig: []byte(`{"auths":{}}`), FetchURL: func(string) string { return "" }})
	if err != nil {
		t.Fatal(err)
	}
	sec, _ := f.GetCore(context.Background(), "secrets", BuildNamespace, "build-b1-base")
	if sec == nil {
		t.Fatal("no credentials secret")
	}
	owners, _ := dig(sec, "metadata", "ownerReferences").([]any)
	if len(owners) != 1 || str(owners[0].(map[string]any)["kind"]) != "Pod" || str(owners[0].(map[string]any)["name"]) != "build-b1" {
		t.Errorf("secret must be owned by the build pod: %v", owners)
	}
}

// A build mounts the project's own build account (written by the registry's account sync), never a shared one: the
// push container always, the base container for an image on the sandbox registry. StartBuild makes the project's
// namespace first (the sync derives the accounts from it), leaves its quota alone and writes no Secret itself.
func TestStartBuildUsesTheProjectBuildAccount(t *testing.T) {
	f := newFake()
	f.secrets["sandbox-system/"+TemplatePullSecret] = map[string][]byte{".dockerconfigjson": []byte(`{"auths":{}}`)}
	s := NewWithAPI(f, Config{}, "svc")
	base := testRegistry + "/p1/t0@sha256:" + strings.Repeat("a", 64)
	res, _ := RenderDockerfile(base, "", nil)
	if err := s.StartBuild(context.Background(), BuildRequest{ProjectID: "p1", TemplateID: "t1", BuildID: "b1", Image: testRegistry + "/p1/t1:b1",
		Result: res, Base: base, BaseAuth: BaseAuthRegistry, FetchURL: func(string) string { return "" }}); err != nil {
		t.Fatal(err)
	}
	if l := f.namespaces[NamespaceFor("p1")]; l[LabelTenant] != "true" || l[LabelService] != "svc" {
		t.Errorf("the project namespace was not made: %v", l)
	}
	if len(f.quotas) != 0 {
		t.Errorf("a build must not touch the project's quota: %v", f.quotas)
	}
	pod, _ := f.GetCore(context.Background(), "pods", BuildNamespace, "build-b1")
	if vols, _ := json.Marshal(dig(pod, "spec", "volumes")); strings.Count(string(vols), `"secretName":"registry-build-p1"`) != 2 ||
		!strings.Contains(string(vols), `"configMap":{"name":"registry-ca","optional":true}`) {
		t.Errorf("push and base must mount the project's build account and the registry CA: %s", vols)
	}
	// crane in base and push trusts the registry's own CA (Zot's certificate is not from a public CA).
	for _, k := range []string{"initContainers", "containers"} {
		for _, c := range dig(pod, "spec", k).([]any) {
			m := c.(map[string]any)
			env, _ := json.Marshal(m["env"])
			if n := str(m["name"]); (n == "base" || n == "push") != strings.Contains(string(env), `"SSL_CERT_DIR"`) {
				t.Errorf("%s: SSL_CERT_DIR %s", n, env)
			}
		}
	}
	for k := range f.core {
		if strings.HasPrefix(k, "secrets/") {
			t.Errorf("StartBuild wrote a Secret %s", k)
		}
	}
	snap := SnapshotObjects(Config{}, SnapshotRequest{ProjectID: "p2", TemplateID: "t", BuildID: "b2", Base: "x", Image: "y", LayerURL: "z"})
	if v, _ := json.Marshal(dig(snap, "spec", "volumes")); !strings.Contains(string(v), `"secretName":"registry-build-p2"`) {
		t.Errorf("a snapshot pushes with its project's build account: %s", v)
	}
}

func TestTemplateOfSavedKeepsStartAsRoot(t *testing.T) {
	cfg := Config{Envd: true, Templates: map[string]Template{"ci": {Image: "ci", CPU: 1, MemoryGiB: 1, StartCmd: "serve", StartAsRoot: true}}}
	cr := BuildCR(cfg, "svc", Spec{ID: "sbx-00000001", ProjectID: "p1", Template: "ci", CPU: 1, MemoryGiB: 1}, time.Unix(0, 0))
	if tm := TemplateOfSaved(cr); !tm.StartAsRoot || tm.StartCmd != "serve" {
		t.Errorf("a snapshot of a startAsRoot sandbox must keep it: %+v", tm)
	}
	if got := (Template{Command: []string{"sleep", "infinity"}}).Start(); got != "'sleep' 'infinity'" && got != "sleep infinity" {
		t.Errorf("Start() from Command = %q", got)
	}
}

func TestSandboxCRKeepsLiteralDollars(t *testing.T) {
	const text, escaped = `$$ $(NAME) $(NONE)`, `$$$$ $$(NAME) $$(NONE)`
	tm := Template{Image: "image", Command: []string{"echo", text}, StartCmd: text, ReadyCmd: text, User: text, Workdir: "/" + text}
	spec := Spec{ID: "sbx-00000001", ProjectID: "p1", Custom: &tm, Env: map[string]string{"NAME": "value", "TEXT": text}}
	for _, envd := range []bool{false, true} {
		cfg := Config{Envd: envd}
		if err := spec.Validate(cfg); err != nil {
			t.Fatal(err)
		}
		saved := BuildCR(cfg, "svc", spec, time.Unix(0, 0))
		container := firstContainer(saved)
		env := map[string]string{}
		for _, e := range container["env"].([]any) {
			m := e.(map[string]any)
			env[str(m["name"])] = str(m["value"])
		}
		if env["TEXT"] != escaped || spec.Env["TEXT"] != text {
			t.Errorf("envd=%t: CR or spec did not preserve literal env", envd)
		}
		if !envd {
			if got := container["command"].([]any); !slices.Equal(got, []any{RuntimeMountPath + "/sandbox-init", "-native", "echo", escaped}) {
				t.Errorf("native command = %v", got)
			}
			continue
		}
		for _, key := range []string{"PROXCLOUD_START_CMD", "PROXCLOUD_READY_CMD", "PROXCLOUD_DEFAULT_USER"} {
			if env[key] != escaped {
				t.Errorf("%s = %q, want %q", key, env[key], escaped)
			}
		}
		if env["PROXCLOUD_DEFAULT_WORKDIR"] != "/"+escaped {
			t.Errorf("CR workdir = %q", env["PROXCLOUD_DEFAULT_WORKDIR"])
		}
		snapshot := TemplateOfSaved(saved)
		if snapshot.StartCmd != tm.StartCmd || snapshot.ReadyCmd != tm.ReadyCmd || snapshot.User != tm.User || snapshot.Workdir != tm.Workdir {
			t.Errorf("snapshot changed runtime settings: %+v", snapshot)
		}
		for _, e := range container["env"].([]any) {
			m := e.(map[string]any)
			if m["name"] == "PROXCLOUD_START_CMD" {
				m["value"] = "echo $$" // Older CRs had unescaped values.
			}
		}
		if got := TemplateOfSaved(saved).StartCmd; got != "echo $" {
			t.Errorf("legacy snapshot start command = %q, want the command kubelet delivered", got)
		}
	}
}

// testRegistry stands in for a provider's config.sandbox.templateRegistry.
const testRegistry = "registry.example.org/sandbox-templates"

func TestManagedRunPod(t *testing.T) {
	cfg := Config{Shared: true, Import: ImportConfig{Managed: true}}
	for _, auth := range []BaseAuth{BaseAuthNone, BaseAuthRegistry} {
		_, pod := BuildObjects(cfg, BuildRequest{BuildID: "attempt", ProjectID: "project", TemplateID: "template", BaseAuth: auth, Result: &BuildResult{}, ManagedPull: []byte("runtime-password"), ManagedPush: []byte("writer-password")})
		raw, _ := json.Marshal(pod)
		for _, bad := range []string{"runtime-password", "writer-password", "registry-build-", "imagePullSecrets", "\"name\":\"fetch\""} {
			if strings.Contains(string(raw), bad) {
				t.Fatalf("managed pod contains %q", bad)
			}
		}
		if digStr(pod, "spec", "nodeSelector", LabelNodeGroup) != NodeGroupSandbox || digStr(pod, "spec", "runtimeClassName") != "gvisor" || digStr(pod, "spec", "priorityClassName") != "proxcloud-build" || dig(pod, "spec", "automountServiceAccountToken") != false || dig(pod, "spec", "enableServiceLinks") != false || dig(pod, "spec", "activeDeadlineSeconds") != int64(1800) {
			t.Fatal("missing confinement")
		}
		builder := firstInitContainer(pod, "kaniko")
		serialized, _ := json.Marshal(builder)
		if strings.Contains(string(serialized), "secret") || strings.Contains(string(serialized), "/docker\"") || digStr(builder, "resources", "requests", "ephemeral-storage") != "10Gi" {
			t.Fatal(string(serialized))
		}
		if cpu, mem := PodRequests(pod); cpu != 1000 || mem != 2<<30 {
			t.Fatalf("scheduler sees %d mCPU, %d bytes", cpu, mem)
		}
		if strings.Contains(string(raw), "build-attempt-base") != (auth == BaseAuthRegistry) || !strings.Contains(string(raw), "build-attempt-push") {
			t.Fatal("wrong registry login names")
		}
		var scratch int64
		for _, v := range dig(pod, "spec", "volumes").([]any) {
			bytes, _ := ParseMemBytes(dig(v.(map[string]any), "emptyDir", "sizeLimit"))
			scratch += bytes
		}
		if scratch <= 0 || scratch >= 10<<30 {
			t.Fatal("scratch leaves no room for layers and logs")
		}
	}
	if _, err := cfg.BuilderResources(BuildResources{DiskGiB: 9}); err == nil {
		t.Fatal("managed budget may not be overridden")
	}
}

func TestManagedBuildCapacity(t *testing.T) {
	alloc := map[string]any{"cpu": "2", "memory": "4Gi", "ephemeral-storage": "11Gi"}
	spec := map[string]any{}
	nodes := []map[string]any{{"metadata": map[string]any{"name": "worker", "labels": BuildNodeSelector()}, "spec": spec, "status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}, "allocatable": alloc}}}
	request := map[string]any{"cpu": "1", "memory": "2Gi", "ephemeral-storage": "1Gi"}
	pods := []map[string]any{{"spec": map[string]any{"nodeName": "worker", "initContainers": []any{map[string]any{"resources": map[string]any{"requests": request}}}}}}
	if err := ManagedBuildCapacity(nodes, pods); err != nil {
		t.Fatal(err)
	}
	for key, tooMuch := range map[string]string{"cpu": "1001m", "memory": "2049Mi", "ephemeral-storage": "1025Mi"} {
		old := request[key]
		request[key] = tooMuch
		if ManagedBuildCapacity(nodes, pods) == nil {
			t.Fatal(key)
		}
		request[key] = old
	}
	spec["taints"] = []any{map[string]any{"key": taintUnsecured, "effect": "NoSchedule"}}
	if ManagedBuildCapacity(nodes, nil) == nil {
		t.Fatal("unsecured node eligible")
	}
	delete(spec, "taints")
	delete(alloc, "ephemeral-storage")
	if ManagedBuildCapacity(nodes, nil) == nil {
		t.Fatal("unknown capacity admitted")
	}
}

func TestManagedRunEgress(t *testing.T) {
	const network, registry = "192.0.2.0/24", "192.0.2.4"
	render := renderSandboxChart(t, "shared", "--set", "builds.enabled=true,builds.registryAddress="+registry+",guardrail.extraDeny[0]="+network)
	for _, obj := range yamlDocs(t, render) {
		if digStr(obj, "metadata", "name") != "build-egress" {
			continue
		}
		if !BuildEgressReady(obj, network, registry) || BuildEgressReady(obj, "198.51.100.0/24", registry) || BuildEgressReady(obj, network, "192.0.2.5") {
			t.Fatal("build must match the live platform and registry fence")
		}
		return
	}
	t.Fatal("missing build-egress policy")
}
