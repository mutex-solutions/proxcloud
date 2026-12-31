package project

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/registrypins"
)

type retiredImportRepo struct {
	RegistryID string    `json:"registryId"`
	ProjectID  string    `json:"projectId"`
	Repository string    `json:"repository"`
	At         time.Time `json:"at"`
}

// A durable notice names a physical repository, not an alias. The bytes are
// still in the measured quota. No storage is removed here.
func (h *Handler) rememberRetiredImports(ctx context.Context, cfg sandbox.Config, t *sandboxTemplateDoc) error {
	if !t.ManagedImport {
		if cfg.Import.Managed {
			return h.retireBuildRepository(ctx, cfg, t)
		}
		return nil
	}
	host, _, _ := strings.Cut(cfg.TemplateRegistry, "/")
	rows := h.sbTemplates.DB().C("registry_template_retirement")
	if err := rows.Ensure(ctx); err != nil {
		return err
	}
	for _, b := range t.Builds {
		if b.Import == nil || b.Import.Registry == nil {
			continue
		}
		image := b.Image
		if importPinActive(b) && strings.HasSuffix(b.Import.Destination, ":"+b.BuildID) {
			image = b.Import.Destination // a copy with an unknown outcome can have left layers
		} else if buildPinSDKStatus(&b) != sandbox.BuildReady {
			continue
		}
		ref, err := registrypins.ParseRef(host, image)
		id := b.Import.Registry.RegistryID
		if err != nil || id == "" || ref.Project != t.ProjectID {
			return errBuildPinState
		}
		repo := ref.Repo[strings.LastIndexByte(ref.Repo, '/')+1:]
		key := id + "/" + t.ProjectID + "/" + repo
		if err := rows.Upsert(ctx, key, retiredImportRepo{id, t.ProjectID, repo, time.Now().UTC()}); err != nil {
			return err
		}
	}
	return nil
}

// Failed pushes can leave partial layers. The whole physical repository is
// retained-only only while no ready template or in-flight writer references it.
func (h *Handler) retireBuildRepository(ctx context.Context, cfg sandbox.Config, t *sandboxTemplateDoc) error {
	id := cfg.Import.RegistryID
	if id == "" || !registry.TemplateRepo(t.ProjectID, "t/"+t.ProjectID+"/"+t.ID) {
		return errBuildPinState
	}
	rows := h.sbTemplates.DB().C("registry_template_retirement")
	if err := rows.Ensure(ctx); err != nil {
		return err
	}
	return rows.Upsert(ctx, id+"/"+t.ProjectID+"/"+t.ID, retiredImportRepo{id, t.ProjectID, t.ID, time.Now().UTC()})
}

func measuredTemplateBytes(project string, used int64, shares map[string]int64, retired, live map[string]bool) (template, retained int64, err error) {
	if used < 0 {
		return 0, 0, errors.New("negative registry byte count")
	}
	for repo, bytes := range shares {
		if !registry.TemplateRepo(project, "t/"+project+"/"+repo) || bytes < 0 || bytes > used-template {
			return 0, 0, errors.New("inconsistent registry template share")
		}
		template += bytes
		if retired[repo] && !live[repo] {
			retained += bytes
		}
	}
	return template, retained, nil
}

func (h *Handler) registryTemplateUsage(ctx context.Context, host, registryID, project string, at time.Time, used int64, shares map[string]int64) (int64, int64, error) {
	if len(shares) == 0 || h.sbTemplates == nil {
		return measuredTemplateBytes(project, used, shares, nil, nil)
	}
	rows := h.sbTemplates.DB().C("registry_template_retirement")
	if err := rows.Ensure(ctx); err != nil {
		return 0, 0, err
	}
	var notices []retiredImportRepo
	if err := rows.Find(ctx, pgdoc.M{"registryId": registryID, "projectId": project}, &notices); err != nil {
		return 0, 0, err
	}
	retired := map[string]bool{}
	for _, r := range notices {
		if at.After(r.At) {
			retired[r.Repository] = true
		}
	}
	live := map[string]bool{}
	if len(retired) > 0 {
		var records []sandboxTemplateDoc
		if err := h.sbTemplates.Find(ctx, pgdoc.M{"projectId": project, "deleting": pgdoc.M{"$ne": true}}, &records); err != nil {
			return 0, 0, err
		}
		mark := func(image string) {
			if ref, err := registrypins.ParseRef(host, image); err == nil && ref.Project == project {
				live[ref.Repo[strings.LastIndexByte(ref.Repo, '/')+1:]] = true
			}
		}
		for _, t := range records {
			for _, b := range t.Builds {
				if buildPinSDKStatus(&b) == sandbox.BuildReady {
					mark(b.Image)
				}
				if buildPinActive(b) {
					mark(b.From)
					if b.Registry != nil {
						mark(b.Registry.Destination)
					}
					if b.Import != nil {
						mark(b.Import.Destination)
					}
				}
			}
		}
	}
	return measuredTemplateBytes(project, used, shares, retired, live)
}
