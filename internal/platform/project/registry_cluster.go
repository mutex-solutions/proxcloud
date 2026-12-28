package project

// registry_cluster.go: "Use in cluster".
//
//	POST /api/v1/project/{id}/registry/cluster-access  {clusterId, namespace}
//
// gives one namespace of the project's Kubernetes cluster a pull login of the project's registry: the Secret
// proxcloud-registry, which a pod names in imagePullSecrets. The login is a registry token of the kind cluster
// (registry_tokens.go) that nobody reads in the portal. It may only pull, hangs on no member, and is in the project's
// token list under the cluster's name; revoking it there or deleting the cluster ends it.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	registryPullSecret     = "proxcloud-registry"
	registryPullSecretType = "kubernetes.io/dockerconfigjson"
)

var errNoSuchCluster = httpx.NotFound("Kubernetes cluster not found")

var namespaceRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// registryClusterTokens are the tokens made for a cluster. An external id is unique only within its provider, and a sync
// can give a cluster a new row, so the two together name it.
func registryClusterTokens(cr *cloud.CloudResource) pgdoc.M {
	return pgdoc.M{"projectId": cr.ProjectID, "kind": registry.KindCluster, "serviceId": cr.ServiceID, "refId": cr.ExternalID}
}

// registryTokenCluster is the row of the cluster a token was made for.
func registryTokenCluster(t *registryToken) pgdoc.M {
	return pgdoc.M{"projectId": t.ProjectID, "type": cloud.TypeKubernetesCluster, "serviceId": t.ServiceID, "externalId": t.RefID}
}

