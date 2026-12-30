package kamajik8s

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestCreateDatabaseObject(t *testing.T) {
	const accepted = `{"apiVersion":"argoproj.io/v1alpha1","kind":"Application","metadata":{"name":"db","namespace":"argo","uid":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee","resourceVersion":"7"}}`
	for _, tc := range []struct {
		name string
		code int
		body string
		ok   bool
	}{
		{"created", 201, accepted, true}, {"apply", 200, accepted, false}, {"already exists", 409, accepted, false}, {"redirect", 307, accepted, false},
		{"duplicate UID", 201, strings.Replace(accepted, `"uid":`, `"uid":"other","u\u0069d":`, 1), false},
		{"wrong namespace", 201, strings.Replace(accepted, `"argo"`, `"other"`, 1), false}, {"lost response", 201, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, calls := storeClaimTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.RequestURI != "/apis/argoproj.io/v1alpha1/namespaces/argo/applications" {
					t.Errorf("path: %s", r.RequestURI)
				}
				w.Header().Set("Location", "/other")
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, tc.body)
			})
			app, err := c.CreateDatabaseObject(t.Context(), map[string]any{"apiVersion": "argoproj.io/v1alpha1", "kind": "Application", "metadata": map[string]any{"name": "db", "namespace": "argo"}})
			if (err == nil) != tc.ok || (app != nil) != tc.ok || calls.Load() != 1 {
				t.Fatalf("err=%v calls=%d", err, calls.Load())
			}
		})
	}
}
