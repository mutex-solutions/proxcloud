package kamajik8s

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The API server refuses a precondition that does not hold, so it must be sent.
func TestDeleteNamespaceUID(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != "/api/v1/namespaces/vault" {
			t.Error(r.Method, r.URL.Path)
		}
		json.NewDecoder(r.Body).Decode(&body)
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := &Client{rc: &restConfig{server: srv.URL}, http: srv.Client()}
	if err := c.DeleteNamespaceUID(t.Context(), "vault", "uid-1"); err != nil {
		t.Fatal(err)
	}
	if p, _ := body["preconditions"].(map[string]any); p["uid"] != "uid-1" {
		t.Fatal("no UID precondition", body)
	}
	if c.DeleteNamespaceUID(t.Context(), "vault", "") == nil {
		t.Fatal("deleted a namespace without its UID")
	}
}
