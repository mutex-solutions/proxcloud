package project

import (
	"context"
	"crypto/rsa"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// One row per registry and managed cluster. The external ID is local to the provider.
type registryAttachment struct {
	ID               string     `json:"id"`
	ProjectID        string     `json:"projectId"`
	RegistryID       string     `json:"registryId"`
	ServiceID        string     `json:"serviceId"`
	RefID            string     `json:"refId"`
	ClusterProjectID string     `json:"clusterProjectId"`
	Scope            string     `json:"scope"`
	Namespaces       []string   `json:"namespaces"`
	CreatedBy        string     `json:"createdBy"`
	CreatedAt        time.Time  `json:"createdAt"`
	LastUsedAt       *time.Time `json:"lastUsedAt,omitempty"`
}

func registryAttachmentID(registryID, serviceID, clusterID string) string {
	return registryID + "/" + serviceID + "/" + clusterID
}

func (a registryAttachment) belongsTo(projectID, registryID, serviceID, clusterID string) bool {
	return a.RegistryID == registryID && a.ServiceID == serviceID && a.RefID == clusterID &&
		a.ProjectID == projectID && a.ClusterProjectID == projectID
}

func (a registryAttachment) permits(tok *registryToken, registryID string) bool {
	return a.belongsTo(tok.ProjectID, registryID, tok.ServiceID, tok.RefID) &&
		(a.Scope == attachmentCluster || a.Scope == attachmentNamespaces && slices.Contains(a.Namespaces, tok.Namespace))
}

// checkRegistryAttachment runs on every exchange, including when the signing key is cached.
func checkRegistryAttachment(ctx context.Context, rows *pgdoc.Store, tok *registryToken, registryID string) error {
	var a registryAttachment
	found, err := rows.Get(ctx, registryAttachmentID(registryID, tok.ServiceID, tok.RefID), &a)
	if err != nil {
		return err
	}
	if !found || !a.permits(tok, registryID) {
		return registryDenied(fmt.Sprintf("namespace %s of cluster %s is not attached to this registry", tok.Namespace, tok.RefID))
	}
	tok.ID, tok.LastUsedAt = a.ID, a.LastUsedAt
	return nil
}

type registryBoundObject struct {
	Name string `json:"name"`
	UID  string `json:"uid"`
}

type registryPodClaims struct {
	jwt.Claims
	Kubernetes struct {
		Namespace      string              `json:"namespace"`
		ServiceAccount registryBoundObject `json:"serviceaccount"`
		Pod            registryBoundObject `json:"pod"`
	} `json:"kubernetes.io"`
}

// The provider and cluster come from the login, the project from the live inventory row.
// A token supplies no address, key or project, only a signed identity within that cluster.
func (h *Handler) registryClusterLogin(ctx context.Context, serviceID, clusterID, secret string) (registryToken, error) {
	var none registryToken
	signed, err := jwt.ParseSigned(secret, []jose.SignatureAlgorithm{jose.RS256})
	if err != nil {
		return none, errRegistryLogin
	}
	cr, err := h.cloud.FindByServiceIDAndExternalID(ctx, serviceID, clusterID)
	if err != nil {
		return none, err
	}
	if cr == nil || cr.Type != cloud.TypeKubernetesCluster || cr.ProjectID == "" {
		return none, errRegistryLogin
	}
	var claims registryPodClaims
	if err := h.verifyRegistryPod(ctx, cr, signed, &claims); err != nil {
		return none, err
	}
	k := claims.Kubernetes
	want := jwt.Expected{
		Issuer:      "https://kubernetes.default.svc.cluster.local",
		AnyAudience: jwt.Audience{registry.ClusterAudience},
		Subject:     "system:serviceaccount:" + k.Namespace + ":" + k.ServiceAccount.Name,
	}
	if len(claims.Audience) != 1 || claims.Expiry == nil || claims.IssuedAt == nil || *claims.IssuedAt <= 0 ||
		!claims.Expiry.Time().After(time.Now()) || claims.ValidateWithLeeway(want, registryClockLead) != nil || !namespaceRe.MatchString(k.Namespace) ||
		k.ServiceAccount.Name == "" || k.ServiceAccount.UID == "" || k.Pod.Name == "" || k.Pod.UID == "" {
		return none, errRegistryLogin
	}
	end := claims.Expiry.Time()
	return registryToken{Kind: registry.KindCluster, ProjectID: cr.ProjectID, ServiceID: serviceID,
		RefID: clusterID, Namespace: k.Namespace, ExpiresAt: &end}, nil
}

// The kubelet asks right after the cluster issued a token: a portal clock that is a little behind must not refuse it.
// Only "issued at" and "not before" get this; a token ends when it says so.
const registryClockLead = 30 * time.Second

const registryKeyLifetime = 10 * time.Minute

type registryClusterKey struct {
	mu      sync.Mutex
	key     *rsa.PublicKey
	expires time.Time
	retry   time.Time
	forget  *time.Timer
}

var errRegistryKey = errors.New("cannot read the cluster's ServiceAccount verification key")

// Serialize reads per cluster, never across clusters. A failed signature can discover a
// rotation once a minute. An unreadable replacement invalidates the old key as well.
func (h *Handler) verifyRegistryPod(ctx context.Context, cr *cloud.CloudResource, token *jwt.JSONWebToken, claims *registryPodClaims) error {
	id := [4]string{cr.ServiceID, cr.ExternalID, cr.ProjectID, cr.ID}
	entry, _ := h.regKeys.LoadOrStore(id, &registryClusterKey{})
	cached := entry.(*registryClusterKey)
	cached.mu.Lock()
	defer cached.mu.Unlock()
	now := time.Now()
	if h.regNow != nil {
		now = h.regNow()
	}
	if now.Before(cached.expires) {
		if cached.key == nil {
			return errRegistryKey
		}
		err := token.Claims(cached.key, claims)
		if err == nil {
			return nil
		}
		if !errors.Is(err, jose.ErrCryptoFailure) || now.Before(cached.retry) {
			return errRegistryLogin
		}
		cached.retry = now.Add(time.Minute)
	}
	// A client disconnect must not turn a shared key read into a cached outage.
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), registryPingTimeout)
	defer cancel()
	key, err := h.readRegistryKey(readCtx, cr)
	// Drop idle entries, but keep the retry deadline across a late rotation.
	if cached.forget == nil {
		cached.forget = time.AfterFunc(registryKeyLifetime, func() { h.regKeys.CompareAndDelete(id, cached) })
	} else {
		cached.forget.Reset(registryKeyLifetime)
	}
	if err != nil {
		cached.key, cached.expires = nil, now.Add(time.Minute)
		return errRegistryKey
	}
	cached.key, cached.expires = key, now.Add(registryKeyLifetime)
	if token.Claims(key, claims) != nil {
		return errRegistryLogin
	}
	return nil
}

func (h *Handler) readRegistryKey(ctx context.Context, cr *cloud.CloudResource) (*rsa.PublicKey, error) {
	if h.kamajiFor == nil {
		return nil, errRegistryKey
	}
	es, err := h.esSvc.Get(ctx, cr.ServiceID)
	if err != nil || !es.IsKamaji() {
		return nil, errRegistryKey
	}
	ks, err := h.kamajiFor(es)
	if err != nil {
		return nil, err
	}
	return ks.ServiceAccountPublicKey(ctx, cr.ProjectID, cr.ExternalID)
}
