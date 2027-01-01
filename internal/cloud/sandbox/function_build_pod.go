package sandbox

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/functionarchive"
)

// Intentionally independent of the template builder pin.
const functionKanikoImage = "ghcr.io/osscontainertools/kaniko:v1.29.4@sha256:2084151adcfcc56b8809a229d21511e799c90b13f10bc8ecc8c4e2a010367bc5"
const commitAnnotation = "proxcloud.io/function-build-commit"
const functionRegistryLabel = "proxcloud.io/function-build-registry"

var functionBuildID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,51}$`)
var commitSHA = regexp.MustCompile(`^[a-f0-9]{40}$`)
var pushedDigest = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
var buildpacksVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
var errFunctionBuildIdentity = errors.New("invalid function build identity")

// ValidBuildpacksPin checks the same mirror, version and digest at BOM admission and pod creation.
func ValidBuildpacksPin(ref, image string) bool {
	versionDigest, ok := strings.CutPrefix(ref, "ghcr.io/mutex-solutions/proxcloud-buildpacks-"+image+":")
	version, digest, _ := strings.Cut(versionDigest, "@")
	return ok && len(version) <= 128 && buildpacksVersion.MatchString(version) && pushedDigest.MatchString(digest)
}

func validFunctionJob(j FunctionBuildJob) bool {
	switch j.BuildMethod {
	case "":
		if !functionarchive.ValidPath(j.Dockerfile) {
			return false
		}
	case FunctionBuildpacksMethod:
		if j.Dockerfile != "" {
			return false
		}
	default:
		return false
	}
	for _, s := range []string{j.ProjectID, j.ServiceID, j.FunctionID, j.BuildID, j.AttemptID, j.RegistryID} {
		if !functionBuildID.MatchString(s) {
			return false
		}
	}
	host, _, _ := strings.Cut(j.Destination, "/")
	return buildHost.MatchString(host) && j.Destination == host+"/"+j.ProjectID+"/functions/"+j.FunctionID+":proxcloud-b-"+j.AttemptID && commitSHA.MatchString(j.Commit) && (j.RootDir == "" || functionarchive.ValidPath(j.RootDir))
}

func functionBuildLabels(j FunctionBuildJob) map[string]any {
	return map[string]any{LabelManagedBy: ManagedByValue, LabelService: j.ServiceID, LabelProject: j.ProjectID, LabelBuild: j.AttemptID, LabelFunctionID: j.FunctionID, functionRegistryLabel: j.RegistryID}
}
func functionBuildAnnotations(j FunctionBuildJob) map[string]any {
	return map[string]any{AnnotationBuildOperation: j.BuildID, AnnotationBuildDest: j.Destination, commitAnnotation: j.Commit}
}
func ownsFunctionPod(j FunctionBuildJob, p map[string]any) bool {
	if !validFunctionJob(j) || digStr(p, "metadata", "namespace") != BuildNamespace || digStr(p, "metadata", "name") != buildName(j.AttemptID) || digStr(p, "metadata", "uid") == "" || (j.PodUID != "" && digStr(p, "metadata", "uid") != j.PodUID) {
		return false
	}
	for k, v := range functionBuildLabels(j) {
		if digStr(p, "metadata", "labels", k) != v {
			return false
		}
	}
	for k, v := range functionBuildAnnotations(j) {
		if digStr(p, "metadata", "annotations", k) != v {
			return false
		}
	}
	return true
}
func functionBuildPod(v FunctionBuildSite, j FunctionBuildJob, mbps int) map[string]any {
	type M = map[string]any
	name := buildName(j.AttemptID)
	resources := func(cpu, mem string, request string) M {
		return M{"limits": M{"cpu": cpu, "memory": mem, "ephemeral-storage": "10Gi"}, "requests": M{"cpu": request, "memory": mem, "ephemeral-storage": "10Gi"}}
	}
	security := func(uid int) M {
		return M{"runAsUser": uid, "runAsNonRoot": uid != 0, "allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "capabilities": M{"drop": []any{"ALL"}}}
	}
	ro := func(n, at string) M { return M{"name": n, "mountPath": at, "readOnly": true} }
	emptyDir := func(n, size string) M { return M{"name": n, "emptyDir": M{"sizeLimit": size}} }
	volumes := []any{emptyDir("workspace", "2Gi"), emptyDir("out", "4Gi"),
		M{"name": "archive", "configMap": M{"name": name}},
		M{"name": "writer", "secret": M{"secretName": name + "-push", "items": []any{M{"key": ".dockerconfigjson", "path": "config.json"}}}},
	}
	pushSecurity := security(65532)
	fsGroup := 65532
	var initContainers []any
	if j.BuildMethod == FunctionBuildpacksMethod {
		fsGroup = 1000
		cnbSecurity := security(1001)
		cnbSecurity["runAsGroup"] = fsGroup
		pushSecurity["runAsGroup"] = 65532
		volumes = append(volumes, emptyDir("run", "2Gi"), emptyDir("scratch", "2032Mi"), emptyDir("platform", "16Mi"))
		const runPath = "/out/layout.invalid/run"
		// Kubernetes expands dollar references in container arguments. Pass the literal path.
		rootDir := strings.ReplaceAll(j.RootDir, "$", "$$")
		// Fetch owns the workspace, scratch subpaths, and parent of the nested run-image mount.
		// Creator can write the source but sees platform inputs and the separately pulled run image read-only.
		// Only fetch reads the archive URL; only push reads the writer, after trusted output preparation.
		initContainers = []any{
			M{"name": "fetch", "image": v.FetchImage, "command": []any{"/function-fetch"}, "args": []any{"stage-buildpacks", rootDir},
				"securityContext": cnbSecurity, "resources": resources("1", "128Mi", "100m"),
				"volumeMounts": []any{mount("workspace", "/workspace"), ro("archive", "/archive"), mount("platform", "/platform"), mount("scratch", "/scratch"), mount("out", "/out")}},
			M{"name": "run-image", "image": craneImage, "args": []any{"pull", "--format=oci", "--platform=linux/amd64", v.BuildpacksRun, runPath + "/base"},
				"securityContext": cnbSecurity, "resources": resources("1", "512Mi", "100m"), "volumeMounts": []any{mount("run", runPath)}},
			M{"name": "creator", "image": v.BuildpacksBuilder, "command": []any{"/cnb/lifecycle/creator"},
				"args": []any{"-layout", "-layout-dir", "/out", "-run", "/platform/run.toml", "-run-image", "layout.invalid/run:base",
					"-app", path.Join("/workspace/source", rootDir), "-layers", "/layers", "-platform", "/platform", "-order", "/platform/order.toml", "-skip-restore", "layout.invalid/app:result"},
				"env":             []any{M{"name": "CNB_PLATFORM_API", "value": "0.15"}, M{"name": "CNB_EXPERIMENTAL_MODE", "value": "warn"}, M{"name": "HOME", "value": "/home/cnb"}, M{"name": "TMPDIR", "value": "/tmp"}},
				"securityContext": cnbSecurity, "resources": resources("1", "2Gi", "250m"),
				"volumeMounts": []any{mount("workspace", "/workspace"), ro("platform", "/platform"), mount("out", "/out"), ro("run", runPath),
					M{"name": "scratch", "mountPath": "/layers", "subPath": "layers"}, M{"name": "scratch", "mountPath": "/home/cnb", "subPath": "home"}, M{"name": "scratch", "mountPath": "/tmp", "subPath": "tmp"}}},
			M{"name": "prepare-output", "image": v.FetchImage, "command": []any{"/function-fetch"}, "args": []any{"prepare-buildpacks-output"},
				"securityContext": cnbSecurity, "resources": resources("1", "128Mi", "100m"), "volumeMounts": []any{mount("out", "/out")}},
		}
	} else {
		root := path.Join("/workspace/source", j.RootDir)
		args := []any{"--context=dir://" + root, "--dockerfile=" + path.Join(root, j.Dockerfile), "--no-push", "--no-push-cache", "--cache=false", "--credential-helpers=", "--image-format=oci", "--oci-layout-path=/out/image", "--destination=" + j.Destination}
		for _, mirror := range v.Mirrors {
			args = append(args, "--registry-mirror="+mirror)
		}
		env := []any{}
		for _, k := range []string{"FF_KANIKO_CONFINE_CONTEXT_ROOT", "FF_KANIKO_CONFINE_COPY_DEST", "FF_KANIKO_CONFINE_COPY_SOURCE", "FF_KANIKO_CONFINE_HARDLINK_TARGET"} {
			env = append(env, M{"name": k, "value": "true"})
		}
		for _, k := range []string{"KUBERNETES_SERVICE_HOST", "KUBERNETES_SERVICE_PORT", "KUBERNETES_SERVICE_PORT_HTTPS", "KUBERNETES_PORT", "KUBERNETES_PORT_443_TCP", "KUBERNETES_PORT_443_TCP_ADDR", "KUBERNETES_PORT_443_TCP_PORT", "KUBERNETES_PORT_443_TCP_PROTO"} {
			env = append(env, M{"name": k, "value": ""})
		}
		initContainers = []any{
			M{"name": "fetch", "image": v.FetchImage, "command": []any{"/function-fetch"}, "args": []any{j.RootDir, j.Dockerfile}, "securityContext": security(65532), "resources": resources("1", "128Mi", "100m"), "volumeMounts": []any{mount("workspace", "/workspace"), ro("archive", "/archive")}},
			M{"name": "kaniko", "image": functionKanikoImage, "args": args, "env": env, "securityContext": M{"runAsUser": 0, "allowPrivilegeEscalation": false}, "resources": resources("1", "2Gi", "250m"), "volumeMounts": []any{ro("workspace", "/workspace"), mount("out", "/out")}},
			M{"name": "prepare-output", "image": craneDebugImage, "command": []any{"/busybox/sh", "-c", buildOutputScript}, "securityContext": security(0), "resources": resources("1", "128Mi", "100m"), "volumeMounts": []any{mount("out", "/out")}},
		}
	}
	annotations := functionBuildAnnotations(j)
	annotations["kubernetes.io/egress-bandwidth"] = fmt.Sprintf("%dM", mbps)
	return M{"apiVersion": "v1", "kind": "Pod", "metadata": M{"namespace": BuildNamespace, "name": name, "labels": functionBuildLabels(j), "annotations": annotations}, "spec": M{
		"runtimeClassName": "gvisor", "nodeSelector": BuildNodeSelector(), "automountServiceAccountToken": false, "enableServiceLinks": false,
		"priorityClassName": "proxcloud-build", "activeDeadlineSeconds": int64(BuildTimeout.Seconds()), "terminationGracePeriodSeconds": int64(5), "restartPolicy": "Never",
		"securityContext": M{"fsGroup": fsGroup, "seccompProfile": M{"type": "RuntimeDefault"}}, "volumes": volumes, "initContainers": initContainers,
		"containers": []any{M{"name": "push", "image": craneImage, "args": []any{"push", "/out/image", j.Destination, "--image-refs", "/dev/termination-log"},
			"securityContext": pushSecurity, "env": []any{M{"name": "DOCKER_CONFIG", "value": "/docker"}}, "resources": resources("1", "512Mi", "100m"), "volumeMounts": []any{ro("out", "/out"), ro("writer", "/docker")}}},
	}}
}

func (s *Service) StartFunctionBuild(ctx context.Context, v FunctionBuildSite, j FunctionBuildJob, archive string, push []byte) (string, error) {
	api, ok := s.api.(interface {
		CreateCoreUID(context.Context, string, map[string]any) (string, error)
		CreateCore(context.Context, string, map[string]any) error
	})
	if !ok || !validFunctionJob(j) || j.PodUID != "" || s.serviceID != j.ServiceID || !strings.HasPrefix(j.Destination, v.RegistryHost+"/") || !functionarchive.ValidURL(archive) || len(push) == 0 || len(push) > 65536 {
		return "", errFunctionBuildIdentity
	}
	if j.BuildMethod == FunctionBuildpacksMethod && (!ValidBuildpacksPin(v.BuildpacksBuilder, "builder") || !ValidBuildpacksPin(v.BuildpacksRun, "run")) {
		return "", ErrFunctionBuildFence
	}
	if err := s.FunctionBuildFence(ctx, v); err != nil {
		return "", err
	}
	if err := s.CheckBuildCapacity(ctx); err != nil {
		return "", err
	}
	pod := functionBuildPod(v, j, s.cfg.EgressMbps)
	uid, err := api.CreateCoreUID(ctx, "pods", pod)
	if err != nil || uid == "" {
		return "", errors.New("function build pod create not confirmed")
	}
	j.PodUID = uid
	live, err := s.api.GetCore(ctx, "pods", BuildNamespace, buildName(j.AttemptID))
	if err != nil || !ownsFunctionPod(j, live) {
		return uid, errFunctionBuildIdentity
	}
	cm := map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "immutable": true, "metadata": map[string]any{"name": buildName(j.AttemptID), "namespace": BuildNamespace, "ownerReferences": workerOwner(j.AttemptID, uid), "labels": functionBuildLabels(j)}, "data": map[string]any{"url": archive}}
	if err = api.CreateCore(ctx, "configmaps", cm); err != nil {
		return uid, errors.New("function build source mount unavailable")
	}
	if err = s.workerSecret(ctx, api.CreateCore, j.ProjectID, j.AttemptID, uid, buildName(j.AttemptID)+"-push", push); err != nil {
		return uid, errors.New("function build writer mount unavailable")
	}
	return uid, nil
}
