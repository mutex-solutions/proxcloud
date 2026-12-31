package project

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

const registryUsageInterval = 5 * time.Minute // scheduler.RegistryUsageSpec

// The one non-tag row per registry in registry_tags, keyed by @<service>.
// Seen acknowledges a committed batch. SupportedAt expires after two missed polls.
// After is the last repository visited. A nonempty Through means the read
// stopped inside that repository, at this tag or digest.
type registryCursor struct {
	Seen        string    `json:"seen"`
	SupportedAt time.Time `json:"supportedAt"`
	PullsSince  time.Time `json:"pullsSince"`
	NextScan    time.Time `json:"nextScan"`
	ScanStart   time.Time `json:"scanStart,omitzero"` // one first-seen group across checkpoints and polls
	After       string    `json:"after,omitempty"`
	Through     string    `json:"through,omitempty"`
}

type registryNote struct {
	Repository string `json:"repository"`
	Tag        string `json:"tag,omitempty"` // absent on a pull by tag or digest
	Digest     string `json:"digest"`
}

type registryBatch struct {
	Seen  string         `json:"seen"`
	Over  bool           `json:"over"`
	Notes []registryNote `json:"notes"`
}

var registrySeen = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}\.[1-9][0-9]{0,19}$`)

func (o *ociRegistry) activity(ctx context.Context, ack string) (registryBatch, error) {
	var batch registryBatch
	// The front holds up to 100,000 notes, each with a 255-byte repository,
	// a 128-byte tag and a digest of at most 255 bytes. More than the usual 8 MiB.
	_, err := o.getJSONLimit(ctx, "/activity?ack="+url.QueryEscape(ack), "", &batch, 70<<20)
	if err == nil && (!registrySeen.MatchString(batch.Seen) || len(batch.Notes) > 100_000) {
		err = errors.New("invalid registry activity batch")
	}
	return batch, err
}

// Run last under the usage job's lock. Neither a slow inventory nor a failed
// poll can delay a measurement (including that of another registry) or a cleanup.
func (h *Handler) syncRegistryActivity(ctx context.Context, services []externalservice.ExternalService) {
	// Bound all optional work together and leave time to release the job lock.
	budget := registryReadTimeout
	if end, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(end)-time.Second)
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	var registries, scans []*externalservice.ExternalService
	for i := range services {
		// Nobody answers for a registry whose data a Remove deleted.
		if _, gone := services[i].DataGoneSince(); services[i].IsRegistry() && !gone {
			registries = append(registries, &services[i])
		}
	}
	if len(registries) == 0 {
		return
	}
	// Reserve a share for every remaining registry. Rotate the first one so
	// unused time and a missed deadline don't always fall to the same site.
	end, _ := ctx.Deadline()
	first := int(time.Now().UnixNano()/int64(registryUsageInterval)) % len(registries)
	for i := range registries {
		if ctx.Err() != nil {
			return
		}
		es := registries[(first+i)%len(registries)]
		poll, stop := context.WithTimeout(ctx, time.Until(end)/time.Duration(len(registries)-i))
		scan, err := h.pollRegistry(poll, es)
		stop()
		if err != nil {
			slog.Warn("registry activity: poll", "serviceId", es.ID, "err", err)
		} else if scan {
			scans = append(scans, es)
		}
	}
	for i, es := range scans {
		if ctx.Err() != nil {
			return
		}
		scan, stop := context.WithTimeout(ctx, time.Until(end)/time.Duration(len(scans)-i))
		err := h.scanRegistry(scan, es)
		stop()
		if err != nil {
			slog.Warn("registry activity: inventory", "serviceId", es.ID, "err", err)
		}
	}
}

func (h *Handler) pollRegistry(ctx context.Context, es *externalservice.ExternalService) (bool, error) {
	reg, _, err := h.registryClient(es)
	if err != nil {
		return false, err
	}
	db := h.cloud.DB()
	tags := db.C("registry_tags")
	var c registryCursor
	if _, err := tags.Get(ctx, "@"+es.ID, &c); err != nil {
		return false, err
	}
	batch, err := reg.activity(ctx, c.Seen)
	if isOCIStatus(err, http.StatusNotFound) { // older front, including a rollback
		if !c.SupportedAt.IsZero() {
			// Keep the acknowledgment so a temporary 404 cannot redate a batch.
			_, err = tags.SetByID(ctx, "@"+es.ID, nil, []string{"supportedAt"})
			return false, err
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if c.Seen == "" {
		for _, table := range []string{"registry_tags", "registry_pulls"} {
			s := db.C(table)
			if err := s.Ensure(ctx); err != nil {
				return false, err
			}
			if err := s.EnsureIndex(ctx, "repository", false, pgdoc.F("serviceId"), pgdoc.F("repository")); err != nil {
				return false, err
			}
		}
	}
	var scan bool
	err = db.WithTx(ctx, func(ctx context.Context) error {
		tx, err := db.Tx(ctx)
		if err != nil {
			return err
		}
		var now time.Time
		if err := tx.QueryRow(ctx, "SELECT now()").Scan(&now); err != nil {
			return err
		}
		if batch.Seen != c.Seen {
			start, poll, _ := strings.Cut(c.Seen, ".")
			n, err := strconv.ParseUint(poll, 10, 64)
			if batch.Over || err != nil || batch.Seen != start+"."+strconv.FormatUint(n+1, 10) {
				// A restart or missed notes break continuity for both pushes and pulls.
				c = registryCursor{PullsSince: now.UTC()}
			}
			if batch.Over {
				// A push in this batch may predate the gap. Pulls still identify the digest.
				batch.Notes = slices.DeleteFunc(batch.Notes, func(n registryNote) bool { return n.Tag != "" })
			}
			if err := storeRegistryNotes(ctx, db, es.ID, batch.Notes, nil); err != nil {
				return err
			}
			c.Seen = batch.Seen
		}
		c.SupportedAt = now.UTC()
		scan = !now.Before(c.NextScan)
		if scan && c.ScanStart.IsZero() {
			c.ScanStart = c.SupportedAt
		}
		return tags.Upsert(ctx, "@"+es.ID, c)
	})
	return scan, err
}

// Lock attached projects so a late note cannot restore rows after teardown.
// If one is busy, roll back the batch for retry rather than hold up the rest.
// Filter hot pulls before INSERT: ON CONFLICT ... WHERE alone writes a row
// lock on every conflict, even when it skips the update.
func storeRegistryNotes(ctx context.Context, db *pgdoc.DB, service string, notes []registryNote, firstSeen *time.Time) error {
	notes = slices.DeleteFunc(notes, func(n registryNote) bool {
		id, _, _ := strings.Cut(n.Repository, "/")
		return !registry.InProject(id, n.Repository) || !registryDigestRe.MatchString(n.Digest) || n.Tag != "" && !registry.ValidTag(n.Tag)
	})
	if len(notes) == 0 {
		return nil
	}
	tx, err := db.Tx(ctx)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `WITH pending AS (
		SELECT n.*, split_part(repository, '/', 1) AS project_id, $1::text || '/' || repository AS prefix
		FROM jsonb_to_recordset($2::jsonb) AS n(repository text, tag text, digest text)
		WHERE tag IS NOT NULL OR NOT EXISTS (
			SELECT 1 FROM registry_pulls WHERE id = $1 || '/' || repository || '@' || digest
			AND (doc->>'lastPulledAt')::timestamptz > now() - interval '1 hour')
	), attached AS (
		SELECT id FROM project WHERE id IN (SELECT project_id FROM pending)
		AND doc->'services' @> jsonb_build_array(jsonb_build_object('serviceId',$1::text))
		AND doc->>'status' NOT IN ($4,$5) ORDER BY id FOR SHARE NOWAIT
	), images AS (
		SELECT tag, prefix, digest, jsonb_build_object('serviceId',$1::text,'projectId',project_id,
			'repository',repository,'digest',digest) AS image
		FROM pending JOIN attached ON project_id = attached.id
	), pushes AS (
		INSERT INTO registry_tags (id, doc)
		SELECT prefix || ':' || tag, image || jsonb_build_object('tag',tag,
			'pushedAt',coalesce($3::timestamptz,now()),'firstSeen',$3 IS NOT NULL)
		FROM images WHERE tag IS NOT NULL
		ON CONFLICT (id) DO UPDATE SET doc = excluded.doc
		WHERE $3 IS NULL OR registry_tags.doc->>'digest' <> excluded.doc->>'digest'
			OR registry_tags.doc->>'removed' = 'true'
	)
	INSERT INTO registry_pulls (id, doc)
	SELECT prefix || '@' || digest, image || jsonb_build_object('lastPulledAt',now()) FROM images WHERE tag IS NULL
	ON CONFLICT (id) DO UPDATE SET doc = excluded.doc`, service, notes, firstSeen, StatusDeleteInProgress, StatusDeleted)
	return err
}

// Check names daily. Only unknown tags and old pulls with no matching tag
// need a HEAD: an untagged image (including an index part) can still exist.
// Once such an image is gone, what was attached to it goes too.
func (h *Handler) scanRegistry(ctx context.Context, es *externalservice.ExternalService) error {
	db := h.cloud.DB()
	tags := db.C("registry_tags")
	var c registryCursor
	if found, err := tags.Get(ctx, "@"+es.ID, &c); err != nil || !found {
		return err
	}
	reg, _, err := h.registryClient(es, registryAccess("", "pull"))
	if err != nil {
		return err
	}
	repos, err := reg.repos(ctx, "")
	if err != nil {
		return err
	}
	cutoff := c.SupportedAt.Add(-24 * time.Hour)
	pulls := db.C("registry_pulls")
	slices.Sort(repos)
	for _, repo := range repos {
		id, _, _ := strings.Cut(repo, "/")
		if repo < c.After || repo == c.After && c.Through == "" || !registry.InProject(id, repo) {
			continue
		}
		reg, _, err := h.registryClient(es, registryAccess(repo, "pull", "delete"))
		if err != nil {
			return err
		}
		filter := pgdoc.M{"serviceId": es.ID, "repository": repo}
		names, err := reg.tagNames(ctx, repo)
		if err != nil && !isOCIStatus(err, http.StatusNotFound) {
			return err
		}
		// After a gap recheck old tags, not the pushes just reported by the front.
		if c.NextScan.IsZero() {
			filter["pushedAt"] = pgdoc.M{"$gte": c.PullsSince}
		}
		// A removed name in the live list is a new push, even if the
		// digest is unchanged and the front lost its note on restart.
		filter["removed"] = pgdoc.M{"$ne": true}
		var known []struct{ Tag, Digest string }
		if err := tags.Find(ctx, filter, &known); err != nil {
			return err
		}
		delete(filter, "removed")
		delete(filter, "pushedAt")
		byTag := make(map[string]string, len(known))
		for _, t := range known {
			byTag[t.Tag] = t.Digest
		}
		named := make(map[string]bool)
		var refs []string
		for _, name := range names {
			if digest := byTag[name]; digest != "" {
				named[digest] = true
			} else {
				refs = append(refs, name)
			}
		}
		filter["lastPulledAt"] = pgdoc.M{"$lte": cutoff}
		old, err := pulls.Distinct(ctx, "digest", filter)
		if err != nil {
			return err
		}
		delete(filter, "lastPulledAt")
		for _, digest := range old {
			if !named[digest] && registryDigestRe.MatchString(digest) {
				refs = append(refs, digest)
			}
		}
		if repo == c.After {
			refs = slices.DeleteFunc(refs, func(ref string) bool { return ref <= c.Through })
		}
		slices.Sort(refs)
		live := sync.OnceValues(func() ([]registryTag, error) { return reg.tagged(ctx, repo) })
		// Keep progress on a slow volume without holding locks during HEADs.
		for {
			n := min(250, len(refs))
			found, err := reg.manifestDigests(ctx, repo, refs[:n])
			if err != nil {
				return err
			}
			var notes []registryNote
			for i, digest := range found {
				ref := refs[i]
				if strings.Contains(ref, ":") { // only digests contain a colon
					if digest != "" {
						continue
					}
					// The record is the only trace of the image: it goes last, and one by one, so that a slow run gets on.
					if err := reg.removeReferrers(ctx, repo, ref, live); ctx.Err() != nil {
						return ctx.Err()
					} else if err != nil {
						slog.Warn("registry activity: what was attached to an image that is gone is left to the next inventory", "repository", repo, "digest", ref, "err", err)
						continue
					}
					if _, err := pulls.DeleteByID(ctx, es.ID+"/"+repo+"@"+ref); err != nil {
						return err
					}
				} else if digest != "" {
					notes = append(notes, registryNote{repo, ref, digest})
				}
			}
			c.After, c.Through = repo, ""
			if n < len(refs) {
				c.Through = refs[n-1]
			}
			if err := db.WithTx(ctx, func(ctx context.Context) error {
				if err := storeRegistryNotes(ctx, db, es.ID, notes, &c.ScanStart); err != nil {
					return err
				}
				if c.Through == "" {
					filter["pushedAt"] = pgdoc.M{"$lte": cutoff}
					filter["tag"] = pgdoc.M{"$nin": names}
					if _, err := tags.DeleteMany(ctx, filter); err != nil {
						return err
					}
				}
				return tags.Upsert(ctx, "@"+es.ID, c)
			}); err != nil {
				return err
			}
			if c.Through == "" {
				break
			}
			refs = refs[n:]
		}
	}
	for store, date := range map[*pgdoc.Store]string{tags: "pushedAt", pulls: "lastPulledAt"} {
		if _, err := store.DeleteMany(ctx, pgdoc.M{"serviceId": es.ID, "repository": pgdoc.M{"$nin": repos}, date: pgdoc.M{"$lte": cutoff}}); err != nil {
			return err
		}
	}
	_, err = db.Pool.Exec(ctx, `UPDATE registry_tags SET doc=(doc-'after'-'through'-'scanStart') || jsonb_build_object('nextScan',now()+interval '24 hours') WHERE id=$1`, "@"+es.ID)
	return err
}

// Only join dates to the live tag list, never serve the poll as an inventory.
// A tag can already name another digest before its push reaches the portal.
type registryTagDates struct {
	PushedAt     *time.Time `json:"pushedAt,omitempty"`
	FirstSeen    bool       `json:"firstSeen,omitempty"`
	LastPulledAt *time.Time `json:"lastPulledAt,omitempty"`
	PullsSince   *time.Time `json:"pullsSince,omitempty"`
}

type registryDates struct {
	since *time.Time
	tags  map[registryTag]registryTagDates
	pulls map[string]time.Time
}

func (h *Handler) registryDates(ctx context.Context, service, repo string) (registryDates, error) {
	// Optional dates must not use up the live tag list's request timeout.
	ctx, cancel := context.WithTimeout(ctx, registryPingTimeout)
	defer cancel()
	db := h.cloud.DB()
	var c registryCursor
	if _, err := db.C("registry_tags").Get(ctx, "@"+service, &c); err != nil || c.SupportedAt.IsZero() {
		return registryDates{}, err
	}
	var now time.Time // same clock as the poll, even on a different portal replica
	if err := db.Pool.QueryRow(ctx, "SELECT now()").Scan(&now); err != nil || now.Sub(c.SupportedAt) > 2*registryUsageInterval {
		return registryDates{}, err
	}
	dates := registryDates{since: &c.PullsSince}
	filter := pgdoc.M{"serviceId": service, "repository": repo}
	var tags []struct {
		Tag, Digest string
		registryTagDates
	}
	var pulls []struct {
		Digest       string
		LastPulledAt time.Time
	}
	if err := db.C("registry_tags").Find(ctx, filter, &tags); err != nil {
		return registryDates{}, err
	}
	if err := db.C("registry_pulls").Find(ctx, filter, &pulls); err != nil {
		return registryDates{}, err
	}
	dates.tags = make(map[registryTag]registryTagDates, len(tags))
	for _, t := range tags {
		// A tag can be pushed again with the same digest during a gap.
		// Keep the digest match for pulls, but don't claim the old push.
		if !t.FirstSeen && t.PushedAt != nil && t.PushedAt.Before(c.PullsSince) {
			t.PushedAt = nil
		}
		dates.tags[registryTag{t.Tag, t.Digest}] = t.registryTagDates
	}
	dates.pulls = make(map[string]time.Time, len(pulls))
	for _, p := range pulls {
		dates.pulls[p.Digest] = p.LastPulledAt
	}
	return dates, nil
}

func (d *registryDates) of(tag registryTag, im registryImage) registryTagDates {
	v, matched := d.tags[tag]
	v.PullsSince = d.since
	if !matched || im.partial { // a part beyond registryMaxParts could have a newer pull
		return v
	}
	for _, digest := range im.digests {
		if at, ok := d.pulls[digest]; ok && (v.LastPulledAt == nil || at.After(*v.LastPulledAt)) {
			v.LastPulledAt = &at
		}
	}
	return v
}
