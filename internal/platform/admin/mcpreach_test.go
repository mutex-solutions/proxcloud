package admin

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeMCPEdge answers as the API and its identity provider do behind one name. hold writes the first event of the
// listen stream and never flushes it, as a hop that buffers holds it; silent is a path that never answers ("*": every
// path but the resource metadata).
func fakeMCPEdge(t *testing.T, hold bool, silent string) *httptest.Server {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // the server sees the client leave only once it has read the body
		switch {
		case r.URL.Path == silent, silent == "*" && r.URL.Path != "/.well-known/oauth-protected-resource":
			<-r.Context().Done()
		case r.URL.Path == "/.well-known/oauth-protected-resource":
			fmt.Fprintf(w, `{"resource":%q,"authorization_servers":[%q]}`, srv.URL+"/mcp", srv.URL+"/realms/clients")
		case r.URL.Path == "/mcp" && r.Header.Get("Authorization") == "":
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srv.URL+`/.well-known/oauth-protected-resource"`)
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/mcp":
			if r.Header.Get("Authorization") != "Bearer operator-token" || r.Header.Get("Mcp-Method") != "subscriptions/listen" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: message\ndata: {\"method\":\"notifications/subscriptions/acknowledged\"}\n\n")
			if !hold {
				w.(http.Flusher).Flush()
			}
			<-r.Context().Done() // the stream stays open, as the server's does
		case r.URL.Path == "/.well-known/openid-configuration/realms/clients":
			http.NotFound(w, r) // the form the identity provider does not serve: still an answer
		default:
			_, _ = io.WriteString(w, `{"issuer":"x"}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestMCPReach runs the check against a fake that passes the stream on and one that holds it, and against an identity
// provider URL that never answers: each finding is a failed row, and nothing else is.
func TestMCPReach(t *testing.T) {
	defer func(d time.Duration) { mcpReachLimit = d }(mcpReachLimit)
	mcpReachLimit = 500 * time.Millisecond

	const rootAS = "/.well-known/oauth-authorization-server"
	for _, tt := range []struct {
		name     string
		hold     bool
		silent   string
		bearer   string
		wantFail []string // ids of the failed rows; every other row is ok
		wantWarn []string
	}{
		{name: "the stream passes", bearer: "operator-token"},
		{name: "a hop holds the stream", hold: true, bearer: "operator-token", wantFail: []string{"mcp-stream"}},
		{name: "an identity provider URL is silent", silent: rootAS, bearer: "operator-token", wantFail: []string{rootAS}},
		{name: "the API does not answer /mcp", silent: "/mcp", bearer: "operator-token", wantFail: []string{"mcp-401", "mcp-stream"}},
		{name: "no bearer to open the stream", bearer: "", wantWarn: []string{"mcp-stream"}},
		// Six silent rows: in turn they wait 6 x the limit, side by side one limit.
		{name: "nothing after the metadata answers", silent: "*", bearer: "operator-token", wantFail: []string{
			rootAS + "/realms/clients", rootAS, "/.well-known/openid-configuration/realms/clients",
			"/realms/clients/.well-known/openid-configuration", "mcp-401", "mcp-stream"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := fakeMCPEdge(t, tt.hold, tt.silent)
			start := time.Now()
			checks := mcpReach(context.Background(), srv.URL+"/", tt.bearer)
			// Below two limits: with /mcp silent, mcp-401 and mcp-stream one after another wait 2 x the limit.
			if took := time.Since(start); took > 3*mcpReachLimit/2 {
				t.Errorf("the check took %s: its requests must run side by side, each within %s", took, mcpReachLimit)
			}
			ids := []string{}
			for _, c := range checks {
				id := strings.TrimPrefix(c.ID, srv.URL)
				ids = append(ids, id)
				want := checkOK
				if slices.Contains(tt.wantFail, id) {
					want = checkFail
				} else if slices.Contains(tt.wantWarn, id) {
					want = checkWarn
				}
				if c.Status != want {
					t.Errorf("%s: %s (%s), want %s", id, c.Status, c.Message, want)
				}
				// A silent /mcp fails this row too: a proxy is named only on the condition that mcp-401 passes.
				if id == "mcp-stream" && strings.Contains(c.Message, "proxy") && !strings.Contains(c.Message, "if mcp-401 passes") {
					t.Errorf("mcp-stream blames a proxy without the mcp-401 condition: %s", c.Message)
				}
			}
			wantIDs := []string{"resource-metadata", rootAS + "/realms/clients", rootAS,
				"/.well-known/openid-configuration/realms/clients", "/realms/clients/.well-known/openid-configuration",
				"mcp-401", "mcp-stream"}
			if !slices.Equal(ids, wantIDs) {
				t.Errorf("rows %q, want %q", ids, wantIDs)
			}
		})
	}
}

func TestMCPReachNoBaseURL(t *testing.T) {
	if c := mcpReach(context.Background(), "", "t"); len(c) != 1 || c[0].Status != checkFail {
		t.Errorf("no API URL: %+v, want one failed row", c)
	}
}

// An issuer without a path has two metadata URLs, not four of which two repeat.
func TestIdPMetadataURLsAtTheRoot(t *testing.T) {
	got := idpMetadataURLs("https://id.example.com/")
	want := []string{"https://id.example.com/.well-known/oauth-authorization-server", "https://id.example.com/.well-known/openid-configuration"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
