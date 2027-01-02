package project

// cloud_function_registry.go — functions that run an image of their own project in the platform's container registry:
//
//	deployImage   what a request's image deploys: a tag of the project's registry becomes the digest it names now
//	functionLogin the platform's pull login, rendered as a second pull Secret (function.BuildPlatformPullSecret)
//	ensurePin     the tag proxcloud-<deployment id>, which keeps the image from the registry's clean-up
//	releasePins   takes the tags of failed and forgotten deployments away, and then the records of the forgotten ones
//
// A pin is there before its deployment is applied, and goes before the deployment's record: the record is all that
// names it. Both are done under the project's registry lock, as is a member's delete of a tag.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/sandboxproxy"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// registryPinTimeout bounds one change of a pin, the wait for the lock included; a request may wait for it.
const registryPinTimeout = 20 * time.Second

// registryOfImage is the platform registry that image names, with the repository and the tag or digest; nil when its
// host is none.
//
// ponytail: the registry's region is not compared with the function's. A registry of another region fails the pull;
// compare them once a site has two.
func (h *Handler) registryOfImage(ctx context.Context, image string) (*externalservice.ExternalService, registryNeed, error) {
	host, _, ok := strings.Cut(image, "/")
	if !ok {
		return nil, registryNeed{}, nil
	}
	es, err := h.esSvc.RegistryByHost(ctx, strings.ToLower(strings.TrimSuffix(host, ":443")))
	if err != nil || es == nil {
		return nil, registryNeed{}, err
	}
	n, _ := registryReference(host, image)
	return es, n, nil
}

// ownRegistry is the platform registry that holds image, when the image is the project's own; nil for any other image.
func (h *Handler) ownRegistry(ctx context.Context, projectID, image string) (*externalservice.ExternalService, registryNeed, error) {
	es, n, err := h.registryOfImage(ctx, image)
	if err != nil || es == nil || !registry.InProject(projectID, n.repository) {
		return nil, n, err
	}
	return es, n, nil
}

var errOwnRegistryAuth = httpx.BadRequest("registryAuth: leave it out for an image of this project's container registry. The platform pulls it with a login of its own")

// deployImage is the reference that a request for image deploys, and whether it is an image of the project's own
// registry. That one is deployed as <repository>:<tag>@<digest>, with the digest the tag names now, so every start and
// every rollback runs the same image. serving is what the function runs now ("" for none): asked for again, nothing is
// read. Any other image is deployed as it is written.
func (h *Handler) deployImage(ctx context.Context, p *Project, image, serving string) (deploy string, own bool, err error) {
	image = strings.TrimSpace(image)
	es, n, err := h.registryOfImage(ctx, image)
	if err != nil || es == nil {
		return image, false, err
	}
	own = registry.InProject(p.ID, n.repository)
	if image == serving && (n.digest != "" || !own) { // another project's: from before the host was a registry of the platform
		return image, own, nil
	}
	reg, cfg, err := h.registryClient(es, registryAccess(n.repository, "pull"))
	if err != nil {
		return "", false, err
	}
	name, _, byDigest := strings.Cut(image, "@")
	_, path, _ := strings.Cut(name, "/")
	_, tag, tagged := strings.Cut(path, ":")
	switch {
	case !own:
		return "", false, httpx.BadRequest("image: in the registry " + cfg.Host + " a function runs images of its own project only: " + cfg.Host + "/" + p.ID + "/<repository>:<tag>")
	case !p.HasService(es.ID):
		return "", false, httpx.BadRequest("image: this project has no container registry")
	case tagged && !registry.ValidTag(tag), byDigest && !digestRe.MatchString(n.digest):
		return "", false, httpx.BadRequest("image must be <repository>:<tag>, or <repository>@sha256:<64 hex digits>")
	case !cfg.Functions:
		return "", false, conflict("Functions cannot reach the container registry here yet. Ask your platform operator")
	}
	ref := n.digest
	if ref == "" {
		ref = n.tag
	}
	hdr, err := reg.head(ctx, http.MethodHead, "/v2/"+n.repository+"/manifests/"+ref)
	if isOCIStatus(err, http.StatusNotFound) {
		return "", false, httpx.BadRequest("image: the project's container registry has no " + strings.TrimPrefix(n.repository, p.ID+"/") + " " + ref)
	}
	digest := ""
	if err == nil {
		if digest = hdr.Get("Docker-Content-Digest"); !digestRe.MatchString(digest) || n.digest != "" && n.digest != digest {
			err = fmt.Errorf("registry: %s of %s has the digest %q", ref, n.repository, digest)
		}
	}
	if err != nil {
		return "", false, registryDown(err)
	}
	if n.digest == "" && !tagged {
		path += ":" + n.tag
	}
	return cfg.Host + "/" + path + "@" + digest, true, nil
}

