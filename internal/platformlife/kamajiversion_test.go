package platformlife

import (
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	kamajiList = "/apis/controlplane.cluster.x-k8s.io/v1alpha2/kamajicontrolplanes"
	kamajiPath = "/apis/controlplane.cluster.x-k8s.io/v1alpha2/namespaces/tenant/kamajicontrolplanes/demo-kamaji-cp"
	tenantPath = "/apis/kamaji.clastix.io/v1alpha1/namespaces/tenant/tenantcontrolplanes/demo-kamaji-cp"
	ownerPath  = "/apis/cluster.x-k8s.io/v1beta2/namespaces/tenant/clusters/demo"
	checkKey   = "proxcloud.io/kamaji-version-check"
)

// Kamaji finished the upgrade but the Cluster API provider missed the change.
func staleKamaji(w *fakeSeed, ns, cluster, want, live string) string {
	w.tick = nil // keep both controllers' status as recorded, not the etcd upgrade simulation's
	name := cluster + "-kamaji-cp"
	path := "/apis/controlplane.cluster.x-k8s.io/v1alpha2/namespaces/" + ns + "/kamajicontrolplanes/" + name
	w.put(path, map[string]any{
		"metadata": map[string]any{"name": name, "namespace": ns, "resourceVersion": "31",
			"ownerReferences": []any{map[string]any{"kind": "Cluster", "name": cluster}},
			"annotations":     map[string]any{"argocd.argoproj.io/tracking-id": "keep"}},
		"spec": map[string]any{"version": want}, "status": map[string]any{"version": "v1.36.8"},
	})
	w.put("/apis/cluster.x-k8s.io/v1beta2/namespaces/"+ns+"/clusters/"+cluster, meta(cluster, nil))
	w.put("/apis/kamaji.clastix.io/v1alpha1/namespaces/"+ns+"/tenantcontrolplanes/"+name, map[string]any{
		"metadata": map[string]any{"name": name, "namespace": ns},
		"status":   map[string]any{"kubernetesResources": map[string]any{"version": map[string]any{"status": "Ready", "version": live}}},
	})
	return path
}

func TestKamajiVersionCheck(t *testing.T) {
	s := newLostSite(t)
	ready(s.node, "True")
	s.mutate(func(_ *Run, in *Installation, _ *Secrets) { in.Status.TargetBOM = &BOMRef{Release: "next"} })
	staleKamaji(s.wl, "tenant", "demo", "v1.37.4", "1.37.4")
	sandbox := staleKamaji(s.wl, SandboxClusterName, SandboxClusterName, "1.37.4", "v1.37.4")
	staleKamaji(s.wl, "other", "demo", "v1.37.4", "v1.36.8") // same name, not ready at the new version
	before := jsonOf(s.wl.obj(kamajiPath))
	_, log := s.look(t)
	if !slices.Equal(s.wl.writes, []string{"PATCH " + sandbox, "PATCH " + kamajiPath}) || strings.Count(log, "\n") != 2 || !strings.Contains(log, "tenant/demo-kamaji-cp") {
		t.Fatalf("writes %v, log %q", s.wl.writes, log)
	}
	kcp := s.wl.obj(kamajiPath)
	value := str(kcp, "metadata", "annotations", checkKey)
	version, stamp, _ := strings.Cut(value, " ")
	if at, err := time.Parse(time.RFC3339, stamp); err != nil || time.Since(at).Abs() > time.Minute || version != "1.37.4" {
		t.Fatalf("version check %q", value)
	}
	if got := jsonOf(mergePatch(kcp, map[string]any{"metadata": map[string]any{"annotations": map[string]any{checkKey: nil}}})); got != before {
		t.Fatalf("changed more than one annotation: %s", got)
	}
	// Another portal replica has not seen the first pass. The annotation still limits it, even across version changes.
	s.job = &LostMachines{Store: s, Log: s.r.Log}
	dig(kcp, "metadata", "annotations").(map[string]any)[checkKey] = "1.37.3 " + time.Now().Add(-110*time.Second).UTC().Format(time.RFC3339)
	if _, log := s.look(t); s.wl.writeCount() != 2 || log != "" {
		t.Fatalf("checked twice: %v, %q", s.wl.writes, log)
	}
	dig(kcp, "metadata", "annotations").(map[string]any)[checkKey] = version + " " + time.Now().Add(-121*time.Second).UTC().Format(time.RFC3339)
	s.look(t) // the 15-second machine pass does not check versions again yet
	if s.wl.writeCount() != 2 {
		t.Fatalf("checked every machine pass: %v", s.wl.writes)
	}
	s.job.lastVersionCheck = time.Now().Add(-time.Minute)
	s.look(t)
	if s.wl.writeCount() != 3 || s.wl.writes[2] != "PATCH "+kamajiPath {
		t.Fatalf("no retry after two minutes: %v", s.wl.writes)
	}
}

