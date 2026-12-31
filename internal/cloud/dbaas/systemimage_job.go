package dbaas

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// ImageRebuilds keeps definitions on the portal primary, outside job history,
// Application annotations and the cloud resource cache. A job holds only the row key.
type ImageRebuilds struct {
	rows     *pgdoc.Store
	jobs     *durablejobs.Store
	Provider func(context.Context, string) (*Service, error)
}

type imageRebuild struct {
	ID                                                  string `json:"id"`
	ServiceID, ProjectID, Database, UID, Version, JobID string

	Phase    string // drop, switch, wait (the image part), create, done
	Reason   string
	Switched time.Time // when the Application got the new image
	Before   string    `json:",omitempty"` // what runningImage said before the change
	Next     int
	Retries  int
	Indexes  []imageIndex

	// LeftOut is written by LeaveIndexOut alone, also while the worker holds the rest.
	LeftOut []IndexName `json:",omitempty"`
}

// The hold expires; the wait for all instances never does.
const (
	imageWait = 30 * time.Minute
	imagePoll = 15 * time.Second
)

func (r *imageRebuild) leftOut(ix imageIndex) bool { return slices.Contains(r.LeftOut, ix.IndexName) }

// lags reports that the instances still run the image from before the last change of the Application. A pod can name the
// next image while its container runs the other one, and a runtime that reports only a digest does not show it. image is
// what runningImage says, or only the image ID of the primary. After a change that was taken back the ID proves nothing,
// because the old tag can have been pulled again: there the collations tell the two systems apart.
func (r *imageRebuild) lags(app map[string]any, image string) bool {
	const collations = " collations"
	if postgresOSBase(app) != "" {
		id, _, _ := strings.Cut(image, " ")
		before, _, _ := strings.Cut(r.Before, " ")
		return id == before
	}
	_, now, asked := strings.Cut(image, collations)
	_, before, known := strings.Cut(r.Before, collations)
	return asked && known && now != before
}

func (ix imageIndex) pending() bool { return !ix.Done && ix.End == "" }

// failed notes how a step ended, and reports a failure.
func (ix *imageIndex) failed(err error) bool {
	ix.Failure = ""
	if err == nil {
		return false
	}
	failure := indexFailure(err)
	if ix.Failure = failure.reason; failure.gone {
		ix.End = indexGone
	}
	return true
}

func NewImageRebuilds(ctx context.Context, db *pgdoc.DB, jobs *durablejobs.Store) (*ImageRebuilds, error) {
	r := &ImageRebuilds{rows: db.C("databaseImageRebuild"), jobs: jobs}
	return r, r.rows.Ensure(ctx)
}

func (s *Service) SetImageRebuilds(r *ImageRebuilds) { s.rebuilds, s.actionDB = r, r.rows.DB() }

func (s *Service) rebuildKey(dbID string) string { return s.serviceID + "/" + dbID }

// Serialize admission with restores and major upgrades, including the check
// before the first row exists. The durable row takes over when the request ends.
// Only the image part of a job holds the database, never an index that is missing.
func (s *Service) imageChange(ctx context.Context, dbID string) (r imageRebuild, release func(), err error) {
	if s.actionDB == nil { // standalone service
		return r, func() {}, nil
	}
	id := s.rebuildKey(dbID)
	release, ok, err := s.actionDB.TryAdvisoryLock(ctx, "database-image/"+id)
	if err != nil {
		return r, nil, err
	}
	if !ok {
		return r, nil, conflict("Another database change is in progress. Try again later")
	}
	if s.rebuilds == nil {
		return r, release, nil
	}
	if _, err := s.rebuilds.rows.Get(ctx, id, &r); err != nil {
		release()
		return r, nil, err
	}
	if r.imagePart() {
		release()
		return r, nil, conflict("Wait until the update of the system image is over")
	}
	return r, release, nil
}

func (r *imageRebuild) imagePart() bool {
	return r.Phase == "drop" || r.Phase == "switch" || r.Phase == "wait" && time.Since(r.Switched) < imageWait
}

