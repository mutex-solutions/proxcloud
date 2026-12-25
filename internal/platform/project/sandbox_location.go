package project

// sandbox_location.go: which sandbox provider the sandbox things of a project belong to. A project can be on several, one
// for each location. An API key, a custom template and a snapshot carry the id of theirs (serviceId), as sandboxes and
// functions always did: a key never starts a sandbox anywhere else, and a template is found, built and deleted only there.
//
// A record without a serviceId was written before the field was there, or by an API of an older release that still ran
// beside this one. While the project has one sandbox provider it is that one's. StampSandboxRecords writes the field, at
// the start of the API, every minute, and before a project gets a further sandbox provider. On a project with several,
// such a record is nobody's until the field is written, so every use of a record writes it first (callerOn, ownerOf).

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// firstLive is the id of the first sandbox provider ("" if none), a live one before a DISABLED one: where a call of the
// older release went. A DISABLED one still counts, so that its use is refused as unavailable (503).
func firstLive(provs []*externalservice.ExternalService) string {
	if i := slices.IndexFunc(provs, func(es *externalservice.ExternalService) bool { return !es.IsDisabled() }); i >= 0 {
		return provs[i].ID
	}
	if len(provs) > 0 {
		return provs[0].ID
	}
	return ""
}

// sandboxProviders are the sandbox providers the project is on, in the order they were attached. The error is of one that
// could not be read; the others are answered all the same.
func (h *Handler) sandboxProviders(ctx context.Context, p *Project) (provs []*externalservice.ExternalService, err error) {
	for _, id := range p.ServiceIDs() {
		es, gerr := h.esSvc.Get(ctx, id)
		if gerr != nil && !errors.Is(gerr, externalservice.ErrNotFound) {
			err = errors.Join(err, gerr)
		}
		if gerr == nil && es != nil && es.IsSandbox() {
			provs = append(provs, es)
		}
	}
	return provs, err
}

// sandboxPlace is the sandbox provider that a request which makes something is for: the one it names (x-service-id or
// ?serviceId=), else the only one the project has; "" when it has none. With several and none named it is a 400. A
// DISABLED provider counts as one: otherwise the day an operator switches the first location off, the same request would
// start things in the second. One that has no cluster any more (SandboxOffSince) does not. A named service of
// another kind says nothing here. offers narrows the providers down to those that have what is asked for; nil = all.
func (h *Handler) sandboxPlace(r *http.Request, p *Project, what string, offers func(*externalservice.ExternalService) bool) (string, error) {
	named, err := namedService(r, p)
	if err != nil {
		return "", err
	}
	provs, err := h.sandboxProviders(r.Context(), p)
	if err != nil {
		return "", err
	}
	if slices.ContainsFunc(provs, func(es *externalservice.ExternalService) bool { return es.ID == named }) {
		return named, nil
	}
	var ids []string
	for _, es := range provs {
		if _, off := es.SandboxOffSince(); !off && (offers == nil || offers(es)) {
			ids = append(ids, es.ID)
		}
	}
	switch {
	case len(ids) == 1:
		return ids[0], nil
	case len(ids) > 1:
		return "", httpx.BadRequest(fmt.Sprintf("This project has %s in several locations: name the service with x-service-id or ?serviceId= (one of %s)",
			what, strings.Join(ids, ", ")))
	case offers != nil:
		return "", nil
	}
	return firstLive(provs), nil
}

// ofLocation filters the template records of the project on one sandbox provider. A record that names none is the only
// provider's; with several it is none's here (stampSeveral).
func ofLocation(projectID, serviceID string, several bool) pgdoc.M {
	if several {
		return pgdoc.M{"projectId": projectID, "serviceId": serviceID}
	}
	return pgdoc.M{"projectId": projectID, "$or": []pgdoc.M{{"serviceId": serviceID}, {"serviceId": pgdoc.M{"$exists": false}}}}
}

// callerOn is a caller of the project on one of its sandbox providers.
func (h *Handler) callerOn(ctx context.Context, u *user.User, p *Project, es *externalservice.ExternalService, ss *sandbox.Service) (*e2bCaller, error) {
	several, err := h.stampSeveral(ctx, p)
	if err != nil {
		return nil, err
	}
	return &e2bCaller{user: u, proj: p, es: es, ss: ss, several: several}, nil
}

// templates filters the template records this caller may see and change.
func (c *e2bCaller) templates() pgdoc.M { return ofLocation(c.proj.ID, c.es.ID, c.several) }

// visibleTemplates are those that count against maxTemplatesPerProject: not the ones a pause or a fork made.
func (c *e2bCaller) visibleTemplates() pgdoc.M {
	of := c.templates()
	of["internal"] = pgdoc.M{"$ne": true}
	return of
}

