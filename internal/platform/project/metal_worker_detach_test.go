package project

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
)

// detachWorld is the tenant cluster, both sides of the fence and the record of one detach.
type detachWorld struct {
	t        *testing.T
	hold     metal.WorkerIntent
	node     map[string]any
	pods     map[string]map[string]any
	budget   []string // pods whose eviction is refused
	attached []any
	claims   []any
	kubelet  bool // answers its summary
	policies []string

	lost bool  // the control plane does not answer
	gone error // of the cluster's Application

	fenced, unplaced, applied bool
	released                  int
	die                       string // the pass ends with this step, which has already happened
	log                       []string
}

var errKilled = errors.New("killed")

func (w *detachWorld) did(step string) error {
	w.log = append(w.log, step)
	if w.die == step {
		w.die = ""
		return errKilled
	}
	return nil
}

func (w *detachWorld) StepWorkerDetach(_ context.Context, held metal.WorkerIntent, step metal.DetachStep, waiting string) error {
	if held.Detach.Step != w.hold.Detach.Step || w.hold.NodeUID != "" && w.hold.NodeUID != held.NodeUID {
		return metal.ErrConflict
	}
	d := *w.hold.Detach
	d.Step, d.WaitingFor = step, waiting
	w.hold.Detach, w.hold.NodeUID = &d, held.NodeUID
	return w.did("step " + string(step))
}

func (w *detachWorld) ReleaseWorker(context.Context, metal.WorkerIntent) error {
	if !w.fenced || !w.unplaced || !w.hold.Detach.ClusterLost && (w.node != nil || len(w.policies) != 0) {
		w.t.Error("released with something left")
	}
	w.released++
	w.hold.State = metal.WorkerReleased
	return w.did("release")
}

func (w *detachWorld) WorkerTokenRevoked(context.Context, metal.WorkerIntent) error {
	now := time.Now()
	w.hold.TokenRevokedAt = &now
	return w.did("token revoked")
}

func (w *detachWorld) WithdrawWorkerJoin(context.Context, metal.WorkerIntent, string) error {
	w.hold.TokenID = ""
	return w.did("join withdrawn")
}

func (w *detachWorld) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	answer := func(v any) { _ = json.NewEncoder(rw).Encode(v) }
	refuse := func(code int) { rw.WriteHeader(code); answer(map[string]any{"message": "refused"}) }
	const admission = "/apis/admissionregistration.k8s.io/v1/"
	switch path := r.URL.Path; {
	case path == "/api/v1/nodes/metal-1" && r.Method == http.MethodGet:
		if w.node == nil {
			refuse(404)
			return
		}
		answer(w.node)
	case path == "/api/v1/nodes/metal-1" && r.Method == http.MethodPatch:
		w.node["spec"] = map[string]any{"unschedulable": true}
		answer(w.node)
	case path == "/api/v1/nodes/metal-1" && r.Method == http.MethodDelete:
		var in struct{ Preconditions struct{ UID string } }
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.Preconditions.UID == "" || in.Preconditions.UID != nodeStr(w.node, "metadata", "uid") {
			w.t.Error("deleted a Node by its name alone")
		}
		if !w.fenced {
			w.t.Error("deleted the Node before the fence")
		}
		w.node = nil
		answer(map[string]any{})
	case path == "/api/v1/nodes/metal-1/proxy/stats/summary":
		if !w.kubelet {
			refuse(502)
			return
		}
		answer(map[string]any{"pods": []any{map[string]any{"volume": w.claims}}})
	case path == "/api/v1/pods":
		if r.URL.Query().Get("fieldSelector") != "spec.nodeName=metal-1" {
			w.t.Error("listed the pods of other nodes")
		}
		items := []any{}
		for _, p := range w.pods {
			items = append(items, p)
		}
		answer(map[string]any{"items": items})
	case strings.HasSuffix(path, "/eviction"):
		name := strings.Split(path, "/")[6]
		var in struct {
			DeleteOptions struct{ Preconditions struct{ UID string } }
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if w.node["spec"] == nil || in.DeleteOptions.Preconditions.UID != "uid-"+name {
			w.t.Error("evicted before the cordon, or not the pod that was read")
		}
		if slices.Contains(w.budget, name) {
			refuse(429)
			return
		}
		delete(w.pods, name)
		answer(map[string]any{})
	case path == "/apis/certificates.k8s.io/v1/certificatesigningrequests":
		answer(map[string]any{"items": []any{}})
	case w.hold.TokenID != "" && (strings.HasPrefix(path, "/api/v1/namespaces/kube-system/secrets/") || strings.HasPrefix(path, "/apis/"+rbacGroup+"/")):
		refuse(404)
	case path == "/apis/storage.k8s.io/v1/volumeattachments":
		answer(map[string]any{"items": w.attached})
	case strings.HasPrefix(path, admission) && r.Method == http.MethodDelete:
		w.policies = slices.DeleteFunc(w.policies, func(p string) bool { return p == strings.TrimPrefix(path, admission) })
		answer(map[string]any{})
	default:
		w.t.Errorf("unexpected %s %s", r.Method, path)
		refuse(404)
	}
}

