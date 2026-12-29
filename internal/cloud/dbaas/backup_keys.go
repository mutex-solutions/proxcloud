package dbaas

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// LimitBackupKeys keeps the key of its own project in the backup Secret of every database on an operator's store with
// LimitedKeys, also of one that was made with the provider's key. The store has the user and its policy first. The folders
// stay, so the chain of backups goes on, and nothing restarts: the barman-cloud sidecar reads the Secret for each file it
// moves and holds it for ten seconds. It runs again and again, so a store that lost its users gets them back.
//
// A database that is wired to another store than the provider's keeps the key it has: the project's user is not there.
func (s *Service) LimitBackupKeys(ctx context.Context) error {
	if !s.cfg.Backup.LimitedKeys {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute) // a slow store leaves time for the next provider
	defer cancel()
	secrets, err := s.api.ListSecretsAllNamespaces(ctx, LabelService+"="+s.serviceID+","+LabelManagedBy+"="+ManagedByValue)
	if err != nil {
		return err
	}
	projects := map[string]bool{}
	for _, sec := range secrets {
		project := digStr(sec, "metadata", "labels", LabelProject)
		if digStr(sec, "metadata", "namespace") == NamespaceFor(project) && backupSecretOf(sec) != "" {
			projects[project] = true
		}
	}
	var errs []error
	for project := range projects {
		if ctx.Err() != nil {
			errs = append(errs, fmt.Errorf("the time was up, a later run takes the other projects: %w", ctx.Err()))
			break
		}
		if err := s.limitProjectKeys(ctx, project); err != nil {
			errs = append(errs, fmt.Errorf("project %s: %w", project, err))
		}
	}
	return errors.Join(errs...)
}

// backupSecretOf is the id of the database whose backup Secret this is, "" for any other Secret.
func backupSecretOf(sec map[string]any) string {
	if id, ok := strings.CutSuffix(digStr(sec, "metadata", "name"), BackupSecretName("")); ok && restoreDatabaseID.MatchString(id) {
		return id
	}
	return ""
}

func (s *Service) limitProjectKeys(ctx context.Context, project string) error {
	wait, cancel := context.WithTimeout(ctx, storeWait)
	defer cancel()
	ns := NamespaceFor(project)
	apps, held := map[string]map[string]any{}, []string{}
	access, secret, err := s.sharedKey(wait, project, func(ctx context.Context) ([]string, error) {
		// The teardown of a project deletes its namespace and then its user, so in one that goes nobody gets a new user.
		if obj, err := s.api.GetNamespace(ctx, ns); err != nil || obj == nil || dig(obj, "metadata", "deletionTimestamp") != nil {
			return nil, err
		}
		sel := LabelProject + "=" + project + "," + LabelService + "=" + s.serviceID + "," + LabelManagedBy + "=" + ManagedByValue
		secrets, err := s.api.ListSecrets(ctx, ns, sel)
		if err != nil {
			return nil, err
		}
		for _, sec := range secrets {
			if id := backupSecretOf(sec); id != "" {
				held = append(held, id)
				apps[id] = nil // without an Application a last pod can still archive the end of its log
			}
		}
		if len(held) == 0 {
			return nil, nil
		}
		list, err := s.api.ListApplications(ctx, s.cfg.ArgoNamespace, sel)
		if err != nil {
			return nil, err
		}
		for _, app := range list {
			if id := digStr(app, "metadata", "name"); restoreDatabaseID.MatchString(id) {
				apps[id] = app
			}
		}
		var paths []string
		for id, app := range apps {
			own, err := s.backupPaths(id, app)
			if err != nil {
				return nil, err
			}
			paths = append(paths, own...)
		}
		return paths, nil
	})
	if err != nil || access == "" {
		return err
	}
	var errs []error
	for _, id := range held {
		has, err := s.api.GetSecretData(ctx, ns, BackupSecretName(id))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		key := string(has[BackupCredKeys.AWSAccess])
		if has == nil || key == access && string(has[BackupCredKeys.AWSSecret]) == secret {
			continue
		}
		// Without an Application there is no store to compare, so only the two keys of this one are replaced.
		s3 := wiredStore(apps[id])
		if s3 != nil && !s.inProviderBucket(s3) || s3 == nil && key != access && key != s.cfg.Backup.AccessKey {
			slog.WarnContext(ctx, "dbaas: a database backs up to another store than the provider's and keeps its key", "database", id, "project", project)
			continue
		}
		if err := s.writeBackupSecret(ctx, project, id, access, secret); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Service) sharedKey(ctx context.Context, projectID string, paths func(context.Context) ([]string, error)) (string, string, error) {
	if s.cfg.SharedKey == nil {
		return "", "", errors.New("dbaas: the backup store's per-project credentials are not available here")
	}
	return s.cfg.SharedKey(ctx, projectID, paths)
}

// inProviderBucket reports that an s3 block of a database's values is in the provider's bucket, in whatever folder: the
// provider can have got another prefix since.
func (s *Service) inProviderBucket(s3 map[string]any) bool {
	return digStr(s3, "endpoint") == s.cfg.Backup.Endpoint && digStr(s3, "bucket") == s.cfg.Backup.Bucket
}

// backupPaths are the folders of a database in the provider's bucket as "<bucket>/<folder>": where one is made now, where
// its values say, and those of the last sync, and the folder of the database whose backup it was made from. That one can
// be deleted while it is still read. app is nil when there is none.
func (s *Service) backupPaths(dbID string, app map[string]any) ([]string, error) {
	paths, err := s.foldersOf(s.cfg.Backup.Prefix, dbID)
	if err != nil {
		return nil, err
	}
	synced, _ := dig(lastApplied(app), "helm", "valuesObject").(map[string]any)
	for _, values := range []map[string]any{appValues(app), synced} {
		for block, id := range map[string]string{"backup": dbID, "restore": digStr(values, "restore", "sourceId")} {
			s3, _ := dig(values, block, "s3").(map[string]any)
			if id == "" || !s.inProviderBucket(s3) {
				continue
			}
			more, err := s.foldersOf(digStr(s3, "prefix"), id)
			if err != nil {
				return nil, err
			}
			paths = append(paths, more...)
		}
	}
	return paths, nil
}

// foldersOf is <prefix>/<id> as the chart writes it (backupPath and mariadbBackupStorage in _backup.tpl). Without a prefix
// barman writes to <id> and the others to proxcloud/<id>.
func (s *Service) foldersOf(prefix, dbID string) ([]string, error) {
	if !restoreDatabaseID.MatchString(dbID) { // it becomes part of a policy
		return nil, fmt.Errorf("dbaas: %q is not the id of a database", dbID)
	}
	bucket := s.cfg.Backup.Bucket + "/"
	if prefix = strings.TrimLeft(prefix, "/"); prefix != "" { // barman-cloud drops it too
		return []string{bucket + prefix + "/" + dbID}, nil
	}
	return []string{bucket + dbID, bucket + "proxcloud/" + dbID}, nil
}
