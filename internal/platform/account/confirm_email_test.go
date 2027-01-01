package account

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// The console offers the confirmation mail only where it can arrive and only to a password sign-in.
func TestCanConfirmEmail(t *testing.T) {
	const withMail, without = `{"realm":"r","smtpServer":{"host":"smtp.example.test"}}`, `{"realm":"r","smtpServer":{}}`
	now := time.Now()
	unproven := user.User{Sub: "u1", Email: "a@example.test"}
	proven, bound, noAddress := unproven, unproven, unproven
	proven.EmailConfirmedAt, bound.SSOAlias, noAddress.Email = &now, "org-acme", ""
	password := httpx.RequestContext{Sub: "u1"}
	for _, c := range []struct {
		name  string
		realm string
		u     user.User
		rc    httpx.RequestContext
		want  bool
	}{
		{"a password account on a site with mail", withMail, unproven, password, true},
		{"a site without mail", without, unproven, password, false},
		{"the realm cannot be read", "", unproven, password, false},
		{"a realm that does not show its settings", `{"realm":"r"}`, unproven, password, false},
		{"a proven address", withMail, proven, password, false},
		{"no address", withMail, noAddress, password, false},
		{"a provider for everybody", withMail, unproven, httpx.RequestContext{Sub: "u1", IdP: "github"}, false},
		{"an organization's provider", withMail, unproven, httpx.RequestContext{Sub: "u1", IdP: "org-acme"}, false},
		{"an account bound to an organization's provider", withMail, bound, password, false},
		{"an API token", withMail, unproven, httpx.RequestContext{Sub: "u1", PAT: true}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("POST /realms/r/protocol/openid-connect/token", func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, `{"access_token":"tok","expires_in":300}`)
			})
			mux.HandleFunc("GET /admin/realms/r", func(w http.ResponseWriter, _ *http.Request) {
				if c.realm == "" {
					w.WriteHeader(http.StatusInternalServerError)
				}
				fmt.Fprint(w, c.realm)
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			kc, err := sso.NewKCAdmin(srv.URL+"/realms/r", "", "c", "s")
			if err != nil {
				t.Fatal(err)
			}
			h := &Handler{kc: kc}
			if got := h.canConfirmEmail(httpx.WithRC(context.Background(), &c.rc), &c.u); got != c.want {
				t.Errorf("canConfirmEmail = %v, want %v", got, c.want)
			}
		})
	}
	if (&Handler{}).canConfirmEmail(httpx.WithRC(context.Background(), &password), &unproven) {
		t.Error("offered on a site without the realm's service account")
	}
}
