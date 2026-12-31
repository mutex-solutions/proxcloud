package vault

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"
)

const (
	BreakGlassRole = "pc-vault-break-glass"
	breakGlassTTL  = 300
	// Deliberately compare the entire fixed policy, not snippets. A different
	// serialization requires rehearing bootstrap rather than accepting unknown
	// paths, capability order or policy text as proof of equivalence.
	BreakGlassPolicy = `path "auth/approle/role/pc-vault-provisioner/secret-id" { capabilities = ["update"] }
path "auth/token/revoke-self" { capabilities = ["update"] }`
)

// VerifyAudit uses a separately scoped token and the pinned active endpoint.
// An audited request must succeed and the only device must be the fixed
// stdout device. OpenBao refuses serving requests when no audit device writes.
func (c *Client) VerifyAudit(ctx context.Context, token string) error {
	var response struct {
		Data map[string]struct {
			Type    string
			Options map[string]string
		}
	}
	if err := c.call(ctx, http.MethodGet, "sys/audit", "", token, nil, &response); err != nil {
		return ErrUnavailable
	}
	d, ok := response.Data["to-stdout/"]
	if !ok || len(response.Data) != 1 || d.Type != "file" || len(d.Options) != 2 || d.Options["file_path"] != "stdout" || d.Options["log_raw"] != "false" {
		return ErrIdentity
	}
	return nil
}

// VerifyBreakGlass reads exactly one role, its policy and its selected SecretID
// without authenticating as break-glass or sending that credential to another
// path. An expired, exhausted or altered kit authority cannot establish custody.
func (c *Client) VerifyBreakGlass(ctx context.Context, token, roleID, secretID string) error {
	if !clusterUUID.MatchString(roleID) || !clusterUUID.MatchString(secretID) || roleID == secretID {
		return ErrInvalid
	}
	var policy struct{ Data struct{ Policy string } }
	if c.call(ctx, http.MethodGet, "sys/policies/acl/"+BreakGlassRole, "", token, nil, &policy) != nil || strings.TrimSpace(policy.Data.Policy) != BreakGlassPolicy {
		return ErrIdentity
	}
	const path = "auth/approle/role/" + BreakGlassRole
	var role struct {
		Data struct {
			BindSecretID    *bool    `json:"bind_secret_id"`
			NoDefaultPolicy *bool    `json:"token_no_default_policy"`
			TokenPolicies   []string `json:"token_policies"`
			TokenType       string   `json:"token_type"`
			TokenTTL        int      `json:"token_ttl"`
			TokenMaxTTL     int      `json:"token_max_ttl"`
			TokenPeriod     *int     `json:"token_period"`
		}
	}
	if c.call(ctx, http.MethodGet, path, "", token, nil, &role) != nil {
		return ErrIdentity
	}
	r := role.Data
	if r.BindSecretID == nil || !*r.BindSecretID || r.NoDefaultPolicy == nil || !*r.NoDefaultPolicy || !slices.Equal(r.TokenPolicies, []string{BreakGlassRole}) ||
		r.TokenType != "service" || r.TokenTTL <= 0 || r.TokenTTL > breakGlassTTL || r.TokenMaxTTL < r.TokenTTL || r.TokenMaxTTL > breakGlassTTL || r.TokenPeriod == nil || *r.TokenPeriod != 0 {
		return ErrIdentity
	}
	var id struct {
		Data struct {
			RoleID string `json:"role_id"`
		}
	}
	if c.call(ctx, http.MethodGet, path+"/role-id", "", token, nil, &id) != nil || id.Data.RoleID != roleID {
		return ErrIdentity
	}
	var lookup struct {
		Data struct {
			Accessor  string    `json:"secret_id_accessor"`
			ExpiresAt time.Time `json:"expiration_time"`
			Uses      *int      `json:"secret_id_num_uses"`
		}
	}
	if c.call(ctx, http.MethodPost, path+"/secret-id/lookup", "", token, map[string]string{"secret_id": secretID}, &lookup) != nil ||
		!clusterUUID.MatchString(lookup.Data.Accessor) || lookup.Data.Uses == nil || *lookup.Data.Uses < 0 ||
		!lookup.Data.ExpiresAt.IsZero() && !lookup.Data.ExpiresAt.After(time.Now()) {
		return ErrIdentity
	}
	return nil
}
