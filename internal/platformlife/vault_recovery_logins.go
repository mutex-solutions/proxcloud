package platformlife

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// prepareRecoveryLogins makes the login of the empty restore target and the
// new SecretIDs of the three service logins for one recovery case. The same case gets the same ones again, so a repeat
// after a lost answer settles on them. The logins in use stay as they are
// until useRecoveryLogins. The caller saves sec before the restore.
func (in *Installation) prepareRecoveryLogins(keys *textcrypt.BlobKeys, sec *Secrets, caseID string, m VaultEvidenceMaterial) (vaultBootstrap, error) {
	var b vaultBootstrap
	if err := in.checkVaultBootstrap(keys, sec); err != nil {
		return b, err
	}
	if err := in.openVaultCredential(keys, vaultBootstrapPurpose, sec.Vault.Bootstrap, &b); err != nil {
		return b, err
	}
	if caseID == "" || b.Roles.Recovery == (vaultAppRole{}) {
		return b, ErrVaultPreserved
	}
	if b.RecoveryCase == caseID {
		return b, nil
	}
	var provisioner vaultAppRole
	if err := in.openVaultCredential(keys, vaultLoginPurpose, sec.Vault.Provisioner, &provisioner); err != nil {
		return b, err
	}
	b.Restore = vaultAppRole{RoleID: uuid.NewString(), SecretID: uuid.NewString()}
	b.RecoveryCase, b.Rotated = caseID, vault.BootstrapRoles{
		Provisioner: vaultAppRole{RoleID: provisioner.RoleID, SecretID: uuid.NewString()},
		Evidence:    vaultAppRole{RoleID: m.EvidenceRoleID, SecretID: uuid.NewString()},
		Snapshot:    vaultAppRole{RoleID: m.SnapshotRoleID, SecretID: uuid.NewString()},
	}
	blob, err := in.sealVaultCredential(keys, vaultBootstrapPurpose, b)
	if err != nil {
		return b, err
	}
	sec.Vault.Bootstrap = blob
	return b, nil
}

// useRecoveryLogins makes the logins of the restored voter the current ones.
func (in *Installation) useRecoveryLogins(keys *textcrypt.BlobKeys, sec *Secrets, b vaultBootstrap, m *VaultEvidenceMaterial) error {
	blob, err := in.sealVaultCredential(keys, vaultLoginPurpose, b.Rotated.Provisioner)
	if err != nil {
		return err
	}
	sec.Vault.Provisioner = blob
	m.EvidenceSecretID, m.SnapshotSecretID = b.Rotated.Evidence.SecretID, b.Rotated.Snapshot.SecretID
	return nil
}

func (s *Store) saveRecoveryLogins(ctx context.Context, sec *Secrets) error {
	ok, err := s.secrets().SetByID(ctx, sec.ID, pgdoc.M{
		"vault.bootstrap": sec.Vault.Bootstrap, "vault.provisioner": sec.Vault.Provisioner, "updatedAt": time.Now().UTC(),
	}, nil)
	if err != nil || !ok {
		return vault.ErrUnavailable
	}
	return nil
}

// verifyRestoredVault waits for the original cluster on the restore target,
// replaces its service logins and then checks the audit device and the control
// that was captured before the snapshot. The target may restart the voter
// after the restore, and before that it still has its own identity.
func verifyRestoredVault(ctx context.Context, target vaultRestoreTarget, logins vaultBootstrap, cluster string, control vault.RecoveryControl) error {
	// A big Raft file on slow storage takes a while to load, and a timeout
	// ends the recovery case.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for target.VerifyActive(ctx, cluster) != nil {
		select {
		case <-ctx.Done():
			return vault.ErrUnavailable
		case <-tick.C:
		}
	}
	if err := target.RotateServiceLogins(ctx, logins.Roles.Recovery, logins.Rotated); err != nil {
		return err
	}
	evidence := logins.Rotated.Evidence
	return target.WithVaultEvidence(ctx, evidence.RoleID, evidence.SecretID, func(token string) error {
		if err := target.VerifyAudit(ctx, token); err != nil {
			return err
		}
		return target.VerifyRecoveryControl(ctx, token, control)
	})
}
