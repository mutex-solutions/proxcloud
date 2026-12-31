package vault

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"time"
)

type AppSession struct {
	token, accessor string
	ttl             int
}

func (AppSession) String() string     { return "[redacted]" }
func (AppSession) GoString() string   { return "[redacted]" }
func (s AppSession) Token() string    { return s.token }
func (s AppSession) Accessor() string { return s.accessor }
func (s AppSession) TTL() int         { return s.ttl }

// NativeSession is what the holder of a recorded token may learn about it.
// The accessor is absent: only the portal revokes by accessor.
type NativeSession struct {
	Policy  string
	Expires time.Time
}

// workloadSecretSeconds is the life of a SecretID that the portal uses at once.
const workloadSecretSeconds = 60

// LoginWorkload opens a session for a workload that the portal has checked
// itself. Its SecretID works for this one login and never leaves the portal.
func (n Namespace) LoginWorkload(ctx context.Context, provisioner string, g AppGrant, roleID string) (AppSession, error) {
	if !g.valid() || !g.NoSecret || n.path == "" {
		return AppSession{}, ErrInvalid
	}
	meta, _ := json.Marshal(map[string]string{"pc_cred": g.CredentialID})
	var issued struct {
		Data struct {
			Secret string `json:"secret_id"`
		}
	}
	if err := n.client.call(ctx, http.MethodPost, g.role()+"/secret-id", n.path, provisioner, map[string]any{"metadata": string(meta), "ttl": workloadSecretSeconds, "num_uses": 1}, &issued); err != nil {
		return AppSession{}, err
	}
	return n.LoginApp(ctx, provisioner, g, roleID, issued.Data.Secret)
}

// LoginApp returns only a checked service token. The portal must durably record
// its hash and accessor, audit the result and recheck admission before delivery.
func (n Namespace) LoginApp(ctx context.Context, provisioner string, g AppGrant, roleID, secretID string) (AppSession, error) {
	if !g.valid() || n.path == "" || !clusterUUID.MatchString(roleID) || !clusterUUID.MatchString(secretID) || roleID == secretID {
		return AppSession{}, ErrInvalid
	}
	if err := n.checkAppMount(ctx, provisioner, false); err != nil {
		return AppSession{}, ErrUnavailable
	}
	id, err := n.verifyApp(ctx, provisioner, g)
	if err != nil || id != roleID {
		return AppSession{}, ErrIdentity
	}
	var response struct {
		Auth struct {
			Token            string            `json:"client_token"`
			Accessor         string            `json:"accessor"`
			Policies         []string          `json:"policies"`
			TokenPolicies    []string          `json:"token_policies"`
			IdentityPolicies []string          `json:"identity_policies"`
			Type             string            `json:"token_type"`
			TTL              int               `json:"lease_duration"`
			Metadata         map[string]string `json:"metadata"`
		}
	}
	if err := n.client.call(ctx, http.MethodPost, "auth/approle/login", n.path, "", map[string]string{"role_id": roleID, "secret_id": secretID}, &response); err != nil {
		return AppSession{}, err
	}
	a := response.Auth
	if !n.client.validToken(a.Token) || a.Token == provisioner || a.Token == secretID || a.Token == roleID {
		return AppSession{}, ErrIdentity
	}
	if !n.client.validToken(a.Accessor) || a.Accessor == a.Token || a.Type != "service" || a.TTL < 1 || a.TTL > AppTokenMaxSeconds || !slices.Equal(a.Policies, []string{g.name()}) || !slices.Equal(a.TokenPolicies, []string{g.name()}) || len(a.IdentityPolicies) != 0 || a.Metadata["pc_cred"] != g.CredentialID || a.Metadata["role_name"] != g.name() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = n.RevokeAppToken(cleanup, a.Token)
		return AppSession{}, ErrIdentity
	}
	// AppRole may label its service tokens renewable. The explicit max TTL is
	// checked above on the role. No ACL or native route permits renewal.
	return AppSession{a.Token, a.Accessor, a.TTL}, nil
}
func (n Namespace) RevokeAppToken(ctx context.Context, token string) error {
	if n.path == "" {
		return ErrInvalid
	}
	return n.client.call(ctx, http.MethodPost, "auth/token/revoke-self", n.path, token, nil, nil)
}
func (n Namespace) RevokeAppAccessor(ctx context.Context, provisioner, accessor string) error {
	if n.path == "" || !n.client.validToken(accessor) || accessor == provisioner {
		return ErrInvalid
	}
	return n.client.call(ctx, http.MethodPost, "auth/token/revoke-accessor", n.path, provisioner, map[string]string{"accessor": accessor}, nil)
}
