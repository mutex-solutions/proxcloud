package admin

// mcpreach.go — GET /admin/mcp/reach: whether the MCP endpoint is usable from outside. The API asks its own public URL
// (PROXCLOUD_SELF_API_BASE_URL) as an MCP client does, so every request passes the hops in front of the API: DNS, the
// edge, a proxy or a CDN. It finds the causes of a slow connect that are not the server's own work: a URL that does
// not answer, an identity provider whose metadata does not answer (a discovering client waits 5 s on each URL), and a
// hop that holds the event stream (a client of protocol 2026-07-28 waits its whole limit for the first event). It runs
// from the API's network, not from the agent's machine: a private address or a VPN on the agent's side is not seen.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// mcpReachPerm: the check sits on the API keys page, whose keys are the ones MCP clients send.
const mcpReachPerm = "admin:hmac_key:manage"

// mcpReachLimit bounds each request: the stdio bridge measured gives each discovery URL 5 s. Tests shorten it.
var mcpReachLimit = 5 * time.Second

// mcpReachSlow: the server's own part of an answer is milliseconds, so a slower one is a hop worth a look. Tests
// shorten it.
var mcpReachSlow = time.Second

// mcpReachClient follows no redirect: a redirect is the answer a client gets, and the caller's token goes only to the
// API's own URL.
var mcpReachClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (h *Handler) routeMCPReach(r chi.Router) { r.Get("/mcp/reach", h.mcpReachGet) }

// mcpReachGet answers {ok, checks}. The stream is opened with the caller's own bearer token (the console's), which is
// sent only to the API's own URL; a caller without one (a signed request) gets that row as a warning.
func (h *Handler) mcpReachGet(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, mcpReachPerm) {
		return
	}
	bearer := ""
	if b, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		bearer = b
	}
	checks := mcpReach(r.Context(), h.apiBaseURL, bearer)
	ok := !slices.ContainsFunc(checks, func(c PVECheck) bool { return c.Status == checkFail })
	httpx.OK(w, map[string]any{"ok": ok, "checks": checks})
}

// mcpReach runs the checks against base, the API's public URL: the resource metadata first (it names the identity
// provider), then at once the identity provider's metadata URLs, the 401 of /mcp and the first byte of the stream.
func mcpReach(ctx context.Context, base, bearer string) []PVECheck {
	base = strings.TrimRight(base, "/")
	if base == "" {
		return []PVECheck{{ID: "api-url", Status: checkFail, Message: "PROXCLOUD_SELF_API_BASE_URL is not set: the API does not know its public URL."}}
	}
	meta, servers := reachMetadata(ctx, base)
	var idpURLs []string
	for _, s := range servers {
		for _, u := range idpMetadataURLs(s) {
			if !slices.Contains(idpURLs, u) {
				idpURLs = append(idpURLs, u)
			}
		}
	}
	rows := make([]PVECheck, len(idpURLs)+2)
	var wg sync.WaitGroup
	for i, u := range idpURLs {
		wg.Go(func() { rows[i] = reachIdP(ctx, u) })
	}
	wg.Go(func() { rows[len(idpURLs)] = reachUnauthorized(ctx, base) })
	wg.Go(func() { rows[len(idpURLs)+1] = reachStream(ctx, base, bearer) })
	wg.Wait()
	return append([]PVECheck{meta}, rows...)
}

// reachDo sends req within mcpReachLimit and returns the answer, the time to the first byte of its body (to its end
// when it has none) and at most 64 KiB of the body; of an event stream, which stays open, only the first byte.
func reachDo(ctx context.Context, req *http.Request) (*http.Response, []byte, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, mcpReachLimit)
	defer cancel()
	start := time.Now()
	res, err := mcpReachClient.Do(req.WithContext(ctx))
	if err != nil {
		return nil, nil, time.Since(start), err
	}
	defer res.Body.Close()
	first := make([]byte, 1)
	n, err := io.ReadFull(res.Body, first)
	took := time.Since(start)
	switch {
	case errors.Is(err, io.EOF):
		return res, nil, took, nil
	case err != nil:
		return res, nil, took, err
	case strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream"):
		return res, first, took, nil
	}
	rest, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	return res, append(first[:n], rest...), took, err
}

func ms(d time.Duration) string { return fmt.Sprintf("%d ms", d.Milliseconds()) }

// noAnswer says what a request that failed means; a request still waiting at the limit is a client's wait.
func noAnswer(err error, wait string) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Sprintf("no answer in %s: %s", mcpReachLimit, wait)
	}
	return "no answer: " + err.Error()
}

// timed is ok, or a warning when the answer was slow.
func timed(took time.Duration, msg string) PVECheck {
	if took > mcpReachSlow {
		return PVECheck{Status: checkWarn, Message: msg + ", slow: the server's own part is milliseconds, so a hop in front of it waits"}
	}
	return PVECheck{Status: checkOK, Message: msg}
}

