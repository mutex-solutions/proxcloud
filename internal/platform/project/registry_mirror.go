package project

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type mirrorView struct {
	Host      string     `json:"host"`
	Username  string     `json:"username,omitempty"`
	UpdatedAt time.Time  `json:"updatedAt"`
	State     string     `json:"state"`
	CheckedAt *time.Time `json:"checkedAt,omitempty"`
	Last429   *time.Time `json:"last429,omitempty"`
	RetryAt   *time.Time `json:"retryAt,omitempty"`
	Limit     string     `json:"limit,omitempty"`
	Remaining string     `json:"remaining,omitempty"`
}

type registryMirror struct {
	mirrorView
	DrainUntil *time.Time `json:"drainUntil,omitempty"`
	ProjectID  string     `json:"projectId"`
	ServiceID  string     `json:"serviceId"`
	Version    string     `json:"version"`
	Login      *fnSecret  `json:"login,omitempty"`
}

func (m registryMirror) key() string { return m.ServiceID + "/" + m.ProjectID + "/" + m.Host }
func (m registryMirror) aad() []byte { return []byte("registry-mirror/" + m.key() + "/" + m.Version) }

func projectMirrors(ctx context.Context, db *pgdoc.DB, service, project string) ([]registryMirror, error) {
	var rows []registryMirror
	err := db.C("registry_mirrors").Find(ctx, pgdoc.M{"serviceId": service, "projectId": project}, &rows, pgdoc.Sort(pgdoc.Asc("host")))
	return rows, err
}

func (h *Handler) registryMirrors(w http.ResponseWriter, r *http.Request) {
	_, p, es, ok := h.projectRegistry(w, r, rbac.ProjectCloudResourceRead)
	if !ok {
		return
	}
	cfg, err := es.RegistryConfig()
	if err != nil {
		h.fail(w, err)
		return
	}
	rows, err := projectMirrors(r.Context(), h.cloud.DB(), es.ID, p.ID)
	if err != nil {
		h.fail(w, err)
		return
	}
	views := make([]mirrorView, 0, len(rows))
	for _, m := range rows {
		views = append(views, m.mirrorView)
	}
	httpx.OK(w, map[string]any{"settings": cfg.Mirrors, "mirrors": views})
}

type mirrorInput struct {
	TestImage string `json:"testImage"`
	Username  string `json:"username"`
	Password  string `json:"password"`
	Anonymous bool   `json:"anonymous"`
}

func (in mirrorInput) valid(host string, cfg externalservice.RegistryConfig) bool {
	if !registry.MirrorHost(host) || host == cfg.Host || !cfg.Mirrors.Allows(host, in.Anonymous) {
		return false
	}
	if in.Anonymous {
		return in.Username == "" && in.Password == ""
	}
	return in.TestImage != "" && in.Username != "" && len(in.Username) <= 256 && !strings.ContainsAny(in.Username, ":\r\n\x00") && in.Password != "" && len(in.Password) <= 8192
}

type mirrorCheck struct {
	Candidate registryMirror         `json:"candidate"`
	ProjectID string                 `json:"projectId"`
	Request   registry.MirrorRequest `json:"request"`
	ExpiresAt time.Time              `json:"expiresAt"`
}

// Keep the previous login live while the worker tests the new, sealed one.
// A check can only read its exact source tag and receives no write pass.
func (h *Handler) checkMirrorLogin(ctx context.Context, es *externalservice.ExternalService, m registryMirror, image string) error {
	source, tag, _ := strings.Cut(image, ":")
	req := registry.MirrorRequest{Repository: m.ProjectID + "/mirror/" + m.Host + "/" + source, Tag: tag, CheckID: m.Version}
	if _, _, _, ok := req.Parts(); !ok {
		return httpx.BadRequest("Enter a test image as repository:tag without a registry host")
	}
	reg, _, err := h.registryClient(es)
	if err != nil {
		return err
	}
	store := h.cloud.DB().C("registry_mirror_checks")
	check := mirrorCheck{Candidate: m, ProjectID: m.ProjectID, Request: req, ExpiresAt: time.Now().UTC().Add(time.Minute)}
	if err := store.Upsert(ctx, m.Version, check); err != nil {
		return err
	}
	defer func() {
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, _ = store.DeleteByID(clean, m.Version)
	}()
	body, _ := json.Marshal(req)
	res, err := reg.send(ctx, "POST", "/mirror/check", "", "application/json", bytes.NewReader(body))
	if err != nil {
		return registryDown(err)
	}
	res.Body.Close()
	if res.StatusCode == 403 {
		return httpx.BadRequest("The upstream refused the login or the test image cannot be pulled")
	}
	if res.StatusCode != 204 {
		return httpx.NewError(503, 503, "The mirror worker could not check this login. Try again later")
	}
	return nil
}