// owed are the indexes an earlier job still has to bring back. It could build one between the look and the change of the
// image, and end: so the next update takes them over, also when it finds nothing itself.
func (r *imageRebuild) owed(uid string, found []imageIndex) (owed, gone []imageIndex) {
	for _, ix := range r.Indexes {
		if r.UID != uid || r.leftOut(ix) || slices.ContainsFunc(found, func(f imageIndex) bool { return f.IndexName == ix.IndexName }) {
			continue
		}
		if ix.End == indexGone {
			gone = append(gone, ix)
		} else if r.Phase != "done" && !ix.Done {
			ix.Image = "" // the next job must clear the name again
			owed = append(owed, ix)
		}
	}
	return owed, gone
}

func (s *Service) queueRebuild(ctx context.Context, projectID, dbID string, app map[string]any, indexes, gone []imageIndex, earlier imageRebuild) error {
	uid := digStr(app, "metadata", "uid")
	if s.rebuilds == nil || !managedBy(app) || uid == "" || digStr(app, "metadata", "resourceVersion") == "" ||
		digStr(app, "metadata", "labels", LabelProject) != projectID || digStr(app, "metadata", "labels", LabelService) != s.serviceID {
		return conflict("ProxCloud cannot start an index rebuild for this database")
	}
	before, _, err := s.runningImage(ctx, app, projectID, dbID)
	if err != nil {
		return conflict(imageNotReady)
	}
	// Those that cannot come back stay on the page, and are not touched.
	r := imageRebuild{ID: s.rebuildKey(dbID), ServiceID: s.serviceID, ProjectID: projectID, Database: dbID, UID: uid, Version: digStr(appValues(app), "engineVersion"),
		Phase: "drop", Before: before, Next: len(gone), Indexes: append(gone, indexes...)}
	payload, _ := json.Marshal(r.ID)
	return s.rebuilds.rows.DB().WithTx(ctx, func(tc context.Context) error {
		if earlier.JobID != "" {
			if err := s.rebuilds.jobs.EndImageRebuildTx(tc, earlier.JobID); err != nil {
				return err
			}
		}
		id, err := s.rebuilds.jobs.EnqueueTx(tc, durablejobs.ImageRebuild, pgdoc.NewID(), payload, 20)
		if err != nil {
			return err
		}
		r.JobID = id
		return s.rebuilds.rows.Upsert(tc, r.ID, &r)
	})
}

// endRebuild ends the job of a database that is deleted and forgets its indexes: their SQL can hold values of its rows.
func (s *Service) endRebuild(ctx context.Context, projectID, dbID string) error {
	if s.rebuilds == nil {
		return nil
	}
	var r imageRebuild
	ok, err := s.rebuilds.rows.Get(ctx, s.rebuildKey(dbID), &r)
	if err != nil || !ok || r.ProjectID != projectID {
		return err
	}
	return s.rebuilds.rows.DB().WithTx(ctx, func(tc context.Context) error {
		if err := s.rebuilds.jobs.EndImageRebuildTx(tc, r.JobID); err != nil {
			return err
		}
		_, err := s.rebuilds.rows.DeleteOne(tc, pgdoc.M{"id": r.ID, "JobID": r.JobID})
		return err
	})
}

func (s *Service) rebuildStatus(ctx context.Context, app, d map[string]any, pods func() []map[string]any) error {
	var r imageRebuild
	ok, err := s.rebuilds.rows.Get(ctx, s.rebuildKey(digStr(app, "metadata", "name")), &r)
	if err != nil || !ok || r.UID != digStr(app, "metadata", "uid") {
		return err
	}
	if r.Reason != "" && (r.Phase != "done" || !movedSystemImage(app)) {
		d["system_image_error"] = r.Reason
	}
	switch {
	case r.imagePart():
		delete(d, "system_image_update")
		d["system_image_updating"], d["notice"] = true, systemImageUpdating
	case r.Phase == "wait":
		var names []string
		for _, ix := range r.Indexes {
			if ix.pending() {
				names = append(names, ix.Database+"."+ix.Name)
			}
		}
		d["index_rebuild"] = true
		if len(names) != 0 {
			d["system_image_error"] = "Searches are slower without " + strings.Join(names, ", ") + " until every instance runs the requested image; your platform operator can see what is delaying the update."
		}
	case r.Phase == "create":
		d["index_rebuild"] = true
		if d["system_image_updating"] != true && d["system_image_update"] != true {
			d["notice"] = "ProxCloud is creating the indexes again. Searches may be slower until it finishes."
		}
	}
	var missing []map[string]any
	for _, ix := range r.missing() {
		missing = append(missing, map[string]any{"database": ix.Database, "name": ix.Name, "reason": ix.Failure, "ended": ix.End != ""})
	}
	if len(missing) > 0 {
		d["missing_indexes"] = missing
		_, primary, all := systemImageState(app, pods())
		d["can_leave_index_out"] = all && !r.lags(app, primary)
	}
	return nil
}

