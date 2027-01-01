package project

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"strconv"
	"strings"
	"unicode"

	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func (h *Handler) ConfigureFunctionBuilds(allow string) error {
	projects := map[string]bool{}
	for _, id := range strings.Split(allow, ",") {
		if id = strings.TrimSpace(id); id == "" {
			continue
		}
		if !h.github.offers(id) {
			return errors.New("GitHub build projects must also be enabled for GitHub linking")
		}
		projects[id] = true
	}
	h.buildProjects = projects
	return nil
}

// linkId is the decimal installation ID from the project's builds selection.
// It is only a selector: neither an installation nor a repository can be
// authorized by a value in a request.
type sourceChoice struct {
	LinkID       string `json:"linkId"`
	RepositoryID int64  `json:"repositoryId"`
	Branch       string `json:"branch"`
	RootDir      string `json:"rootDir"`
	Dockerfile   string `json:"dockerfile"`
	AutoDeploy   bool   `json:"autoDeploy"`
	// BuildMethod is empty for a Dockerfile build, as in every older record.
	BuildMethod string `json:"buildMethod,omitempty"`
}
type sourceView struct {
	sourceChoice
	Repository  string `json:"repository"`
	Paused      bool   `json:"paused"`
	BuildID     string `json:"buildId,omitempty"`
	Head        string `json:"head,omitempty"`
	SourceError string `json:"sourceError,omitempty"`
}
type buildSource struct {
	sourceView
	Revision string `json:"revision"`
	ETag     string `json:"etag,omitempty"`
	NextPoll int64  `json:"nextPoll"`
	Failures int    `json:"failures,omitempty"`
	// Manual also requests the initial head for a one-shot source. Revision
	// changes invalidate an outstanding read even on a reconnect to the same repo.
	Manual bool `json:"manual"`
}

func (s *buildSource) view() *sourceView {
	if s == nil {
		return nil
	}
	return &s.sourceView
}
func (s *buildSource) key() functionBuildSource {
	if s == nil {
		return functionBuildSource{}
	}
	return functionBuildSource{Revision: s.Revision, BuildID: s.BuildID}
}
func (s *buildSource) reset(paused bool) {
	*s = buildSource{sourceView: sourceView{sourceChoice: s.sourceChoice, Repository: s.Repository, Paused: paused}, Revision: pgdoc.NewID(), Manual: !paused}
}
func (s *buildSource) usesBuildpacks() bool {
	return s != nil && s.BuildMethod == sandbox.FunctionBuildpacksMethod
}

var errBuildpacksUnavailable = conflict("Buildpacks are not available at this location.")

func (h *Handler) checkBuildSourceOffer(ctx context.Context, p *Project, serviceID string, s *buildSource) error {
	if s.usesBuildpacks() && !h.functionBuildpacksOffered(ctx, p, serviceID) {
		return errBuildpacksUnavailable
	}
	return nil
}

