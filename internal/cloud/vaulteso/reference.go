// Package vaulteso renders namespaced External Secrets Operator manifests.
// It does not authenticate workloads, create any resources, or open a path to OpenBao.
package vaulteso

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

const (
	operatorAPI = "external-secrets.io/v1"
	kvMount     = "secret"
	readPrefix  = kvMount + "/data/"
)

var (
	ErrInvalid      = errors.New("vault ESO reference: invalid binding or request")
	ErrMismatch     = errors.New("vault ESO reference: current binding does not match")
	ErrPrerequisite = errors.New("vault ESO reference: operator prerequisites are not confirmed")
	ErrUnavailable  = errors.New("vault ESO reference: binding evidence unavailable")

	objectID = regexp.MustCompile(`^[0-9a-f]{24}$`)
	install  = regexp.MustCompile(`^pi-[0-9a-f]{8}$`)
	id       = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
	uid      = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
	label    = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
)

// Cluster identifies a managed tenant cluster, not a kubeconfig or endpoint.
// UID is the recorded immutable cluster incarnation, not a name or issuer.
type Cluster struct {
	ResourceID string
	ServiceID  string
	ExternalID string
	UID        string
}

// Scope is an operator-approved, recorded binding. It is not a request body.
// ItemID is the inventory ID for exactly Path, not a KV value or version.
type Scope struct {
	OrganizationID string
	InstallationID string
	Location       string
	Region         string
	VaultClusterID string
	VaultSealID    string
	Vault          vault.Binding
	Cluster        Cluster
	Namespace      string
	NamespaceUID   string
	ServiceAccount string
	AccountUID     string
	Path           string
	ItemID         string
}

// Operator records the reference endpoint and role names. None of these fields
// are credentials. URL and auth configuration must not come from the tenant.
type Operator struct {
	Endpoint   string
	Controller string
	Mount      string
	Role       string
	Audience   string
	Policy     string
}

type Reference struct {
	Scope    Scope
	Operator Operator
	Name     string // name shared by the namespaced store, sync and target Secret
	Property string // one KV field name; the renderer never observes its value
}

// Lookup limits an observer to explicit locators. It must independently read
// current ownership, incarnation UIDs, Vault generation, item ID and RBAC; it
// must not copy expected values into its response. No URLs or credentials come
// from this input, and no observer is wired to the production API.
type Lookup struct {
	ProjectID, VaultServiceID, Location string
	KubeServiceID, ClusterResourceID    string
	Namespace, ServiceAccount, Path     string
	Mount, Role                         string
}

// Observation is the typed read-only projection used by the contract fixture.
// A future adapter must derive these from the live, authoritative sources and
// treat ambiguous, unavailable and missing reads as non-ready, not as defaults.
type Observation struct {
	Scope          Scope
	ProjectActive  bool
	VaultAttached  bool
	ClusterLinked  bool // current managed Kamaji provider attachment, in this project and location
	NamespaceReady bool // not terminating
	AccountPresent bool // not terminating
	ItemActive     bool // exact, non-pending inventory entry
	ESO            ESOObservation
	Auth           AuthObservation
}

type ESOObservation struct {
	StoreAPI, ExternalSecretAPI, Controller, Endpoint string
	TokenRequestAllowed                               bool // ESO controller may request a token for exactly the observed account
}

type AuthObservation struct {
	Type, Mount, Role, Audience, AliasSource string
	Cluster                                  Cluster // pinned API/CA and reviewer belong to this cluster
	BoundNamespaces, BoundAccounts           []string
	UsesNamespaceSelector                    bool
	ReviewerTokenReviewAllowed               bool
	Policies                                 []string
	Rules                                    []Rule // expanded effective policy, not the role's policy name alone
	IncludesDefaultPolicy                    bool
	TokenMaxTTL                              time.Duration // effective hard cap, including renewals
}

type Rule struct {
	Path         string
	Capabilities []string
}

type Observer interface {
	Observe(context.Context, Lookup) (Observation, error)
}

