package vault

import (
	"context"
	"net/http"
	"slices"
	"strings"
)

const (
	controlKV      = "pc-vault-control-kv"
	controlTransit = "pc-vault-control-transit"
	controlValue   = "proxcloud-vault-recovery-v1"
	controlData    = controlKV + "/data/canary"
	controlKey     = controlTransit + "/keys/canary"
	controlEncrypt = controlTransit + "/encrypt/canary"
	controlDecrypt = controlTransit + "/decrypt/canary"
)

// RecoveryControl contains no customer data or key material. The expected
// marker and paths are fixed; this ciphertext is captured before the backup.
type RecoveryControl struct {
	Version    uint64 `json:"kvVersion"`
	Ciphertext string `json:"transitCiphertext"`
}

func (e RecoveryControl) Valid() bool {
	return e.Version == 1 && len(e.Ciphertext) <= 256 && strings.HasPrefix(e.Ciphertext, "vault:v1:") && ValidCiphertext(e.Ciphertext)
}

// CaptureRecoveryControl first checks the control of the last verified
// snapshot, if there is one, so that a patch or a restore since then that lost
// the key is noticed. A new ciphertext alone would not show it.
func (c *Client) CaptureRecoveryControl(ctx context.Context, token string, last RecoveryControl) (RecoveryControl, error) {
	if last != (RecoveryControl{}) {
		if err := c.VerifyRecoveryControl(ctx, token, last); err != nil {
			return RecoveryControl{}, err
		}
	}
	var response struct{ Data struct{ Ciphertext string } }
	if err := c.call(ctx, http.MethodPost, controlEncrypt, "", token, map[string][]byte{"plaintext": []byte(controlValue)}, &response); err != nil {
		return RecoveryControl{}, err
	}
	e := RecoveryControl{Version: 1, Ciphertext: response.Data.Ciphertext}
	if err := c.VerifyRecoveryControl(ctx, token, e); err != nil {
		return RecoveryControl{}, err
	}
	return e, nil
}

// VerifyRecoveryControl checks the exact version and decrypts the original
// pre-snapshot ciphertext, never one freshly minted by the restored server.
// Callers separately verify the target identity, unseal and voter health.
func (c *Client) VerifyRecoveryControl(ctx context.Context, token string, e RecoveryControl) error {
	if !e.Valid() {
		return ErrInvalid
	}
	var kv struct {
		Data struct {
			Data     map[string]string
			Metadata struct {
				Version      uint64
				Destroyed    *bool
				DeletionTime *string `json:"deletion_time"`
			}
		}
	}
	if err := c.call(ctx, http.MethodGet, controlData+"?version=1", "", token, nil, &kv); err != nil {
		return err
	}
	m := kv.Data.Metadata
	if m.Version != e.Version || m.Destroyed == nil || *m.Destroyed || m.DeletionTime == nil || *m.DeletionTime != "" || len(kv.Data.Data) != 1 || kv.Data.Data["marker"] != controlValue {
		return ErrIdentity
	}
	var transit struct{ Data struct{ Plaintext []byte } }
	if err := c.call(ctx, http.MethodPost, controlDecrypt, "", token, map[string]string{"ciphertext": e.Ciphertext}, &transit); err != nil {
		return err
	}
	if string(transit.Data.Plaintext) != controlValue {
		return ErrIdentity
	}
	return nil
}

// RotateServiceLogins gives the three service logins of a restored voter the
// SecretIDs in next and removes every other one the snapshot brought back.
// It is for an isolated restore target only. A repeat with the same next is
// safe: a SecretID that is there already is recognized by its lookup.
func (c *Client) RotateServiceLogins(ctx context.Context, recovery AppRole, next BootstrapRoles) error {
	return c.withRole(ctx, recovery.RoleID, recovery.SecretID, recoveryPolicy, recoveryTTL, func(token string) error {
		for _, l := range []struct {
			name  string
			ttl   int
			login AppRole
		}{
			{provisionerPolicy, provisionerTTL, next.Provisioner},
			{evidencePolicy, evidenceTTL, next.Evidence},
			{snapshotPolicy, snapshotTTL, next.Snapshot},
		} {
			if err := c.replaceSecretID(ctx, token, l.name, l.ttl, l.login); err != nil {
				return err
			}
		}
		return nil
	})
}

func (c *Client) replaceSecretID(ctx context.Context, token, name string, ttl int, login AppRole) error {
	if !login.valid() {
		return ErrInvalid
	}
	role := "auth/approle/role/" + name + "/"
	secret := map[string]string{"secret_id": login.SecretID}
	// A repeat is refused here. Only the lookup says if the new one exists.
	_ = c.call(ctx, http.MethodPost, role+"custom-secret-id", "", token, secret, nil)
	var found struct {
		Data struct {
			Accessor string `json:"secret_id_accessor"`
		}
	}
	if err := c.call(ctx, http.MethodPost, role+"secret-id/lookup", "", token, secret, &found); err != nil {
		return err
	}
	if !clusterUUID.MatchString(found.Data.Accessor) {
		return ErrIdentity
	}
	// Remove nothing until the new login works with exactly its own policy.
	if err := c.withRole(ctx, login.RoleID, login.SecretID, name, ttl, func(string) error { return nil }); err != nil {
		return err
	}
	var all struct{ Data struct{ Keys []string } }
	if err := c.call(ctx, http.MethodGet, role+"secret-id?list=true", "", token, nil, &all); err != nil {
		return err
	}
	if !slices.Contains(all.Data.Keys, found.Data.Accessor) {
		return ErrIdentity
	}
	for _, accessor := range all.Data.Keys {
		if accessor == found.Data.Accessor {
			continue
		}
		if err := c.call(ctx, http.MethodPost, role+"secret-id-accessor/destroy", "", token, map[string]string{"secret_id_accessor": accessor}, nil); err != nil {
			return err
		}
	}
	return nil
}
