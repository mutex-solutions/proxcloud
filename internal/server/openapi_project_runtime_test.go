package server

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/coding"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/internal/platform/mcp"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
)

// TestOpenAPIProjectRuntimeShapes verifies the documented runner-pool, function, sandbox and GitHub
// response/request schemas against the Go JSON tags and the handler wire maps that serialize them.
func TestOpenAPIProjectRuntimeShapes(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(openAPIJSON, &doc); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	pauseReason := map[string]any{"code": "disabled", "message": "not offered"}
	zeroMap := func(keys ...string) map[string]any {
		m := map[string]any{}
		for _, k := range keys {
			m[k] = any(nil)
		}
		return m
	}
	codingTask := project.CodingTask{Reason: "r", Model: "m", SandboxID: "s", Deadline: &now, Change: &coding.ChangeInfo{}, Publishing: true, Pull: &project.CodingPull{}}
	for _, tc := range []struct {
		schema       string
		zero, filled any
	}{
		{"RunnerPoolSize", runners.Size{}, runners.Size{VCPUs: 2, RAMMiB: 4096, DiskGiB: 30}},
		{"RunnerJob", project.RunnerJobView{}, project.RunnerJobView{RunID: 1, JobID: "j1", Start: now, Finish: now, Completed: true, Lost: false, Deadline: now,
			Repository: "acme/app", Result: "succeeded", WaitSeconds: new(int64(3)), IO: &runners.JobIO{ReadBytes: 1}}},
		{"RunnerJobIO", runners.JobIO{}, runners.JobIO{ReadBytes: 1, WrittenBytes: 2}},
		{"RunnerPoolVMCounts", runners.VMCounts{}, runners.VMCounts{Starting: 1, Idle: 1, Busy: 1, Removing: 1}},
		{"RunnerPool", map[string]any{
			"id": "", "name": "", "organization": "", "group": "", "serviceId": "", "flavorId": "",
			"minIdle": 0, "max": 0, "longestMinutes": 0, "state": "", "size": map[string]any{},
			"runsOn": "", "assignedWaiting": 0, "vms": map[string]any{},
		}, map[string]any{
			"id": "p1", "name": "pool", "organization": "acme", "group": "Default", "serviceId": "svc1", "flavorId": "small",
			"minIdle": 1, "max": 2, "longestMinutes": 360, "state": "ACTIVE", "size": map[string]any{"vcpus": 2, "ramMb": 4096, "diskGb": 30},
			"runsOn": "runs-on: pool", "assignedWaiting": 1, "operation": "RESUME_PENDING",
			"bootFailures": 3, "drainReason": runners.DrainPublicGroup, "vms": map[string]any{}, "capacityReason": runners.ShortNode,
			"networkId": "v1", "networkMode": runners.NetworkStatic,
		}},
		{"RunnerPoolQuota", zeroMap("servers", "vcpus", "ramMb", "diskGb", "networks", "floatingIps"), map[string]any{
			"servers": 1, "vcpus": 2, "ramMb": 4096, "diskGb": 30, "networks": 0, "floatingIps": 0,
		}},
		{"RunnerPoolPreview", zeroMap("runsOn", "quota", "standby", "jobDeadlineMinutes", "admissionConfigured"), map[string]any{
			"runsOn": "runs-on: pool", "quota": map[string]any{}, "standby": 1, "jobDeadlineMinutes": 390, "admissionConfigured": true,
		}},
		{"RunnerPoolVM", zeroMap("id", "state", "reservedAt", "deadline"), map[string]any{
			"id": "vm1", "state": "ready", "reservedAt": now, "deadline": now,
		}},
		{"RunnerPoolJob", zeroMap("vmId", "job", "provenMinutes"), map[string]any{
			"vmId": "vm1", "job": map[string]any{}, "provenMinutes": 4,
		}},
		{"BareMetalOffers", project.BareMetalOffers{}, project.BareMetalOffers{Limit: 1}},
		{"BareMetalClass", project.BareMetalClass{}, project.BareMetalClass{GPUModel: "x", GPUCount: 1, Currency: "USD", Monthly: "1"}},
		{"BareMetalImage", project.MetalImage{}, project.MetalImage{GPU: true}},
		{"BareMetalNetwork", project.BareMetalNetwork{}, project.BareMetalNetwork{CIDR: "10.0.0.0/24"}},
		{"BareMetalServer", project.BareMetalServer{}, project.BareMetalServer{Step: "checking", Power: "on", Operation: "off", Fault: "x", KeyName: "k", IP: "10.0.0.10", Gateway: "10.0.0.1",
			CIDR: "10.0.0.0/24", CreatedAt: now, DeliveredAt: &now, ReturnedAt: &now}},
		{"BareMetalISO", project.BareMetalISO{}, project.BareMetalISO{DNS: []string{"192.0.2.53"}, Deadline: &now}},
		{"FunctionRegistryAuth", function.RegistryAuth{}, function.RegistryAuth{Server: "ghcr.io", Username: "u", Version: "v1"}},
		{"FunctionRegistryAuthRequest", zeroMap("username", "password"), map[string]any{"server": "ghcr.io", "username": "u", "password": "p"}},
		{"FunctionRegistryAuthView", zeroMap("server", "username", "setAt"), map[string]any{"server": "ghcr.io", "username": "u", "setAt": now}},
		{"FunctionImageFollowView", zeroMap("tag", "paused"), map[string]any{"tag": "latest", "paused": true}},
		{"FunctionImageFollowRequest", zeroMap("tag"), map[string]any{"tag": "latest", "paused": true}},
		{"FunctionSourceView", map[string]any{
			"linkId": "", "repositoryId": int64(0), "branch": "", "rootDir": "", "dockerfile": "",
			"autoDeploy": false, "repository": "", "paused": false,
		}, map[string]any{
			"linkId": "1", "repositoryId": int64(2), "branch": "main", "rootDir": "", "dockerfile": "", "buildMethod": "buildpacks",
			"autoDeploy": true, "repository": "acme/app", "paused": false, "buildId": "b1", "head": "abc", "sourceError": "x",
		}},
		// Shape coverage includes both mutually exclusive keys, not a valid request.
		{"FunctionSourceRequest", zeroMap("linkId", "repositoryId", "branch"), map[string]any{
			"linkId": "1", "repositoryId": int64(2), "branch": "main", "rootDir": "", "dockerfile": "Dockerfile", "buildMethod": "buildpacks", "autoDeploy": true,
		}},
		{"FunctionNetwork", map[string]any{}, map[string]any{
			"allowOut": []string{"example.org"}, "denyOut": []string{"10.0.0.0/8"}, "dnsServers": []string{"1.1.1.1"}, "allowInternet": false,
		}},
		{"FunctionPublicRateLimit", zeroMap("rps", "burst"), map[string]any{"rps": 20, "burst": 40}},
		{"FunctionView", map[string]any{
			"id": "", "serviceId": "", "name": "", "image": "", "port": 0, "cpuMillis": 0, "memoryMi": 0,
			"minInstances": 0, "idleSeconds": 0, "maxInstances": 0, "concurrency": 0, "exposure": "",
			"host": "", "url": "", "status": "", "instances": 0, "suspended": false,
		}, map[string]any{
			"id": "fn1", "serviceId": "svc1", "name": "app", "image": "ghcr.io/a/b:1", "port": 8080, "cpuMillis": 250, "memoryMi": 256,
			"env": map[string]any{"K": "V"}, "command": []string{"cmd"}, "args": []string{"arg"}, "secretNames": []string{"S"},
			"secretsVersion": "sv1", "network": map[string]any{}, "minInstances": 0, "idleSeconds": 300, "maxInstances": 1,
			"concurrency": 50, "exposure": "private", "auth": "token", "publicRateLimit": map[string]any{"rps": 1, "burst": 2},
			"source": map[string]any{}, "host": "app.example.org", "url": "https://app.example.org", "status": "READY",
			"reason": "Rollout", "instances": 1, "suspended": false, "lastError": "x", "secretsSetAt": map[string]any{"S": now},
			"registryAuth": map[string]any{"server": "ghcr.io", "username": "u", "setAt": now}, "tokenSetAt": now,
			"imageFollow": map[string]any{"tag": "latest", "paused": false}, "currentDeployment": map[string]any{"id": "d1", "seq": 1, "image": "i"},
			"lastActiveAt": now, "createdAt": now, "updatedAt": now, "warning": "widened",
		}},
		{"FunctionDeploymentRef", zeroMap("id", "seq", "image"), map[string]any{"id": "d1", "seq": 1, "image": "i", "deployedAt": now}},
		{"FunctionDeployment", map[string]any{
			"id": "", "functionId": "", "projectId": "", "seq": 0, "image": "", "port": 0, "cpuMillis": 0, "memoryMi": 0, "state": "",
		}, map[string]any{
			"id": "d1", "buildId": "b1", "commit": "abc", "functionId": "fn1", "projectId": "p1", "seq": 1, "image": "i",
			"port": 8080, "cpuMillis": 250, "memoryMi": 256, "env": map[string]any{"K": "V"}, "command": []string{"cmd"},
			"args": []string{"arg"}, "secretNames": []string{"S"}, "secretsVersion": "sv1",
			"registryAuth": map[string]any{"server": "ghcr.io", "username": "u", "version": "v1"}, "network": map[string]any{},
			"imageDigest": "sha256:x", "registryId": "r1", "pinning": true, "unpin": true, "rollbackOf": 1, "state": "ACTIVE",
			"message": "x", "createdAt": now, "finishedAt": now,
		}},
		{"FunctionToken", zeroMap("token", "tokenSetAt"), map[string]any{"token": "t", "tokenSetAt": now}},
		{"FunctionLogs", zeroMap("logs"), map[string]any{"logs": "line"}},
		{"FunctionBuild", map[string]any{
			"id": "", "state": "", "trigger": "", "repository": "", "linkId": "", "repositoryId": int64(0), "branch": "",
			"rootDir": "", "dockerfile": "", "autoDeploy": false, "commit": "", "createdAt": time.Time{},
		}, map[string]any{
			"id": "b1", "state": "QUEUED", "trigger": "push", "repository": "acme/app", "linkId": "1", "repositoryId": int64(2),
			"branch": "main", "rootDir": "", "dockerfile": "", "buildMethod": "buildpacks", "autoDeploy": true, "commit": "abc", "digest": "sha256:x",
			"deploymentId": "d1", "reason": "x", "createdAt": now, "endedAt": now,
		}},
		{"FunctionBuildRequested", zeroMap("requested"), map[string]any{"requested": true}},
		{"FunctionBuildLogStage", zeroMap("phase", "text", "truncated"), map[string]any{"phase": "fetch", "text": "ok", "truncated": false}},
		{"FunctionBuildLogAttempt", map[string]any{"archived": false, "lost": false, "stages": nil}, map[string]any{
			"archived": true, "lost": false, "stages": []any{map[string]any{"phase": "fetch", "text": "ok", "truncated": false}},
		}},
		{"FunctionBuildLogs", map[string]any{"attempts": []any{}}, map[string]any{"attempts": []any{map[string]any{}}}},
		{"SandboxAPIKey", zeroMap("id", "projectId", "name", "hint", "createdAt"), map[string]any{
			"id": "k1", "projectId": "p1", "serviceId": "svc1", "sub": "s1", "kind": "service_account",
			"serviceAccountId": "a1", "madeBy": "s1", "name": "key", "hint": "e2b_1234…abcd", "createdAt": now, "lastUsedAt": now,
		}},
		{"SandboxAPIKeyCreated", zeroMap("id", "key", "name", "hint", "createdAt"), map[string]any{
			"id": "k1", "key": "e2b_" + strings.Repeat("a", 40), "name": "key", "hint": "e2b_1234…abcd", "createdAt": now, "serviceId": "svc1",
		}},
		{"SandboxAPIKeyRequest", map[string]any{}, map[string]any{"name": "key"}},
		{"PausedSandbox", map[string]any{
			"sandboxId": "", "serviceId": "", "state": "", "pausedAt": nil, "resumeAvailable": false, "resumeUnavailableReason": "",
		}, map[string]any{
			"sandboxId": "sb1", "serviceId": "svc1", "state": "paused", "pausedAt": now, "resumeAvailable": false, "resumeUnavailableReason": "held",
		}},
		{"PausedSandboxResumeRequest", map[string]any{}, map[string]any{"timeoutSeconds": 300}},
		{"PausedSandboxResumeResult", zeroMap("sandboxId", "resourceId"), map[string]any{"sandboxId": "sb1", "resourceId": "r1"}},
		{"SandboxTemplateBuildResources", sandbox.BuildResources{}, sandbox.BuildResources{CPU: 1, MemoryGiB: 2, DiskGiB: 10}},
		{"SandboxTemplateGPU", sandbox.GPURequest{}, sandbox.GPURequest{Model: "a10", Count: 1}},
		{"SandboxTemplateBuildStage", sandbox.BuildStage{}, sandbox.BuildStage{Phase: "fetch", State: "ready", Reason: "x", Message: "y", ExitCode: ptrInt(1), Signal: 1, CPU: "1", Memory: "2", Disk: "3"}},
		{"SandboxTemplateDiagnostics", map[string]any{"revision": 0}, map[string]any{
			"revision": 1, "stages": []any{map[string]any{}}, "podReason": "x", "podMessage": "y", "warnings": []string{"w"},
			"logsUnavailable": true, "truncated": true, "archivedAt": now, "cleanedAt": now, "lastCaptureAt": now,
			"terminalTail": []string{"tail"}, "lossReason": "x",
		}},
		{"SandboxTemplateBuild", map[string]any{
			"buildID": "", "status": "", "mode": "", "buildResources": map[string]any{}, "tags": []string{},
		}, map[string]any{
			"buildID": "b1", "status": "ready", "reason": "x", "step": "fetch", "mode": "build", "source": "img", "image": "img@sha256:x",
			"digest": "sha256:x", "buildResources": map[string]any{"buildCpu": 1, "buildMemoryGiB": 2, "buildDiskGiB": 10},
			"diagnostics": map[string]any{"revision": 1}, "tags": []string{"default"}, "startCmd": "s", "readyCmd": "r", "createdAt": now, "finishedAt": now,
		}},
		{"SandboxTemplate", map[string]any{
			"id": "", "name": "", "aliases": []string{}, "kind": "", "mode": "", "cpu": 0, "memoryGiB": 0,
			"status": "", "ready": false, "builds": []any{},
		}, map[string]any{
			"id": "t1", "serviceId": "svc1", "name": "base", "aliases": []string{"latest"}, "kind": "snapshot", "mode": "snapshot",
			"source": "img", "image": "img@sha256:x", "digest": "sha256:x", "cpu": 1, "memoryGiB": 2,
			"gpu": map[string]any{"model": "a10", "count": 1}, "sizeBytes": int64(10), "sourceSandbox": "sb1",
			"status": "ready", "ready": true, "builds": []any{map[string]any{}}, "createdAt": now, "updatedAt": now,
		}},
		{"SandboxTemplateReason", zeroMap("code", "message"), map[string]any{"code": "x", "message": "y"}},
		{"SandboxTemplateRuntimeCapabilities", zeroMap("cpu", "memoryGiB", "maxCpu", "maxMemoryGiB"), map[string]any{
			"cpu": 1, "memoryGiB": 2, "maxCpu": 4, "maxMemoryGiB": 8,
		}},
		{"SandboxTemplateBuildCapabilities", zeroMap("cpu", "memoryGiB", "diskGiB", "maxCpu", "maxMemoryGiB", "maxDiskGiB", "maxConcurrent"), map[string]any{
			"cpu": 1, "memoryGiB": 2, "diskGiB": 10, "maxCpu": 4, "maxMemoryGiB": 8, "maxDiskGiB": 20, "maxConcurrent": 2,
		}},
		{"SandboxTemplateCapabilities", map[string]any{
			"runtime": map[string]any{}, "build": map[string]any{}, "buildEnabled": false, "managedImport": false,
			"importEnabled": false, "trustedWorkerAvailable": false, "warmingEnabled": false,
			"snapshotCaptureEnabled": false, "savedLifecycleEnabled": false, "savedLifecycleReason": "",
		}, map[string]any{
			"runtime": map[string]any{}, "build": map[string]any{}, "buildEnabled": true, "baseBuildReason": pauseReason,
			"buildReason": pauseReason, "importReason": pauseReason, "snapshotCaptureReason": pauseReason,
			"managedImport": true, "importEnabled": true, "trustedWorkerAvailable": true, "warmingEnabled": true,
			"snapshotCaptureEnabled": true, "savedLifecycleEnabled": true, "savedLifecycleReason": "held",
		}},
		{"SandboxTemplateImportRequest", zeroMap("source", "name"), map[string]any{
			"source": "img", "name": "tpl", "aliases": []string{"a"}, "tags": []string{"default"}, "cpuCount": 1, "memoryMB": 2048,
			"user": "u", "workdir": "/w", "startCmd": "s", "readyCmd": "r", "registry": map[string]any{"username": "u", "password": "p"},
		}},
		{"SandboxTemplateImportResult", zeroMap("templateID", "buildID", "status", "aliases", "reused"), map[string]any{
			"templateID": "t1", "buildID": "b1", "status": "building", "aliases": []string{"tpl"}, "reused": false,
		}},
		{"SandboxTemplateAliasesRequest", map[string]any{}, map[string]any{"aliases": []string{"a"}}},
		{"SandboxTemplateAliases", zeroMap("aliases"), map[string]any{"aliases": []string{"tpl", "a"}}},
		{"SandboxTemplateWarmCoverage", sandbox.WarmCoverage{}, sandbox.WarmCoverage{Enabled: true, Image: "img", Pool: "p", Pulled: 1, Total: 2, Ready: true, ExpiresAt: now}},
		{"SandboxTemplateBuildAccepted", zeroMap("templateID", "buildID", "status"), map[string]any{"templateID": "t1", "buildID": "b1", "status": "building"}},
		{"SandboxTemplateBuildLogs", map[string]any{
			"templateID": "", "buildID": "", "status": "", "reason": "", "step": "", "logs": []string{},
			"nextLogsOffset": 0, "buildResources": map[string]any{}, "diagnostics": nil,
		}, map[string]any{
			"templateID": "t1", "buildID": "b1", "status": "ready", "reason": "", "step": "", "logs": []string{"line"},
			"nextLogsOffset": 1, "buildResources": map[string]any{}, "diagnostics": map[string]any{"revision": 1},
		}},
		{"GitHubRepository", githubapp.Repository{}, githubapp.Repository{ID: 1, FullName: "acme/app", Private: true, DefaultBranch: "main"}},
		{"GitHubInstallation", githubapp.Installation{}, githubapp.Installation{ID: 1, Account: "acme", Repositories: []githubapp.Repository{{ID: 1, FullName: "acme/app"}}}},
		{"GitHubConnectResponse", zeroMap("url"), map[string]any{"url": "https://github.com/login"}},
		{"GitHubBuildsGrant", zeroMap("purpose", "buildsEnabled", "installations"), map[string]any{
			"purpose": "builds", "buildsEnabled": true, "installations": []any{map[string]any{}},
		}},
		{"GitHubAgentsGrant", zeroMap("purpose", "installations"), map[string]any{"purpose": "agents", "installations": []any{}}},
		{"CodingOptions", project.CodingOptions{}, project.CodingOptions{}},
		{"CodingKey", coding.Key{}, coding.Key{}},
		{"CodingChange", coding.ChangeInfo{}, coding.ChangeInfo{}},
		{"CodingChangeDetail", project.CodingChangeDetail{}, project.CodingChangeDetail{}},
		{"CodingFile", coding.File{}, coding.File{}},
		{"CodingWarning", coding.Warning{}, coding.Warning{}},
		{"CodingDraftRequest", project.CodingDraftRequest{}, project.CodingDraftRequest{}},
		{"CodingPull", project.CodingPull{}, project.CodingPull{BaseMoved: true}},
		{"CodingMessage", coding.Message{}, coding.Message{}},
		{"CodingTask", project.CodingTask{}, codingTask},
		{"CodingTaskDetail", project.CodingTaskDetail{}, project.CodingTaskDetail{CodingTask: codingTask, Base: "b", Error: "e"}},
		{"GitHubBranches", zeroMap("branches"), map[string]any{"branches": []string{"main"}}},
		{"GitHubRunnerGrant", zeroMap("purpose", "organization", "networkModes"), map[string]any{"purpose": "runners", "organization": "acme", "networkModes": map[string]any{"compute": []string{runners.NetworkStatic}}}},
		{"GitHubCallbackRequest", zeroMap("state"), map[string]any{"state": "st", "code": "c", "repositoryIds": []int64{1}}},
		{"GitHubBuildsSelection", zeroMap("projectId", "installations"), map[string]any{"projectId": "p1", "installations": []any{}, "purpose": "agents"}},
		{"GitHubBuildsSaved", zeroMap("projectId", "saved"), map[string]any{"projectId": "p1", "saved": true, "purpose": "agents"}},
		{"GitHubRunnerCallback", zeroMap("purpose", "organization", "projectId"), map[string]any{"purpose": "runners", "organization": "acme", "projectId": "p1"}},
	} {
		checkOpenAPISchemaShape(t, doc, tc.schema, tc.zero, tc.filled)
	}

	// Request schemas derive their keys from function.Spec plus the handler-only keys.
	fullSpec := function.Spec{
		Name: "app", Snapshot: function.Snapshot{
			Image: "img", Port: 8080, CPUMillis: 250, MemoryMi: 256, Env: map[string]string{"K": "V"},
			Command: []string{"c"}, Args: []string{"a"}, SecretNames: []string{"S"}, SecretsVersion: "v",
			RegistryAuth: &function.RegistryAuth{Server: "s", Username: "u", Version: "v"}, Network: &sandbox.Network{},
		},
		MinInstances: 0, IdleSeconds: 300, MaxInstances: 1, Concurrency: 50, Exposure: "private", Auth: "token",
		PublicRateLimit: &sandbox.RateLimit{RPS: 1, Burst: 2}, GPU: json.RawMessage(`{}`), Source: json.RawMessage(`{}`),
	}
	createProps := append(sortedJSONKeys(t, fullSpec), "secrets")
	slices.Sort(createProps)
	updateProps := append(append([]string{}, createProps...), "imageFollow")
	slices.Sort(updateProps)
	createSchema := openAPISchemaAt(t, doc, "FunctionCreateRequest")
	if got := slices.Sorted(maps.Keys(createSchema["properties"].(map[string]any))); !slices.Equal(got, createProps) {
		t.Errorf("FunctionCreateRequest: properties %v, want %v", got, createProps)
	}
	updateSchema := openAPISchemaAt(t, doc, "FunctionUpdateRequest")
	if got := slices.Sorted(maps.Keys(updateSchema["properties"].(map[string]any))); !slices.Equal(got, updateProps) {
		t.Errorf("FunctionUpdateRequest: properties %v, want %v", got, updateProps)
	}
	if func() bool {
		raw, _ := createSchema["required"].([]any)
		return !slices.Equal(raw, []any{"name"})
	}() {
		t.Errorf("FunctionCreateRequest: required = %v, want [name]", createSchema["required"])
	}
	if raw, ok := updateSchema["required"]; ok {
		t.Errorf("FunctionUpdateRequest: required = %v, want none", raw)
	}
	// Internal fields must not leak into the view/deployment contracts.
	for _, tc := range []struct{ schema, field string }{
		{"FunctionView", "secrets"}, {"FunctionView", "pendingSecrets"}, {"FunctionView", "registryPassword"},
		{"FunctionView", "tokenSha256"}, {"FunctionView", "egressPolicyAt"}, {"FunctionDeployment", "refused"},
		{"FunctionDeployment", "pendingSecrets"}, {"FunctionDeployment", "registryPassword"},
	} {
		props, _ := openAPISchemaAt(t, doc, tc.schema)["properties"].(map[string]any)
		if _, ok := props[tc.field]; ok {
			t.Errorf("%s must not document internal field %q", tc.schema, tc.field)
		}
	}
}