// forget drops what only a rebuild needs. The SQL of an index that could not come back stays for the page.
func (r *imageRebuild) forget() {
	for i := range r.Indexes {
		if ix := &r.Indexes[i]; ix.End != indexGone || r.leftOut(*ix) {
			ix.Definition, ix.Comment = "", nil
		}
	}
}

// absent are the missing indexes, and those that were dropped and wait for their turn or for the image.
func (r *imageRebuild) absent() (absent []imageIndex) {
	for _, ix := range r.Indexes {
		if (ix.Failure != "" || ix.Dropped && ix.pending()) && !r.leftOut(ix) {
			absent = append(absent, ix)
		}
	}
	return absent
}

func (r *imageRebuild) missing() (missing []imageIndex) {
	for _, ix := range r.Indexes {
		if ix.Failure != "" && !r.leftOut(ix) {
			missing = append(missing, ix)
		}
	}
	return missing
}

func (s *Service) missingIndexes(ctx context.Context, projectID, dbID string, list func(*imageRebuild) []imageIndex, leaving bool) (r imageRebuild, missing []imageIndex, err error) {
	if s.rebuilds != nil {
		if _, err := s.rebuilds.rows.Get(ctx, s.rebuildKey(dbID), &r); err != nil {
			return r, nil, err
		}
	}
	if missing = list(&r); r.ProjectID != projectID || len(missing) == 0 {
		return r, nil, conflict("No index is missing")
	}
	app, err := s.api.GetApplication(ctx, s.cfg.ArgoNamespace, dbID)
	if err != nil {
		return r, nil, err
	}
	if digStr(app, "metadata", "uid") != r.UID || dig(app, "metadata", "deletionTimestamp") != nil {
		return r, nil, conflict("The database has changed")
	}
	if leaving {
		pods, err := s.api.ListPods(ctx, digStr(app, "spec", "destination", "namespace"), "")
		if err != nil {
			return r, nil, err
		}
		if _, primary, all := systemImageState(app, pods); !all || r.lags(app, primary) {
			return r, nil, conflict("Wait until every instance runs the requested system image")
		}
	}
	return r, missing, nil
}

// MissingIndexes has the SQL also of the indexes that wait for a late image. It serves only the project management
// action. Never put DDL (which can include literals in a predicate) in a synced resource or the log.
func (s *Service) MissingIndexes(ctx context.Context, projectID, dbID string) ([]map[string]string, error) {
	_, missing, err := s.missingIndexes(ctx, projectID, dbID, (*imageRebuild).absent, false)
	var result []map[string]string
	for _, ix := range missing {
		result = append(result, map[string]string{"database": ix.Database, "name": ix.Name, "definition": ix.Definition})
	}
	return result, err
}

// RetryIndexes has the job try the missing indexes now.
func (s *Service) RetryIndexes(ctx context.Context, projectID, dbID string) error {
	r, _, err := s.missingIndexes(ctx, projectID, dbID, (*imageRebuild).missing, false)
	if err != nil {
		return err
	}
	return s.rebuilds.jobs.WakeImageRebuild(ctx, r.JobID)
}

// LeaveIndexOut ends a missing index: the job no longer tries it, and the page no longer names it.
func (s *Service) LeaveIndexOut(ctx context.Context, projectID, dbID string, name IndexName) error {
	r, missing, err := s.missingIndexes(ctx, projectID, dbID, (*imageRebuild).missing, true)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(missing, func(ix imageIndex) bool { return ix.IndexName == name }) {
		return conflict("This index is not missing")
	}
	if _, err := s.rebuilds.rows.PushToArray(ctx, pgdoc.M{"id": r.ID, "JobID": r.JobID}, "LeftOut", name); err != nil {
		return err
	}
	return s.rebuilds.jobs.WakeImageRebuild(ctx, r.JobID)
}

