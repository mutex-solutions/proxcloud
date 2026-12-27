package dnsnames

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Access is what a caller was allowed: whose credentials, and as whom.
type Access struct {
	Credentials *Credentials
	Owner, Sub  string
	// Allowed asks again, in the transaction that stores a token, whether the caller may still do it.
	Allowed func(context.Context) error
	// Replaced is told that a credential has another token. nil: nobody asks.
	Replaced func(context.Context, *Credential)
	// Audit records a change (CREATE, UPDATE, DELETE) or a check (CHECK) with what is safe to keep. nil: the caller's
	// router does it.
	Audit func(action string, c *Credential, check *CheckResult)
	// Authorities are the certificate authorities the owner can choose. None: the site gets no certificates by itself.
	Authorities []Authority
	// ClusterOptions is offered only for projects whose portal serves cluster TLS.
	ClusterOptions func(ctx context.Context, projectID string) (annotation string, older []string, err error)
	// InUse refuses the deletion of a token that something needs. nil: nothing uses one. It is asked again in the transaction
	// that deletes the token, and there takes a lock that the deletion of another token and a change of what needs one wait
	// for: of the last two tokens, deleted at once, one stays.
	InUse func(ctx context.Context, id string) error
}

// Authority is a certificate authority as the forms offer it. Public: every client trusts its certificates.
type Authority struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Public bool   `json:"public"`
}

// Gate decides about one request and answers a refusal itself. change: the request stores, uses or removes a token.
type Gate func(w http.ResponseWriter, r *http.Request, change bool) (*Access, bool)

// Routes registers the credential routes below prefix, the same for a project and for the site:
//
//	GET    {prefix}/certificate-options               the DNS providers, with the fields of their forms, and the authorities
//	GET    {prefix}/dns-credentials                   the tokens: name, domains, what was proved; never the token
//	POST   {prefix}/dns-credentials                   {name, provider, fields} (Cloudflare also accepts token)
//	PUT    {prefix}/dns-credentials/{credId}          {name?, fields?} (Cloudflare also accepts token)
//	DELETE {prefix}/dns-credentials/{credId}
//	POST   {prefix}/dns-credentials/{credId}/check    {name?}: prove that the token may write for name
func Routes(r chi.Router, prefix string, gate Gate) {
	handle := func(change bool, f func(a *Access, r *http.Request) (any, error)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			a, ok := gate(w, r, change)
			if !ok {
				return
			}
			if a.Credentials == nil {
				httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, noKeyMsg)
				return
			}
			out, err := f(a, r)
			if httpx.WriteError(w, err) {
				return
			}
			httpx.OK(w, out)
		}
	}
	r.Get(prefix+"/certificate-options", handle(false, func(a *Access, r *http.Request) (any, error) {
		providers := Providers
		if a.Owner == Site {
			providers = RecordProviders()
		}
		if r.URL.Query().Get("view") == "summary" {
			rows := make([]map[string]any, len(providers))
			for i, p := range providers {
				rows[i] = map[string]any{"id": p.ID, "name": p.Name, "levels": p.Levels, "reach": p.Reach}
			}
			return map[string]any{"providers": rows}, nil
		}
		out := map[string]any{"providers": providers}
		if len(a.Authorities) > 0 {
			out["authorities"] = a.Authorities
		}
		if a.ClusterOptions != nil {
			annotation, old, err := a.ClusterOptions(r.Context(), a.Owner)
			if err != nil {
				return nil, err
			}
			out["clusterAnnotation"] = annotation
			if len(old) > 0 {
				out["clustersToUpdate"] = old
			}
		}
		return out, nil
	}))
	r.Get(prefix+"/dns-credentials", handle(false, func(a *Access, r *http.Request) (any, error) {
		views, err := a.Credentials.List(r.Context(), a.Owner)
		if err != nil || r.URL.Query().Get("view") != "summary" {
			return views, err
		}
		// MCP needs the ids and domain names, not test records or their values.
		rows := make([]map[string]any, len(views))
		for i, v := range views {
			domains := make([]string, len(v.Zones))
			for j, z := range v.Zones {
				domains[j] = z.Name
			}
			rows[i] = map[string]any{"id": v.ID, "name": v.Name, "provider": v.Provider, "levels": v.Levels, "domains": domains}
		}
		return rows, nil
	}))
	r.Post(prefix+"/dns-credentials", handle(true, func(a *Access, r *http.Request) (any, error) {
		req, err := readCredential(r)
		if err != nil {
			return nil, err
		}
		c, err := a.Credentials.create(r.Context(), a.Owner, a.Sub, req, a.Allowed)
		if err != nil {
			return nil, err
		}
		a.audit("CREATE", c, nil)
		return c.view(), nil
	}))
	r.Put(prefix+"/dns-credentials/{credId}", handle(true, func(a *Access, r *http.Request) (any, error) {
		req, err := readCredential(r)
		if err != nil {
			return nil, err
		}
		c, err := a.Credentials.update(r.Context(), a.Owner, chi.URLParam(r, "credId"), req, a.Allowed)
		if err != nil {
			return nil, err
		}
		a.audit("UPDATE", c, nil)
		if a.Replaced != nil && req.fields != nil {
			a.Replaced(r.Context(), c)
		}
		return c.view(), nil
	}))
	r.Delete(prefix+"/dns-credentials/{credId}", handle(true, func(a *Access, r *http.Request) (any, error) {
		c, left, err := a.Credentials.Delete(r.Context(), a.Owner, chi.URLParam(r, "credId"), a.InUse)
		if err != nil {
			return nil, err
		}
		a.audit("DELETE", c, nil)
		return map[string]any{"id": c.ID, "leftover": left}, nil
	}))
	r.Post(prefix+"/dns-credentials/{credId}/check", handle(true, func(a *Access, r *http.Request) (any, error) {
		var req struct{ Name string }
		if err := decode(r, &req); err != nil {
			return nil, err
		}
		c, res, err := a.Credentials.Check(r.Context(), a.Owner, chi.URLParam(r, "credId"), strings.TrimSpace(req.Name))
		if err != nil {
			return nil, err
		}
		a.audit("CHECK", c, res)
		return struct {
			View
			Check *CheckResult `json:"check"`
		}{c.view(), res}, nil
	}))
}

