package httpx

import (
	"context"
	"net/http"
	"time"
)

// RequestContext is the per-request tenant context (user + org + project +
// billing profile + services). Propagated via context.Context — NEVER a
// package global or goroutine-local — so it survives across goroutines without
// cross-tenant leakage. Populated by auth middleware.
type RequestContext struct {
	Sub            string
	Email          string
	EmailVerified  bool // OIDC email_verified claim; false when absent (fail closed)
	GivenName      string
	FamilyName     string
	Issuer         string
	SignInIssuedAt time.Time     `json:"-"` // verified OIDC token issue time
	AuthTime       time.Time     `json:"-"` // verified OIDC authentication time; zero if absent
	SignInExpiry   time.Time     `json:"-"` // verified OIDC expiry; zero for other credentials
	KeyExpiry      time.Time     `json:"-"` // verified end of a client API token (PAT); zero for one without an end and for other credentials
	Azp            string        // authorized party (token azp claim) — gates the admin realm/client
	Audience       []string      // token aud claim; only /mcp reads it (internal/platform/mcp)
	SigV4KeyID     string        // set when the request authenticated via AWS SigV4 (hmac_keys) — Admin API
	ProjectToken   *ProjectToken // present only on a project bearer, including a tool call
	PAT            bool          // authenticated with a client API token
	IdP            string        // alias of the org IdP this session came through; "" for a local login
	IdPGroups      []string
	IdPGroupsAlias string       `json:"-"` // provider that wrote IdPGroups, not necessarily the session's IdP
	Entra          *EntraClaims `json:"-"` // what Microsoft Entra said at the sign-in; nil when the token names neither a tenant nor an object
	SSOScope       bool         // the token carries the proxcloud-sso scope, so an empty IdP really means local
	Guest          *Guest       `json:"-"` // Only the sign-in guard sets this.
	// OperatorRole is the role the operator gate found for this request (admin.Handler), for the audit log. It grants nothing.
	OperatorRole string `json:"-"`
	// Roles/permissions populate in later slices (Org/Project).
}

// ProjectToken is the ceiling of one request, not a grant. ReadRequest is computed from the actual HTTP request.
type ProjectToken struct {
	ProjectID, Level string
	MembershipID     string // a new invitation must not revive an old token
	ReadRequest      bool
	ScrapeRequest    bool            // matched GET of the project's metrics, not just any read
	Credential       string          // token digest, never the bearer
	ServiceAccount   *ServiceAccount // set only by a live service account lookup
}

// ServiceAccount is a project principal, never an organization member or a customer login.
type ServiceAccount struct {
	ID, Name, Level, OrganizationID string
}

func (t *ProjectToken) IsServiceAccount() bool {
	return t != nil && t.ServiceAccount != nil
}

func Token(ctx context.Context) *ProjectToken {
	if rc := RC(ctx); rc != nil {
		return rc.ProjectToken
	}
	return nil
}

type ctxKey int

const rcKey ctxKey = iota

// WithRC returns a context carrying the request context.
func WithRC(ctx context.Context, rc *RequestContext) context.Context {
	return context.WithValue(ctx, rcKey, rc)
}

// RC extracts the request context (nil if unset).
func RC(ctx context.Context) *RequestContext {
	rc, _ := ctx.Value(rcKey).(*RequestContext)
	return rc
}

// FromRequest is a convenience for handlers.
func FromRequest(r *http.Request) *RequestContext { return RC(r.Context()) }
