package vault

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"time"
)

const (
	provisionerPolicy = "pc-vault-provisioner"
	evidencePolicy    = "pc-vault-evidence"
	snapshotPolicy    = "pc-vault-snapshot-reader"
	recoveryPolicy    = "pc-vault-recovery"
	restorePolicy     = "pc-vault-restore"
	provisionerTTL    = 300
	evidenceTTL       = 300
	snapshotTTL       = 2700
	recoveryTTL       = 300
	// The source is read and checked once more between this login and the POST.
	restoreTTL = 4200
)

// AppRole is one login of the installation, never a value for a status or log.
type AppRole struct{ RoleID, SecretID string }

func (AppRole) String() string     { return "[private Vault AppRole]" }
func (a AppRole) GoString() string { return a.String() }

func (a AppRole) valid() bool {
	return clusterUUID.MatchString(a.RoleID) && clusterUUID.MatchString(a.SecretID) && a.RoleID != a.SecretID
}

// Only roles installed and checked by the project lifecycle are eligible.
// Even a valid path segment from a caller is not a token role selector.
func projectTokenRole(s string) bool {
	switch s {
	case ProjectKVRead, ProjectKVWrite, ProjectKVRestore, ProjectKVAdmin, ProjectTransitRead, ProjectTransitWrite, ProjectTransitAdmin, ProjectTransitManage:
		return true
	}
	return false
}

type issuedToken struct {
	Auth struct {
		Token            string            `json:"client_token"`
		Accessor         string            `json:"accessor"`
		Policies         []string          `json:"policies"`
		TokenPolicies    []string          `json:"token_policies"`
		IdentityPolicies []string          `json:"identity_policies"`
		Type             string            `json:"token_type"`
		TTL              int               `json:"lease_duration"`
		Renewable        *bool             `json:"renewable"`
		Metadata         map[string]string `json:"metadata"`
	} `json:"auth"`
}

func (g *issuedToken) matches(c *Client, policy string, maxTTL int, child bool) bool {
	a := g.Auth
	return c.validToken(a.Accessor) && a.Accessor != a.Token && a.Type == "service" && a.TTL > 0 && a.TTL <= maxTTL &&
		a.Renewable != nil && (!child || !*a.Renewable) && slices.Equal(a.Policies, []string{policy}) &&
		slices.Equal(a.TokenPolicies, []string{policy}) && len(a.IdentityPolicies) == 0
}

// withIssued revokes on success, callback error, cancellation, panic or a
// mismatching grant. A lost issuance response leaves only the configured TTL;
// never retry issuance automatically or return the network diagnostic.
func (c *Client) withIssued(ctx context.Context, namespace, issuer, policy string, maxTTL int, issued *issuedToken, use func(string) error) (err error) {
	a := issued.Auth
	if !c.validToken(a.Token) || a.Token == issuer {
		return ErrIdentity
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if c.call(cleanup, http.MethodPost, "auth/token/revoke-self", namespace, a.Token, nil, nil) != nil {
			err = ErrUnavailable
		}
	}()
	if !issued.matches(c, policy, maxTTL, namespace != "") {
		return ErrIdentity
	}
	return use(a.Token)
}

// WithProvisioner logs in to a root-namespace AppRole, never a root token.
// The role must have a hard 300s explicit maximum, only its named policy,
// no default policy and no renewal ACL. Tokens are never cached.
func (c *Client) WithProvisioner(ctx context.Context, roleID, secretID string, use func(string) error) error {
	return c.withRole(ctx, roleID, secretID, provisionerPolicy, provisionerTTL, use)
}

// WithVaultEvidence and WithVaultSnapshot are distinct fixed-purpose AppRoles.
// Neither accepts an arbitrary role policy, shares the provisioner token, or
// grants restore authority. The snapshot TTL accommodates the backup budget.
func (c *Client) WithVaultEvidence(ctx context.Context, roleID, secretID string, use func(string) error) error {
	return c.withRole(ctx, roleID, secretID, evidencePolicy, evidenceTTL, use)
}
func (c *Client) WithVaultSnapshot(ctx context.Context, roleID, secretID string, use func(string) error) error {
	return c.withRole(ctx, roleID, secretID, snapshotPolicy, snapshotTTL, use)
}

