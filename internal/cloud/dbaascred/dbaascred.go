// Package dbaascred stores the per-project credentials of the platform's internal object store used by managed
// database backups. A platform-managed provider gives every project its own limited S3 user on the internal store
// (client.EnsureProjectBackupUser), scoped to the project's own bucket arn:aws:s3:::<baseBucket>-<projectId>/*; its
// secret key is kept here sealed with the shared encryption key, keyed by (projectId, serviceId). Never in a
// project document (which is serialized to the client) and never in a project namespace other than the per-database
// backup Secret derived from it.
package dbaascred

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"slices"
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
	// Paths is what the user may reach on a store with one bucket for all projects (client.SharedBackupPolicy).
	Paths []string `json:"paths,omitempty"`
}

// Repo persists the per-project backup credentials (secret key encrypted via the shared textcrypt key).
type Repo struct {
	db  *pgdoc.DB
	col *pgdoc.Store
	enc *textcrypt.Encryptor
}

// New returns the repository over db, sealing secret keys with enc.
func New(db *pgdoc.DB, enc *textcrypt.Encryptor) *Repo {
	return &Repo{db: db, col: db.C("dbaasBackupCredential"), enc: enc}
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

// EnsureShared is Ensure for an operator's store with one bucket for all projects: the user reaches the paths of the
// project's databases, those asked for now and every one before. Two creates at once would otherwise each write a policy
// without the other's database. paths is asked under the lock that Revoke takes: when it names none, the project needs no
// user, and none is made.
// ponytail: a path stays after its database is gone (it is the project's own); drop them when a policy nears RustFS's 1 MiB,
// at more than 10,000 databases of one project.
func (r *Repo) EnsureShared(ctx context.Context, admin client.ObjectStoreConfig, projectID, serviceID string, paths func(context.Context) ([]string, error)) (accessKey, secretKey string, err error) {
	if projectID == "" || serviceID == "" {
		return "", "", errors.New("dbaas backup credential: project and service are required")
	}
	_, err = r.db.WithAdvisoryLock(ctx, "dbaas-backup-cred:"+projectID+":"+serviceID, false, func() error {
		asked, err := paths(ctx)
		if err != nil || len(asked) == 0 {
			return err
		}
		c, err := r.Get(ctx, projectID, serviceID)
		if err != nil {
			return err
		}
		user, had := client.SharedBackupUser(projectID, serviceID), 0
		if c == nil || c.AccessKey != user {
			secret, err := newSecret()
			if err != nil {
				return err
			}
			c = &Credential{ProjectID: projectID, ServiceID: serviceID, AccessKey: user, SecretKey: secret}
		} else {
			had = len(c.Paths)
		}
		c.Paths = append(c.Paths, asked...)
		slices.Sort(c.Paths)
		c.Paths = slices.Compact(c.Paths)
		if err := client.EnsureSharedBackupUser(ctx, admin, user, c.SecretKey, c.Paths); err != nil {
			return err
		}
		accessKey, secretKey = user, c.SecretKey
		if len(c.Paths) == had {
			return nil
		}
		return r.Save(ctx, c)
	})
	if err != nil {
		return "", "", err
	}
	return accessKey, secretKey, nil
}

func newSecret() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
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

// Revoke removes a project's user from the store and then its record, which stays while the store does not answer. It takes
// the lock of Ensure and EnsureShared, so neither makes the user again in between.
func (r *Repo) Revoke(ctx context.Context, admin client.ObjectStoreConfig, projectID, serviceID, user string) error {
	_, err := r.db.WithAdvisoryLock(ctx, "dbaas-backup-cred:"+projectID+":"+serviceID, false, func() error {
		if err := client.RemoveBackupUser(ctx, admin, user); err != nil {
			return err
		}
		_, err := r.col.DeleteByID(ctx, credID(projectID, serviceID))
		return err
	})
	return err
}

// ExpireBackups is client.ExpireBackups for one caller at a time: two of them, as the maintenance jobs, the deletion of a
// project and other API replicas are, would lose each other's rules. The lock is the bucket's own, so that a create, which
// waits for Ensure, does not wait for it.
func (r *Repo) ExpireBackups(ctx context.Context, admin client.ObjectStoreConfig, bucket, projectID string, folders []string, at time.Time) error {
	_, err := r.db.WithAdvisoryLock(ctx, "dbaas-backup-expiry:"+admin.AdminURL+":"+client.BackupProjectBucket(bucket, projectID), false, func() error {
		return client.ExpireBackups(ctx, admin, bucket, projectID, folders, at)
	})
	return err
}

// Ensure returns the project's limited backup-user keys on the internal store. The credential is created once per
// (project, provider) and re-asserted on every use: the stored secret is set on the user again (add-user with the
// stored access key and secret, policy, attach) so a store that lost the user (object storage off then on, or
// Remove then apply) matches the record and backups keep working. A new secret is minted only when nothing is
// stored. The read-mint-store sequence is serialised per (project, service) by a database advisory lock, so two
// concurrent first creates mint one secret and both callers get it.
func (r *Repo) Ensure(ctx context.Context, admin client.ObjectStoreConfig, bucket, projectID, serviceID string) (accessKey, secretKey string, err error) {
	if bucket == "" || projectID == "" || serviceID == "" {
		return "", "", errors.New("dbaas backup credential: project, service and bucket are required")
	}
	_, err = r.db.WithAdvisoryLock(ctx, "dbaas-backup-cred:"+projectID+":"+serviceID, false, func() error {
		if c, gerr := r.Get(ctx, projectID, serviceID); gerr != nil {
			return gerr
		} else if c != nil {
			accessKey, secretKey = c.AccessKey, c.SecretKey
			return client.EnsureProjectBackupUser(ctx, admin, bucket, projectID, c.SecretKey)
		}
		secret, rerr := newSecret()
		if rerr != nil {
			return rerr
		}
		if uerr := client.EnsureProjectBackupUser(ctx, admin, bucket, projectID, secret); uerr != nil {
			return uerr
		}
		access := client.BackupProjectUser(projectID)
		c := &Credential{ProjectID: projectID, ServiceID: serviceID, AccessKey: access, SecretKey: secret}
		if serr := r.Save(ctx, c); serr != nil {
			return serr
		}
		accessKey, secretKey = access, secret
		return nil
	})
	if err != nil {
		return "", "", err
	}
	return accessKey, secretKey, nil
}