func validSourcePath(p string) bool {
	return len(p) <= 512 && p != "." && fs.ValidPath(p) && !strings.Contains(p, `\`) && strings.IndexFunc(p, unicode.IsControl) < 0
}
func validSourceBranch(b string) bool {
	if len(b) > 255 || !validSourcePath(b) || strings.HasPrefix(b, "-") || strings.ContainsAny(b, " ~^:?*[") || strings.Contains(b, "..") || strings.Contains(b, "@{") || strings.HasSuffix(b, ".") || b == "@" || b == "HEAD" {
		return false
	}
	for _, part := range strings.Split(b, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}
func (h *Handler) sourceRequest(fn *functionDoc, given map[string]json.RawMessage) (*buildSource, error) {
	raw, chosen := given["source"]
	if chosen && string(raw) == "null" {
		if fn.Image == "" && fn.SourceBuild != nil && given["image"] == nil {
			return nil, httpx.BadRequest("source: give an image, or delete the function")
		}
		return nil, nil
	}
	if !chosen && fn.SourceBuild == nil {
		return nil, nil
	}
	var fields map[string]json.RawMessage
	var fieldsErr error
	if chosen {
		fieldsErr = json.Unmarshal(raw, &fields)
		if fields["buildMethod"] == nil && !h.buildProjects[fn.ProjectID] {
			return nil, httpx.BadRequest("source: functions built from a repository are not offered here: name an image")
		}
	}
	if given["image"] != nil || given["registryAuth"] != nil || given["imageFollow"] != nil || fn.ImageFollow != nil {
		return nil, httpx.BadRequest("source: disconnect the source before choosing an image, registry credentials or a followed tag; stop following before choosing a source")
	}
	if !chosen {
		return fn.SourceBuild, nil
	}
	var c sourceChoice
	if fieldsErr != nil || json.Unmarshal(raw, &c) != nil || checkKeys(raw, fields, []string{"linkId", "repositoryId", "branch", "rootDir", "dockerfile", "autoDeploy", "buildMethod"}) != nil || fields["domains"] != nil {
		return nil, httpx.BadRequest("source: invalid fields")
	}
	for _, v := range fields {
		if string(v) == "null" {
			return nil, httpx.BadRequest("source: fields cannot be null")
		}
	}
	if _, explicit := fields["buildMethod"]; explicit {
		if c.BuildMethod != sandbox.FunctionBuildpacksMethod {
			return nil, httpx.BadRequest("source: buildMethod must be buildpacks when specified")
		}
		if _, given := fields["dockerfile"]; given {
			return nil, httpx.BadRequest("source: omit dockerfile when using Buildpacks")
		}
	} else {
		c.Dockerfile = cmp.Or(c.Dockerfile, "Dockerfile")
	}
	id, err := strconv.ParseInt(c.LinkID, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != c.LinkID || c.RepositoryID <= 0 || !validSourceBranch(c.Branch) || (c.RootDir != "" && !validSourcePath(c.RootDir)) || (c.Dockerfile != "" && !validSourcePath(c.Dockerfile)) {
		return nil, httpx.BadRequest("source: select a connected repository, branch and relative paths")
	}
	s := &buildSource{sourceView: sourceView{sourceChoice: c}}
	s.reset(false)
	return s, nil
}
func (s *buildSource) selection(sel githubapp.Selection) (int64, githubapp.Repository, bool) {
	for _, inst := range sel.Installations {
		if strconv.FormatInt(inst.ID, 10) != s.LinkID {
			continue
		}
		for _, r := range inst.Repositories {
			if r.ID == s.RepositoryID && r.FullName != "" && (s.Repository == "" || s.Repository == r.FullName) {
				return inst.ID, r, true
			}
		}
	}
	return 0, githubapp.Repository{}, false
}
func (h *Handler) bindSource(ctx context.Context, fn *functionDoc, s *buildSource) error {
	return h.ghStep(ctx, fn.ProjectID, rbac.ProjectCloudResourceManage, func(tc context.Context, step ghStep) error {
		if err := h.checkBuildSourceOffer(tc, step.project, fn.ServiceID, s); err != nil {
			return err
		}
		sel, err := step.grant(tc, h.policy)
		if err != nil {
			return err
		}
		_, repo, ok := s.selection(sel)
		if !ok {
			return httpx.BadRequest("source: repository not connected")
		}
		s.Repository = repo.FullName
		return nil
	})
}

// Re-read after the quota lock. In particular an image-only PATCH must not
// cross a source switch, or a settings PATCH overwrite a first rollout.
func (h *Handler) checkSourceUpdate(tc context.Context, fn *functionDoc, chosen bool) error {
	var cur functionDoc
	if found, err := h.fns.GetForUpdate(tc, fn.ID, &cur); err != nil || !found {
		return cmp.Or(err, function.ErrNotFound)
	}
	if cur.SourceBuild.key().Revision != fn.SourceBuild.key().Revision {
		return errFunctionBusy
	}
	if chosen && cur.ImageFollow.revision() != fn.ImageFollow.revision() {
		return errFunctionBusy
	}
	if chosen || fn.Image == "" {
		if cur.DeployingID != "" || cur.CurrentDeploymentID != fn.CurrentDeploymentID || !sameSnapshot(cur.Snapshot, fn.Snapshot) {
			return errFunctionBusy
		}
	}
	if chosen && cur.SourceBuild != nil {
		return h.supersedeBuilds(tc, fn.ID)
	}
	return nil
}

// Called under the registration and project locks, in the grant replacement
// transaction. Re-selecting an old repo must not revive a previous build.
func (h *Handler) refreshBuildSources(ctx context.Context, project string, sel githubapp.Selection) error {
	if h.fns == nil {
		return nil
	}
	var rows []functionDoc
	if err := h.fns.Find(ctx, pgdoc.M{"projectId": project, "sourceBuild.revision": pgdoc.M{"$exists": true}}, &rows, pgdoc.Sort(pgdoc.Asc("_id"))); err != nil {
		return err
	}
	for _, row := range rows {
		var fn functionDoc
		found, err := h.fns.GetForUpdate(ctx, row.ID, &fn)
		if err != nil {
			return err
		}
		s := fn.SourceBuild
		if !found || s == nil {
			continue
		}
		// A reconnect lifts a lost grant, not a rollback pause. A one-shot
		// source with a completed request must not become automatic either.
		rebuild := s.AutoDeploy || s.Manual || s.SourceError != ""
		s.reset(s.Paused && s.SourceError == "")
		s.Manual = !s.Paused && rebuild
		if _, _, ok := s.selection(sel); !ok {
			s.SourceError = "repository no longer connected"
			s.Paused = true
			s.Manual = false
		}
		if err := h.supersedeBuilds(ctx, fn.ID); err != nil {
			return err
		}
		if _, err := h.fns.SetByID(ctx, fn.ID, pgdoc.M{"sourceBuild": s}, nil); err != nil {
			return err
		}
	}
	return nil
}