func TestKamajiVersionCheckLeavesAlone(t *testing.T) {
	paused := map[string]any{"metadata": map[string]any{"annotations": map[string]any{"cluster.x-k8s.io/paused": ""}}}
	deleting := map[string]any{"metadata": map[string]any{"deletionTimestamp": "2026-01-01T00:00:00Z"}}
	for _, c := range []struct {
		name, path string
		patch      map[string]any
	}{
		{"same version", kamajiPath, map[string]any{"status": map[string]any{"version": "1.37.4"}}},
		{"new cluster", kamajiPath, map[string]any{"status": nil}},
		{"no target", kamajiPath, map[string]any{"spec": nil}},
		{"no revision", kamajiPath, map[string]any{"metadata": map[string]any{"resourceVersion": nil}}},
		{"no owner", kamajiPath, map[string]any{"metadata": map[string]any{"ownerReferences": nil}}},
		{"remote control plane", kamajiPath, map[string]any{"spec": map[string]any{"deployment": map[string]any{"externalClusterReference": map[string]any{"name": "remote"}}}}},
		{"provider paused", kamajiPath, paused},
		{"provider deleting", kamajiPath, deleting},
		{"cluster paused", ownerPath, map[string]any{"spec": map[string]any{"paused": true}}},
		{"cluster annotated", ownerPath, paused},
		{"cluster deleting", ownerPath, deleting},
		{"Kamaji paused", tenantPath, map[string]any{"metadata": map[string]any{"annotations": map[string]any{"kamaji.clastix.io/paused": ""}}}},
		{"tenant deleting", tenantPath, deleting},
		{"not Ready", tenantPath, map[string]any{"status": map[string]any{"kubernetesResources": map[string]any{"version": map[string]any{"status": "Upgrading"}}}}},
		{"old version", tenantPath, map[string]any{"status": map[string]any{"kubernetesResources": map[string]any{"version": map[string]any{"version": "v1.36.8"}}}}},
		{"list failed", kamajiList, nil},
		{"cluster read failed", ownerPath, nil},
		{"tenant read failed", tenantPath, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newLostSite(t)
			ready(s.node, "True")
			staleKamaji(s.wl, "tenant", "demo", "v1.37.4", "v1.37.4")
			if c.patch == nil {
				s.wl.refuse = map[string]denial{"GET " + c.path: {503, "unavailable"}}
			} else {
				s.wl.put(c.path, mergePatch(s.wl.obj(c.path), c.patch))
			}
			_, log := s.look(t)
			if s.wl.writeCount() != 0 || (c.patch == nil) != strings.Contains(log, "unavailable") {
				t.Fatalf("writes %v, log %q", s.wl.writes, log)
			}
			if c.path == kamajiPath && slices.Contains(s.wl.callsOf("sa"), "GET "+ownerPath) {
				t.Fatal("read the owner for a control plane that needs no check")
			}
		})
	}
}

func TestKamajiVersionCheckConflictsWithConcurrentChange(t *testing.T) {
	s := newLostSite(t)
	ready(s.node, "True")
	staleKamaji(s.wl, "tenant", "demo", "v1.37.4", "v1.37.4")
	s.wl.onRead = func(path string) {
		if path == tenantPath { // paused after the list
			m := s.wl.objs[kamajiPath]["metadata"].(map[string]any)
			m["resourceVersion"] = "32"
			m["annotations"].(map[string]any)["cluster.x-k8s.io/paused"] = ""
		}
	}
	if _, log := s.look(t); annotated(s.wl.obj(kamajiPath), checkKey) || !strings.Contains(log, "409") {
		t.Fatalf("changed a newer revision or did not see the conflict: %s", log)
	}
}