// functionLogin is the platform's login that the function pulls image with: nil unless it is its own project's. The
// token service answers it as long as the function's record is there (registryPassFor).
func (h *Handler) functionLogin(ctx context.Context, fn *functionDoc, image string) (*function.RegistryLogin, error) {
	es, _, err := h.ownRegistry(ctx, fn.ProjectID, image)
	if err != nil || es == nil {
		return nil, err
	}
	cfg, err := es.RegistryConfig()
	if err != nil {
		return nil, fmt.Errorf("provider %s: %w", es.ID, err)
	}
	user := registryFunctionUser + fn.ID
	return &function.RegistryLogin{Host: cfg.Host, Username: user, Password: sandboxproxy.RegistryPassword(cfg.PullKey, user)}, nil
}

// errNotPinned wraps what kept ensurePin from its tag.
var errNotPinned = errors.New("the image of the deployment is not kept in the container registry")

func pinTag(dep *functionDeployment) string { return registry.PinPrefix + dep.ID }

// ensurePin puts the deployment's tag on its image. Without it the registry's clean-up takes the image once the tag it
// was deployed by has moved. It can be repeated. Only a deployment that is still rolled out gets one: once it is settled or
// forgotten its tag is taken away under the same lock, and no later look would find one that came after.
//
// With the tag the deployment may be applied, so from here on its size is billed too (billedSize).
func (h *Handler) ensurePin(ctx context.Context, dep *functionDeployment) error {
	if dep.RegistryID == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, registryPinTimeout)
	defer cancel()
	es, err := h.esSvc.Get(ctx, dep.RegistryID)
	if err != nil {
		return fmt.Errorf("%w: %w", errNotPinned, err)
	}
	_, path, _ := strings.Cut(dep.Image, "/")
	name, digest, _ := strings.Cut(path, "@")
	repo, _, _ := strings.Cut(name, ":")
	reg, _, err := h.registryClient(es, registryAccess(repo, "pull", "push"))
	if err == nil {
		err = h.withRegistryLock(ctx, dep.ProjectID, func() error {
			open, err := h.fnDeps.Exists(ctx, pgdoc.M{"_id": dep.ID, "state": depDeploying, "unpin": nil})
			if err != nil {
				return err
			}
			if !open {
				return function.ErrNotFound
			}
			if err := h.notePushRight(ctx, &Project{ID: dep.ProjectID}); err != nil {
				return err
			}
			err = reg.tagImage(ctx, repo, digest, pinTag(dep))
			if isOCIStatus(err, http.StatusNotFound) {
				return conflict("The image is no longer in the project's container registry")
			}
			if err != nil {
				return registryDown(err)
			}
			return nil
		})
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errNotPinned, err)
	}
	return h.fns.DB().WithTx(ctx, func(tc context.Context) error {
		var fn functionDoc
		if found, err := h.fns.GetForUpdate(tc, dep.FunctionID, &fn); err != nil || !found || fn.DeployingID != dep.ID {
			return cmp.Or(err, function.ErrNotFound) // deleted, or settled, meanwhile
		}
		if _, err := h.fnDeps.SetByID(tc, dep.ID, nil, []string{"pinning"}); err != nil {
			return err
		}
		_, err := h.syncFunctionRow(tc, &fn, time.Now().UTC())
		return err
	})
}

