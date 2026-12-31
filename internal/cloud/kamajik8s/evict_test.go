package kamajik8s

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestEvictPod(t *testing.T) {
	status := http.StatusCreated
	c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if json.NewDecoder(r.Body).Decode(&body) != nil || r.Method != "POST" || r.URL.Path != "/api/v1/namespaces/vault/pods/bao-0/eviction" || body["kind"] != "Eviction" || body["apiVersion"] != "policy/v1" {
			t.Error("not an eviction", r.Method, r.URL.Path, body)
		}
		options, _ := body["deleteOptions"].(map[string]any)
		only, _ := options["preconditions"].(map[string]any)
		if only["uid"] != "u1" {
			t.Error("may evict another pod of this name", body)
		}
		w.WriteHeader(status)
	})
	if err := c.EvictPod(t.Context(), "vault", "bao-0", "u1"); err != nil {
		t.Fatal(err)
	}
	for _, status = range []int{http.StatusTooManyRequests, http.StatusConflict, http.StatusNotFound} {
		if err := c.EvictPod(t.Context(), "vault", "bao-0", "u1"); err == nil || DisruptionRefused(err) != (status == http.StatusTooManyRequests) {
			t.Error(status, err)
		}
	}
	if c.EvictPod(t.Context(), "vault", "bao-0", "") == nil {
		t.Error("evicted a pod nobody looked at")
	}
}