func (h *Handler) registryMirrorPut(w http.ResponseWriter, r *http.Request) {
	u, p, es, ok := h.projectRegistry(w, r, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	cfg, err := es.RegistryConfig()
	if err != nil {
		h.fail(w, err)
		return
	}
	host := chi.URLParam(r, "host")
	var in mirrorInput
	if json.UnmarshalRead(http.MaxBytesReader(w, r.Body, 16<<10), &in, json.RejectUnknownMembers(true)) != nil || !in.valid(host, cfg) {
		h.fail(w, httpx.BadRequest("Choose an enabled upstream and supply a read-only login or confirm anonymous pulls"))
		return
	}
	ctx, db := r.Context(), h.cloud.DB()
	now := time.Now().UTC()
	m := registryMirror{ProjectID: p.ID, ServiceID: es.ID, Version: rand.Text(), mirrorView: mirrorView{Host: host, Username: in.Username, UpdatedAt: now, State: "pending"}}
	if !in.Anonymous {
		if h.fnKeys == nil {
			h.fail(w, errNoFunctionKey)
			return
		}
		id, blob, err := h.fnKeys.Seal([]byte(in.Password), m.aad())
		if err != nil {
			h.fail(w, errNoFunctionKey)
			return
		}
		m.Login = &fnSecret{KeyID: id, Sealed: base64.StdEncoding.EncodeToString(blob), SetAt: now}
	}
	if in.TestImage != "" {
		if err := h.checkMirrorLogin(ctx, es, m, in.TestImage); err != nil {
			h.fail(w, err)
			return
		}
		m.State = "ready"
		m.CheckedAt = &now
	}
	err = h.withRegistryLock(ctx, p.ID, func() error {
		rows, err := projectMirrors(ctx, db, es.ID, p.ID)
		if err != nil {
			return err
		}
		create := !slices.ContainsFunc(rows, func(v registryMirror) bool { return v.Host == host })
		for _, row := range rows {
			if row.Host == host && row.DrainUntil != nil {
				return conflict("The mirror is still being removed")
			}
		}
		if create {
			if err := db.C("registry_lifecycle").Ensure(ctx); err != nil {
				return err
			}
			if len(rows) >= cfg.Mirrors.Max {
				return conflict("This project already has the maximum number of mirrors")
			}
			repos, err := h.projectRepositories(ctx, es, p.ID)
			if err != nil {
				return registryDown(err)
			}
			for _, repo := range repos {
				if registry.MirrorName(p.ID, repo, []string{host}) != "" {
					return conflict("An existing repository already uses this mirror name")
				}
			}
		}
		return db.WithTx(ctx, func(ctx context.Context) error {
			var current Project
			found, err := db.C("project").GetForUpdate(ctx, p.ID, &current)
			if err != nil {
				return err
			}
			if !found || !current.IsEnabled() || !current.HasService(es.ID) {
				return errNoRegistry
			}
			if create {
				settings := lifecycleSettings{ProjectID: p.ID, ServiceID: es.ID}
				if _, err := db.C("registry_lifecycle").Get(ctx, settings.key(), &settings); err != nil {
					return err
				}
				if settings.Document.Mirrors == nil {
					settings.Document.Mirrors = map[string]lifecyclePolicy{}
				}
				settings.Document.Mirrors[host] = defaultMirrorPolicy()
				if err := h.saveLifecycle(ctx, p, &settings, now); err != nil {
					return err
				}
			}
			return db.C("registry_mirrors").Upsert(ctx, m.key(), &m)
		})
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	ev := registryAudit(u, p, audit.ActionUpdate)
	ev.ResourceMetadata = map[string]any{"field": "registryMirror", "serviceId": es.ID, "host": host, "anonymous": in.Anonymous}
	h.audit.LogAsync(ev)
	httpx.OK(w, m.mirrorView)
}

func defaultMirrorPolicy() lifecyclePolicy {
	return lifecyclePolicy{Rules: []lifecycleRule{{Tags: "*", NotPulledDays: new(7)}}}
}

// A cache fill can move a tag while the portal holds its lock. Only remove
// the version we observed, and leave the underlying digest to Zot.
func (h *Handler) removeMirrorTag(ctx context.Context, service, repo string, tag registryTag, reg *ociRegistry, now time.Time) error {
	c, err := lifecycleCursor(ctx, h.cloud.DB(), service, now)
	if err != nil {
		return err
	}
	if c.Seen == "" || !registryDigestRe.MatchString(tag.digest) {
		return conflict("Wait for the registry activity report before removing a cached tag")
	}
	status, err := reg.removeLifecycleTag(ctx, repo, &lifecycleLine{Tag: tag.name, Digest: tag.digest}, c.Seen, false)
	if err != nil {
		return registryDown(err)
	}
	if status != "deleted" && status != "gone" {
		return conflict("The cached tag or registry activity changed. Refresh before deleting")
	}
	_, err = h.cloud.DB().C("registry_tags").SetFields(ctx, pgdoc.M{"_id": service + "/" + repo + ":" + tag.name, "digest": tag.digest, "pushedAt": pgdoc.M{"$lte": now}}, pgdoc.M{"removed": true}, nil)
	return err
}

// ready: cleanup may remove cached tags, as the mirror can fetch them again. A
// full quota is no failure of the source, and removing old tags frees it.
func (m registryMirror) ready(cfg externalservice.RegistryConfig) bool {
	return (m.State == "ready" || m.State == "quota reached") && cfg.Mirrors.Allows(m.Host, m.Username == "")
}

func (m *registryMirror) record(report *registry.MirrorReport, now time.Time) {
	m.CheckedAt = &now
	m.RetryAt = nil
	if report.Limit != "" {
		m.Limit, m.Remaining = report.Limit, report.Remaining
	}
	switch report.Status {
	case 200, 404:
		m.State = "ready"
	case 429:
		m.State = "limited"
		m.Last429 = &now
	case 401:
		m.State = "login refused"
	case 403:
		m.State = "quota reached"
	default:
		m.State = "unavailable"
	}
	if report.Retry.After(now) {
		m.RetryAt = &report.Retry
	}
}

// The worker is not a registry login. It can get a short pass for the one
// configured repository but neither the portal key nor an unmetered pass.
func (h *Handler) registryMirrorJob(w http.ResponseWriter, r *http.Request) {
	user, key, ok := r.BasicAuth()
	host := r.Header.Get("X-Registry-Host")
	ctx := r.Context()
	if !ok || user != "registry-mirror" || len(key) < 32 || h.esSvc == nil || h.cloud == nil {
		w.WriteHeader(401)
		return
	}
	es, err := h.esSvc.RegistryByHost(ctx, host)
	if err != nil || es == nil {
		w.WriteHeader(401)
		return
	}
	cfg, err := es.RegistryConfig()
	if err != nil || !cfg.Mirrors.Enabled || subtle.ConstantTimeCompare([]byte(key), []byte(cfg.MirrorKey)) != 1 {
		w.WriteHeader(401)
		return
	}
	var op registry.MirrorOperation
	if json.UnmarshalRead(http.MaxBytesReader(w, r.Body, 4096), &op, json.RejectUnknownMembers(true)) != nil {
		w.WriteHeader(400)
		return
	}
	project, upstream, _, ok := op.Parts()
	if !ok || upstream == host {
		w.WriteHeader(400)
		return
	}
	p, err := h.svc.GetProjectByID(ctx, project)
	if err != nil || !p.IsEnabled() || !p.HasService(es.ID) {
		w.WriteHeader(403)
		return
	}
	store := h.cloud.DB().C("registry_mirrors")
	var m registryMirror
	var found bool
	if op.CheckID != "" {
		var check mirrorCheck
		found, err = h.cloud.DB().C("registry_mirror_checks").Get(ctx, op.CheckID, &check)
		if op.Report != nil || check.Request != op.MirrorRequest || !time.Now().Before(check.ExpiresAt) {
			w.WriteHeader(403)
			return
		}
		m = check.Candidate
	} else {
		found, err = store.Get(ctx, es.ID+"/"+project+"/"+upstream, &m)
	}
	if err != nil || !found || m.DrainUntil != nil || m.ProjectID != project || m.ServiceID != es.ID || m.Host != upstream || !cfg.Mirrors.Allows(m.Host, m.Username == "") {
		w.WriteHeader(403)
		return
	}
	now := time.Now().UTC()
	if report := op.Report; report != nil {
		if report.Version != m.Version {
			w.WriteHeader(409)
			return
		}
		m.record(report, now)
		if _, err := store.SetFields(ctx, pgdoc.M{"_id": m.key(), "version": m.Version}, pgdoc.M{"state": m.State, "checkedAt": now, "last429": m.Last429, "retryAt": m.RetryAt, "limit": m.Limit, "remaining": m.Remaining}, nil); err != nil {
			w.WriteHeader(503)
			return
		}
		if report.Status == 404 && registryDigestRe.MatchString(report.CachedDigest) {
			err := h.withRegistryLock(ctx, p.ID, func() error {
				var current registryMirror
				if found, err := store.Get(ctx, m.key(), &current); err != nil || !found || m.Version != current.Version {
					return err
				}
				return h.dropCachedTag(ctx, es, p.ID, op.Repository, registryTag{op.Tag, report.CachedDigest})
			})
			if err != nil {
				w.WriteHeader(409)
				return
			}
		}
		w.WriteHeader(200)
		return
	}
	if m.State == "login refused" || m.RetryAt != nil && now.Before(*m.RetryAt) {
		w.WriteHeader(429)
		return
	}
	job := registry.MirrorJob{Username: m.Username, Version: m.Version, QuotaBytes: cfg.QuotaBytes}
	if m.Username != "" {
		if h.fnKeys == nil || m.Login == nil {
			w.WriteHeader(503)
			return
		}
		blob, err := base64.StdEncoding.DecodeString(m.Login.Sealed)
		if err != nil {
			w.WriteHeader(503)
			return
		}
		raw, err := h.fnKeys.Open(m.Login.KeyID, blob, m.aad())
		if err != nil {
			w.WriteHeader(503)
			return
		}
		job.Password = string(raw)
	}
	if op.CheckID != "" {
		registryJSON(w, 200, job)
		return
	}
	if err := h.notePushRight(ctx, p); errors.Is(err, ErrProjectDeleting) {
		w.WriteHeader(403)
		return
	} else if err != nil {
		w.WriteHeader(503)
		return
	}
	job.Pass, job.Expires, err = registry.Sign(cfg.SigningKey, registry.Claims{Subject: registry.KindMirror, Audience: cfg.Host, Access: []registry.Access{registryAccess(op.Repository, "pull", "push")}, Portal: registry.PortalClaim{Project: project, Kind: registry.KindMirror, QuotaBytes: cfg.QuotaBytes, Mirrors: []string{upstream}}}, now, nil)
	if err != nil {
		w.WriteHeader(503)
		return
	}
	registryJSON(w, 200, job)
}

// Caller holds the project registry lock. Honor all deployment/import holds
// and compare against the digest observed before the upstream request.
func (h *Handler) dropCachedTag(ctx context.Context, es *externalservice.ExternalService, project, repo string, tag registryTag) error {
	reg, cfg, err := h.registryClient(es, registryAccess(repo, "pull", "delete"))
	if err != nil {
		return err
	}
	needs, err := h.registryNeeds(ctx, cfg.Host, project)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(needs, func(n registryNeed) bool { return n.repository == repo }) {
		return conflict("A deployment or import needs this repository")
	}
	return h.removeMirrorTag(ctx, es.ID, repo, tag, reg, time.Now().UTC())
}

// Stop issuing passes first. A push that began with an earlier pass may still
// publish a tag within registryDrain, so keep the name reserved until the final sweep.
func (h *Handler) registryMirrorDelete(w http.ResponseWriter, r *http.Request) {
	u, p, es, ok := h.projectRegistry(w, r, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	host := chi.URLParam(r, "host")
	if !registry.MirrorHost(host) || r.URL.Query().Get("confirm") != host {
		h.fail(w, httpx.BadRequest("Confirm deletion of the mirror and its cached tags with the upstream hostname"))
		return
	}
	ctx := r.Context()
	store := h.cloud.DB().C("registry_mirrors")
	err := h.withRegistryLock(ctx, p.ID, func() error {
		var m registryMirror
		found, err := store.Get(ctx, es.ID+"/"+p.ID+"/"+host, &m)
		if err != nil {
			return err
		}
		if !found {
			return httpx.NotFound("Mirror not found")
		}
		if m.DrainUntil != nil {
			return nil
		}
		cfg, err := es.RegistryConfig()
		if err != nil {
			return err
		}
		needs, err := h.registryNeeds(ctx, cfg.Host, p.ID)
		if err != nil {
			return err
		}
		for _, n := range needs {
			if registry.MirrorName(p.ID, n.repository, []string{host}) != "" {
				return conflict("A deployment or import still needs this mirror")
			}
		}
		m.State = "removing"
		m.Login = nil
		m.Version = rand.Text()
		m.DrainUntil = new(time.Now().UTC().Add(registryDrain))
		return store.Upsert(ctx, m.key(), &m)
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	ev := registryAudit(u, p, audit.ActionDelete)
	ev.ResourceMetadata = map[string]any{"field": "registryMirror", "host": host, "serviceId": es.ID}
	h.audit.LogAsync(ev)
	httpx.OK(w, map[string]string{"state": "removing"})
}

func (h *Handler) finishMirrorRemovals(ctx context.Context, services []externalservice.ExternalService) {
	db := h.cloud.DB()
	now := time.Now().UTC()
	if _, err := db.C("registry_mirror_checks").DeleteMany(ctx, pgdoc.M{"expiresAt": pgdoc.M{"$lt": now}}); err != nil {
		slog.Warn("registry mirror: expire checks", "err", err)
	}
	var due []registryMirror
	if err := db.C("registry_mirrors").Find(ctx, pgdoc.M{"state": "removing", "drainUntil": pgdoc.M{"$lte": now}}, &due); err != nil {
		slog.Warn("registry mirror: list removals", "err", err)
		return
	}
	for _, m := range due {
		i := slices.IndexFunc(services, func(es externalservice.ExternalService) bool { return es.ID == m.ServiceID && es.IsRegistry() })
		if i < 0 {
			continue
		}
		es := &services[i]
		if _, gone := es.DataGoneSince(); gone {
			continue
		}
		sweep, cancel := context.WithTimeout(ctx, registryDeleteTimeout)
		err := h.withRegistryLock(sweep, m.ProjectID, func() error { return h.removeMirrorCache(sweep, es, m) })
		cancel()
		if err != nil {
			slog.Warn("registry mirror: removal paused", "projectId", m.ProjectID, "host", m.Host, "err", err)
		}
	}
}

func (h *Handler) removeMirrorCache(ctx context.Context, es *externalservice.ExternalService, m registryMirror) error {
	db := h.cloud.DB()
	store := db.C("registry_mirrors")
	var current registryMirror
	if found, err := store.Get(ctx, m.key(), &current); err != nil || !found || current.Version != m.Version || current.DrainUntil == nil || current.DrainUntil.After(time.Now()) {
		return err
	}
	p, err := h.svc.GetProjectByID(ctx, m.ProjectID)
	if err != nil || !p.HasService(es.ID) || p.Deleting() {
		return err
	}
	repos, err := h.projectRepositories(ctx, es, m.ProjectID)
	if err != nil {
		return err
	}
	for _, repo := range repos {
		if registry.MirrorName(m.ProjectID, repo, []string{m.Host}) == "" {
			continue
		}
		reg, _, err := h.registryClient(es, registryAccess(repo, "pull"))
		if err != nil {
			return err
		}
		tags, err := reg.tagged(ctx, repo)
		if isOCIStatus(err, 404) {
			continue
		}
		if err != nil {
			return err
		}
		for _, tag := range tags {
			if strings.HasPrefix(tag.name, registry.PinPrefix) {
				return conflict("A platform pin still needs this mirror")
			}
			if err := h.dropCachedTag(ctx, es, m.ProjectID, repo, tag); err != nil {
				return err
			}
		}
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		settings := lifecycleSettings{ProjectID: m.ProjectID, ServiceID: es.ID}
		if found, err := db.C("registry_lifecycle").Get(ctx, settings.key(), &settings); err != nil {
			return err
		} else if found {
			delete(settings.Document.Mirrors, m.Host)
			if err := h.saveLifecycle(ctx, p, &settings, time.Now().UTC()); err != nil {
				return err
			}
		}
		_, err := store.DeleteOne(ctx, pgdoc.M{"_id": m.key(), "version": m.Version})
		return err
	})
}
