package vault

import (
	"context"
	"net/http"
	"slices"
)

// Names and ACL text are product constants. Neither a user nor a saved role
// supplies paths, policy text or capabilities. Even a combined restore token
// cannot change retention, purge a path, issue tokens or export a Transit key.
const (
	ProjectKVRead        = "pc-kv-read"
	ProjectKVWrite       = "pc-kv-write"
	ProjectKVRestore     = "pc-kv-restore"
	ProjectKVAdmin       = "pc-kv-admin"
	ProjectTransitRead   = "pc-transit-read"
	ProjectTransitWrite  = "pc-transit-write"
	ProjectTransitAdmin  = "pc-transit-admin"
	ProjectTransitManage = "pc-transit-manage"
	cliRead              = "pc-kv-cli-read"
	cliWrite             = "pc-kv-cli-write"
	cliMaxSeconds        = 3600
	cliReadACL           = `path "secret/metadata/*" { capabilities = ["read", "list"] }
path "transit/keys/+" { capabilities = ["read", "list"] }
path "transit/decrypt/+" { capabilities = ["update"] }
`
)

const projectKVAdminACL = `path "secret/destroy/*" { capabilities = ["update"] }
path "secret/metadata/*" { capabilities = ["read"] }`

var projectPolicies = []struct{ name, acl string }{
	{cliRead, cliReadACL + `path "secret/data/*" { capabilities = ["read"] }`},
	{cliWrite, cliReadACL + `path "secret/data/*" { capabilities = ["read", "create", "update"] }
path "secret/delete/*" { capabilities = ["update"] }
path "secret/undelete/*" { capabilities = ["update"] }
path "transit/encrypt/+" { capabilities = ["update"] }`},
	{ProjectKVRead, `path "secret/data/*" { capabilities = ["read"] }
path "secret/metadata/*" { capabilities = ["read"] }`},
	{ProjectKVWrite, `path "secret/data/*" { capabilities = ["create", "update"] }
path "secret/delete/*" { capabilities = ["update"] }
path "secret/undelete/*" { capabilities = ["update"] }
path "secret/metadata/*" { capabilities = ["read"] }`},
	{ProjectKVRestore, `path "secret/data/*" { capabilities = ["read", "update"] }`},
	{ProjectKVAdmin, projectKVAdminACL},
	{ProjectTransitRead, `path "transit/keys/+" { capabilities = ["read"] }
path "transit/decrypt/+" { capabilities = ["update"] }`},
	{ProjectTransitWrite, `path "transit/encrypt/+" { capabilities = ["update"] }`},
	{ProjectTransitAdmin, `path "transit/keys/+" { capabilities = ["read", "create", "update"] }
path "transit/keys/+/rotate" { capabilities = ["update"] }`},
}

// A token with no default policy needs explicit permission to revoke itself.
const revokeOwnToken = `
path "auth/token/revoke-self" { capabilities = ["update"] }`

// Keep deletion separate from the existing create/rotate grant. Install this
// fixed role only on an explicit admin change, including for older namespaces.
const transitManageACL = `path "transit/keys/+" { capabilities = ["read", "delete"] }
path "transit/keys/+/config" {
  capabilities = ["update"]
  allowed_parameters = {
    "min_decryption_version" = []
    "deletion_allowed" = []
  }
}` + revokeOwnToken

func (n Namespace) PrepareTransitManagement(ctx context.Context, provisioner string) error {
	return n.projectPolicy(ctx, provisioner, ProjectTransitManage, transitManageACL, true)
}

// The token must be an orphan: a child of the provisioner token carries that
// login's identity from the root namespace, and OpenBao then denies every
// request of it in the project namespace. Each role has a hard TTL instead.
type projectRoleSettings struct {
	Allowed   []string `json:"allowed_policies"`
	Globs     []string `json:"allowed_policies_glob"`
	Aliases   []string `json:"allowed_entity_aliases"`
	NoDefault *bool    `json:"token_no_default_policy"`
	Renewable *bool    `json:"renewable"`
	Orphan    *bool    `json:"orphan"`
	Type      string   `json:"token_type"`
	Max       int      `json:"token_explicit_max_ttl"`
	Period    *int     `json:"token_period"`
}

