package kamajik8s

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestVaultNamespaceCreateOnly(t *testing.T) {
	for _, state := range []string{"created", "exists", "ambiguous", "wrong name"} {
		t.Run(state, func(t *testing.T) {
			var calls int
			c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != "POST" || r.URL.Path != "/api/v1/namespaces" || r.URL.RawQuery != "" {
					t.Error("unexpected mutation")
				}
				var obj map[string]any
				if json.NewDecoder(r.Body).Decode(&obj) != nil || obj["kind"] != "Namespace" {
					t.Fatal("bad namespace create")
				}
				if state == "exists" {
					w.WriteHeader(409)
					return
				}
				m := obj["metadata"].(map[string]any)
				if state != "ambiguous" {
					m["uid"] = "new-uid"
				}
				if state == "wrong name" {
					m["name"] = "replacement"
				}
				w.WriteHeader(201)
				_ = json.NewEncoder(w).Encode(obj)
			})
			uid, err := c.CreateNamespaceUID(t.Context(), "vault", map[string]string{"installation": "fixture"})
			if calls != 1 || (err == nil) != (state == "created") || (uid != "") != (state == "created") {
				t.Fatal("unexpected acknowledgement or retry")
			}
		})
	}
}
