package vault

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestVaultVerifyActive(t *testing.T) {
	const id = "11223344-aabb-4433-8899-112233445566"
	for _, kind := range []string{"active", "standby", "missing", "sealed", "uninitialized", "new disk", "pin", "redirect", "oversize", "other cluster"} {
		t.Run(kind, func(t *testing.T) {
			c := fake(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.RequestURI() != "/v1/sys/health" || r.Header.Get("X-Vault-Token") != "" || r.Header.Get("X-Vault-Namespace") != "" {
					t.Error("unexpected credential or request")
				}
				h := map[string]any{"cluster_id": id, "version": "2.7.4", "sealed": false, "initialized": true, "standby": false}
				switch kind {
				case "standby":
					h["standby"] = true
				case "missing":
					delete(h, "standby")
				case "sealed":
					h["sealed"] = true
				case "uninitialized":
					h["initialized"] = false
				case "new disk":
					h["cluster_id"] = ""
				case "other cluster":
					h["cluster_id"] = "11223344-aabb-4433-8899-112233445567"
				case "pin":
					h["version"] = "2.7.3"
				case "redirect":
					http.Redirect(w, r, "/not-allowed", 307)
					return
				case "oversize":
					h["x"] = strings.Repeat("a", 8192)
				}
				_ = json.NewEncoder(w).Encode(h)
			})
			if err := c.VerifyActive(t.Context(), id); (err == nil) != (kind == "active") {
				t.Fatalf("unexpected health result: %v", err)
			}
			got, err := c.ActiveCluster(t.Context())
			if first := kind == "active" || kind == "other cluster"; (err == nil) != first || first && got == "" || !first && got != "" {
				t.Fatalf("unexpected first contact: %q %v", got, err)
			}
		})
	}
}