// reachMetadata reads the RFC 9728 document: a client finds the identity provider in it. It returns the row and the
// http(s) authorization servers it names (at most four).
func reachMetadata(ctx context.Context, base string) (PVECheck, []string) {
	const id = "resource-metadata"
	u := base + "/.well-known/oauth-protected-resource"
	req, _ := http.NewRequest(http.MethodGet, u, nil)
	res, body, took, err := reachDo(ctx, req)
	if err != nil {
		return PVECheck{ID: id, Status: checkFail, Message: u + ": " + noAnswer(err, "clients that sign in wait here and fail")}, nil
	}
	var doc struct {
		AuthorizationServers []string `json:"authorization_servers"`
	}
	if res.StatusCode != http.StatusOK || json.Unmarshal(body, &doc) != nil {
		return PVECheck{ID: id, Status: checkFail, Message: fmt.Sprintf("%s answered %d, not the JSON document: clients that sign in cannot find the identity provider", u, res.StatusCode)}, nil
	}
	servers := slices.DeleteFunc(doc.AuthorizationServers, func(s string) bool {
		p, err := url.Parse(s)
		return err != nil || p.Host == "" || (p.Scheme != "https" && p.Scheme != "http")
	})
	servers = servers[:min(len(servers), 4)]
	c := timed(took, fmt.Sprintf("200 in %s; identity provider: %s", ms(took), strings.Join(servers, ", ")))
	if len(servers) == 0 {
		c = PVECheck{Status: checkFail, Message: "200 in " + ms(took) + ", but it names no identity provider: clients cannot sign in"}
	}
	c.ID = id
	return c, servers
}

// idpMetadataURLs are the four URLs where a discovering client looks for an authorization server's metadata, in the
// order the stdio bridge measured asks them: RFC 8414 with the issuer's path, its root form, then the OpenID forms.
func idpMetadataURLs(issuer string) []string {
	p, err := url.Parse(strings.TrimRight(issuer, "/"))
	if err != nil {
		return nil
	}
	origin := p.Scheme + "://" + p.Host
	return slices.Compact([]string{
		origin + "/.well-known/oauth-authorization-server" + p.Path,
		origin + "/.well-known/oauth-authorization-server",
		origin + "/.well-known/openid-configuration" + p.Path,
		origin + p.Path + "/.well-known/openid-configuration",
	})
}

// reachIdP: any answer is fine (a provider serves some of the forms and answers 404 on the rest); silence is
// what a client waits on.
func reachIdP(ctx context.Context, u string) PVECheck {
	req, _ := http.NewRequest(http.MethodGet, u, nil)
	res, _, took, err := reachDo(ctx, req)
	if err != nil {
		return PVECheck{ID: u, Status: checkFail, Message: noAnswer(err, "a client that discovers the sign-in, a bridge command too when it is given a key, waits here")}
	}
	c := timed(took, fmt.Sprintf("%d in %s", res.StatusCode, ms(took)))
	c.ID = u
	return c
}

// reachUnauthorized: /mcp without a credential answers 401 with the RFC 9728 pointer, at once.
func reachUnauthorized(ctx context.Context, base string) PVECheck {
	const id = "mcp-401"
	req, _ := http.NewRequest(http.MethodPost, base+"/mcp", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	res, _, took, err := reachDo(ctx, req)
	switch {
	case err != nil:
		return PVECheck{ID: id, Status: checkFail, Message: base + "/mcp: " + noAnswer(err, "every client waits its connect limit here and fails")}
	case res.StatusCode != http.StatusUnauthorized:
		return PVECheck{ID: id, Status: checkFail, Message: fmt.Sprintf("%s/mcp answered %d, not 401: the URL does not reach the API's /mcp", base, res.StatusCode)}
	case !strings.Contains(res.Header.Get("WWW-Authenticate"), "resource_metadata="):
		return PVECheck{ID: id, Status: checkWarn, Message: "401 in " + ms(took) + ", without the resource_metadata pointer: a hop drops the WWW-Authenticate header or answers 401 in the API's place, and clients that sign in cannot find the identity provider"}
	}
	c := timed(took, "401 in "+ms(took))
	c.ID = id
	return c
}

// reachStream opens a subscriptions/listen stream (protocol 2026-07-28) and times its first byte. The server sends the
// first event at once and keeps the stream open, so a hop that buffers holds that event until the client gives up.
func reachStream(ctx context.Context, base, bearer string) PVECheck {
	const id = "mcp-stream"
	if bearer == "" {
		return PVECheck{ID: id, Status: checkWarn, Message: "not measured: the stream is opened with the caller's bearer token, and this request has none (run the check from the console)"}
	}
	const params = `{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28",` +
		`"io.modelcontextprotocol/clientInfo":{"name":"proxcloud-reach-check","version":"1"},` +
		`"io.modelcontextprotocol/clientCapabilities":{}},"notifications":{"toolsListChanged":true}}`
	req, _ := http.NewRequest(http.MethodPost, base+"/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen","params":`+params+`}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", "subscriptions/listen")
	req.Header.Set("Authorization", "Bearer "+bearer)
	res, first, took, err := reachDo(ctx, req)
	switch {
	case err != nil:
		return PVECheck{ID: id, Status: checkFail, Message: "no first byte of the listen stream: " + noAnswer(err,
			"if mcp-401 passes, a hop in front of the API holds text/event-stream answers (a proxy or CDN that buffers), "+
				"and a client of protocol 2026-07-28 waits its own limit for the first event before it connects")}
	case res.StatusCode != http.StatusOK || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream"):
		return PVECheck{ID: id, Status: checkFail, Message: fmt.Sprintf("the listen request answered %d %q, not an event stream", res.StatusCode, res.Header.Get("Content-Type"))}
	case len(first) == 0:
		return PVECheck{ID: id, Status: checkFail, Message: "the listen stream ended in " + ms(took) + " without a byte: the server keeps it open, so something in front of the API ends it"}
	}
	c := timed(took, "first byte of the listen stream in "+ms(took))
	c.ID = id
	return c
}