func (q *ImageRebuilds) Run(ctx context.Context) {
	for ctx.Err() == nil {
		did, err := q.RunOnce(ctx)
		if err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "dbaas: index rebuild worker", "error", serverError(err))
		}
		if did && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

// One external step per acquisition. Re-read the committed cursor every time,
// including after a lost response, before deciding which step may run again.
func (q *ImageRebuilds) RunOnce(ctx context.Context) (bool, error) {
	const lease = time.Minute
	j, err := q.jobs.ClaimKinds(ctx, lease, []string{durablejobs.ImageRebuild})
	if err != nil || j == nil {
		return false, err
	}
	return true, durablejobs.WithLease(ctx, lease, func(rc context.Context) error { return q.jobs.Renew(rc, j, lease) }, func(work context.Context) error {
		var id string
		if err := json.Unmarshal(j.Payload, &id); err != nil {
			return err
		}
		var r imageRebuild
		if err := q.jobs.Checkpoint(work, j, func(tc context.Context) error {
			ok, err := q.rows.Get(tc, id, &r)
			if err != nil {
				return err
			}
			if !ok || r.JobID != j.ID {
				return durablejobs.ErrLeaseLost
			}
			return nil
		}); err != nil {
			return err
		}
		s, err := q.Provider(work, r.ServiceID)
		if err != nil || s == nil {
			return q.jobs.Defer(work, j, time.Minute, "provider_unavailable")
		}
		app, err := s.api.GetApplication(work, s.cfg.ArgoNamespace, r.Database)
		if err != nil {
			return q.jobs.Defer(work, j, 15*time.Second, "application_unavailable")
		}
		var delay time.Duration
		if app == nil || dig(app, "metadata", "deletionTimestamp") != nil || digStr(app, "metadata", "uid") != r.UID {
			r.Phase, r.Indexes = "done", []imageIndex{} // deleted; never replay DDL on a replacement
		} else {
			delay = r.step(work, s, app)
		}
		if work.Err() != nil {
			return work.Err()
		}
		save := func(tc context.Context) error {
			ok, err := q.rows.SetByID(tc, id, pgdoc.M{"Phase": r.Phase, "Reason": r.Reason, "Switched": r.Switched,
				"Next": r.Next, "Retries": r.Retries, "Indexes": r.Indexes}, nil)
			if err == nil && !ok {
				return durablejobs.ErrLeaseLost
			}
			return err
		}
		if r.Phase == "done" {
			r.forget()
			return q.jobs.Complete(work, j, save)
		}
		if err := q.jobs.Checkpoint(work, j, save); err != nil {
			return err
		}
		code := "index_rebuild"
		if r.Phase == "wait" {
			code = durablejobs.ImageWait
		}
		return q.jobs.Defer(work, j, delay, code)
	})
}

