// Package dbaascred stores the per-project credentials of the platform's internal object store used by managed
// database backups. A platform-managed provider gives every project its own limited S3 user on the internal store
// (client.EnsureProjectBackupUser), scoped to arn:aws:s3:::cnpg-backups/projects/<projectId>/*; its secret key is
// kept here sealed with the shared encryption key, keyed by (projectId, serviceId). Never in a project document
// (which is serialized to the client) and never in a project namespace other than the per-database backup Secret
// derived from it.
package dbaascred

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// Credential is one dbaasBackupCredential document: the project's limited backup user on the internal store.
type Credential struct {
	ID        string     `json:"id,omitempty"` // _id = projectId + "_" + serviceId
	ProjectID string     `json:"projectId"`
	ServiceID string     `json:"serviceId"`
	AccessKey string     `json:"accessKey"`
	SecretKey string     `json:"secretKey"` // encrypted at rest, decrypted on read
	CreatedAt *time.Time `json:"createdAt,omitempty"`
}

// Repo persists the per-project backup credentials (secret key encrypted via the shared textcrypt key).
type Repo struct {
	col *pgdoc.Store
	enc *textcrypt.Encryptor
}

// New returns the repository over db, sealing secret keys with enc.
func New(db *pgdoc.DB, enc *textcrypt.Encryptor) *Repo {
	return &Repo{col: db.C("dbaasBackupCredential"), enc: enc}
}

func credID(projectID, serviceID string) string { return projectID + "_" + serviceID }

// Get loads the (decrypted) credential for a project on a dbaas service, or nil when absent.
func (r *Repo) Get(ctx context.Context, projectID, serviceID string) (*Credential, error) {
	var c Credential
	found, err := r.col.Get(ctx, credID(projectID, serviceID), &c)
	if err != nil || !found {
		return nil, err
	}
	c.SecretKey = r.enc.Decrypt(c.SecretKey)
	return &c, nil
}

// Save upserts the credential (encrypting the secret key).
func (r *Repo) Save(ctx context.Context, c *Credential) error {
	c.ID = credID(c.ProjectID, c.ServiceID)
	if c.CreatedAt == nil {
		now := time.Now().UTC()
		c.CreatedAt = &now
	}
	stored := *c
	stored.SecretKey = r.enc.Encrypt(c.SecretKey)
	return r.col.Upsert(ctx, c.ID, &stored)
}

// Delete removes a project's stored credential.
func (r *Repo) Delete(ctx context.Context, projectID, serviceID string) error {
	_, err := r.col.DeleteByID(ctx, credID(projectID, serviceID))
	return err
}

// Ensure returns the project's limited backup-user keys on the internal store, creating (or rotating) the user
// there when the project has no stored credential yet: a new random secret is set on the user
// (client.EnsureProjectBackupUser, which also writes the policy scoped to the project's prefix) and stored sealed.
// A stored credential is returned as it is.
func (r *Repo) Ensure(ctx context.Context, admin client.ObjectStoreConfig, bucket, projectID, serviceID string) (accessKey, secretKey string, err error) {
	if c, gerr := r.Get(ctx, projectID, serviceID); gerr != nil {
		return "", "", gerr
	} else if c != nil {
		return c.AccessKey, c.SecretKey, nil
	}
	if bucket == "" || projectID == "" || serviceID == "" {
		return "", "", errors.New("dbaas backup credential: project, service and bucket are required")
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", "", err
	}
	secret := hex.EncodeToString(raw)
	if err := client.EnsureProjectBackupUser(ctx, admin, bucket, projectID, secret); err != nil {
		return "", "", err
	}
	access := client.BackupProjectUser(projectID)
	c := &Credential{ProjectID: projectID, ServiceID: serviceID, AccessKey: access, SecretKey: secret}
	if err := r.Save(ctx, c); err != nil {
		return "", "", err
	}
	return access, secret, nil
}
