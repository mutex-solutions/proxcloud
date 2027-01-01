package project

import (
	"context"
	"strconv"

	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// A project can select repos from several installations. Remove only the one
// GitHub positively reported missing/suspended, and only from the same grant.
func withoutBuildInstallation(sel githubapp.Selection, observed, current string, installation int64) (githubapp.Selection, bool) {
	if installation <= 0 || observed == "" || current != observed {
		return sel, false
	}
	next := sel
	next.Installations = make([]githubapp.Installation, 0, len(sel.Installations))
	for _, item := range sel.Installations {
		if item.ID != installation {
			next.Installations = append(next.Installations, item)
		}
	}
	return next, len(next.Installations) != len(sel.Installations)
}

func (s *buildSource) pauseUnavailableInstallation(link string) bool {
	if s == nil || s.LinkID != link {
		return false
	}
	s.reset(true)
	s.SourceError = "GitHub installation unavailable; reconnect GitHub"
	return true
}

// A one-shot source does not poll again. Handle the token-mint result at
// dispatch as well as at poll; neither a transport error nor a stale reply
// invalidates an installation. Never rely on a function still having the
// same head: a newer head on the same grant does not restore authority.
func (h *Handler) dropBuildInstallation(ctx context.Context, project, observed string, installation int64) error {
	return h.withBuildApp(ctx, project, "", func(tc context.Context, step ghStep) error {
		store := step.g.db.C(step.g.grants)
		var row ghGrant
		ok, err := store.GetForUpdate(tc, project, &row)
		if err != nil || !ok || row.Generation != step.scope.Generation {
			return err
		}
		scope := step.scope
		scope.Subject = row.LinkedBy
		aad := step.g.aad("grant", scope, "")
		sel, err := step.g.open(row.Choices, aad)
		if err != nil {
			return err
		}
		next, changed := withoutBuildInstallation(sel, observed, row.stamp(), installation)
		if !changed {
			return nil
		}
		row.Revision = observed
		row.Choices, err = step.g.seal(next, aad)
		if err != nil {
			return err
		}
		if _, err = store.Replace(tc, project, &row); err != nil {
			return err
		}
		link := strconv.FormatInt(installation, 10)
		var rows []functionDoc
		if err = h.fns.Find(tc, pgdoc.M{"projectId": project, "sourceBuild.linkId": link}, &rows, pgdoc.Sort(pgdoc.Asc("_id"))); err != nil {
			return err
		}
		for i := range rows {
			var fn functionDoc
			found, err := h.fns.GetForUpdate(tc, rows[i].ID, &fn)
			if err != nil {
				return err
			}
			if !found || fn.ProjectID != project || !fn.SourceBuild.pauseUnavailableInstallation(link) {
				continue
			}
			if err = h.supersedeBuilds(tc, fn.ID); err != nil {
				return err
			}
			if _, err = h.fns.SetByID(tc, fn.ID, pgdoc.M{"sourceBuild": fn.SourceBuild}, nil); err != nil {
				return err
			}
		}
		return nil
	})
}
