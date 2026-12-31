package vault

import "encoding/json"

// Root namespace ACLs of the four fixed logins. OpenBao gets them once, with
// its first start: no login may change them later. "+/" is one project
// namespace; OpenBao wants sudo for a token in a child namespace and for a new
// login method. To settle a pending slot the provisioner reads and stamps the
// metadata of a secret and reads a key, never a secret value. It can delete a
// secret only via its metadata path. Every token
// revokes itself; none has the default policy, may restore a snapshot or may
// write in the root namespace outside its own rows. OpenBao checks a list as
// "keys/" and "+" matches the empty rest, so one row lists and reads keys.
const (
	provisionerACL = `path "sys/namespaces/+" { capabilities = ["create", "read", "update"] }
path "+/sys/mounts/secret" { capabilities = ["create", "read", "update"] }
path "+/sys/mounts/transit" { capabilities = ["create", "read", "update"] }
path "+/secret/config" { capabilities = ["create", "read", "update"] }
path "+/transit/config/keys" { capabilities = ["create", "read", "update"] }
path "+/secret/metadata/*" { capabilities = ["list", "read", "update", "delete"] }
path "+/transit/keys/+" { capabilities = ["list", "read"] }
path "+/sys/policies/acl/pc-kv-*" { capabilities = ["create", "read", "update"] }
path "+/sys/policies/acl/pc-transit-*" { capabilities = ["create", "read", "update"] }
path "+/sys/policies/acl/pc-app-*" { capabilities = ["create", "read", "update", "delete"] }
path "+/auth/token/roles/pc-kv-*" { capabilities = ["create", "read", "update"] }
path "+/auth/token/roles/pc-transit-*" { capabilities = ["create", "read", "update"] }
path "+/auth/token/create/pc-kv-*" { capabilities = ["create", "update", "sudo"] }
path "+/auth/token/create/pc-transit-*" { capabilities = ["create", "update", "sudo"] }
path "+/auth/token/revoke-accessor" { capabilities = ["update"] }
path "+/sys/auth" { capabilities = ["read"] }
path "+/sys/auth/approle" { capabilities = ["create", "update", "sudo"] }
path "+/auth/approle/role/pc-app-*" { capabilities = ["create", "read", "update", "delete"] }` + revokeOwnToken

	// The two Raft reads are the voter list and how far each voter is behind.
	evidenceACL = `path "sys/audit" { capabilities = ["read", "sudo"] }
path "sys/storage/raft/configuration" { capabilities = ["read"] }
path "sys/storage/raft/autopilot/state" { capabilities = ["read"] }
path "sys/policies/acl/` + BreakGlassRole + `" { capabilities = ["read"] }
path "auth/approle/role/` + BreakGlassRole + `" { capabilities = ["read"] }
path "auth/approle/role/` + BreakGlassRole + `/role-id" { capabilities = ["read"] }
path "auth/approle/role/` + BreakGlassRole + `/secret-id/lookup" { capabilities = ["update"] }` + revokeOwnToken

	snapshotACL = `path "` + snapshotPath + `" { capabilities = ["read"] }` + revokeOwnToken
)

// BootstrapRoles are the logins of a new installation.
type BootstrapRoles struct{ Provisioner, Evidence, Snapshot, BreakGlass AppRole }

// SelfInit renders the one-use initialize.json of a new installation: OpenBao
// runs these requests when it first starts on an empty disk and revokes its
// own root token after them. It holds the SecretIDs, so it belongs only in the
// bootstrap Secret. The chart declares the audit device, never this file.
func (r BootstrapRoles) SelfInit() ([]byte, error) {
	type request struct {
		Operation string         `json:"operation"`
		Path      string         `json:"path"`
		Data      map[string]any `json:"data"`
	}
	requests := []map[string]request{{"approle": {"update", "sys/auth/approle", map[string]any{"type": "approle"}}}}
	seen := map[string]bool{}
	for _, l := range []struct {
		name, acl string
		ttl       int
		login     AppRole
	}{
		{provisionerPolicy, provisionerACL, provisionerTTL, r.Provisioner},
		{evidencePolicy, evidenceACL, evidenceTTL, r.Evidence},
		{snapshotPolicy, snapshotACL, snapshotTTL, r.Snapshot},
		{BreakGlassRole, BreakGlassPolicy, breakGlassTTL, r.BreakGlass},
	} {
		if !l.login.valid() || seen[l.login.RoleID] || seen[l.login.SecretID] {
			return nil, ErrInvalid
		}
		seen[l.login.RoleID], seen[l.login.SecretID] = true, true
		role := "auth/approle/role/" + l.name
		requests = append(requests,
			map[string]request{l.name + "-policy": {"update", "sys/policies/acl/" + l.name, map[string]any{"policy": l.acl}}},
			map[string]request{l.name + "-role": {"update", role, map[string]any{
				"bind_secret_id": true, "secret_id_num_uses": 0, "secret_id_ttl": 0,
				"token_policies": []string{l.name}, "token_no_default_policy": true, "token_type": "service",
				"token_ttl": l.ttl, "token_max_ttl": l.ttl, "token_explicit_max_ttl": l.ttl, "token_period": 0}}},
			map[string]request{l.name + "-role-id": {"update", role + "/role-id", map[string]any{"role_id": l.login.RoleID}}},
			map[string]request{l.name + "-secret-id": {"update", role + "/custom-secret-id", map[string]any{"secret_id": l.login.SecretID}}},
		)
	}
	return json.Marshal(map[string]any{"initialize": []any{map[string]any{"platform": map[string]any{"request": requests}}}})
}