func projectRoleTTL(name string) int {
	if name == cliRead || name == cliWrite {
		return cliMaxSeconds
	}
	return 60
}

func (r projectRoleSettings) matches(name string) bool {
	return slices.Equal(r.Allowed, []string{name}) && len(r.Globs) == 0 && len(r.Aliases) == 0 && r.NoDefault != nil && *r.NoDefault &&
		r.Renewable != nil && !*r.Renewable && r.Orphan != nil && *r.Orphan && r.Type == "service" && r.Max == projectRoleTTL(name) && r.Period != nil && *r.Period == 0
}

func (n Namespace) projectPolicy(ctx context.Context, token, name, acl string, create bool) error {
	path := "sys/policies/acl/" + name
	var policy struct{ Data struct{ Name, Policy string } }
	err := n.client.call(ctx, http.MethodGet, path, n.path, token, nil, &policy)
	if err == ErrNotFound && create {
		if err = n.client.call(ctx, http.MethodPost, path, n.path, token, map[string]string{"policy": acl}, nil); err != nil {
			return err
		}
		err = n.client.call(ctx, http.MethodGet, path, n.path, token, nil, &policy)
	}
	if err != nil {
		return err
	}
	if policy.Data.Name != name || policy.Data.Policy != acl {
		return ErrConfiguration
	}
	rolePath := "auth/token/roles/" + name
	var role struct{ Data projectRoleSettings }
	err = n.client.call(ctx, http.MethodGet, rolePath, n.path, token, nil, &role)
	if err == ErrNotFound && create {
		body := map[string]any{"allowed_policies": []string{name}, "orphan": true, "renewable": false, "token_type": "service", "token_no_default_policy": true, "token_period": 0, "token_explicit_max_ttl": projectRoleTTL(name)}
		if err = n.client.call(ctx, http.MethodPost, rolePath, n.path, token, body, nil); err != nil {
			return err
		}
		err = n.client.call(ctx, http.MethodGet, rolePath, n.path, token, nil, &role)
	}
	if err != nil {
		return err
	}
	if !role.Data.matches(name) {
		return ErrConfiguration
	}
	return nil
}

// PrepareProjectPolicies is only for a newly owned namespace before the
// initial inventory transaction. Existing but different settings stop setup.
func (n Namespace) PrepareProjectPolicies(ctx context.Context, provisioner string) error {
	for _, p := range projectPolicies {
		if err := n.projectPolicy(ctx, provisioner, p.name, p.acl+revokeOwnToken, true); err != nil {
			return err
		}
	}
	return nil
}

// PrepareProjectKVAdmin adds the fixed destroy scope to an already verified
// project namespace. It never overwrites an existing role or policy.
func (n Namespace) PrepareProjectKVAdmin(ctx context.Context, provisioner string) error {
	return n.projectPolicy(ctx, provisioner, ProjectKVAdmin, projectKVAdminACL+revokeOwnToken, true)
}

// VerifyProjectPolicy reads back the exact expected ACL and token role before
// issuance. The allowlist is checked before constructing any API path.
func (n Namespace) VerifyProjectPolicy(ctx context.Context, provisioner, role string) error {
	if role == ProjectTransitManage {
		return n.projectPolicy(ctx, provisioner, role, transitManageACL, false)
	}
	for _, p := range projectPolicies {
		if role == p.name {
			return n.projectPolicy(ctx, provisioner, p.name, p.acl+revokeOwnToken, false)
		}
	}
	return ErrInvalid
}

// VerifyEmptyProject is for the initial inventory only, after ownership and
// mount checks. One directory, leaf or Transit key makes the inventory unsafe
// to initialize. Do not recurse, adopt names or read any values.
func (n Namespace) VerifyEmptyProject(ctx context.Context, provisioner string) error {
	for _, path := range []string{"secret/metadata?list=true", "transit/keys?list=true"} {
		var list struct{ Data struct{ Keys []string } }
		err := n.client.call(ctx, http.MethodGet, path, n.path, provisioner, nil, &list)
		if err == ErrNotFound {
			continue
		}
		if err != nil || list.Data.Keys == nil || len(list.Data.Keys) != 0 {
			return ErrIdentity
		}
	}
	return nil
}
