package cloud

import (
	"context"
	"errors"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

var ErrDatabaseDeleting = errors.New("cloud: registered database awaiting release")

// DatabaseDeleteMeter is server-written, outside the provider projection. A
// nil acceptance freezes the watermark, it is not evidence of a free interval.
type DatabaseDeleteMeter struct {
	PriorStatus string     `json:"priorStatus"`
	AcceptedAt  *time.Time `json:"acceptedAt,omitempty"`
}

func (row databaseRow) beginDatabaseDelete(c DatabaseCleanup) (*DatabaseDeleteMeter, error) {
	d, _ := row.Data["database"].(map[string]any)
	status, _ := d["status"].(string)
	if d["id"] != c.ExternalID || d["engine"] != c.Engine || row.DatabaseMeter != nil || row.PendingMigration != "" {
		return nil, errDatabaseCheck
	}
	switch status {
	case "PENDING", "READY", "PROGRESSING", "DEGRADED", "SUSPENDED", "UNKNOWN":
		return &DatabaseDeleteMeter{PriorStatus: status}, nil
	}
	return nil, errDatabaseCheck
}

func (row databaseRow) deleting(c DatabaseCleanup) bool {
	d, _ := row.Data["database"].(map[string]any)
	return row.Registration != nil && row.Registration.allows(c, row.Registration.Target) && c.matches(&row.CloudResource) &&
		row.Binding != nil && *row.Binding == c && row.DatabaseMeter != nil && d["id"] == c.ExternalID && d["engine"] == c.Engine && d["status"] == "DELETING"
}

// AcceptDatabaseDelete persists the zero-grace Kubernetes deletionTimestamp
// while the Application is held by this operation's finalizer. Never use now.
func (r *Repo) AcceptDatabaseDelete(ctx context.Context, c DatabaseCleanup, target DatabaseTarget, at time.Time) error {
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return err
	}
	return r.db.WithTx(ctx, func(tc context.Context) error {
		var row databaseRow
		ok, err := r.resources.GetForUpdate(tc, c.RowID, &row)
		if err != nil {
			return err
		}
		if !ok || !row.deleting(c) || row.Registration.Target != target || at.IsZero() || row.CreatedAt == nil || at.Before(row.CreatedAt.Truncate(time.Second)) {
			return errDatabaseCheck
		}
		if prior := row.DatabaseMeter.AcceptedAt; prior != nil {
			if !prior.Equal(at) {
				return errDatabaseCheck
			}
			return nil
		}
		at = at.UTC()
		row.DatabaseMeter.AcceptedAt = &at
		ok, err = r.resources.SetByID(tc, c.RowID, pgdoc.M{"databaseDeleteMeter": row.DatabaseMeter, "data.deleteAcceptedAt": at.Format(time.RFC3339Nano)}, nil)
		if err == nil && !ok {
			return errDatabaseCheck
		}
		return err
	})
}

// PendingDatabaseDelete is a private sweep cursor. Scan from rows even if the
// Kubernetes marker disappeared or the process died without enqueuing work.
type PendingDatabaseDelete struct {
	Subject         DatabaseCleanup
	AcceptedAt      *time.Time
	CreateOperation string
	Release         *DatabaseRelease
}

func (r *Repo) PendingDatabaseDeletes(ctx context.Context, serviceID, projectID string, target DatabaseTarget) ([]PendingDatabaseDelete, error) {
	filter := pgdoc.M{"serviceId": serviceID, "type": TypeDatabaseCluster, "databaseDeleteMeter": pgdoc.M{"$exists": true}}
	if projectID != "" {
		filter["projectId"] = projectID
	}
	var rows []databaseRow
	if err := r.resources.Find(ctx, filter, &rows); err != nil {
		return nil, err
	}
	var out []PendingDatabaseDelete
	for _, row := range rows {
		if row.Binding == nil || !row.deleting(*row.Binding) || row.Registration.Target != target {
			return nil, errDatabaseCheck
		}
		out = append(out, PendingDatabaseDelete{Subject: *row.Binding, AcceptedAt: row.DatabaseMeter.AcceptedAt, CreateOperation: row.Registration.OperationID, Release: row.Release})
	}
	return out, nil
}
