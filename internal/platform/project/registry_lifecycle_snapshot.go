package project

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/paging"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// An old front does not enforce conditions. Do not run on the last report of a
// registry which stopped reporting, or before the inventory after a gap is complete.
func lifecycleCursor(ctx context.Context, db *pgdoc.DB, service string, now time.Time) (registryCursor, error) {
	var c registryCursor
	_, err := db.C("registry_tags").Get(ctx, "@"+service, &c)
	if err != nil || !registrySeen.MatchString(c.Seen) || c.PullsSince.IsZero() || now.Sub(c.SupportedAt) > 2*registryUsageInterval {
		return registryCursor{}, err
	}
	return c, nil
}

// How many images a run reads at most, only to show their last pull in its history.
const lifecycleShownReads = 500

type lifecycleTagRow struct {
	Repository, Tag, Digest string
	PushedAt                time.Time
	FirstSeen, Removed      bool
}

func (t lifecycleTagRow) tag(since time.Time) lifecycleTag {
	v := lifecycleTag{registryTag: registryTag{t.Tag, t.Digest}}
	switch {
	case t.PushedAt.IsZero():
	case t.PushedAt.Before(since):
		// An identical push may have been lost in the gap. The inventory
		// confirmed this digest again, not the date of its old push.
		v.firstSeenAt = since
	case t.FirstSeen:
		v.firstSeenAt = t.PushedAt
	default:
		v.pushedAt = t.PushedAt
	}
	return v
}

func (p lifecyclePlan) page(page paging.Params) []lifecycleRemoval {
	start := min(int64(len(p.remove)), page.Offset)
	return p.remove[start:min(int64(len(p.remove)), start+int64(page.Limit))]
}

