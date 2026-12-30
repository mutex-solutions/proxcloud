package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/lbgw"
	"github.com/mutex-solutions/proxcloud/pkg/certfile"
)

// This process is deliberately separate from the controller: no kubeconfig,
// no API callback during admission and no possibility of blocking a state PUT.
func serveDrain(cluster, ns, user string, gw *gateway, log *slog.Logger) error {
	if !strings.HasPrefix(cluster, "pc-c-") || !strings.HasPrefix(ns, "pc-") || !strings.HasPrefix(user, "system:serviceaccount:") {
		return errors.New("drain webhook needs the tenant cluster, project namespace and CAPI service account")
	}
	cert, err := certfile.Files("/etc/drain-tls/tls.crt", "/etc/drain-tls/tls.key")
	if err != nil {
		return err
	}
	h := &drainWebhook{cluster: cluster, ns: ns, user: user, wait: gw.waitDrain, log: log}
	srv := &http.Server{Addr: ":9443", Handler: h, ReadTimeout: time.Second, WriteTimeout: 4500 * time.Millisecond,
		IdleTimeout: 15 * time.Second, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: cert}}
	return srv.ListenAndServeTLS("", "")
}

type drainWebhook struct {
	cluster, ns, user string
	busy              atomic.Bool
	wait              func(context.Context, string, lbgw.DrainIdentity) bool
	log               *slog.Logger
}

type drainReview struct {
	APIVersion, Kind string
	Request          struct {
		UID, Operation, Namespace, Name, SubResource string
		DryRun                                       bool
		UserInfo                                     struct{ Username string }
		Resource                                     struct{ Group, Version, Resource string }
		OldObject                                    struct {
			APIVersion, Kind string
			Metadata         struct {
				Name, Namespace, UID, DeletionTimestamp string
				Labels                                  map[string]string
				Finalizers                              []string
				OwnerReferences                         []struct {
					APIVersion, Kind, Name, UID string
					Controller                  bool
				}
			}
			Spec struct{ ProviderID string }
		}
	}
}

func (h *drainWebhook) target(review *drainReview) (lbgw.DrainIdentity, bool) {
	const group = "infrastructure.cluster.x-k8s.io"
	r := &review.Request
	m := &r.OldObject.Metadata
	_, cp := m.Labels["cluster.x-k8s.io/control-plane"]
	if r.Operation != "DELETE" || r.DryRun || r.SubResource != "" || r.UserInfo.Username != h.user || r.Namespace != h.ns ||
		r.Resource.Group != group || r.Resource.Version != "v1alpha2" || r.Resource.Resource != "proxmoxmachines" ||
		r.OldObject.APIVersion != group+"/v1alpha2" || r.OldObject.Kind != "ProxmoxMachine" || m.Name == "" || r.Name != m.Name ||
		m.Namespace != h.ns || m.UID == "" || m.DeletionTimestamp != "" || len(m.Finalizers) == 0 || cp ||
		m.Labels["cluster.x-k8s.io/cluster-name"] != h.cluster || !strings.HasPrefix(r.OldObject.Spec.ProviderID, "proxmox://") {
		return lbgw.DrainIdentity{}, false
	}
	var id lbgw.DrainIdentity
	for _, o := range m.OwnerReferences {
		if !o.Controller {
			continue
		}
		if id.MachineUID != "" || o.Kind != "Machine" || o.Name == "" || o.UID == "" ||
			(o.APIVersion != "cluster.x-k8s.io/v1beta2" && o.APIVersion != "cluster.x-k8s.io/v1beta1") {
			return lbgw.DrainIdentity{}, false
		}
		id = lbgw.DrainIdentity{Namespace: m.Namespace, Machine: o.Name, MachineUID: o.UID, Infrastructure: m.Name, ProviderID: r.OldObject.Spec.ProviderID}
	}
	return id, id.MachineUID != ""
}

func (h *drainWebhook) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	var review drainReview
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 128<<10))
	if err != nil || r.Method != http.MethodPost || r.URL.Path != "/drain" || json.Unmarshal(raw, &review) != nil ||
		review.APIVersion != "admission.k8s.io/v1" || review.Kind != "AdmissionReview" || review.Request.UID == "" {
		http.Error(w, "invalid AdmissionReview", http.StatusBadRequest)
		return
	}
	if id, ok := h.target(&review); ok && h.busy.CompareAndSwap(false, true) {
		defer h.busy.Store(false)
		confirmed := h.wait(ctx, h.cluster, id)
		h.log.Info("worker drain before infrastructure deletion", "cluster", h.cluster, "machine", id.Machine, "confirmed", confirmed)
	}
	// No rejection, patch or finalizer, including on an error or expiry.
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": review.APIVersion, "kind": review.Kind,
		"response": map[string]any{"uid": review.Request.UID, "allowed": true}})
}

func (g *gateway) waitDrain(ctx context.Context, cluster string, id lbgw.DrainIdentity) bool {
	client, token, err := g.client()
	if err != nil || !strings.HasPrefix(token, lbgw.TokenID(cluster)+"=") {
		return false
	}
	body, _ := json.Marshal(id)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(g.url, "/")+lbgw.DrainPath, bytes.NewReader(body))
	if err != nil {
		return false
	}
	r.Header.Set("Authorization", "PVEAPIToken="+token)
	r.Header.Set("Content-Type", "application/json")
	res, err := client.Do(r)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	return res.StatusCode == http.StatusNoContent
}
