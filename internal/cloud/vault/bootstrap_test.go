package vault

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func bootstrapRoles() BootstrapRoles {
	id := func(n int) AppRole {
		return AppRole{fmt.Sprintf("10000000-0000-4000-a000-%012d", n), fmt.Sprintf("20000000-0000-4000-a000-%012d", n)}
	}
	return BootstrapRoles{id(1), id(2), id(3), id(4), id(5)}
}

func TestVaultSelfInit(t *testing.T) {
	raw, err := bootstrapRoles().SelfInit()
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Initialize []struct {
			Platform struct {
				Request []map[string]struct {
					Operation, Path string
					Data            map[string]any
				}
			}
		}
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&file); err != nil || len(file.Initialize) != 1 {
		t.Fatal("unexpected file", err)
	}
	sent, last := map[string]map[string]any{}, ""
	for _, one := range file.Initialize[0].Platform.Request {
		for _, r := range one {
			if r.Operation != "update" || sent[r.Path] != nil {
				t.Error("unexpected or repeated request", r.Path)
			}
			sent[r.Path], last = r.Data, r.Path
		}
	}
	// AppRole, five for the control data, and policy, role, RoleID and SecretID of five logins. No audit device, seal or token request.
	if len(sent) != 26 || sent["sys/auth/approle"]["type"] != "approle" {
		t.Fatal("unexpected requests", len(sent))
	}
	if last != controlData {
		t.Fatal("control data can reach the KV mount before it is ready; the last request is", last)
	}
	for name, l := range map[string]struct {
		login AppRole
		ttl   float64
	}{
		provisionerPolicy: {bootstrapRoles().Provisioner, 300}, evidencePolicy: {bootstrapRoles().Evidence, 300},
		snapshotPolicy: {bootstrapRoles().Snapshot, 2700}, BreakGlassRole: {bootstrapRoles().BreakGlass, 300},
		recoveryPolicy: {bootstrapRoles().Recovery, 300},
	} {
		role := sent["auth/approle/role/"+name]
		if sent["auth/approle/role/"+name+"/role-id"]["role_id"] != l.login.RoleID || sent["auth/approle/role/"+name+"/custom-secret-id"]["secret_id"] != l.login.SecretID ||
			fmt.Sprint(role["token_policies"]) != "["+name+"]" || role["token_no_default_policy"] != true || role["token_type"] != "service" || role["bind_secret_id"] != true ||
			role["token_ttl"] != l.ttl || role["token_max_ttl"] != l.ttl || role["token_explicit_max_ttl"] != l.ttl || role["token_period"] != 0.0 {
			t.Error("wrong login", name)
		}
		if acl, _ := sent["sys/policies/acl/"+name]["policy"].(string); !strings.Contains(acl, `path "auth/token/revoke-self" { capabilities = ["update"] }`) {
			t.Error("cannot revoke its own token", name)
		}
	}
	if sent["sys/policies/acl/"+BreakGlassRole]["policy"] != BreakGlassPolicy {
		t.Error("recovery policy would not verify")
	}
	for _, broken := range []func(*BootstrapRoles){
		func(r *BootstrapRoles) { r.Snapshot = AppRole{} },
		func(r *BootstrapRoles) { r.Evidence.SecretID = "root" },
		func(r *BootstrapRoles) { r.Evidence = r.Provisioner },
	} {
		r := bootstrapRoles()
		broken(&r)
		if _, err := r.SelfInit(); err != ErrInvalid {
			t.Error("missing or shared login accepted")
		}
	}
	if r := bootstrapRoles(); strings.Contains(fmt.Sprintf("%v %+v %#v", r, r, r), "0000") {
		t.Error("login in log formatting")
	}
}

