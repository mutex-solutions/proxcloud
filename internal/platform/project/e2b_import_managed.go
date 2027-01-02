package project

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/sandboxproxy"
)

type templateAccess int

const (
	templatePull templateAccess = iota
	templateImportAccess
	templateBuildAccess
)

// managedTemplateRegistry checks the complete binding. Pulls need the binding
// but not new-work admission; turning imports off must not break cold starts.
func (h *Handler) managedTemplateRegistry(ctx context.Context, p *Project, sb *externalservice.ExternalService, cfg sandbox.Config, access templateAccess) (*externalservice.ExternalService, error) {
	denied := registryDenied("This project needs both the sandbox and its paired registry in this location")
	installation := sb.OwningInstallation()
	if installation == "" || !cfg.Shared || cfg.Import.RegistryID == "" || h.regTokens == nil || !p.HasService(sb.ID) || !p.HasService(cfg.Import.RegistryID) {
		return nil, denied
	}
	es, err := h.esSvc.Get(ctx, cfg.Import.RegistryID)
	if err != nil {
		return nil, err
	}
	data, _ := es.Config["registry"].(map[string]any)
	if !es.IsRegistry() || es.OwningInstallation() != installation || data["templateSandboxId"] != sb.ID || data["host"] != strings.TrimSuffix(cfg.TemplateRegistry, "/t") || p.ServiceRegion(sb.ID) != p.ServiceRegion(es.ID) {
		return nil, denied
	}
	where := pgdoc.M{"_id": installation, "status.providers.sandbox": sb.ID, "status.providers.registry": es.ID}
	if access != templatePull {
		if es.IsDisabled() || sb.SandboxImportProblem() != "" {
			return nil, denied
		}
		where["status.sandbox.imports.worker"] = cfg.Import.WorkerImage
		if access == templateBuildAccess {
			where["spec.sandbox.templates.builds.enabled"], where["status.sandbox.imports.buildsReady"] = true, true
		} else {
			where["spec.sandbox.templates.imports.enabled"], where["status.sandbox.imports.ready"] = true, true
		}
	}
	ok, err := h.regTokens.DB().C("platformInstallation").Exists(ctx, where)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, denied
	}
	return es, nil
}

func (h *Handler) managedImportAdmission(ctx context.Context, c *e2bCaller) (*externalservice.ExternalService, *templateReason) {
	if c.user == nil || c.readOnly || !c.user.ServiceAccount && h.policy.RequireProjectPermission(ctx, c.user.Sub, c.proj, rbac.ProjectCloudResourceRead) != nil {
		return nil, &templateReason{"registry_read", "Imports require permission to read the project's registry."}
	}
	es, err := h.managedTemplateRegistry(ctx, c.proj, c.es, c.ss.Config(), templateImportAccess)
	if err != nil {
		return nil, &templateReason{"managed_import_closed", errManagedImportClosed.Error()}
	}
	return es, nil
}

func registryDockerAuth(host, name, secret string) []byte {
	config, _ := json.Marshal(map[string]any{"auths": map[string]any{host: map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte(name + ":" + secret))}}})
	return config
}

func managedTemplatePull(es *externalservice.ExternalService, project string) ([]byte, error) {
	cfg, err := es.RegistryConfig()
	if err != nil {
		return nil, err
	}
	user := "sbx-" + project
	return registryDockerAuth(cfg.Host, user, sandboxproxy.RegistryPassword(cfg.PullKey, user)), nil
}

func (h *Handler) issueImportAuth(ctx context.Context, es *externalservice.ExternalService, req *sandbox.ImportRequest, inPlace bool) error {
	pull, err := managedTemplatePull(es, req.ProjectID)
	if err != nil {
		return err
	}
	req.ManagedPull = pull
	if inPlace {
		return nil
	}
	req.ManagedSource, req.ManagedPush, err = h.issueAttemptAuth(ctx, es.ID, req.ProjectID, req.BuildID, req.Source, req.Destination)
	return err
}