// WithVaultRestore is the one login of an empty restore target (RestoreInit).
// The restored storage does not know its token, so a revocation that fails
// after use says nothing: only use decides.
func (c *Client) WithVaultRestore(ctx context.Context, roleID, secretID string, use func(string) error) error {
	if use == nil {
		return ErrInvalid
	}
	ran, result := false, error(nil)
	err := c.withRole(ctx, roleID, secretID, restorePolicy, restoreTTL, func(token string) error {
		ran, result = true, use(token)
		return result
	})
	if ran {
		return result
	}
	return err
}
func (c *Client) withRole(ctx context.Context, roleID, secretID, policy string, maxTTL int, use func(string) error) error {
	if use == nil || !(AppRole{roleID, secretID}).valid() {
		return ErrInvalid
	}
	var grant issuedToken
	if err := c.call(ctx, http.MethodPost, "auth/approle/login", "", "", map[string]string{"role_id": roleID, "secret_id": secretID}, &grant); err != nil {
		return err
	}
	return c.withIssued(ctx, "", "", policy, maxTTL, &grant, use)
}

// WithProjectToken takes its only namespace selector from a verified handle.
// Request an orphan, non-renewable 60s service token of one fixed role.
// Both this callback and its parent are internal: never return either token.
func (n Namespace) WithProjectToken(ctx context.Context, provisioner, role string, use func(string) error) error {
	if n.client == nil || n.path == "" || !projectTokenRole(role) || !n.client.validToken(provisioner) || use == nil {
		return ErrInvalid
	}
	grant, err := n.createToken(ctx, provisioner, role, 60)
	if err != nil {
		return err
	}
	return n.client.withIssued(ctx, n.path, provisioner, role, 60, &grant, use)
}

func (n Namespace) createToken(ctx context.Context, provisioner, role string, seconds int) (issuedToken, error) {
	var grant issuedToken
	ttl := strconv.Itoa(seconds) + "s"
	body := map[string]any{"policies": []string{role}, "ttl": ttl, "explicit_max_ttl": ttl, "renewable": false, "no_default_policy": true, "type": "service"}
	err := n.client.call(ctx, http.MethodPost, "auth/token/create/"+role, n.path, provisioner, body, &grant)
	return grant, err
}

// IssueCLI returns an orphan, not an operation token. Only the portal may
// release it, after committing its session and audit under the project lock.
func (n Namespace) IssueCLI(ctx context.Context, provisioner string, write bool, sourceEnd time.Time) (AppSession, time.Time, error) {
	role := cliRead
	if write {
		role = cliWrite
	}
	if n.path == "" || !n.client.validToken(provisioner) || !sourceEnd.After(time.Now()) {
		return AppSession{}, time.Time{}, ErrInvalid
	}
	if err := n.VerifyProjectPolicy(ctx, provisioner, role); err != nil {
		return AppSession{}, time.Time{}, err
	}
	start := time.Now().UTC()
	seconds := min(cliMaxSeconds, int(sourceEnd.Sub(start)/time.Second))
	if seconds < 1 {
		return AppSession{}, time.Time{}, ErrDenied
	}
	grant, err := n.createToken(ctx, provisioner, role, seconds)
	if err != nil {
		return AppSession{}, time.Time{}, err
	}
	a := grant.Auth
	if !n.client.validToken(a.Token) || a.Token == provisioner {
		return AppSession{}, time.Time{}, ErrIdentity
	}
	if !grant.matches(n.client, role, seconds, true) || a.Accessor == provisioner {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = n.RevokeAppToken(cleanup, a.Token)
		return AppSession{}, time.Time{}, ErrIdentity
	}
	return AppSession{a.Token, a.Accessor, a.TTL}, start.Add(time.Duration(a.TTL) * time.Second), nil
}
