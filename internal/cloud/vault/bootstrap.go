package vault

import (
	"encoding/json"
	"strings"
)

// Root namespace ACLs of the five fixed logins. OpenBao gets them once, with
// its first start: no login may change them later. "+/" is one project
// namespace; OpenBao wants sudo for a token in a child namespace and for a new
// login method. To settle a pending slot the provisioner reads and stamps the
// metadata of a secret and reads a key, never a secret value. It can delete a
// secret only via its metadata path. Every token
// revokes itself; none has the default policy, may restore a snapshot or may
// write in the root namespace outside its own rows. OpenBao checks a list as
// "keys/" and "+" matches the empty rest, so one row lists and reads keys.
const (
	provisionerACL = `path "sys/namespaces/+" { capabilities = ["create", "read", "update", "delete"] }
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
path "+/auth/approle/role/pc-app-*" { capabilities = ["create", "read", "update", "delete"] }
path "+/sys/auth/oidc" { capabilities = ["create", "update", "sudo"] }
path "+/auth/oidc/config" { capabilities = ["create", "read", "update"] }
path "+/auth/oidc/role/+" { capabilities = ["create", "read", "update", "delete"] }` + revokeOwnToken

	// The two Raft reads are the voter list and how far each voter is behind. A
	// voter steps down before its pod is replaced; OpenBao wants sudo for that.
	evidenceACL = `path "` + controlData + `" { capabilities = ["read"] }
path "` + controlEncrypt + `" { capabilities = ["update"] }
path "` + controlDecrypt + `" { capabilities = ["update"] }
path "sys/audit" { capabilities = ["read", "sudo"] }
path "sys/storage/raft/configuration" { capabilities = ["read"] }
path "sys/storage/raft/autopilot/state" { capabilities = ["read"] }
path "sys/step-down" { capabilities = ["update", "sudo"] }
path "sys/policies/acl/` + BreakGlassRole + `" { capabilities = ["read"] }
path "auth/approle/role/` + BreakGlassRole + `" { capabilities = ["read"] }
path "auth/approle/role/` + BreakGlassRole + `/role-id" { capabilities = ["read"] }
path "auth/approle/role/` + BreakGlassRole + `/secret-id/lookup" { capabilities = ["update"] }` + revokeOwnToken

	snapshotACL = `path "` + snapshotPath + `" { capabilities = ["read"] }` + revokeOwnToken

	restoreACL = `path "` + snapshotPath + `" { capabilities = ["update"] }` + revokeOwnToken
)

// recoveryACL lets the recovery login replace the credentials of the three
// service logins, and nothing else: not their policies, not break-glass and
// not itself. Every kept snapshot holds it, so it also opens a restored voter
// whose service logins are older than the portal's.
func recoveryACL() string {
	var b strings.Builder
	for _, name := range []string{provisionerPolicy, evidencePolicy, snapshotPolicy} {
		id := `path "auth/approle/role/` + name + `/`
		b.WriteString(id + `custom-secret-id" { capabilities = ["update"] }
` + id + `secret-id/" { capabilities = ["list"] }
` + id + `secret-id/lookup" { capabilities = ["update"] }
` + id + `secret-id-accessor/destroy" { capabilities = ["update"] }
`)
	}
	return b.String() + strings.TrimPrefix(revokeOwnToken, "\n")
}

// BootstrapRoles are the logins of a new installation.
type BootstrapRoles struct{ Provisioner, Evidence, Snapshot, BreakGlass, Recovery AppRole }

// SelfInit renders the one-use initialize.json of a new installation: OpenBao
// runs these requests when it first starts on an empty disk and revokes its
// own root token after them. It holds the SecretIDs, so it belongs only in the
// bootstrap Secret. The chart declares the audit device, never this file.
func (r BootstrapRoles) SelfInit() ([]byte, error) {
	requests := []map[string]initRequest{
		enableAppRole,
		{"control-kv": {"update", "sys/mounts/" + controlKV, map[string]any{"type": "kv", "options": map[string]string{"version": "2"}}}},
		{"control-transit": {"update", "sys/mounts/" + controlTransit, map[string]any{"type": "transit"}}},
		{"control-transit-config": {"update", controlTransit + "/config/keys", map[string]any{"disable_upsert": true}}},
		{"control-key": {"update", controlKey, map[string]any{"type": keyType, "exportable": false, "allow_plaintext_backup": false}}},
	}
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
		{recoveryPolicy, recoveryACL(), recoveryTTL, r.Recovery},
	} {
		if !l.login.valid() || seen[l.login.RoleID] || seen[l.login.SecretID] {
			return nil, ErrInvalid
		}
		seen[l.login.RoleID], seen[l.login.SecretID] = true, true
		requests = append(requests, l.login.initRequests(l.name, l.acl, l.ttl)...)
	}
	// Last on purpose: OpenBao finishes a new KV v2 mount in the background and
	// refuses writes to it until then. One refused request here leaves a disk
	// that never starts again, and the requests above give it the time. The
	// installation also takes this one as the proof that all of them are done.
	requests = append(requests, map[string]initRequest{"control-data": {"update", controlData, map[string]any{"options": map[string]int{"cas": 0}, "data": map[string]string{"marker": controlValue}}}})
	return initFile(requests)
}

type initRequest struct {
	Operation string         `json:"operation"`
	Path      string         `json:"path"`
	Data      map[string]any `json:"data"`
}

var enableAppRole = map[string]initRequest{"approle": {"update", "sys/auth/approle", map[string]any{"type": "approle"}}}

// initRequests makes one fixed login with only its own policy.
func (a AppRole) initRequests(name, acl string, ttl int) []map[string]initRequest {
	role := "auth/approle/role/" + name
	return []map[string]initRequest{
		{name + "-policy": {"update", "sys/policies/acl/" + name, map[string]any{"policy": acl}}},
		{name + "-role": {"update", role, map[string]any{
			"bind_secret_id": true, "secret_id_num_uses": 0, "secret_id_ttl": 0,
			"token_policies": []string{name}, "token_no_default_policy": true, "token_type": "service",
			"token_ttl": ttl, "token_max_ttl": ttl, "token_explicit_max_ttl": ttl, "token_period": 0}}},
		{name + "-role-id": {"update", role + "/role-id", map[string]any{"role_id": a.RoleID}}},
		{name + "-secret-id": {"update", role + "/custom-secret-id", map[string]any{"secret_id": a.SecretID}}},
	}
}

func initFile(requests []map[string]initRequest) ([]byte, error) {
	return json.Marshal(map[string]any{"initialize": []any{map[string]any{"platform": map[string]any{"request": requests}}}})
}

// RestoreInit renders the initialize.json of an empty restore target: one
// temporary login that may put a snapshot in and nothing else. The snapshot
// replaces the storage, and this login goes with it.
func (a AppRole) RestoreInit() ([]byte, error) {
	if !a.valid() {
		return nil, ErrInvalid
	}
	return initFile(append([]map[string]initRequest{enableAppRole}, a.initRequests(restorePolicy, restoreACL, restoreTTL)...))
}