// A public base needs no login. Otherwise issue a separate read-only parent
// login and a writer restricted to exactly this attempt's repository and tag.
func (h *Handler) issueAttemptAuth(ctx context.Context, registryID, project, build, source, destination string) ([]byte, []byte, error) {
	host, _, _ := strings.Cut(destination, "/")
	dest, ok := registryReference(host, destination)
	if !ok || dest.tag != build {
		return nil, nil, errBuildPinState
	}
	expires := time.Now().Add(sandbox.BuildTimeout + buildLaunchTimeout)
	var pull []byte
	if source != "" {
		src, ok := registryReference(host, source)
		if !ok || !digestRe.MatchString(src.digest) {
			return nil, nil, errBuildPinState
		}
		token, err := h.IssueTemplateRegistryToken(ctx, project, registryID, src.repository, "", expires, build)
		if err != nil {
			return nil, nil, err
		}
		pull = registryDockerAuth(host, "import", token)
	}
	token, err := h.IssueTemplateRegistryToken(ctx, project, registryID, dest.repository, dest.tag, expires, build)
	if err != nil {
		return nil, nil, err
	}
	return pull, registryDockerAuth(host, "import", token), nil
}

// The intent is recorded under the same lock as manual and lifecycle deletes.
// A lost response protects the source until the exact attempt is settled.
type importSourceHold struct {
	RegistryID string `json:"registryId"`
	Host       string `json:"host"`
	Repository string `json:"repository"`
	Digest     string `json:"digest"`
	Tag        string `json:"tag"`
	Confirmed  bool   `json:"confirmed,omitempty"`
}

func (h *Handler) holdImportSource(ctx context.Context, c *e2bCaller, es *externalservice.ExternalService, t *sandboxTemplateDoc, b *templateBuild) error {
	ctx, cancel := context.WithTimeout(ctx, registryPinTimeout)
	defer cancel()
	host, _, _ := strings.Cut(b.Import.Source, "/")
	src, ok := registryReference(host, b.Import.Source)
	if !ok || !registry.InProject(t.ProjectID, src.repository) || !digestRe.MatchString(src.digest) {
		return errBuildPinState
	}
	hold := &importSourceHold{RegistryID: es.ID, Host: host, Repository: src.repository, Digest: src.digest, Tag: registry.PinPrefix + "import-" + b.BuildID}
	return h.withRegistryLock(ctx, t.ProjectID, func() error {
		// A project closing while the request was being validated must not gain a new hold.
		current, err := h.svc.GetProjectByID(ctx, t.ProjectID)
		if err != nil {
			return err
		}
		if err := refuseNewUsage(current); err != nil {
			return err
		}
		if _, err := h.managedTemplateRegistry(ctx, current, c.es, c.ss.Config(), templateImportAccess); err != nil {
			return err
		}
		err = h.importOperationWrite(ctx, t, b, buildPreparing, func(_ *sandboxTemplateDoc, cb *templateBuild) error {
			cb.Import.Registry.SourceHold = hold
			return nil
		})
		if err != nil {
			return err
		}
		reg, _, err := h.registryClient(es, registryAccess(src.repository, "pull", "push"))
		if err != nil {
			return err
		}
		if err := h.notePushRight(ctx, current); err != nil {
			return err
		}
		if err := reg.tagImage(ctx, src.repository, src.digest, hold.Tag); err != nil {
			return err
		}
		header, err := reg.head(ctx, http.MethodHead, "/v2/"+src.repository+"/manifests/"+hold.Tag)
		if err != nil || header.Get("Docker-Content-Digest") != hold.Digest {
			return fmt.Errorf("the ordinary source hold could not be confirmed")
		}
		return h.importOperationWrite(ctx, t, b, buildPreparing, func(_ *sandboxTemplateDoc, cb *templateBuild) error {
			cb.Import.Registry.SourceHold.Confirmed = true
			return nil
		})
	})
}

