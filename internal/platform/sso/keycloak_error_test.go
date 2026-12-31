package sso

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// What Keycloak answers, and the address it is asked at, are not for the organization's admin.
func TestKeycloakErrorKeepsTheCause(t *testing.T) {
	kc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/token") {
			fmt.Fprint(w, `{"access_token":"tok","expires_in":300}`)
			return
		}
		http.Error(w, "marker-of-keycloak", http.StatusBadRequest)
	}))
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	defer kc.Close()
	for _, base := range []string{kc.URL, gone.URL} {
		k := &KCAdmin{base: base, realm: "r", http: http.DefaultClient}
		_, _, err := k.GetIdP(context.Background(), "alias")
		if err == nil {
			t.Fatal("no error")
		}
		w := httptest.NewRecorder()
		httpx.WriteError(w, keycloakError(err))
		if body := w.Body.String(); w.Code != http.StatusBadGateway || strings.Contains(body, "marker-of-keycloak") || strings.Contains(body, "127.0.0.1") || strings.Contains(body, "/admin/") {
			t.Errorf("%d %s", w.Code, body)
		}
	}
}