// The restore target gets one login: it can put a snapshot in, not take one.
func TestVaultRestoreInit(t *testing.T) {
	login := bootstrapRoles().Snapshot
	raw, err := login.RestoreInit()
	if err != nil || !strings.Contains(string(raw), login.SecretID) || strings.Count(string(raw), `"operation"`) != 5 || strings.Count(string(raw), `"auth/approle/role/`+restorePolicy) != 3 {
		t.Fatal("not exactly one login", err)
	}
	if !aclAllows(t, restoreACL, snapshotPath, "update") || aclAllows(t, restoreACL, snapshotPath, "read") || aclAllows(t, restoreACL, snapshotPath+"-force", "update") {
		t.Fatal("wrong restore authority")
	}
	if _, err := (AppRole{}).RestoreInit(); err != ErrInvalid {
		t.Fatal("empty login accepted")
	}
}

var aclRow = regexp.MustCompile(`(?m)^path "([^"]+)" \{ capabilities = \[([^]]+)\] \}$`)

// aclAllows reads the ACL text the way OpenBao matches it: "+" is one path
// segment, also the empty one after the last slash that OpenBao adds to every
// list, and a last "*" is any rest. The rows of one policy here never
// overlap, so no precedence is needed.
func aclAllows(t *testing.T, acl, path, capability string) bool {
	t.Helper()
	rows := aclRow.FindAllStringSubmatch(acl, -1)
	if len(rows) != strings.Count(acl, "\n")+1 {
		t.Fatal("unreadable policy row")
	}
	var hit []string
	for _, r := range rows {
		p := strings.ReplaceAll(regexp.QuoteMeta(r[1]), `\+`, `[^/]*`)
		if glob, ok := strings.CutSuffix(p, `\*`); ok {
			p = glob + ".*"
		}
		if regexp.MustCompile("^" + p + "$").MatchString(path) {
			hit = append(hit, r[2])
		}
	}
	if len(hit) > 1 {
		t.Fatal("overlapping policy rows", path)
	}
	return len(hit) == 1 && slices.Contains(strings.Split(hit[0], ", "), `"`+capability+`"`)
}