func ptrInt(n int) *int { return &n }

// TestOpenAPIProjectRuntimeOperations verifies each runner-pool, function, sandbox, service-account
// sandbox-key and GitHub operation: typed success shapes, request shapes, query/header parameters,
// effective authentication (inherited bearer security, project-token level and runtime 401), and the
// empty 202/204 responses.
func TestOpenAPIProjectRuntimeOperations(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(openAPIJSON, &doc); err != nil {
		t.Fatal(err)
	}
	paths := doc["paths"].(map[string]any)

	inventory := projectTokenInventory(t)
	type opCase struct {
		method, path   string
		status, kind   string
		dataRef        string
		pagingRef      string
		bodyRef        string
		bodyProps      []string
		bodyRequired   []string
		query, headers []string
	}
	cases := []opCase{
		// runner pools
		{"GET", "/api/v1/project/{id}/runner-pools", "200", "list", "#/components/schemas/RunnerPool", "", "", nil, nil, nil, nil},
		{"POST", "/api/v1/project/{id}/runner-pools", "200", "data", "#/components/schemas/RunnerPool", "", "#/components/schemas/RunnerPoolConfig", nil, nil, nil, nil},
		{"POST", "/api/v1/project/{id}/runner-pools/preview", "200", "data", "#/components/schemas/RunnerPoolPreview", "", "#/components/schemas/RunnerPoolConfig", nil, nil, nil, nil},
		{"GET", "/api/v1/project/{id}/runner-pools/{pool}", "200", "data", "#/components/schemas/RunnerPool", "", "", nil, nil, nil, nil},
		{"PUT", "/api/v1/project/{id}/runner-pools/{pool}", "200", "data", "#/components/schemas/RunnerPool", "", "#/components/schemas/RunnerPoolConfig", nil, nil, nil, nil},
		{"DELETE", "/api/v1/project/{id}/runner-pools/{pool}", "200", "data", "#/components/schemas/RunnerPool", "", "", nil, nil, nil, nil},
		{"POST", "/api/v1/project/{id}/runner-pools/{pool}/drain", "200", "data", "#/components/schemas/RunnerPool", "", "", nil, nil, nil, nil},
		{"POST", "/api/v1/project/{id}/runner-pools/{pool}/resume", "200", "data", "#/components/schemas/RunnerPool", "", "", nil, nil, nil, nil},
		{"GET", "/api/v1/project/{id}/runner-pools/{pool}/vms", "200", "list", "#/components/schemas/RunnerPoolVM", "", "", nil, nil, nil, nil},
		{"GET", "/api/v1/project/{id}/runner-pools/{pool}/jobs", "200", "list", "#/components/schemas/RunnerPoolJob", "", "", nil, nil, nil, nil},
		// physical servers
		{"GET", "/api/v1/project/{id}/baremetal", "200", "list", "#/components/schemas/BareMetalServer", "", "", nil, nil, nil, nil},
		{"POST", "/api/v1/project/{id}/baremetal", "202", "data", "#/components/schemas/BareMetalServer", "", "#/components/schemas/BareMetalOrder", nil, nil, nil, []string{"Idempotency-Key"}},
		{"GET", "/api/v1/project/{id}/baremetal/offers", "200", "data", "#/components/schemas/BareMetalOffers", "", "", nil, nil, nil, nil},
		{"GET", "/api/v1/project/{id}/baremetal/{server}", "200", "data", "#/components/schemas/BareMetalServer", "", "", nil, nil, nil, nil},
		{"GET", "/api/v1/project/{id}/baremetal/{server}/iso", "200", "data", "#/components/schemas/BareMetalISO", "", "", nil, nil, nil, nil},
		{"POST", "/api/v1/project/{id}/baremetal/{server}/iso", "202", "data", "#/components/schemas/BareMetalServer", "", "#/components/schemas/BareMetalISORequest", nil, nil, nil, nil},
		{"POST", "/api/v1/project/{id}/baremetal/{server}/installed", "202", "data", "#/components/schemas/BareMetalServer", "", "", nil, nil, nil, nil},
		{"POST", "/api/v1/project/{id}/baremetal/{server}/power", "202", "data", "#/components/schemas/BareMetalServer", "", "#/components/schemas/BareMetalPowerRequest", nil, nil, nil, nil},
		{"DELETE", "/api/v1/project/{id}/baremetal/{server}", "202", "data", "#/components/schemas/BareMetalServer", "", "", nil, nil, []string{"name"}, nil},
		// functions
		{"GET", "/api/v1/project/{id}/functions", "200", "list", "#/components/schemas/FunctionView", "", "", nil, nil, []string{"location"}, nil},
		{"POST", "/api/v1/project/{id}/functions", "200", "data", "#/components/schemas/FunctionView", "", "#/components/schemas/FunctionCreateRequest", nil, nil, []string{"serviceId"}, []string{"x-service-id"}},
		{"GET", "/api/v1/project/{id}/functions/{fn}", "200", "data", "#/components/schemas/FunctionView", "", "", nil, nil, nil, nil},
		{"PATCH", "/api/v1/project/{id}/functions/{fn}", "200", "data", "#/components/schemas/FunctionView", "", "#/components/schemas/FunctionUpdateRequest", nil, nil, nil, nil},
		{"DELETE", "/api/v1/project/{id}/functions/{fn}", "202", "no-content", "", "", "", nil, nil, nil, nil},
		{"GET", "/api/v1/project/{id}/functions/{fn}/deployments", "200", "list", "#/components/schemas/FunctionDeployment", "", "", nil, nil, nil, nil},
		{"GET", "/api/v1/project/{id}/functions/{fn}/builds", "200", "list", "#/components/schemas/FunctionBuild", "", "", nil, nil, nil, nil},
		{"POST", "/api/v1/project/{id}/functions/{fn}/builds", "200", "data", "#/components/schemas/FunctionBuildRequested", "", "", nil, nil, nil, nil},
		{"GET", "/api/v1/project/{id}/functions/{fn}/builds/{build}/log", "200", "data", "#/components/schemas/FunctionBuildLogs", "", "", nil, nil, nil, nil},
		{"POST", "/api/v1/project/{id}/functions/{fn}/rollback", "200", "data", "#/components/schemas/FunctionView", "", "#/components/schemas/FunctionRollbackRequest", nil, nil, nil, nil},
		{"POST", "/api/v1/project/{id}/functions/{fn}/action", "200", "data", "#/components/schemas/FunctionView", "", "#/components/schemas/FunctionActionRequest", nil, nil, nil, nil},
		{"GET", "/api/v1/project/{id}/functions/{fn}/logs", "200", "data", "#/components/schemas/FunctionLogs", "", "", nil, nil, []string{"tail"}, nil},
		{"GET", "/api/v1/project/{id}/functions/{fn}/domain", "200", "data", "#/components/schemas/FunctionDomainView", "", "", nil, nil, nil, nil},
		{"POST", "/api/v1/project/{id}/functions/{fn}/domain", "202", "data", "#/components/schemas/FunctionDomainView", "", "#/components/schemas/FunctionDomainRequest", nil, nil, nil, nil},
		{"DELETE", "/api/v1/project/{id}/functions/{fn}/domain", "202", "no-content", "", "", "", nil, nil, nil, nil},
		{"POST", "/api/v1/project/{id}/functions/{fn}/token", "200", "data", "#/components/schemas/FunctionToken", "", "", nil, nil, nil, nil},
		// member sandbox api keys
		{"GET", "/api/v1/project/{id}/sandbox-api-keys", "200", "list", "#/components/schemas/SandboxAPIKey", "", "", nil, nil, []string{"location"}, nil},
		{"POST", "/api/v1/project/{id}/sandbox-api-keys", "200", "data", "#/components/schemas/SandboxAPIKeyCreated", "", "#/components/schemas/SandboxAPIKeyRequest", nil, nil, []string{"serviceId"}, []string{"x-service-id"}},
		{"DELETE", "/api/v1/project/{id}/sandbox-api-keys/{keyId}", "200", "empty", "", "", "", nil, nil, nil, nil},
		// service-account sandbox api keys
		{"GET", "/api/v1/project/{id}/service-accounts/{accountId}/sandbox-api-keys", "200", "list", "#/components/schemas/ServiceAccountSandboxKey", "", "", nil, nil, []string{"location"}, nil},
		{"POST", "/api/v1/project/{id}/service-accounts/{accountId}/sandbox-api-keys", "200", "allOf", "#/components/schemas/ServiceAccountSandboxKey", "", "", []string{"name"}, nil, []string{"serviceId"}, []string{"x-service-id"}},
		{"DELETE", "/api/v1/project/{id}/service-accounts/{accountId}/sandbox-api-keys/{keyId}", "200", "empty", "", "", "", nil, nil, nil, nil},
		// paused sandboxes
		{"GET", "/api/v1/project/{id}/sandbox-paused", "200", "list", "#/components/schemas/PausedSandbox", "", "", nil, nil, nil, nil},
		{"POST", "/api/v1/project/{id}/sandbox-paused/{sandboxID}/resume", "200", "data", "#/components/schemas/PausedSandboxResumeResult", "", "#/components/schemas/PausedSandboxResumeRequest", nil, nil, nil, nil},
		{"DELETE", "/api/v1/project/{id}/sandbox-paused/{sandboxID}", "204", "no-content", "", "", "", nil, nil, nil, nil},
		// sandbox templates
		{"GET", "/api/v1/project/{id}/sandbox-templates", "200", "list", "#/components/schemas/SandboxTemplate", "", "", nil, nil, []string{"location", "serviceId"}, []string{"x-service-id"}},
		{"GET", "/api/v1/project/{id}/sandbox-templates/capabilities", "200", "data", "#/components/schemas/SandboxTemplateCapabilities", "", "", nil, nil, []string{"serviceId"}, []string{"x-service-id"}},
		{"POST", "/api/v1/project/{id}/sandbox-templates/import", "202", "data", "#/components/schemas/SandboxTemplateImportResult", "", "#/components/schemas/SandboxTemplateImportRequest", nil, nil, []string{"serviceId"}, []string{"x-service-id"}},
		{"POST", "/api/v1/project/{id}/sandbox-templates/builds", "202", "data", "#/components/schemas/SandboxTemplateBuildAccepted", "", "#/components/schemas/SandboxTemplateBuildRequest", nil, nil, []string{"serviceId"}, []string{"x-service-id"}},
		{"GET", "/api/v1/project/{id}/sandbox-templates/{templateId}/prepare", "200", "data", "#/components/schemas/SandboxTemplateWarmCoverage", "", "", nil, nil, []string{"serviceId"}, []string{"x-service-id"}},
		{"POST", "/api/v1/project/{id}/sandbox-templates/{templateId}/prepare", "200", "data", "#/components/schemas/SandboxTemplateWarmCoverage", "", "", nil, nil, []string{"serviceId"}, []string{"x-service-id"}},
		{"POST", "/api/v1/project/{id}/sandbox-templates/{templateId}/aliases", "200", "data", "#/components/schemas/SandboxTemplateAliases", "", "#/components/schemas/SandboxTemplateAliasesRequest", nil, nil, []string{"serviceId"}, []string{"x-service-id"}},
		{"DELETE", "/api/v1/project/{id}/sandbox-templates/{templateId}/aliases", "200", "data", "#/components/schemas/SandboxTemplateAliases", "", "#/components/schemas/SandboxTemplateAliasesRequest", nil, nil, []string{"serviceId"}, []string{"x-service-id"}},
		{"POST", "/api/v1/project/{id}/sandbox-templates/{templateId}/builds", "202", "data", "#/components/schemas/SandboxTemplateBuildAccepted", "", "#/components/schemas/SandboxTemplateBuildRequest", nil, nil, []string{"serviceId"}, []string{"x-service-id"}},
		{"GET", "/api/v1/project/{id}/sandbox-templates/{templateId}/builds/{buildId}/logs", "200", "data", "#/components/schemas/SandboxTemplateBuildLogs", "", "", nil, nil, []string{"logsOffset", "serviceId"}, []string{"x-service-id"}},
		{"DELETE", "/api/v1/project/{id}/sandbox-templates/{templateId}", "200", "oneOf", "#/components/schemas/EmptySuccess", "", "", nil, nil, []string{"serviceId"}, []string{"x-service-id"}},
		// github App links and callback
		{"GET", "/api/v1/project/{id}/github", "200", "oneOf", "#/components/schemas/GitHubBuildsGrant", "", "", nil, nil, []string{"purpose"}, nil},
		{"GET", "/api/v1/project/{id}/github/branches", "200", "data", "#/components/schemas/GitHubBranches", "", "", nil, nil, []string{"purpose", "linkId", "repositoryId"}, nil},
		{"POST", "/api/v1/project/{id}/github/connect", "200", "data", "#/components/schemas/GitHubConnectResponse", "", "#/components/schemas/GitHubConnectRequest", nil, nil, nil, nil},
		{"POST", "/api/v1/github/callback", "200", "oneOf", "#/components/schemas/GitHubBuildsSelection", "", "#/components/schemas/GitHubCallbackRequest", nil, nil, nil, nil},
		// coding tasks
		{"GET", "/api/v1/project/{id}/coding/keys", "200", "list", "#/components/schemas/CodingKey", "#/components/schemas/OffsetPaging", "", nil, nil, []string{"limit", "offset"}, nil},
		{"POST", "/api/v1/project/{id}/coding/keys", "200", "data", "#/components/schemas/CodingKey", "", "#/components/schemas/CodingKeyRequest", nil, nil, nil, nil},
		{"DELETE", "/api/v1/project/{id}/coding/keys/{key}", "200", "data", "#/components/schemas/CodingKeyDeleted", "", "", nil, nil, nil, nil},
		{"GET", "/api/v1/project/{id}/coding/options", "200", "data", "#/components/schemas/CodingOptions", "", "", nil, nil, nil, nil},
		{"GET", "/api/v1/project/{id}/coding/tasks", "200", "list", "#/components/schemas/CodingTask", "#/components/schemas/OffsetPaging", "", nil, nil, []string{"limit", "offset"}, nil},
		{"POST", "/api/v1/project/{id}/coding/tasks", "200", "data", "#/components/schemas/CodingTaskDetail", "", "#/components/schemas/CodingTaskRequest", nil, nil, nil, []string{"Idempotency-Key"}},
		{"GET", "/api/v1/project/{id}/coding/tasks/{task}", "200", "data", "#/components/schemas/CodingTaskDetail", "", "", nil, nil, nil, nil},
		{"DELETE", "/api/v1/project/{id}/coding/tasks/{task}", "200", "empty", "", "", "", nil, nil, nil, nil},
		{"GET", "/api/v1/project/{id}/coding/tasks/{task}/change", "200", "data", "#/components/schemas/CodingChangeDetail", "", "", nil, nil, nil, nil},
		{"POST", "/api/v1/project/{id}/coding/tasks/{task}/draft", "200", "data", "#/components/schemas/CodingTaskDetail", "", "#/components/schemas/CodingDraftRequest", nil, nil, nil, nil},
		{"POST", "/api/v1/project/{id}/coding/tasks/{task}/messages", "200", "data", "#/components/schemas/CodingTaskDetail", "", "#/components/schemas/CodingMessageRequest", nil, nil, nil, nil},
		{"POST", "/api/v1/project/{id}/coding/tasks/{task}/stop", "200", "data", "#/components/schemas/CodingTaskDetail", "", "", nil, nil, nil, nil},
	}
	if len(cases) != 71 {
		t.Fatalf("operation table = %d, want 71", len(cases))
	}
	router := appRouter(&auth.Authenticator{}, mcp.New(slog.Default(), nil, "", "", ""))
	for _, tc := range cases {
		pathItem, ok := paths[tc.path].(map[string]any)
		if !ok {
			t.Errorf("%s %s: path is not documented", tc.method, tc.path)
			continue
		}
		op, ok := pathItem[strings.ToLower(tc.method)].(map[string]any)
		if !ok {
			t.Errorf("%s %s: operation is not documented", tc.method, tc.path)
			continue
		}
		if _, ok := op["security"]; ok {
			t.Errorf("%s %s: must inherit the bearer security requirement", tc.method, tc.path)
		}
		responses := op["responses"].(map[string]any)
		for _, required := range []string{tc.status, "401", "default"} {
			if _, ok := responses[required]; !ok {
				t.Errorf("%s %s: response %s is not documented", tc.method, tc.path, required)
			}
		}
		if ref := responses["401"].(map[string]any)["$ref"]; ref != "#/components/responses/Unauthorized" {
			t.Errorf("%s %s: 401 = %v", tc.method, tc.path, ref)
		}
		if ref := responses["default"].(map[string]any)["$ref"]; ref != "#/components/responses/Error" {
			t.Errorf("%s %s: default = %v", tc.method, tc.path, ref)
		}
		resp := responses[tc.status].(map[string]any)
		if _, generic := resp["$ref"]; generic {
			t.Errorf("%s %s: response is still a generic Success envelope", tc.method, tc.path)
		}
		headers, _ := resp["headers"].(map[string]any)
		if h, ok := headers["X-Proxcloud-Api-Level"].(map[string]any); !ok || h["$ref"] != "#/components/headers/ApiLevel" {
			t.Errorf("%s %s: %s does not declare X-Proxcloud-Api-Level", tc.method, tc.path, tc.status)
		}
		content, _ := resp["content"].(map[string]any)
		switch tc.kind {
		case "no-content":
			if len(content) != 0 {
				t.Errorf("%s %s: %s must not document a response body", tc.method, tc.path, tc.status)
			}
		case "empty":
			schema := content["application/json"].(map[string]any)["schema"].(map[string]any)
			if schema["properties"].(map[string]any)["data"].(map[string]any)["$ref"] != "#/components/schemas/EmptySuccess" {
				t.Errorf("%s %s: success data = %v, want EmptySuccess", tc.method, tc.path, schema)
			}
		case "list":
			schema := content["application/json"].(map[string]any)["schema"].(map[string]any)
			data := schema["properties"].(map[string]any)["data"].(map[string]any)
			if data["type"] != "array" || data["items"].(map[string]any)["$ref"] != tc.dataRef {
				t.Errorf("%s %s: list data = %v, want array of %s", tc.method, tc.path, data, tc.dataRef)
			}
			if tc.pagingRef != "" {
				paging, _ := schema["properties"].(map[string]any)["paging"].(map[string]any)
				if required, _ := schema["required"].([]any); paging["$ref"] != tc.pagingRef || !slices.Contains(required, any("paging")) {
					t.Errorf("%s %s: paging = %v, required %v, want a required %s", tc.method, tc.path, paging, required, tc.pagingRef)
				}
			}
		case "oneOf":
			schema := content["application/json"].(map[string]any)["schema"].(map[string]any)
			data := schema["properties"].(map[string]any)["data"].(map[string]any)
			if ref, ok := data["$ref"].(string); ok {
				data = openAPISchemaAt(t, doc, strings.TrimPrefix(ref, "#/components/schemas/"))
			}
			oneOf, _ := data["oneOf"].([]any)
			if len(oneOf) == 0 || oneOf[0].(map[string]any)["$ref"] != tc.dataRef {
				t.Errorf("%s %s: data oneOf = %v, want first %s", tc.method, tc.path, oneOf, tc.dataRef)
			}
		case "allOf":
			schema := content["application/json"].(map[string]any)["schema"].(map[string]any)
			data := schema["properties"].(map[string]any)["data"].(map[string]any)
			allOf, _ := data["allOf"].([]any)
			if len(allOf) != 2 || allOf[0].(map[string]any)["$ref"] != tc.dataRef {
				t.Errorf("%s %s: data allOf = %v, want base %s plus key", tc.method, tc.path, data, tc.dataRef)
			}
		case "data":
			schema := content["application/json"].(map[string]any)["schema"].(map[string]any)
			data := schema["properties"].(map[string]any)["data"].(map[string]any)
			if data["$ref"] != tc.dataRef {
				t.Errorf("%s %s: data schema = %v, want %s", tc.method, tc.path, data, tc.dataRef)
			}
		}
		if tc.status == "202" && (tc.path == "/api/v1/project/{id}/functions/{fn}" ||
			tc.path == "/api/v1/project/{id}/runner-pools/{pool}" || tc.path == "/api/v1/project/{id}/runner-pools/{pool}/resume") {
			if _, ok := content["application/json"]; ok {
				t.Errorf("%s %s: empty 202 must have no JSON body", tc.method, tc.path)
			}
		}
		if (tc.method == "DELETE" && tc.path == "/api/v1/project/{id}/runner-pools/{pool}") ||
			(tc.method == "POST" && tc.path == "/api/v1/project/{id}/runner-pools/{pool}/resume") {
			pending := responses["202"].(map[string]any)
			if _, ok := pending["content"]; ok {
				t.Errorf("%s %s: pending 202 must have no body", tc.method, tc.path)
			}
		}
		rb, hasBody := op["requestBody"].(map[string]any)
		wantBody := tc.bodyRef != "" || tc.bodyProps != nil
		if !wantBody {
			checkOpenAPINoRequestBody(t, tc.method, tc.path, op["requestBody"])
		} else if !hasBody {
			t.Errorf("%s %s: requestBody is not documented", tc.method, tc.path)
		} else {
			bodySchema := rb["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
			if tc.bodyRef != "" {
				if bodySchema["$ref"] != tc.bodyRef {
					t.Errorf("%s %s: request schema = %v, want %s", tc.method, tc.path, bodySchema, tc.bodyRef)
				}
			} else {
				got := slices.Sorted(maps.Keys(bodySchema["properties"].(map[string]any)))
				want := slices.Clone(tc.bodyProps)
				slices.Sort(want)
				if !slices.Equal(got, want) {
					t.Errorf("%s %s: request properties %v, want %v", tc.method, tc.path, got, want)
				}
				var gotReq []string
				if raw, ok := bodySchema["required"].([]any); ok {
					for _, v := range raw {
						gotReq = append(gotReq, fmt.Sprint(v))
					}
				}
				slices.Sort(gotReq)
				wantReq := slices.Clone(tc.bodyRequired)
				slices.Sort(wantReq)
				if !slices.Equal(gotReq, wantReq) {
					t.Errorf("%s %s: required request properties %v, want %v", tc.method, tc.path, gotReq, wantReq)
				}
			}
		}
		var gotQuery, gotHeaders []string
		if params, ok := op["parameters"].([]any); ok {
			for _, raw := range params {
				pm, _ := raw.(map[string]any)
				if ref, ok := pm["$ref"].(string); ok {
					parts := strings.Split(ref, "/")
					pm, _ = doc["components"].(map[string]any)["parameters"].(map[string]any)[parts[len(parts)-1]].(map[string]any)
				}
				switch pm["in"] {
				case "query":
					gotQuery = append(gotQuery, fmt.Sprint(pm["name"]))
				case "header":
					gotHeaders = append(gotHeaders, fmt.Sprint(pm["name"]))
				}
			}
		}
		for _, pair := range []struct {
			name      string
			got, want []string
		}{
			{"query parameters", gotQuery, tc.query},
			{"header parameters", gotHeaders, tc.headers},
		} {
			slices.Sort(pair.got)
			want := slices.Clone(pair.want)
			slices.Sort(want)
			if !slices.Equal(pair.got, want) {
				t.Errorf("%s %s: %s %v, want %v", tc.method, tc.path, pair.name, pair.got, want)
			}
		}

		// Effective authentication: project-token level from the route inventory is documented in
		// the description, and an anonymous request is refused by the real app router.
		level := inventory[tc.path][tc.method]
		wantPhrase := map[string]string{
			"":       "Project tokens cannot call this route.",
			"read":   "Project tokens need read level.",
			"manage": "Project tokens need manage level.",
			"full":   "Project tokens need full level.",
		}[level]
		if desc, _ := op["description"].(string); wantPhrase == "" || !strings.Contains(desc, wantPhrase) {
			t.Errorf("%s %s: description %q does not state effective auth %q", tc.method, tc.path, desc, wantPhrase)
		}
		sample := openAPIPlaceholder.ReplaceAllString(tc.path, "x1")
		if auth.IsPublic(sample) {
			t.Errorf("%s %s: target operation must not be public", tc.method, tc.path)
		}
		req := httptest.NewRequest(tc.method, sample, nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s: anonymous request = %d, want 401", tc.method, tc.path, w.Code)
		}
	}

	// No generic Success reference remains anywhere under the covered families.
	for p, raw := range paths {
		if !(p == "/api/v1/github/callback" || strings.Contains(p, "/runner-pools") || strings.HasPrefix(p, "/api/v1/project/{id}/functions") ||
			strings.HasPrefix(p, "/api/v1/project/{id}/sandbox-") || strings.HasPrefix(p, "/api/v1/project/{id}/service-accounts/{accountId}/sandbox-api-keys") ||
			strings.HasPrefix(p, "/api/v1/project/{id}/github")) {
			continue
		}
		for method, opRaw := range raw.(map[string]any) {
			op, ok := opRaw.(map[string]any)
			if !ok {
				continue
			}
			for status, respRaw := range op["responses"].(map[string]any) {
				if resp, ok := respRaw.(map[string]any); ok && resp["$ref"] == "#/components/responses/Success" {
					t.Errorf("%s %s %s: still references the generic Success response", strings.ToUpper(method), p, status)
				}
			}
		}
	}
}

// projectTokenInventory reads the project-token route inventory: path -> method -> minimum level
// (empty string = no project token can call the route). TestProjectTokenRoutesAndTools holds the
// inventory to the real router.
func projectTokenInventory(t *testing.T) map[string]map[string]string {
	t.Helper()
	data, err := os.ReadFile("testdata/project_token_routes.txt")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		for _, op := range fields[1:] {
			access, _, _ := strings.Cut(op, "=")
			method, level, _ := strings.Cut(access, ":")
			if out[fields[0]] == nil {
				out[fields[0]] = map[string]string{}
			}
			out[fields[0]][method] = level
		}
	}
	return out
}
