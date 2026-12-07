package admin

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeMCPEdge answers as the API and its identity provider do behind one name. hold writes the first event of the
// listen stream and never flushes it, as a hop that buffers holds it; silent is a path that never answers ("*": every
// path but the resource metadata).
func fakeMCPEdge(t *testing.T, hold bool, silent string) *httptest.Server {
	return fakeMCPEdgeBut(t, hold, silent, nil)
}

// fakeMCPEdgeBut is fakeMCPEdge where but answers first: it returns false for a request it leaves to the fake.
func fakeMCPEdgeBut(t *testing.T, hold bool, silent string, but func(w http.ResponseWriter, r *http.Request, base string) bool) *httptest.Server {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // the server sees the client leave only once it has read the body
		switch {
		case but != nil && but(w, r, srv.URL):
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

// TestMCPReachAnswers: what each row says of an answer that is not the expected one. Every row a case does not name
// is ok, and the rows are exactly the ones of wantIDs when it is set. No case waits for the limit.
func TestMCPReachAnswers(t *testing.T) {
	defer func(s time.Duration) { mcpReachSlow = s }(mcpReachSlow)

	var elsewhere atomic.Int32 // requests that followed a redirect
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	t.Cleanup(other.Close)

	const metaPath, rootAS = "/.well-known/oauth-protected-resource", "/.well-known/oauth-authorization-server"
	mcp := func(answer func(w http.ResponseWriter, r *http.Request)) func(http.ResponseWriter, *http.Request, string) bool {
		return func(w http.ResponseWriter, r *http.Request, _ string) bool {
			if r.URL.Path != "/mcp" {
				return false
			}
			answer(w, r)
			return true
		}
	}
	listen := func(answer func(w http.ResponseWriter)) func(http.ResponseWriter, *http.Request, string) bool {
		return func(w http.ResponseWriter, r *http.Request, _ string) bool {
			if r.URL.Path != "/mcp" || r.Header.Get("Authorization") == "" {
				return false
			}
			answer(w)
			return true
		}
	}
	meta := func(answer func(w http.ResponseWriter, base string)) func(http.ResponseWriter, *http.Request, string) bool {
		return func(w http.ResponseWriter, r *http.Request, base string) bool {
			if r.URL.Path != metaPath {
				return false
			}
			answer(w, base)
			return true
		}
	}
	realm := func(name string) []string {
		return []string{rootAS + "/realms/" + name, "/.well-known/openid-configuration/realms/" + name, "/realms/" + name + "/.well-known/openid-configuration"}
	}
	onlyMCP := []string{"resource-metadata", "mcp-401", "mcp-stream"}

	for _, tt := range []struct {
		name    string
		but     func(http.ResponseWriter, *http.Request, string) bool
		slow    time.Duration
		want    map[string]string // id: status; every other row is ok
		wantIDs []string
		notSaid map[string]string // id: a word its message must not have
	}{
		{name: "401 without the pointer", want: map[string]string{"mcp-401": checkWarn},
			but: func(w http.ResponseWriter, r *http.Request, _ string) bool {
				if r.URL.Path != "/mcp" || r.Header.Get("Authorization") != "" {
					return false
				}
				w.WriteHeader(http.StatusUnauthorized)
				return true
			}},
		{name: "/mcp is not the API's", want: map[string]string{"mcp-401": checkFail, "mcp-stream": checkFail},
			notSaid: map[string]string{"mcp-stream": "proxy"},
			but:     mcp(func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })},
		{name: "the listen request gets one JSON answer", want: map[string]string{"mcp-stream": checkFail},
			notSaid: map[string]string{"mcp-stream": "proxy"},
			but: listen(func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{}}`)
			})},
		{name: "the listen stream ends without a byte", want: map[string]string{"mcp-stream": checkFail},
			notSaid: map[string]string{"mcp-stream": "proxy"},
			but:     listen(func(w http.ResponseWriter) { w.Header().Set("Content-Type", "text/event-stream") })},
		{name: "/mcp redirects elsewhere", want: map[string]string{"mcp-401": checkFail, "mcp-stream": checkFail},
			but: mcp(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, other.URL+"/mcp", http.StatusTemporaryRedirect)
			})},
		{name: "every answer is slow", slow: 50 * time.Millisecond,
			want: map[string]string{"resource-metadata": checkWarn, rootAS + "/realms/clients": checkWarn, rootAS: checkWarn,
				"/.well-known/openid-configuration/realms/clients": checkWarn, "/realms/clients/.well-known/openid-configuration": checkWarn,
				"mcp-401": checkWarn, "mcp-stream": checkWarn},
			but: func(http.ResponseWriter, *http.Request, string) bool {
				time.Sleep(150 * time.Millisecond)
				return false
			}},
		{name: "the metadata is not found", want: map[string]string{"resource-metadata": checkFail}, wantIDs: onlyMCP,
			but: meta(func(w http.ResponseWriter, base string) {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprintf(w, `{"authorization_servers":[%q]}`, base+"/realms/clients")
			})},
		{name: "the metadata is not JSON", want: map[string]string{"resource-metadata": checkFail}, wantIDs: onlyMCP,
			but: meta(func(w http.ResponseWriter, _ string) { _, _ = io.WriteString(w, "<html>") })},
		{name: "the metadata names no http identity provider", want: map[string]string{"resource-metadata": checkFail}, wantIDs: onlyMCP,
			but: meta(func(w http.ResponseWriter, _ string) {
				_, _ = io.WriteString(w, `{"authorization_servers":["ftp://id.example.com/realms/a","mailto:a@example.com","/realms/a","http:///realms/a",":"]}`)
			})},
		// Five realms on one host after one that is no URL of a provider: four are asked, and their one root URL once.
		{name: "five identity providers on one host",
			wantIDs: slices.Concat([]string{"resource-metadata"}, realm("a")[:1], []string{rootAS}, realm("a")[1:],
				realm("b"), realm("c"), realm("d"), []string{"mcp-401", "mcp-stream"}),
			but: meta(func(w http.ResponseWriter, base string) {
				fmt.Fprintf(w, `{"authorization_servers":["ftp://id.example.com/realms/x",%q,%q,%q,%q,%q]}`,
					base+"/realms/a", base+"/realms/b", base+"/realms/c", base+"/realms/d", base+"/realms/e")
			})},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mcpReachSlow = time.Second
			if tt.slow != 0 {
				mcpReachSlow = tt.slow
			}
			srv := fakeMCPEdgeBut(t, false, "", tt.but)
			ids := []string{}
			for _, c := range mcpReach(context.Background(), srv.URL, "operator-token") {
				id := strings.TrimPrefix(c.ID, srv.URL)
				ids = append(ids, id)
				want := checkOK
				if s, ok := tt.want[id]; ok {
					want = s
				}
				if c.Status != want {
					t.Errorf("%s: %s (%s), want %s", id, c.Status, c.Message, want)
				}
				if word := tt.notSaid[id]; word != "" && strings.Contains(c.Message, word) {
					t.Errorf("%s names a %s: %s", id, word, c.Message)
				}
			}
			if tt.wantIDs != nil && !slices.Equal(ids, tt.wantIDs) {
				t.Errorf("rows %q, want %q", ids, tt.wantIDs)
			}
			for id := range tt.want {
				if !slices.Contains(ids, id) {
					t.Errorf("no row %s in %q", id, ids)
				}
			}
			if n := elsewhere.Load(); n != 0 {
				t.Errorf("%d requests followed a redirect: the caller's token must go to the API's own URL only", n)
			}
		})
	}
}
