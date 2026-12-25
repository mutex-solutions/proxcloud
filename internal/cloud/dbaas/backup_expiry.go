package dbaas

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"
)

// backup_expiry.go: when backup files leave the platform's own store. The store does the work by its lifecycle rules; the
// portal only sets them (client.ExpireBackups), and on no other store.

// noBackups is the AnnotationBackupRetention of a database that had no backups when it was deleted.
const noBackups = "0"

// backupFolders is what the names of a database's backup files begin with in its project's bucket on the platform's own
// store: <id>/ for barman, proxcloud/<id>/ and proxcloud/<id>-binlog/ for the others. The ids have one length, so none
// begins with another. A marker from before v0.18.0 does not name the engine: both then.
func backupFolders(engine, dbID string) []string {
	barman, others := dbID+"/", "proxcloud/"+dbID
	switch engine {
	case "":
		return []string{barman, others}
	case EnginePostgreSQL, EngineFerretDB:
		return []string{barman}
	}
	return []string{others}
}

// expireDeletedBackups lets the files of a deleted database leave the platform's own store, once the days it kept its
// backups for have passed again. Only when the delete was asked for: an Application that was lost or removed by hand
// may be put back. When the marker does not say how long it kept them, as after an Application that was lost, it is the
// longest retention this store takes. After an error the marker stays, as the only thing that knows of the files, and
// the next sweep tries again.
func (s *Service) expireDeletedBackups(ctx context.Context, projectID, dbID string, marker map[string]any) error {
	note := func(name string) string { return digStr(marker, "metadata", "annotations", name) }
	engine, kept := note(AnnotationEngine), note(AnnotationBackupRetention)
	if s.cfg.ExpireBackups == nil || note(AnnotationDeleteRequested) == "" || kept == noBackups || engine != "" && !Capabilities[engine]["BACKUP"] {
		return nil
	}
	days, err := PlatformRetentionDays(json.Number(kept))
	if err != nil {
		days = platformMaxRetentionDays
	}
	return s.expireBackups(ctx, projectID, backupFolders(engine, dbID), time.Now().AddDate(0, 0, days))
}

func (s *Service) expireBackups(ctx context.Context, projectID string, folders []string, at time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, storeWait)
	defer cancel()
	return s.cfg.ExpireBackups(ctx, projectID, folders, at)
}

// ExpireOldBackups makes sure that every backup bucket on the platform's own store has the rules that end deleted files,
// also the buckets from before v0.18.0 and those of deleted projects, and none for a deleted database whose files are
// gone. A maintenance job runs it again and again; it writes only where something is missing or over.
func (s *Service) ExpireOldBackups(ctx context.Context) error {
	if s.cfg.BackupProjects == nil {
		if s.cfg.Backup.PlatformManaged {
			return errors.New("dbaas: this process cannot set rules on the platform's backup store")
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute) // for all of them, so that a slow store leaves time for the next provider
	defer cancel()
	wait, done := context.WithTimeout(ctx, storeWait)
	defer done()
	projects, err := s.cfg.BackupProjects(wait)
	if err != nil {
		return err
	}
	// In a new order each time: when the time is up before the end, it is not always the same ones that are left out.
	rand.Shuffle(len(projects), func(i, j int) { projects[i], projects[j] = projects[j], projects[i] })
	var errs []error
	for i, projectID := range projects {
		if ctx.Err() != nil {
			errs = append(errs, fmt.Errorf("the time was up after %d of %d buckets, a later run takes the others: %w", i, len(projects), ctx.Err()))
			break
		}
		if err := s.expireBackups(ctx, projectID, nil, time.Time{}); err != nil {
			errs = append(errs, fmt.Errorf("project %s: %w", projectID, err))
		}
	}
	return errors.Join(errs...)
}