func (h *Handler) planLifecycle(ctx context.Context, p *Project, es *externalservice.ExternalService, doc registryLifecycle, preview *paging.Params) (lifecyclePlan, time.Time, error) {
	db := h.cloud.DB()
	now, err := lifecycleClock(ctx, db)
	if err != nil {
		return lifecyclePlan{}, time.Time{}, err
	}
	c, err := lifecycleCursor(ctx, db, es.ID, now)
	if err != nil {
		return lifecyclePlan{}, time.Time{}, err
	}
	if c.Seen == "" || c.NextScan.IsZero() {
		return lifecyclePlan{}, time.Time{}, httpx.NewError(503, 503, "Waiting for the registry to report activity and finish its first inventory")
	}
	s := lifecycleSnapshot{project: p, now: now, historySince: c.PullsSince, repositories: map[string]lifecycleRepository{}}
	filter := pgdoc.M{"projectId": p.ID, "serviceId": es.ID}
	var tags []lifecycleTagRow
	if err := db.C("registry_tags").Find(ctx, filter, &tags); err != nil {
		return lifecyclePlan{}, time.Time{}, err
	}
	for _, row := range tags {
		if row.Removed {
			continue
		}
		repo := s.repositories[row.Repository]
		if repo.images == nil {
			repo.images, repo.pulls = map[string]registryImage{}, map[string]time.Time{}
		}
		repo.tags = append(repo.tags, row.tag(c.PullsSince))
		s.repositories[row.Repository] = repo
	}
	var pulls []struct {
		Repository, Digest string
		LastPulledAt       time.Time
	}
	if err := db.C("registry_pulls").Find(ctx, filter, &pulls); err != nil {
		return lifecyclePlan{}, time.Time{}, err
	}
	for _, row := range pulls {
		if repo, ok := s.repositories[row.Repository]; ok {
			repo.pulls[row.Digest] = row.LastPulledAt
		}
	}
	cfg, err := es.RegistryConfig()
	if err != nil {
		return lifecyclePlan{}, time.Time{}, err
	}
	if err := h.withRegistryLock(ctx, p.ID, func() error {
		s.needs, err = h.registryNeeds(ctx, cfg.Host, p.ID)
		return err
	}); err != nil {
		return lifecyclePlan{}, time.Time{}, err
	}
	mirrors, err := projectMirrors(ctx, db, es.ID, p.ID)
	if err != nil {
		return lifecyclePlan{}, time.Time{}, err
	}
	for repo, r := range s.repositories {
		name := strings.TrimPrefix(repo, p.ID+"/")
		for _, m := range mirrors {
			if registry.MirrorName(p.ID, repo, []string{m.Host}) != "" {
				r.mirrorID, r.mirrorReady = m.Host, m.ready(cfg)
				s.repositories[repo] = r
				break
			}
		}
		if r.mirrorID != "" && !r.mirrorReady {
			continue
		}
		policy, _ := doc.policy(name, r.mirrorID)
		if !registry.InProject(p.ID, repo) || strings.HasPrefix(name+"/", registry.FunctionsPath) || len(policy.Rules) == 0 {
			continue
		}
		// A push note can arrive after the button removed its tag. Count
		// only names still in the registry, with one list, not a HEAD per tag.
		if slices.ContainsFunc(policy.Rules, func(rule lifecycleRule) bool { return rule.KeepNewest != nil }) {
			reg, _, err := h.registryClient(es, registryAccess(repo, "pull"))
			if err != nil {
				return lifecyclePlan{}, time.Time{}, err
			}
			names, err := reg.tagNames(ctx, repo)
			if err != nil && !isOCIStatus(err, http.StatusNotFound) {
				return lifecyclePlan{}, time.Time{}, registryDown(err)
			}
			live := make(map[string]bool, len(names))
			for _, name := range names {
				live[name] = true
			}
			r.tags = slices.DeleteFunc(r.tags, func(t lifecycleTag) bool { return !live[t.name] })
			s.repositories[repo] = r
		}
		needsParts := slices.ContainsFunc(s.needs, func(n registryNeed) bool { return n.repository == repo && n.digest != "" })
		var read []string
		for _, t := range r.tags {
			if !registryDigestRe.MatchString(t.digest) {
				continue
			}
			if im, ok := h.regImages.get(t.digest); ok {
				r.images[t.digest] = im
				continue
			}
			r.images[t.digest] = registryImage{digests: []string{t.digest}}
			i := slices.IndexFunc(policy.Rules, func(rule lifecycleRule) bool { return lifecycleMatch(rule.Tags, t.name) })
			if needsParts || i >= 0 && policy.Rules[i].NotPulledDays != nil && now.Sub(t.date()) >= time.Duration(*policy.Rules[i].NotPulledDays)*24*time.Hour {
				read = append(read, t.digest)
			}
		}
		if err := h.readLifecycleImages(ctx, es, repo, r, read); err != nil {
			return lifecyclePlan{}, time.Time{}, err
		}
	}
	plan, err := doc.decide(s)
	if err != nil {
		return plan, s.historySince, err
	}
	// History and preview show the newest pull of any part, even for age
	// and count rules. A preview only needs the displayed page.
	lines := plan.remove
	if preview != nil {
		lines = plan.page(*preview)
	}
	missing := map[string][]string{}
	for _, l := range lines {
		r := s.repositories[l.repository]
		if im := r.images[l.digest]; im.size == nil && !im.partial && len(r.pulls) != 0 {
			missing[l.repository] = append(missing[l.repository], l.digest)
		}
	}
	left := lifecycleShownReads
	for repo, read := range missing {
		if preview == nil { // nothing is decided by these reads: they may neither hold up nor end a run
			read = read[:min(len(read), left)]
			left -= len(read)
		}
		if err := h.readLifecycleImages(ctx, es, repo, s.repositories[repo], read); err != nil && preview != nil {
			return lifecyclePlan{}, time.Time{}, err
		}
	}
	for i, l := range lines {
		r := s.repositories[l.repository]
		lines[i].lastPulledAt, _ = r.lastPull(r.images[l.digest])
	}
	return plan, s.historySince, nil
}

func (h *Handler) readLifecycleImages(ctx context.Context, es *externalservice.ExternalService, repo string, r lifecycleRepository, read []string) error {
	if len(read) == 0 {
		return nil
	}
	slices.Sort(read)
	read = slices.Compact(read)
	images := make([]registryImage, len(read))
	g, work := errgroup.WithContext(ctx)
	g.SetLimit(registryAtOnce)
	for i, digest := range read {
		if work.Err() != nil {
			break
		}
		g.Go(func() error {
			reg, _, err := h.registryClient(es, registryAccess(repo, "pull"))
			if err != nil {
				return err
			}
			im, err := h.registryImage(work, reg, repo, digest)
			if err != nil && !isOCIStatus(err, http.StatusNotFound) {
				return registryDown(err)
			}
			// An upstream index deliberately includes platforms the mirror
			// never downloaded. All locally readable parts still count.
			im.partial = im.partial || im.size == nil && (r.mirrorID == "" || len(im.digests) == 0)
			images[i] = im
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	for i, digest := range read {
		r.images[digest] = images[i]
	}
	return nil
}
