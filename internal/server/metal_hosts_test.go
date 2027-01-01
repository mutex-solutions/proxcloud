package server

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/adminapi"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestMetalHostAuthentication(t *testing.T) {
	a := auth.New(slog.Default())
	a.SetRealms([]auth.Realm{{Name: "main", IssuerURI: "customer"}})
	pk, sk := "pk"+strings.Repeat("a", 32), "sk"+strings.Repeat("b", 40)
	a.SetClientKeyLookup(func(_ *http.Request, id string) (auth.ClientKey, bool) {
		return auth.ClientKey{SecretHash: auth.HashClientKeySecret(sk), Sub: "project-owner"}, id == pk
	})
	a.SetProjectTokenLookup(func(_ context.Context, id string) (string, httpx.ProjectToken, func(), error) {
		account := &httpx.ServiceAccount{ID: "machine", OrganizationID: "other-org", Level: "full"}
		return account.ID, httpx.ProjectToken{ProjectID: "other-project", Level: "full", Credential: id, ServiceAccount: account}, nil, nil
	})
	a.SetHmacLookup(func(_ context.Context, id string) (string, bool) { return "test-key", id == "admin-key" })
	hosts := &metal.HostService{ReadOnly: true}
	makeRouter := func(on bool) http.Handler {
		return appRouter(a, nil, func(console *admin.Handler, api *adminapi.Handler) {
			*console = *admin.NewHandler(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, "", "operator", "console")
			api.SetMetal(metal.New(nil))
			if on {
				api.SetMetalHosts(hosts)
			}
			console.SetMetalRoutes(api.MetalRoutes)
		})
	}
	on, off := makeRouter(true), makeRouter(false)
	err := chi.Walk(on.(chi.Routes), func(method, path string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if !strings.Contains(path, "/metal/hosts") {
			return nil
		}
		for _, tc := range []struct {
			h    http.Handler
			key  string
			want int
		}{
			{on, "", 401}, {on, "provider-key", 401}, {on, "client", 403}, {on, "project", 403}, {off, "admin-key", 404},
		} {
			r := httptest.NewRequest(method, strings.ReplaceAll(path, "{id}", "id1"), nil)
			switch tc.key {
			case "":
			case "client":
				r.Header.Set("Authorization", "Bearer "+pk+"."+sk)
			case "project":
				r.Header.Set("Authorization", "Bearer pct_"+strings.Repeat("a", 40))
			default:
				auth.SignSigV4(r, tc.key, "test-key", nil, time.Now())
			}
			w := httptest.NewRecorder()
			tc.h.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Errorf("%s %s with %q: %d, want %d", method, path, tc.key, w.Code, tc.want)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
