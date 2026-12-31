package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/lbgw"
)

const firstDelete = `{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":{
"uid":"review-1","operation":"DELETE","namespace":"pc-p1","name":"i1","userInfo":{"username":"system:serviceaccount:capi-system:capi-manager"},
"resource":{"group":"infrastructure.cluster.x-k8s.io","version":"v1alpha2","resource":"proxmoxmachines"},
"oldObject":{"apiVersion":"infrastructure.cluster.x-k8s.io/v1alpha2","kind":"ProxmoxMachine","metadata":{
"namespace":"pc-p1","name":"i1","uid":"infra-1","finalizers":["provider"],"labels":{"cluster.x-k8s.io/cluster-name":"pc-c-1"},
"ownerReferences":[{"apiVersion":"cluster.x-k8s.io/v1beta2","kind":"Machine","name":"m1","uid":"machine-1","controller":true}]},
"spec":{"providerID":"proxmox://worker"}}}}`

func TestDrainWebhookOnlyFirstDelete(t *testing.T) {
	h := &drainWebhook{cluster: "pc-c-1", ns: "pc-p1", user: "system:serviceaccount:capi-system:capi-manager", log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	calls := 0
	h.wait = func(ctx context.Context, cluster string, id lbgw.DrainIdentity) bool {
		calls++
		d, ok := ctx.Deadline()
		if !ok || time.Until(d) > 4*time.Second || cluster != "pc-c-1" || id.Machine != "m1" || id.MachineUID != "machine-1" || id.Infrastructure != "i1" || id.ProviderID != "proxmox://worker" {
			t.Fatal("wrong scope or deadline")
		}
		return calls == 1
	}
	check := func(body string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/drain?timeout=5s", strings.NewReader(body)))
		var res struct {
			Response struct {
				UID     string
				Allowed bool
			}
		}
		if json.Unmarshal(w.Body.Bytes(), &res) != nil || w.Code != 200 || !res.Response.Allowed || res.Response.UID != "review-1" || calls != want {
			t.Fatalf("response %s, calls=%d want=%d", w.Body.String(), calls, want)
		}
	}
	for _, change := range [][2]string{{"DELETE", "UPDATE"}, {`"operation":`, `"dryRun":true,"operation":`}, {"pc-p1", "pc-p2"}, {"pc-c-1", "pc-c-2"}, {"capi-manager", "someone-else"}, {"proxmoxmachines", "machines"}, {`"controller":true`, `"controller":false`}, {`"finalizers":`, `"deletionTimestamp":"already gone","finalizers":`}, {`"labels":{`, `"labels":{"cluster.x-k8s.io/control-plane":"",`}, {"proxmox://", "metal://"}, {`"machine-1"`, `""`}} {
		check(strings.Replace(firstDelete, change[0], change[1], 1), 0)
	}
	h.busy.Store(true)
	check(firstDelete, 0)
	h.busy.Store(false)
	check(firstDelete, 1)
	check(firstDelete, 2) // confirmed and unconfirmed both allow
}

func TestDrainWebhookInterruptionAllowsRetry(t *testing.T) {
	h := &drainWebhook{cluster: "pc-c-1", ns: "pc-p1", user: "system:serviceaccount:capi-system:capi-manager", log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	h.wait = func(wait context.Context, _ string, _ lbgw.DrainIdentity) bool {
		calls++
		if calls == 1 {
			cancel()
			if wait.Err() == nil {
				t.Fatal("the wait outlived its request")
			}
			return false
		}
		return wait.Err() == nil
	}
	for i, parent := range []context.Context{ctx, t.Context()} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(parent, http.MethodPost, "/drain", strings.NewReader(firstDelete)))
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"allowed":true`) || calls != i+1 || h.busy.Load() {
			t.Fatalf("attempt %d: response %s, waits %d, busy %t", i+1, w.Body, calls, h.busy.Load())
		}
	}
}