func (h *Handler) registryClusterAccess(w http.ResponseWriter, r *http.Request) {
	if h.regTokens == nil || h.kamajiFor == nil {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "registry tokens or managed kubernetes are not configured")
		return
	}
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	// The right that hands out the cluster's admin kubeconfig, which reads the Secret too.
	p, ok := h.project(w, r, u, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	var req struct {
		ClusterID string `json:"clusterId"`
		Namespace string `json:"namespace"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ClusterID == "" {
		h.fail(w, httpx.BadRequest("the body must be {clusterId, namespace}"))
		return
	}
	if !namespaceRe.MatchString(req.Namespace) {
		h.fail(w, httpx.BadRequest("The name of a namespace has 1 to 63 lowercase letters, digits and hyphens, and no hyphen at its start or end"))
		return
	}
	reg, err := h.registryTarget(r, p)
	if err != nil {
		h.fail(w, err)
		return
	}
	cr, err := h.ownedResource(r.Context(), req.ClusterID, p)
	if err != nil {
		h.fail(w, err)
		return
	}
	if cr == nil || cr.Type != cloud.TypeKubernetesCluster {
		h.fail(w, errNoSuchCluster)
		return
	}
	// One call at a time for a cluster, on all replicas. The second is refused and does not wait: the lock's connections
	// are few, and a cluster that does not answer would hold them.
	var made *registryToken
	held, err := h.regTokens.DB().WithAdvisoryLock(r.Context(), "registry-cluster-access:"+cr.ServiceID+":"+cr.ExternalID, true, func() (err error) {
		made, err = h.giveClusterRegistryAccess(r.Context(), u, p, cr, req.Namespace, reg)
		return err
	})
	if err == nil && !held {
		err = conflict("Another request for this cluster is running. Try again in a moment")
	}
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, map[string]any{"namespace": req.Namespace, "secretName": registryPullSecret, "tokenId": made.ID, "tokenName": made.Name})
}

// giveClusterRegistryAccess writes a new pull token into the namespace's Secret and then revokes the ones it replaces.
//
// The caller holds the cluster's lock. Should that be lost on the way (its connection broke), no login that a Secret holds
// is revoked all the same: the tokens to revoke are read before the Secret, the Secret before the new token is made, and
// the write names the Secret's version.
func (h *Handler) giveClusterRegistryAccess(ctx context.Context, u *user.User, p *Project, cr *cloud.CloudResource, namespace string, reg *externalservice.ExternalService) (*registryToken, error) {
	if reg == nil {
		return nil, errNoRegistry
	}
	// Recheck the selected registry after taking the lock, without falling back to another one.
	reg, err := h.registryTakesTokens(ctx, p, reg.ID)
	if err == nil {
		reg, err = h.customerRegistry(ctx, p, reg)
	}
	if err != nil {
		return nil, err
	}
	cfg, err := reg.RegistryConfig()
	if err != nil {
		return nil, fmt.Errorf("provider %s: %w", reg.ID, err)
	}
	es, err := h.esSvc.Get(ctx, cr.ServiceID)
	if err != nil {
		return nil, err
	}
	ks, err := h.kamajiFor(es)
	if err != nil {
		return nil, err
	}
	filter := registryClusterTokens(cr)
	filter["namespace"] = namespace
	var replaced []registryToken
	if err := h.regTokens.Find(ctx, filter, &replaced); err != nil {
		return nil, err
	}
	tenant, secret, err := readRegistryPullSecret(ctx, ks, p.ID, cr.ExternalID, namespace)
	if err != nil {
		return nil, err
	}

	// Only a shared Secret needs its old logins. A single registry replaces the file outright.
	other, err := h.registryOf(ctx, p, "", []string{reg.ID})
	if err != nil {
		return nil, err
	}
	images := cfg.Host + "/" + p.ID
	config := map[string]any{}
	if other != nil {
		data, _ := secret["data"].(map[string]any)
		if encoded, present := data[".dockerconfigjson"]; present {
			raw, err := base64.StdEncoding.DecodeString(strAny(encoded))
			if err != nil || json.Unmarshal(raw, &config) != nil || config == nil {
				return nil, conflict("The portal cannot read the registry logins in " + registryPullSecret)
			}
		}
	}
	if config["auths"] == nil {
		config["auths"] = map[string]any{}
	}
	auths, ok := config["auths"].(map[string]any)
	if !ok {
		return nil, conflict("The portal cannot read the registry logins in " + registryPullSecret)
	}
	// A single registry owns every older grant, even if the Secret is gone. With several,
	// each unscoped token must match exactly one registry's login before we write anything.
	if slices.ContainsFunc(replaced, func(t registryToken) bool { return t.RegistryID == "" }) {
		paths := map[string]string{reg.ID: images}
		for _, id := range p.ServiceIDs() {
			if id == reg.ID {
				continue
			}
			es, err := h.esSvc.Get(ctx, id)
			if errors.Is(err, externalservice.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if es.IsRegistry() {
				other, err := es.RegistryConfig()
				if err != nil {
					return nil, fmt.Errorf("provider %s: %w", id, err)
				}
				paths[id] = other.Host + "/" + p.ID
			}
		}
		for i, t := range replaced {
			if t.RegistryID != "" {
				continue
			}
			var matches []string
			for id, path := range paths {
				entry, _ := auths[path].(map[string]any)
				if len(paths) == 1 || hashSandboxKey(strAny(entry["password"])) == t.ID {
					matches = append(matches, id)
				}
			}
			if len(matches) != 1 {
				return nil, conflict("Cannot tell which registry the old login belongs to. Please revoke the old access token and try again")
			}
			replaced[i].RegistryID = matches[0]
		}
	}
	replaced = slices.DeleteFunc(replaced, func(t registryToken) bool { return t.RegistryID != reg.ID })

	// From here on a caller who left must not leave half of it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	cl, _ := cr.Data["cluster"].(map[string]any)
	name := strAny(cl["name"])
	if name == "" {
		name = cr.ExternalID
	}
	made := &registryToken{ProjectID: p.ID, RegistryID: reg.ID, Kind: registry.KindCluster, Name: name + " / " + namespace,
		ServiceID: cr.ServiceID, RefID: cr.ExternalID, Namespace: namespace}
	token, err := h.newRegistryToken(ctx, made)
	if err != nil {
		return nil, err
	}
	auths[images] = map[string]any{"username": "token", "password": token, "auth": base64.StdEncoding.EncodeToString([]byte("token:" + token))}
	refused, werr := writeRegistryPullSecret(ctx, tenant, secret, namespace, config)
	if refused {
		if err := h.endRegistryTokens(ctx, *made); err != nil {
			h.registryTokenAudit(u, p, audit.ActionCreate, made)
			return nil, unfinished(werr.Error()+". The login made for it could not be deleted and is in the list of access tokens as \""+
				made.Name+"\": revoke it there, or try again, which ends it too", err)
		}
		return nil, werr
	}
	h.registryTokenAudit(u, p, audit.ActionCreate, made)
	if werr != nil { // the cluster may have the Secret all the same, so both tokens stay good; the next call revokes them
		return nil, werr
	}
	if err := h.endRegistryTokens(ctx, replaced...); err != nil {
		return nil, unfinished("The namespace "+namespace+" has its new login, but the one before could not be ended and still works. "+
			"Try again, which ends it, or revoke the older access token \""+made.Name+"\"", err)
	}
	for i := range replaced {
		h.registryTokenAudit(u, p, audit.ActionDelete, &replaced[i])
	}

	// While the cluster took its time, somebody may have deleted it, or revoked the token.
	there, err := h.regTokens.DB().C("cloudResource").Exists(ctx, registryTokenCluster(made))
	if err != nil {
		return nil, err
	}
	if !there {
		h.dropClusterRegistryTokens(ctx, p, cr)
		return nil, conflict("The cluster was deleted in the meantime")
	}
	if there, err = h.regTokens.Exists(ctx, pgdoc.M{"_id": made.ID}); err != nil {
		return nil, err
	}
	if !there {
		return nil, conflict("The new access token was revoked in the meantime. Try again")
	}
	return made, nil
}

// endRegistryTokens deletes tokens, all or none, and gives a database that is away for a moment two more tries.
func (h *Handler) endRegistryTokens(ctx context.Context, tokens ...registryToken) error {
	if len(tokens) == 0 {
		return nil
	}
	ids := make([]string, len(tokens))
	for i := range tokens {
		ids[i] = tokens[i].ID
	}
	for try := 1; ; try++ {
		_, err := h.regTokens.DeleteMany(ctx, pgdoc.M{"_id": pgdoc.M{"$in": ids}})
		if err == nil || try == 3 || ctx.Err() != nil {
			return err
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// readRegistryPullSecret opens the cluster and reads the Secret: nil when there is none, an error when it is not ours.
func readRegistryPullSecret(ctx context.Context, ks *kamaji.Service, projectID, clusterID, namespace string) (*kamajik8s.Client, map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, tenantReadWait)
	defer cancel()
	kc, err := ks.TenantKubeconfig(ctx, projectID, clusterID)
	if err != nil {
		return nil, nil, clusterUnread(err)
	}
	tenant, err := kamajik8s.New(string(kc))
	if err != nil {
		return nil, nil, clusterUnread(err)
	}
	secret, err := tenant.GetCore(ctx, "secrets", namespace, registryPullSecret)
	if err != nil {
		return nil, nil, clusterUnread(err)
	}
	if secret != nil {
		md, _ := secret["metadata"].(map[string]any)
		labels, _ := md["labels"].(map[string]any)
		if labels[kamaji.LabelManagedBy] != kamaji.ManagedByValue || secret["type"] != registryPullSecretType {
			return nil, nil, conflict("The namespace " + namespace + " already has a Secret named " + registryPullSecret +
				" that the portal did not make. Rename or delete it first")
		}
	}
	return tenant, secret, nil
}

// writeRegistryPullSecret puts the logins into secret, or a new one when it is nil. refused means nothing was written.
func writeRegistryPullSecret(ctx context.Context, tenant *kamajik8s.Client, secret map[string]any, namespace string, logins map[string]any) (refused bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, tenantReadWait)
	defer cancel()
	fresh, write := secret == nil, tenant.ReplaceCore
	if fresh {
		write = tenant.CreateCore
		secret = map[string]any{"apiVersion": "v1", "kind": "Secret", "type": registryPullSecretType, "metadata": map[string]any{
			"name": registryPullSecret, "namespace": namespace, "labels": map[string]any{kamaji.LabelManagedBy: kamaji.ManagedByValue}}}
	}
	config, err := json.Marshal(logins)
	if err != nil {
		return true, err
	}
	secret["stringData"] = map[string]any{".dockerconfigjson": string(config)}
	err = write(ctx, "secrets", secret)
	var ae *kamajik8s.APIError
	switch {
	case err == nil:
		return false, nil
	case !errors.As(err, &ae) || ae.Status >= http.StatusInternalServerError:
		return false, clusterUnread(err)
	case ae.Status == http.StatusNotFound && fresh:
		return true, conflict("The cluster has no namespace " + namespace + ". Create it first")
	case ae.Status == http.StatusNotFound, ae.Status == http.StatusConflict:
		return true, conflict("The Secret " + registryPullSecret + " was changed at the same moment. Try again")
	}
	said := []rune(ae.Message)
	return true, conflict("The cluster refused the Secret: " + string(said[:min(len(said), 300)]))
}

func conflict(msg string) *httpx.HTTPError {
	return httpx.NewError(http.StatusConflict, http.StatusConflict, msg)
}

// unfinished is the answer when a login that should have ended has not.
func unfinished(msg string, cause error) error {
	return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, msg).WithCause(cause)
}

func clusterUnread(cause error) error {
	return conflict("The portal cannot reach this cluster. It may still be starting, or its API allowlist leaves the portal out. " +
		"Try again later, or ask your platform operator").WithCause(cause)
}

// dropClusterRegistryTokens tidies up after a cluster's delete. The token service refuses these tokens already
// (registryLoginProject), so a failure leaves a dead line in the project's list and nothing else.
func (h *Handler) dropClusterRegistryTokens(ctx context.Context, p *Project, cr *cloud.CloudResource) {
	if h.regTokens == nil {
		return
	}
	if _, err := h.revokeCustomerRegistryTokens(ctx, p, registryClusterTokens(cr)); err != nil {
		slog.Warn("registry: tokens of a deleted cluster stay in the project's list", "cluster", cr.ExternalID, "err", err)
	}
}
