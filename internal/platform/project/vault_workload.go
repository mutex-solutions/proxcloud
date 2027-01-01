package project

import (
	"context"
	"errors"
	"slices"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// vaultWorkload is one service account of one managed cluster of the project. The UIDs change when the cluster, the
// namespace or the account is made again under the same name.
type vaultWorkload struct {
	ClusterID      string `json:"clusterId"` // the cloud resource
	ServiceID      string `json:"serviceId"` // the Kubernetes provider
	ExternalID     string `json:"externalId"`
	ClusterUID     string `json:"clusterUid"` // of the namespace kube-system
	Namespace      string `json:"namespace"`
	NamespaceUID   string `json:"namespaceUid"`
	ServiceAccount string `json:"serviceAccount"`
	AccountUID     string `json:"accountUid"`
}

// readVaultWorkload reads the identity to record at enrolment. location is the Vault's. ErrNotFound: the project has no
// such cluster there, or the cluster no such namespace or account.
func (h *Handler) readVaultWorkload(ctx context.Context, p *Project, location, clusterID, namespace, account string) (vaultWorkload, error) {
	ctx, cancel := context.WithTimeout(ctx, tenantReadWait)
	defer cancel()
	w, _, err := h.openVaultWorkload(ctx, p, location, clusterID, namespace, account)
	return w, err
}

// reviewVaultWorkload accepts jwt only when the cluster itself says that it is a token of the recorded account for exactly
// audience, and nothing of the recorded identity was replaced. The token is never stored, logged or part of an error.
func (h *Handler) reviewVaultWorkload(ctx context.Context, p *Project, location string, rec vaultWorkload, audience, jwt string) error {
	if jwt == "" || audience == "" {
		return vault.ErrDenied
	}
	ctx, cancel := context.WithTimeout(ctx, tenantReadWait)
	defer cancel()
	// Before the token is sent: another cluster under the recorded name must not see it.
	now, tenant, err := h.openVaultWorkload(ctx, p, location, rec.ClusterID, rec.Namespace, rec.ServiceAccount)
	if errors.Is(err, vault.ErrNotFound) || (err == nil && now != rec) {
		return vault.ErrDenied
	}
	if err != nil {
		return err
	}
	got, err := tenant.ReviewToken(ctx, jwt, audience)
	if err != nil {
		return vault.ErrUnavailable
	}
	if !got.Authenticated || got.UID != rec.AccountUID || !slices.Equal(got.Audiences, []string{audience}) ||
		got.Username != "system:serviceaccount:"+rec.Namespace+":"+rec.ServiceAccount {
		return vault.ErrDenied
	}
	return nil
}

// kamajiPlacedOn is the Proxmox provider a cluster is on: the one recorded when it was made. The Kubernetes provider does
// not tell, for it may serve several. A cluster without a record is on the only one that the project's clusters can be on;
// "" when there is more than one, or its address belongs to another.
func (h *Handler) kamajiPlacedOn(ctx context.Context, p *Project, ks *kamaji.Service, clusterID string) (string, error) {
	recorded, err := kamajiRecorded(ctx, ks, clusterID)
	if err != nil || recorded != "" {
		return recorded, err
	}
	d := ks.Config().Defaults
	all, err := h.kamajiComputes(ctx, p, d)
	if err != nil || len(all) != 1 {
		return "", err
	}
	if other, err := h.esSvc.KamajiAddressElsewhere(ctx, d, all[0]); err != nil || other != nil {
		return "", err
	}
	return all[0].ID, nil
}

// projectCluster finds a managed cluster among the project's own, as registryClusterAccess does. ErrNotFound: the project
// has no such cluster.
func (h *Handler) projectCluster(ctx context.Context, p *Project, clusterID string) (*cloud.CloudResource, *kamaji.Service, error) {
	if h.kamajiFor == nil {
		return nil, nil, vault.ErrUnavailable
	}
	cr, err := h.ownedResource(ctx, clusterID, p)
	if err != nil {
		return nil, nil, vault.ErrUnavailable
	}
	if cr == nil || cr.Type != cloud.TypeKubernetesCluster {
		return nil, nil, vault.ErrNotFound
	}
	es, err := h.esSvc.Get(ctx, cr.ServiceID)
	if errors.Is(err, externalservice.ErrNotFound) {
		return nil, nil, vault.ErrNotFound
	}
	if err != nil {
		return nil, nil, vault.ErrUnavailable
	}
	ks, err := h.kamajiFor(es)
	if err != nil {
		return nil, nil, vault.ErrUnavailable
	}
	return cr, ks, nil
}

// pinnedTenant is the client for the cluster with the kubeconfig that the portal holds for it.
func pinnedTenant(ctx context.Context, p *Project, ks *kamaji.Service, cr *cloud.CloudResource) (*kamajik8s.Client, error) {
	kc, err := ks.TenantKubeconfig(ctx, p.ID, cr.ExternalID)
	if err != nil {
		return nil, vault.ErrUnavailable
	}
	tenant, err := kamajik8s.New(string(kc))
	if err != nil || !tenant.PinsCA() { // the UIDs and the review prove nothing when another server can answer
		return nil, vault.ErrUnavailable
	}
	return tenant, nil
}

// openTenantCluster is the client for one of the project's own clusters, wherever it runs. No address, issuer or
// kubeconfig comes from a caller.
func (h *Handler) openTenantCluster(ctx context.Context, p *Project, clusterID string) (*kamajik8s.Client, error) {
	cr, ks, err := h.projectCluster(ctx, p, clusterID)
	if err != nil {
		return nil, err
	}
	return pinnedTenant(ctx, p, ks, cr)
}

// openVaultWorkload reads the identity in one of the project's own clusters at the location.
func (h *Handler) openVaultWorkload(ctx context.Context, p *Project, location, clusterID, namespace, account string) (vaultWorkload, *kamajik8s.Client, error) {
	refuse := func(err error) (vaultWorkload, *kamajik8s.Client, error) { return vaultWorkload{}, nil, err }
	if h.kamajiFor == nil {
		return refuse(vault.ErrUnavailable)
	}
	if clusterID == "" || location == "" || !namespaceRe.MatchString(namespace) || !namespaceRe.MatchString(account) {
		return refuse(vault.ErrInvalid)
	}
	cr, ks, err := h.projectCluster(ctx, p, clusterID)
	if err != nil {
		return refuse(err)
	}
	at, err := h.kamajiPlacedOn(ctx, p, ks, cr.ExternalID)
	if errors.Is(err, kamaji.ErrNoCluster) || errors.Is(err, errKamajiNoCompute) || (err == nil && at != location) {
		return refuse(vault.ErrNotFound)
	}
	if err != nil {
		return refuse(vault.ErrUnavailable)
	}
	tenant, err := pinnedTenant(ctx, p, ks, cr)
	if err != nil {
		return refuse(err)
	}
	read := func(obj map[string]any, failed error) string { // the first failure stays in err
		md, _ := obj["metadata"].(map[string]any)
		uid := strAny(md["uid"])
		switch {
		case err != nil:
		case failed != nil:
			err = vault.ErrUnavailable
		case obj == nil || md["deletionTimestamp"] != nil:
			err = vault.ErrNotFound
		case uid == "":
			err = vault.ErrUnavailable
		}
		return uid
	}
	w := vaultWorkload{
		ClusterID: cr.ID, ServiceID: cr.ServiceID, ExternalID: cr.ExternalID,
		ClusterUID:     read(tenant.GetClusterScoped(ctx, "", "v1", "namespaces", "kube-system")),
		Namespace:      namespace,
		NamespaceUID:   read(tenant.GetClusterScoped(ctx, "", "v1", "namespaces", namespace)),
		ServiceAccount: account,
		AccountUID:     read(tenant.GetCore(ctx, "serviceaccounts", namespace, account)),
	}
	if err != nil {
		return refuse(err)
	}
	return w, tenant, nil
}
