// Package vaulteso renders namespaced External Secrets Operator manifests.
// It does not authenticate workloads, create any resources, or open a path to OpenBao.
package vaulteso

import (
	"errors"
	"net/url"
	"regexp"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

const (
	operatorAPI = "external-secrets.io/v1"
	kvMount     = "secret"
	readPrefix  = kvMount + "/data/"
)

var (
	ErrInvalid     = errors.New("vault ESO reference: invalid binding or request")
	ErrUnavailable = errors.New("vault ESO reference: binding evidence unavailable")

	objectID = regexp.MustCompile(`^[0-9a-f]{24}$`)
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