// Every request this package sends with one of the managed tokens, and what
// those tokens must never do.
func TestVaultBootstrapPoliciesCoverTheClient(t *testing.T) {
	ns := "p-" + project + "-" + project + "/"
	app := AppGrant{ID: project}
	bg := "auth/approle/role/" + BreakGlassRole
	allowed := map[string]map[string][]string{
		provisionerACL: {
			"sys/namespaces/" + strings.TrimSuffix(ns, "/"): {"read", "update", "delete"},
			ns + "sys/mounts/secret":                        {"read", "update"},
			ns + "sys/mounts/transit":                       {"read", "update"},
			ns + "secret/config":                            {"read", "update"},
			ns + "transit/config/keys":                      {"read", "update"},
			ns + "secret/metadata/":                         {"list"},
			ns + "secret/metadata/shop/db/":                 {"list"},
			ns + "secret/metadata/db":                       {"read", "update"},
			ns + "secret/metadata/shop/db":                  {"read", "update", "delete"},
			ns + "transit/keys/":                            {"list"},
			ns + "transit/keys/demo":                        {"read"},
			ns + "sys/auth":                                 {"read"},
			ns + "sys/auth/approle":                         {"update", "sudo"},
			ns + "sys/auth/oidc":                            {"update", "sudo"},
			ns + "auth/oidc/config":                         {"read", "update"},
			ns + "auth/oidc/role/reader":                    {"read", "update", "delete"},
			ns + app.policy():                               {"read", "update", "delete"},
			ns + app.role():                                 {"read", "update", "delete"},
			ns + app.role() + "/role-id":                    {"read"},
			ns + app.role() + "/secret-id":                  {"update"},
			ns + app.role() + "/secret-id-accessor/lookup":  {"update"},
			ns + app.role() + "/secret-id-accessor/destroy": {"update"},
			ns + "auth/token/revoke-accessor":               {"update"},
			"auth/token/revoke-self":                        {"update"},
		},
		evidenceACL: {
			"sys/audit": {"read", "sudo"}, "sys/policies/acl/" + BreakGlassRole: {"read"},
			controlData: {"read"}, controlEncrypt: {"update"}, controlDecrypt: {"update"},
			bg: {"read"}, bg + "/role-id": {"read"}, bg + "/secret-id/lookup": {"update"},
			"sys/storage/raft/configuration": {"read"}, "sys/storage/raft/autopilot/state": {"read"},
			"sys/step-down":          {"update", "sudo"},
			"auth/token/revoke-self": {"update"},
		},
		snapshotACL:   {snapshotPath: {"read"}, "auth/token/revoke-self": {"update"}},
		recoveryACL(): {"auth/token/revoke-self": {"update"}},
	}
	for _, p := range projectPolicies {
		allowed[provisionerACL][ns+"sys/policies/acl/"+p.name] = []string{"read", "update"}
		allowed[provisionerACL][ns+"auth/token/roles/"+p.name] = []string{"read", "update"}
		allowed[provisionerACL][ns+"auth/token/create/"+p.name] = []string{"update", "sudo"}
	}
	for _, name := range []string{provisionerPolicy, evidencePolicy, snapshotPolicy} {
		role := "auth/approle/role/" + name
		allowed[recoveryACL()][role+"/secret-id/"] = []string{"list"}
		for _, op := range []string{"/custom-secret-id", "/secret-id/lookup", "/secret-id-accessor/destroy"} {
			allowed[recoveryACL()][role+op] = []string{"update"}
		}
	}
	for acl, paths := range allowed {
		for path, capabilities := range paths {
			for _, c := range capabilities {
				if !aclAllows(t, acl, path, c) {
					t.Error("not allowed:", c, path)
				}
			}
		}
	}
	denied := map[string][]string{
		provisionerACL: {snapshotPath, "sys/audit", "sys/policies/acl/" + provisionerPolicy, "sys/policies/acl/pc-app-x", bg, bg + "/secret-id", "auth/token/create", "sys/auth/approle",
			"secret/metadata/shop/db", ns + ns + "secret/metadata/shop/db", ns + "secret/data/shop/db", ns + "secret/delete/shop/db", ns + "secret/destroy/shop/db", ns + "transit/decrypt/x", ns + "transit/keys/demo/rotate", ns + "transit/keys/demo/config", ns + "sys/policies/acl/other", "sys/auth/oidc", "auth/oidc/config", "auth/oidc/role/reader", ns + "auth/oidc/oidc/callback", ns + "auth/token/create", ns + "auth/token/create/root", ns + ns + "secret/config", "sys/step-down"},
		evidenceACL: {snapshotPath, "sys/seal", controlKey, controlKV + "/metadata/canary", bg + "/secret-id", "sys/namespaces/x", ns + "secret/config", "sys/storage/raft/remove-peer"},
		snapshotACL: {snapshotPath + "-force", "sys/audit", "sys/storage/raft/configuration"},
		recoveryACL(): {snapshotPath, controlData, "sys/audit", "sys/policies/acl/" + provisionerPolicy, "auth/approle/role/" + provisionerPolicy, "auth/approle/role/" + provisionerPolicy + "/role-id",
			bg + "/secret-id", bg + "/custom-secret-id", "auth/approle/role/" + recoveryPolicy + "/custom-secret-id", "auth/token/create", ns + "secret/config"},
	}
	for acl, paths := range denied {
		for _, path := range paths {
			for _, c := range []string{"create", "read", "update", "delete", "list", "sudo"} {
				if aclAllows(t, acl, path, c) {
					t.Error("too wide:", c, path)
				}
			}
		}
	}
	for _, c := range []string{"create", "sudo"} {
		if aclAllows(t, provisionerACL, ns+"secret/metadata/shop/db", c) {
			t.Error("unexpected provisioner metadata capability:", c)
		}
	}
	for _, c := range []string{"create", "update", "delete", "sudo"} {
		if aclAllows(t, provisionerACL, ns+"transit/keys/demo", c) {
			t.Error("provisioner can change a key:", c)
		}
		if aclAllows(t, snapshotACL, snapshotPath, c) {
			t.Error("snapshot reader can restore")
		}
	}
}