func (r *imageRebuild) step(ctx context.Context, s *Service, app map[string]any) time.Duration {
	image, _, imageErr := s.runningImage(ctx, app, r.ProjectID, r.Database)
	switch r.Phase {
	case "drop":
		if imageErr == nil {
			_, imageErr = s.systemImageChart(ctx, app, r.Database)
		}
		ix := &r.Indexes[r.Next]
		if imageErr != nil || digStr(appValues(app), "engineVersion") != r.Version {
			// The previous acquisition might have dropped this one before it
			// lost its lease. Include it in recovery even if readiness has changed.
			ix.Dropped = true
			r.stop("The database changed before the update. Check again when it is ready.")
			break
		}
		if err := s.changeIndex(ctx, r.ProjectID, r.Database, ix, image, dropOriginal, false); err != nil {
			failure := indexFailure(err)
			reason := failure.reason
			if failure.gone {
				reason = "it or its table was changed"
			} else {
				ix.Dropped = true // include uncertain DROP replies in recovery
			}
			r.stop("The image update stopped at " + ix.Database + "." + ix.Name + ": " + reason)
			break
		}
		ix.Dropped = true
		if r.Next++; r.Next == len(r.Indexes) {
			r.Phase = "switch"
		}
	case "switch":
		// A crash after the Application patch but before the checkpoint: observe
		// the rollout, never patch again or try to drop the indexes a second time.
		if !movedSystemImage(app) {
			if digStr(appValues(app), "engineVersion") != r.Version {
				r.stop("The database version changed before the update.")
				break
			}
			if err := s.updateSystemImage(ctx, r.ProjectID, r.Database, nil, r.UID, imageRebuild{}); err != nil {
				r.Reason = "The system image change could not be confirmed."
				var refusal *httpx.HTTPError
				if errors.As(err, &refusal) {
					r.Reason = "The image update stopped. " + strings.TrimPrefix(refusal.Msg, "Nothing was changed. ")
				}
			}
		}
		r.Phase, r.Switched = "wait", time.Now()
	case "wait":
		if imageErr != nil || r.lags(app, image) {
			return imagePoll
		}
		// Clear every name before starting even one potentially long build, also when the change was taken back: the
		// application can have made an index while the other image ran. A failed drop must be retried first.
		ready := true
		for i := range r.Indexes {
			ix := &r.Indexes[i]
			if !ix.pending() || ix.Image == image {
				continue
			}
			if ix.failed(s.changeIndex(ctx, r.ProjectID, r.Database, ix, image, clearIndex, false)) && ix.pending() {
				ready = false
			}
		}
		if !ready {
			return imagePoll
		}
		if postgresOSBase(app) != "" {
			if !r.markCleared(ctx, s, app, image) {
				return imagePoll
			}
			r.Reason = ""
		} else if r.Reason == "" {
			r.Reason = "The system image was not changed, or the change was taken back."
		}
		r.Phase, r.Next = "create", 0
	case "create":
		if imageErr != nil {
			return imagePoll
		}
		return r.create(ctx, s, image)
	}
	return 0
}

// stop gives up before the change of the image: what was dropped, or may be, is created again.
func (r *imageRebuild) stop(reason string) {
	r.Phase, r.Reason, r.Next = "create", reason, 0
	r.Indexes = slices.DeleteFunc(r.Indexes, func(ix imageIndex) bool { return !ix.Dropped && ix.End == "" })
}

// The original check predates anything recreated during the rollout. A physical restore to that interval needs the
// old image. Record the database clock after all drops and before the first build, even after a lost patch reply.
func (r *imageRebuild) markCleared(ctx context.Context, s *Service, app map[string]any, image string) bool {
	current, at, err := s.runningImage(ctx, app, r.ProjectID, r.Database)
	since, _ := time.Parse(time.RFC3339, digStr(app, "metadata", "annotations", osBaseSinceAnnotation))
	if err != nil || current != image || at.Before(since) {
		return false
	}
	return s.PatchDatabaseApp(ctx, r.Database, func(live map[string]any) error {
		if digStr(live, "metadata", "uid") != r.UID || postgresOSBase(live) != PostgresOSBase || dig(live, "metadata", "deletionTimestamp") != nil ||
			digStr(live, "metadata", "resourceVersion") != digStr(app, "metadata", "resourceVersion") {
			return conflict("The database has changed")
		}
		setOSBaseSince(live, at)
		return nil
	}) == nil
}

func (r *imageRebuild) create(ctx context.Context, s *Service, image string) time.Duration {
	for i := range r.Indexes {
		ix := &r.Indexes[i]
		if ix.pending() && r.leftOut(*ix) && !ix.failed(s.changeIndex(ctx, r.ProjectID, r.Database, ix, image, dropInvalid, false)) {
			ix.End = indexLeftOut
		}
	}
	// A failed index does not hold the others back. Each pass attempts every
	// missing index once, then backs off without spending the job's attempts.
	for r.Next < len(r.Indexes) {
		ix := &r.Indexes[r.Next]
		r.Next++
		if !ix.pending() || r.leftOut(*ix) {
			continue
		}
		last := !slices.ContainsFunc(r.Indexes[r.Next:], func(o imageIndex) bool {
			return o.pending() && o.Database == ix.Database && o.TableOID == ix.TableOID
		})
		ix.failed(s.changeIndex(ctx, r.ProjectID, r.Database, ix, image, buildIndex, last))
		return 0
	}
	r.Next = 0
	if slices.ContainsFunc(r.Indexes, imageIndex.pending) {
		r.Retries = min(r.Retries+1, 9)
		return min(time.Hour, 15*time.Second<<(r.Retries-1))
	}
	r.Phase = "done"
	return 0
}
