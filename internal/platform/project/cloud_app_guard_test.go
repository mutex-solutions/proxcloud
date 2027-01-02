package project

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// Read the dispatchers, not a second inventory of the API. A new action needs
// an explicit decision here, even if the guard already refuses it by default.
func appServerActions(t *testing.T) map[string]bool {
	t.Helper()
	allowed := strings.Fields(`GET_PROTECTION GET_CONSOLE_STATE SHOW_CONSOLE_OUTPUT LIST_EVENTS LIST_SECURITY_GROUPS
		LIST_ATTACH_TARGETS LIST_SNAPSHOTS LIST_BACKUPS LIST_RULES REMOTECONTROL SERIAL_CONSOLE
		START STOP SHUTOFF SHUTDOWN REBOOT REBOOT_HARD REBOOT_SOFT SOFTREBOOT HARDREBOOT
		ADD_SECURITY_GROUP REMOVE_SECURITY_GROUP CREATE_BACKUP DELETE_BACKUP`)
	denied := strings.Fields(`ATTACH_MEDIA EJECT_MEDIA BOOT_FROM_MEDIA SET_GUEST_AGENT ENABLE_PROTECTION DISABLE_PROTECTION
		REBUILD ROLLBACK_SNAPSHOT CREATE_SNAPSHOT DELETE_SNAPSHOT RESTORE_BACKUP RESIZE SET_PASSWORD SET_EGRESS_POLICY RENAME
		ATTACH_PUBLIC_NETWORK DETACH_PUBLIC_NETWORK EXTEND ATTACH DETACH RETYPE ADD_RULE DELETE_RULE UPDATE_RULE`)
	actions := map[string]bool{}
	add := func(e ast.Expr) {
		literal, ok := e.(*ast.BasicLit)
		if !ok || literal.Kind != token.STRING {
			return
		}
		name := strings.Trim(literal.Value, `"`)
		if name == "INVOKEACTION" { // the dispatcher unwraps this before the guard
			return
		}
		permit := slices.Contains(allowed, name)
		if !permit && !slices.Contains(denied, name) {
			t.Errorf("decide whether an app's server allows %s", name)
		}
		actions[name] = permit
	}
	for _, path := range []string{"cloud_writes_pve.go", "cloud_network_pve.go", "cloud_protect_pve.go", "backup_pve.go", "snapshot_pve.go"} {
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || !strings.HasSuffix(fn.Name.Name, "Action") || fn.Name.Name == "pveBulkAction" || fn.Name.Name == "pveSubnetAction" {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.SwitchStmt:
					if id, ok := x.Tag.(*ast.Ident); ok && id.Name == "action" {
						for _, arm := range x.Body.List {
							for _, value := range arm.(*ast.CaseClause).List {
								add(value)
							}
						}
					}
				case *ast.BinaryExpr:
					if id, ok := x.X.(*ast.Ident); ok && id.Name == "action" {
						add(x.Y)
					}
				}
				return true
			})
		}
	}
	for _, name := range slices.Concat(allowed, denied) {
		if _, ok := actions[name]; !ok {
			t.Errorf("did not find %s in the dispatchers", name)
		}
	}
	return actions
}

// Written out: what reaches the server of a VPN is decided here and not taken from the guard.
var vpnServerActions = strings.Fields(`GET_PROTECTION GET_CONSOLE_STATE LIST_EVENTS LIST_SECURITY_GROUPS LIST_ATTACH_TARGETS
	LIST_SNAPSHOTS LIST_BACKUPS LIST_RULES START STOP SHUTOFF SHUTDOWN REBOOT REBOOT_HARD REBOOT_SOFT SOFTREBOOT HARDREBOOT`)

func TestAppServerActions(t *testing.T) {
	for name, allow := range appServerActions(t) {
		if appActionAllowed(cloud.TypeServer, name) != allow {
			t.Errorf("%s: want allowed=%t", name, allow)
		}
		if vpn := slices.Contains(vpnServerActions, name); vpnActionAllowed(name) != vpn || vpn && !allow {
			t.Errorf("%s on the server of a VPN: want allowed=%t", name, vpn)
		}
	}
}