// callerPaused is the paused sandbox id of the caller's own location, nil when there is none.
func (h *Handler) callerPaused(ctx context.Context, c *e2bCaller, id string) *pausedSandbox {
	if p := h.loadPaused(ctx, c.proj.ID, id); p != nil && cmp.Or(p.ServiceID, c.es.ID) == c.es.ID {
		return p
	}
	return nil
}

// listLocation is the filter of a list with ?location=<id of a Proxmox provider>: the project's records without those of
// a provider that belongs to another location (elsewhere). What is left out is the other locations', and not "all but this
// one's", so that a record whose provider is disabled, or belongs to no known location, is in every list and never in
// none. Without the parameter it is all of the project's.
func (h *Handler) listLocation(r *http.Request, p *Project) (of pgdoc.M, elsewhere []string, err error) {
	of = pgdoc.M{"projectId": p.ID}
	q := r.URL.Query()
	if !q.Has("location") {
		return of, nil, nil
	}
	at, known, elsewhere := q.Get("location"), false, []string{}
	for _, id := range p.ServiceIDs() {
		es, err := h.esSvc.Get(r.Context(), id)
		if errors.Is(err, externalservice.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		its, err := h.esSvc.LocationOf(r.Context(), es)
		if err != nil {
			return nil, nil, err
		}
		known = known || its == at
		if its != "" && its != at && !es.IsDisabled() {
			elsewhere = append(elsewhere, es.ID)
		}
	}
	if at == "" || !known {
		return nil, nil, httpx.BadRequest("location must be the id of a Proxmox service of this project")
	}
	of["serviceId"] = pgdoc.M{"$nin": elsewhere}
	return of, elsewhere, nil
}

// locatedRecords are the stores whose records belong to a sandbox provider and may be from before they said so.
func (h *Handler) locatedRecords() []*pgdoc.Store {
	return slices.DeleteFunc([]*pgdoc.Store{h.sbKeys, h.sbTemplates}, func(s *pgdoc.Store) bool { return s == nil })
}

var unstamped = pgdoc.M{"serviceId": pgdoc.M{"$exists": false}}

// StampSandboxRecords writes the sandbox provider into the API keys, templates and snapshots that name none: the one a
// call with them uses today. It replaces nothing and can run at any time, any number of times.
func (h *Handler) StampSandboxRecords(ctx context.Context) error {
	projects := map[string]bool{}
	for _, s := range h.locatedRecords() {
		ids, err := s.Distinct(ctx, "projectId", unstamped)
		if err != nil {
			return err
		}
		for _, id := range ids {
			projects[id] = true
		}
	}
	var errs []error
	for id := range projects {
		p, err := h.svc.repo.FindByID(ctx, id)
		if err == nil && p != nil {
			err = h.stampProject(ctx, p)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("project %s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// stampProject is StampSandboxRecords for one project. A provider that cannot be read stops it: the answer could be wrong
// and is written only once.
func (h *Handler) stampProject(ctx context.Context, p *Project) error {
	provs, err := h.sandboxProviders(ctx, p)
	if err != nil {
		return err
	}
	return h.stamp(ctx, p.ID, provs)
}

func (h *Handler) stamp(ctx context.Context, projectID string, provs []*externalservice.ExternalService) error {
	if len(provs) == 0 {
		return nil
	}
	of := pgdoc.M{"projectId": projectID, "serviceId": unstamped["serviceId"]}
	for _, s := range h.locatedRecords() {
		if _, err := s.SetFields(ctx, of, pgdoc.M{"serviceId": firstLive(provs)}, nil); err != nil {
			return err
		}
	}
	return nil
}

// stampSeveral says whether the project has several sandbox providers. If so, it first writes the provider into the
// records that name none, so that no two of them take the same record for theirs. With one there is nothing to tell
// apart, and nothing is written.
func (h *Handler) stampSeveral(ctx context.Context, p *Project) (bool, error) {
	provs, err := h.sandboxProviders(ctx, p)
	if err != nil || len(provs) < 2 {
		return false, err
	}
	return true, h.stamp(ctx, p.ID, provs)
}

// ownerOf is the sandbox provider of a key or template that was read without one. p has to be read after the record: with
// several providers the record is read again, because the attach of the second one wrote it before p got that provider.
func (h *Handler) ownerOf(ctx context.Context, p *Project, s *pgdoc.Store, id string) (string, error) {
	several, err := h.stampSeveral(ctx, p)
	if err != nil {
		return "", err
	}
	if !several {
		provs, err := h.sandboxProviders(ctx, p)
		return firstLive(provs), err
	}
	var rec struct{ ServiceID string }
	_, err = s.Get(ctx, id, &rec)
	return rec.ServiceID, err
}