// CheckAndRender checks the exact present-day metadata and builds an example;
// a successful render is not an authentication or production readiness result.
// Neither this check nor the manifest can enforce ongoing identity or revoke a
// Kubernetes Secret already materialized by ESO.
func CheckAndRender(ctx context.Context, observer Observer, r Reference) ([]byte, error) {
	if !r.valid() {
		return nil, ErrInvalid
	}
	if observer == nil || ctx.Err() != nil {
		return nil, ErrUnavailable
	}
	s, op := r.Scope, r.Operator
	got, err := observer.Observe(ctx, Lookup{
		ProjectID: s.Vault.ProjectID, VaultServiceID: s.Vault.ServiceID, Location: s.Location,
		KubeServiceID: s.Cluster.ServiceID, ClusterResourceID: s.Cluster.ResourceID,
		Namespace: s.Namespace, ServiceAccount: s.ServiceAccount, Path: s.Path, Mount: op.Mount, Role: op.Role,
	})
	if err != nil || ctx.Err() != nil {
		return nil, ErrUnavailable
	}
	if got.Scope != s || !got.ProjectActive || !got.VaultAttached || !got.ClusterLinked || !got.NamespaceReady || !got.AccountPresent || !got.ItemActive {
		return nil, ErrMismatch
	}
	a, eso := got.Auth, got.ESO
	if eso.StoreAPI != operatorAPI || eso.ExternalSecretAPI != operatorAPI || eso.Controller != op.Controller || eso.Endpoint != op.Endpoint || !eso.TokenRequestAllowed ||
		a.Type != "kubernetes" || a.Cluster != s.Cluster || a.Mount != op.Mount || a.Role != op.Role || a.Audience != op.Audience ||
		a.AliasSource != "serviceaccount_uid" || !a.ReviewerTokenReviewAllowed || a.UsesNamespaceSelector || a.IncludesDefaultPolicy ||
		a.TokenMaxTTL <= 0 || a.TokenMaxTTL > 5*time.Minute || !slices.Equal(a.BoundNamespaces, []string{s.Namespace}) ||
		!slices.Equal(a.BoundAccounts, []string{s.ServiceAccount}) || !slices.Equal(a.Policies, []string{op.Policy}) ||
		len(a.Rules) != 1 || a.Rules[0].Path != readPrefix+s.Path || !slices.Equal(a.Rules[0].Capabilities, []string{"read"}) {
		return nil, ErrPrerequisite
	}
	return render(r, []string{r.Property})
}

func (r Reference) valid() bool {
	s, op := r.Scope, r.Operator
	return objectID.MatchString(s.OrganizationID) && install.MatchString(s.InstallationID) && id.MatchString(s.Location) && id.MatchString(s.Region) &&
		id.MatchString(s.VaultClusterID) && id.MatchString(s.VaultSealID) && s.Vault.Valid() &&
		id.MatchString(s.Cluster.ResourceID) && id.MatchString(s.Cluster.ServiceID) && id.MatchString(s.Cluster.ExternalID) && uid.MatchString(s.Cluster.UID) &&
		s.Cluster.ServiceID != s.Vault.ServiceID && s.Cluster.ServiceID != s.Location && s.Vault.ServiceID != s.Location &&
		label.MatchString(s.Namespace) && uid.MatchString(s.NamespaceUID) && label.MatchString(s.ServiceAccount) && uid.MatchString(s.AccountUID) &&
		s.Path != "" && vault.ValidPath(s.Path) && objectID.MatchString(s.ItemID) &&
		validHTTPSOrigin(op.Endpoint) && label.MatchString(op.Controller) && label.MatchString(op.Mount) && label.MatchString(op.Role) &&
		id.MatchString(op.Audience) && label.MatchString(op.Policy) && label.MatchString(r.Name) && vault.ValidKey(r.Property)
}

// The reference uses one operator-named DNS origin with standard TLS trust.
// Do not preserve alternate paths, userinfo, redirects, ports or IP literals.
func validHTTPSOrigin(s string) bool {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Host == "" || s != "https://"+u.Host || len(u.Host) > 253 {
		return false
	}
	last := ""
	for name := range strings.SplitSeq(u.Host, ".") {
		if !label.MatchString(name) {
			return false
		}
		last = name
	}
	return strings.Contains(u.Host, ".") && last[0] >= 'a' && last[0] <= 'z'
}