// unpin takes the deployment's tag away, and then under the same lock what names it: the record of a forgotten deployment,
// the registry in the record of a failed one, which stays in the list. A tag, an image or a registry that is gone is a
// success. Function-build images enter the digest cleanup queue; other images go with the registry's own cleanup.
func (h *Handler) unpin(ctx context.Context, dep *functionDeployment) error {
	ctx, cancel := context.WithTimeout(ctx, registryPinTimeout)
	defer cancel()
	es, err := h.esSvc.Get(ctx, dep.RegistryID)
	gone := errors.Is(err, externalservice.ErrNotFound)
	if err != nil && !gone {
		return err
	}
	if err == nil {
		_, gone = es.DataGoneSince()
	}
	return h.withRegistryLock(ctx, dep.ProjectID, func() error {
		if !gone {
			_, path, _ := strings.Cut(dep.Image, "/")
			repo, digest, _ := strings.Cut(path, "@")
			repo, _, _ = strings.Cut(repo, ":")
			reg, cfg, err := h.registryClient(es, registryAccess(repo, "delete"))
			if err != nil {
				return err
			}
			if n, ok := registryReference(cfg.Host, dep.Image); ok && n.repository == repo && digestRe.MatchString(digest) &&
				es.OwningInstallation() != "" && functionBuildRepository(dep.ProjectID, repo) != "" {
				if err := h.queueFunctionBuildImage(ctx, dep.ProjectID, dep.RegistryID, cfg.Host, repo, digest); err != nil {
					return err
				}
			}
			if err := reg.remove(ctx, repo, pinTag(dep)); err != nil {
				return err
			}
		}
		if dep.Unpin {
			_, err := h.fnDeps.DeleteByID(ctx, dep.ID)
			return err
		}
		// Not one that was forgotten since it was read: the next run deletes that.
		_, err := h.fnDeps.SetFieldsOne(ctx, pgdoc.M{"_id": dep.ID, "unpin": nil}, nil, []string{"registryId"})
		return err
	})
}

// dropDeployments deletes the deployment records that match filter. One that may have a pin is only marked: releasePins
// deletes it once the pin is gone, so that no request waits for the registry. Marked first: one whose registry unpin takes
// out of the record at the same moment is then among the ones to delete.
func (h *Handler) dropDeployments(ctx context.Context, filter pgdoc.M) error {
	with := func(k string, v any) pgdoc.M {
		f := maps.Clone(filter)
		f[k] = v
		return f
	}
	if _, err := h.fnDeps.SetFields(ctx, with("registryId", pgdoc.M{"$exists": true}), pgdoc.M{"unpin": true}, nil); err != nil {
		return err
	}
	_, err := h.fnDeps.DeleteMany(ctx, with("registryId", nil))
	return err
}

// releasePins takes away the tags of the deployments that nothing goes back to, the failed and the marked ones: a step of
// the job registryUsage, and the only place that does it. What a registry fails on stays for the next run, with everything
// else that the same project has there, and holds up no other project.
func (h *Handler) releasePins(ctx context.Context) {
	if h.fnDeps == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, registryDeleteTimeout)
	defer cancel()
	var deps []functionDeployment
	if err := h.fnDeps.Find(ctx, pgdoc.M{"$or": []pgdoc.M{{"unpin": true}, {"state": depFailed, "registryId": pgdoc.M{"$exists": true}}}}, &deps); err != nil {
		slog.Warn("function: list the deployments whose images need not be kept", "err", err)
		return
	}
	failed := map[string]bool{}
	for i := range deps {
		dep := &deps[i]
		place := dep.RegistryID + "/" + dep.ProjectID
		if failed[place] {
			continue
		}
		if err := h.unpin(ctx, dep); err != nil {
			failed[place] = true
			slog.Warn("function: the image of a failed or forgotten deployment is still kept, the next run tries again", "function", dep.FunctionID, "deployment", dep.ID, "err", err)
		}
	}
}