func newDetachWorld(t *testing.T, force bool) (*detachWorld, func() error) {
	w := &detachWorld{t: t, kubelet: true, applied: true, policies: []string{
		"validatingadmissionpolicies/proxcloud-metal-node", "validatingadmissionpolicybindings/proxcloud-metal-node",
		"validatingadmissionpolicies/proxcloud-metal-scratch", "validatingadmissionpolicybindings/proxcloud-metal-scratch",
		"validatingadmissionpolicies/proxcloud-metal-scheduler", "validatingadmissionpolicybindings/proxcloud-metal-scheduler"}}
	w.hold = metal.WorkerIntent{State: metal.WorkerLeaving, NodeName: "metal-1", NodeUID: "node-uid", Detach: &metal.WorkerDetach{Step: metal.DetachDrain, DetachRequest: metal.DetachRequest{Force: force}}}
	if force {
		w.hold.Detach.Step = metal.DetachFence
	}
	w.hold.Binding.IP = "10.100.0.9"
	w.node = map[string]any{
		"metadata": map[string]any{"name": "metal-1", "uid": "node-uid", "labels": map[string]any{"proxcloud.io/metal": "true", metalLBExclude: "true"}},
		"status": map[string]any{"addresses": []any{map[string]any{"type": "InternalIP", "address": "10.100.0.9"}},
			"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}},
	}
	pod := func(name, kind, phase string, spec map[string]any) map[string]any {
		return map[string]any{"metadata": map[string]any{"namespace": "default", "name": name, "uid": "uid-" + name, "ownerReferences": []any{map[string]any{"kind": kind, "controller": true}}},
			"spec": spec, "status": map[string]any{"phase": phase}}
	}
	w.pods = map[string]map[string]any{
		"web": pod("web", "ReplicaSet", "Running", nil), "agent": pod("agent", "DaemonSet", "Running", nil),
		"done": pod("done", "Job", "Succeeded", map[string]any{"volumes": []any{map[string]any{"persistentVolumeClaim": map[string]any{"claimName": "x"}}}}),
	}
	srv := httptest.NewServer(w)
	t.Cleanup(srv.Close)
	tenant, err := kamajik8s.New(strings.ReplaceAll(`{"apiVersion":"v1","kind":"Config","current-context":"c","contexts":[{"name":"c","context":{"cluster":"c","user":"u"}}],"clusters":[{"name":"c","cluster":{"server":"URL"}}],"users":[{"name":"u","user":{"token":"t"}}]}`, "URL", srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	return w, func() error {
		if w.hold.State != metal.WorkerLeaving { // as ReconcileMetalDetach reads it
			return nil
		}
		d := metalDetach{hold: w.hold, store: w,
			tenant: func(context.Context) (*kamajik8s.Client, error) {
				if w.lost {
					return nil, errors.New("no answer")
				}
				return tenant, w.did("tenant")
			},
			fence: func(context.Context) error { w.fenced = true; return w.did("fence") },
			unplace: func(context.Context) (bool, error) {
				w.unplaced = true
				return w.applied, errors.Join(w.gone, w.did("unplace"))
			},
		}
		return d.run(t.Context())
	}
}

func (w *detachWorld) stopKubelet() {
	status := w.node["status"].(map[string]any)
	status["conditions"] = []any{map[string]any{"type": "Ready", "status": "Unknown"}}
}

func TestMetalDetachHeld(t *testing.T) {
	claim := []any{map[string]any{"name": "v", "pvcRef": map[string]any{"name": "data", "namespace": "default"}, "usedBytes": 1, "availableBytes": 1}}
	for name, tt := range map[string]struct {
		edit func(*detachWorld)
		want string
	}{
		"pod disruption budget": {func(w *detachWorld) { w.budget = []string{"web"} }, "default/web"},
		"mounted claim":         {func(w *detachWorld) { w.claims = claim }, "claim default/data"},
		"claim that the kubelet cannot measure": {func(w *detachWorld) {
			w.node["status"].(map[string]any)["volumesInUse"] = []any{"csi^vol-1"}
		}, "csi^vol-1"},
		"attached volume": {func(w *detachWorld) {
			w.attached = []any{map[string]any{"metadata": map[string]any{"name": "va-1"}, "spec": map[string]any{"nodeName": "metal-1"}}}
		}, "va-1"},
		"claim of a DaemonSet": {func(w *detachWorld) {
			w.pods["agent"]["spec"] = map[string]any{"volumes": []any{map[string]any{"persistentVolumeClaim": map[string]any{"claimName": "x"}}}}
		}, "pod default/agent"},
		"kubelet does not answer": {func(w *detachWorld) { w.kubelet = false }, "did not answer"},
		"another Node":            {func(w *detachWorld) { w.node["metadata"].(map[string]any)["uid"] = "replaced" }, "not the one"},
	} {
		t.Run(name, func(t *testing.T) {
			w, pass := newDetachWorld(t, false)
			tt.edit(w)
			for range 3 {
				if err := pass(); err != nil {
					t.Fatal(err)
				}
			}
			if d := w.hold.Detach; d.Step != metal.DetachDrain || !strings.Contains(d.WaitingFor, tt.want) || w.fenced || w.node == nil {
				t.Fatalf("%+v after %v", d, w.log)
			}
		})
	}
}

// Whatever a pass had done when it ended, the next ones finish the detach once.
func TestMetalDetachGoesOnAfterEveryStep(t *testing.T) {
	for _, die := range []string{"", "tenant", "step drain", "step reset", "step fence", "fence", "unplace", "release"} {
		t.Run(die, func(t *testing.T) {
			w, pass := newDetachWorld(t, false)
			w.die = die
			w.hold.NodeUID = "" // the join did not come to record it
			for range 3 {
				_ = pass()
			}
			if w.fenced || w.node == nil || w.hold.NodeUID != "node-uid" || !strings.Contains(w.hold.Detach.WaitingFor, "reset_script") {
				t.Fatalf("before the reset: %+v, %v", w.hold.Detach, w.log)
			}
			if len(w.pods) != 2 {
				t.Fatalf("pods %v", w.pods)
			}
			w.stopKubelet()
			w.applied = false
			for range 2 {
				_ = pass()
			}
			if w.released != 0 || !strings.Contains(w.hold.Detach.WaitingFor, "ArgoCD") && w.hold.Detach.WaitingFor != metalPortUnverified {
				t.Fatalf("before the cluster settled: %+v, %v", w.hold.Detach, w.log)
			}
			w.applied = true
			for range 3 {
				_ = pass()
			}
			if w.released != 1 || w.node != nil {
				t.Fatalf("released %d times: %v", w.released, w.log)
			}
		})
	}
}

func TestMetalDetachForced(t *testing.T) {
	w, pass := newDetachWorld(t, true)
	w.budget, w.kubelet = []string{"web"}, false
	if err := pass(); err != nil || w.released != 1 || w.log[0] != "fence" {
		t.Fatal(err, w.log)
	}
	// The Node of someone else stays, and the access goes all the same.
	w, pass = newDetachWorld(t, true)
	w.node["metadata"].(map[string]any)["uid"] = "replaced"
	if err := pass(); err != nil || !w.fenced || w.node == nil || w.released != 0 || !strings.Contains(w.hold.Detach.WaitingFor, "not the one") {
		t.Fatal(err, w.hold.Detach, w.log)
	}
	w.node = nil // the operator looked at it and removed it
	if err := pass(); err != nil || w.released != 1 {
		t.Fatal(err, w.log)
	}
}

// The control plane never answers again. Force alone waits for it; with cluster_lost the fence and the placement are enough.
func TestMetalDetachLostCluster(t *testing.T) {
	for _, gone := range []error{nil, kamaji.ErrNoCluster} {
		w, pass := newDetachWorld(t, true)
		w.lost, w.gone = true, gone
		if err := pass(); err != nil || !w.fenced || w.released != 0 || w.hold.Detach.WaitingFor == "" {
			t.Fatal("force:", err, w.hold.Detach, w.log)
		}
		w.hold.Detach.ClusterLost, w.applied = true, gone != nil
		if err := pass(); err != nil || (w.released == 1) != (gone != nil) {
			t.Fatal("before ArgoCD applied it:", err, w.log)
		}
		w.applied = true
		if err := pass(); err != nil || w.released != 1 || w.node == nil {
			t.Fatal(err, w.log)
		}
	}
}

// Bound and never joined: no Node, nothing to drain and nothing to reset.
func TestMetalDetachNeverJoined(t *testing.T) {
	w, pass := newDetachWorld(t, false)
	w.node, w.pods, w.hold.NodeUID = nil, nil, ""
	if err := pass(); err != nil || w.released != 1 || !w.fenced {
		t.Fatal(err, w.log)
	}
	// A Node of that name with another address is not the machine.
	w, pass = newDetachWorld(t, false)
	w.hold.NodeUID, w.hold.Binding.IP = "", "10.100.0.10"
	if err := pass(); err != nil || w.fenced || w.node == nil || !strings.Contains(w.hold.Detach.WaitingFor, "not the one") {
		t.Fatal(err, w.hold.Detach, w.log)
	}
}

// A detach ends a join that is still open: before the drain, and with force right after the fence.
func TestMetalDetachEndsOpenJoin(t *testing.T) {
	for _, force := range []bool{false, true} {
		w, pass := newDetachWorld(t, force)
		until := time.Now().Add(metalJoinTTL)
		w.node, w.pods, w.hold.NodeUID, w.hold.TokenID, w.hold.TokenUntil = nil, nil, "", joinToken, &until
		if err := pass(); err != nil || w.released != 1 || w.hold.TokenRevokedAt == nil || w.hold.TokenID != "" {
			t.Fatal(force, err, w.log)
		}
		if revoked := slices.Index(w.log, "token revoked"); revoked > slices.Index(w.log, "step reset") && !force || revoked > slices.Index(w.log, "unplace") {
			t.Fatal(force, w.log)
		}
	}

	// Its requests go with the token. One that was approved, or chosen by the portal, may have given access.
	for name, tc := range map[string]struct {
		edit   func(*joinCase)
		access bool
		left   int
	}{
		"not decided": {func(*joinCase) {}, false, 1},
		"approved by somebody else": {func(c *joinCase) {
			c.requests[0]["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Approved", "status": "True"}}}
		}, true, 2},
		"chosen by the portal":     {func(c *joinCase) { c.hold.RequestUID = "r" }, true, 1},
		"deleted by the join loop": {func(c *joinCase) { c.must(time.Minute) }, false, 1},
	} {
		t.Run(name, func(t *testing.T) {
			c := newJoin(t)
			other := joinRequest(t, "other", "vm-1", func(_ *x509.CertificateRequest, s map[string]any) { s["username"] = "system:bootstrap:zzz999" })
			c.requests = []map[string]any{joinRequest(t, "r", c.hold.NodeName, nil), other}
			c.hold.State = metal.WorkerLeaving
			tc.edit(c)
			if err := endMetalJoin(t.Context(), c.tenant, c.joinLedger, c.hold, c.start.Add(2*time.Minute)); err != nil {
				t.Fatal(err)
			}
			c.tokenGone()
			if (c.hold.TokenID != "") != tc.access || len(c.requests) != tc.left || len(c.approved) != 0 {
				t.Fatalf("%+v, %d requests left", c.hold, len(c.requests))
			}
		})
	}
	c := newJoin(t)
	c.hold.State = metal.WorkerLeaving
	if err := endMetalJoin(t.Context(), c.tenant, c.joinLedger, c.hold, c.hold.TokenUntil.Add(metalJoinProof+time.Second)); err != nil || c.hold.TokenID == "" {
		t.Fatal("no proof after an approved request may be gone from the cluster", err)
	}
}