func (a *Access) audit(action string, c *Credential, check *CheckResult) {
	if a.Audit != nil {
		a.Audit(action, c, check)
	}
}

type credentialInput struct {
	name, provider string
	fields         map[string]string
}

// setToken keeps the legacy PUT convention: empty token means rename only.
func (in *credentialInput) setToken(token string, create bool) error {
	if !create {
		if token == "" {
			return nil
		}
		if in.provider == "" {
			in.provider = "cloudflare"
		}
	}
	if in.provider != "cloudflare" {
		return httpx.BadRequest("Unknown DNS provider for token. Only Cloudflare takes token instead of fields")
	}
	in.fields = map[string]string{"token": token}
	return nil
}

// Distinguish omission (rename only) from an empty replacement or a mixed body.
func readCredential(r *http.Request) (credentialInput, error) {
	var body struct {
		Name, Provider string
		Token, Fields  json.RawMessage
	}
	if err := decode(r, &body); err != nil {
		return credentialInput{}, err
	}
	in := credentialInput{name: strings.TrimSpace(body.Name), provider: body.Provider}
	switch {
	case body.Fields != nil && body.Token != nil:
		return in, httpx.BadRequest("Send fields or token, not both")
	case body.Fields != nil:
		if json.Unmarshal(body.Fields, &in.fields) != nil || in.fields == nil {
			return in, httpx.BadRequest("Send fields as an object with text values")
		}
	case body.Token != nil:
		var token string
		if json.Unmarshal(body.Token, &token) != nil {
			return in, httpx.BadRequest("Send token as text")
		}
		if err := in.setToken(strings.TrimSpace(token), r.Method == http.MethodPost); err != nil {
			return in, err
		}
	}
	return in, nil
}

// decode reads a small JSON body; an empty one is an empty request. The body may hold a token: neither it nor the
// decoder's error, which can quote it, is passed on.
func decode(r *http.Request, into any) error {
	const limit = 8 << 10
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil || len(body) > limit || len(bytes.TrimSpace(body)) != 0 && json.Unmarshal(body, into) != nil {
		return httpx.BadRequest("Send a JSON object with text fields")
	}
	return nil
}