func (h *Handler) releaseImportSource(ctx context.Context, t *sandboxTemplateDoc, b *templateBuild) error {
	op := b.Import.Registry
	hold := op.SourceHold
	if hold == nil {
		return nil
	}
	if buildUnsettled(*b) { // a worker could still read the source
		return errBuildPinState
	}
	return h.withRegistryLock(ctx, t.ProjectID, func() error {
		es, err := h.esSvc.Get(ctx, hold.RegistryID)
		if err != nil {
			return err
		}
		reg, cfg, err := h.registryClient(es, registryAccess(hold.Repository, "pull", "delete"))
		if err != nil {
			return err
		}
		if cfg.Host != hold.Host {
			return errBuildPinState
		}
		path := "/v2/" + hold.Repository + "/manifests/" + hold.Tag
		header, err := reg.head(ctx, http.MethodHead, path)
		if !isOCIStatus(err, http.StatusNotFound) {
			if err != nil {
				return err
			}
			if header.Get("Docker-Content-Digest") != hold.Digest {
				return errBuildPinState
			}
			if err := reg.remove(ctx, hold.Repository, hold.Tag); err != nil {
				return err
			}
		}
		return h.importOperationWrite(ctx, t, b, op.State, func(_ *sandboxTemplateDoc, cb *templateBuild) error {
			cb.Import.Registry.SourceHold = nil
			return nil
		})
	})
}

// Keep worker evidence through project teardown until the normal build sync has
// settled all accepted operations, or no worker of them can be left.
func (h *Handler) settleTemplateWorkersBeforeTeardown(ctx context.Context, p *Project) error {
	if h.sbTemplates == nil || h.regTokens == nil {
		return nil
	}
	var templates []sandboxTemplateDoc
	if err := h.sbTemplates.Find(ctx, pgdoc.M{"projectId": p.ID, "$or": []pgdoc.M{{"managedImport": true}, {"managedBuild": true}}}, &templates); err != nil {
		return err
	}
	var wait error
	for i := range templates {
		t := &templates[i]
		for j := range t.Builds {
			b := &t.Builds[j]
			if !unsettledWorker(b) {
				continue
			}
			id := b.BuildID
			// Teardown must not erase the worker before positive terminal proof.
			es, err := h.esSvc.Get(ctx, t.ServiceID)
			if err != nil {
				return err
			}
			if !es.IsSandbox() || !p.HasService(es.ID) || h.sandboxFor == nil {
				return errBuildPinState
			}
			ss, err := h.sandboxFor(es)
			if err != nil {
				return err
			}
			if b.Registry != nil {
				h.recordBuildCancellation(ctx, t, b)
			}
			h.syncBuildPod(ctx, &e2bCaller{proj: p, es: es, ss: ss}, t, b, false)
			if current := t.build(id); current != nil && unsettledWorker(current) {
				if !workerRuns(ctx, ss, t.ProjectID, current) {
					return fmt.Errorf("sandbox template worker %s is unsettled", id)
				}
				wait = fmt.Errorf("sandbox template worker %s is unsettled; %w", id, errTeardownWaits)
			}
		}
	}
	return wait
}

// workerRuns is true only for a worker that is seen at work. One that cannot be read, or that is over and still
// unsettled, does not end by itself.
func workerRuns(ctx context.Context, ss *sandbox.Service, project string, b *templateBuild) bool {
	phase := "gone"
	if b.Import != nil {
		if st, err := ss.ImportPodState(ctx, project, b.BuildID); err == nil && st != nil {
			phase = st.Pod.Phase
		}
	} else if st, err := ss.BuildPodState(ctx, project, b.BuildID); err == nil && st != nil {
		phase = st.Pod.Phase
	}
	return phase == "" || phase == "Pending" || phase == "Running"
}

func unsettledWorker(b *templateBuild) bool {
	return buildUnsettled(*b) || b.Import != nil && b.Import.Registry != nil && b.Import.Registry.SourceHold != nil
}

func (h *Handler) importRegistryNeeds(ctx context.Context, host, project string) ([]registryNeed, error) {
	if h.sbTemplates == nil || h.regTokens == nil {
		return nil, nil
	}
	var records []sandboxTemplateDoc
	if err := h.sbTemplates.Find(ctx, pgdoc.M{"projectId": project, "managedImport": true}, &records); err != nil {
		return nil, err
	}
	var out []registryNeed
	for _, t := range records {
		for _, b := range t.Builds {
			if b.Import == nil || b.Import.Registry == nil {
				continue
			}
			if hold := b.Import.Registry.SourceHold; hold != nil && hold.Host == host {
				out = append(out, registryNeed{repository: hold.Repository, tag: hold.Tag, digest: hold.Digest, importAttempt: b.BuildID})
			}
		}
	}
	return out, nil
}
