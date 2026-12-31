package sandbox

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/sandboximport"
)

type ImportConfig struct {
	SourceRepositories map[string][]string `json:"sourceRepositories,omitempty"`
	AllowAnonymous     bool                `json:"allowAnonymous,omitempty"`
	// These fields come only from the managed provider binding, never from installer credentials.
	Managed     bool   `json:"-"`
	RegistryID  string `json:"-"`
	WorkerImage string `json:"-"`
}

func (cfg Config) ImportPolicy() sandboximport.Policy {
	if cfg.Import.Managed {
		return sandboximport.Policy{TemplateRegistry: cfg.TemplateRegistry, ProjectRegistry: true}
	}
	return sandboximport.Policy{TemplateRegistry: cfg.TemplateRegistry, SourceRepositories: cfg.Import.SourceRepositories, AllowAnonymous: cfg.Import.AllowAnonymous}
}

// SetManagedTemplatePull refreshes only the kubelet's pull identity in an owned
// namespace. It is not mounted in the customer's sandbox.
func (s *Service) SetManagedTemplatePull(ctx context.Context, project string, auth []byte) error {
	if !s.cfg.Import.Managed || !s.cfg.ImportPolicy().ManagedRepository(s.cfg.TemplateRegistry+"/"+project+"/00000000000000000000", project) {
		return badBuild("invalid project registry scope")
	}
	ns := NamespaceFor(project)
	obj, err := s.api.GetNamespace(ctx, ns)
	if err != nil {
		return err
	}
	if obj != nil && !s.owns(obj, project) {
		return badBuild("project namespace is not owned by this sandbox provider")
	}
	if err := s.ensureTenantNamespace(ctx, project); err != nil {
		return err
	}
	return s.afterBinding(ctx, func() error {
		return s.api.ApplyCore(ctx, "secrets", map[string]any{
			"apiVersion": "v1", "kind": "Secret", "type": "kubernetes.io/dockerconfigjson",
			"metadata": map[string]any{"name": TemplatePullSecret, "namespace": ns, "labels": map[string]any{LabelManagedBy: ManagedByValue, LabelService: s.serviceID, LabelProject: project}},
			"data":     map[string]any{".dockerconfigjson": base64.StdEncoding.EncodeToString(auth)},
		})
	})
}

// ValidateImportSource is a pure admission check; StartImport and the trusted
// worker independently enforce the same policy before selecting credentials.
func (s *Service) ValidateImportSource(ref, project string, hasExplicitCredentials bool) (bool, error) {
	managed, err := s.cfg.ImportPolicy().Source(ref, project)
	if err != nil {
		return false, badBuild("%s", err)
	}
	if (s.cfg.Import.Managed || managed) && hasExplicitCredentials {
		return false, badBuild("managed project images require project pull verification, not caller credentials")
	}
	if !s.cfg.Import.Managed && !managed && !hasExplicitCredentials && !s.cfg.Import.AllowAnonymous {
		return false, badBuild("external imports require explicit source credentials; anonymous access is not enabled")
	}
	return managed, nil
}

// copyProjectPullSecret copies only this project's pull-only identity, never a
// shared robot or its push account. The warming namespace is trusted; customer
// images never mount this Secret. Missing credentials fail closed. The read needs
// a right the operator grants for warming only (deploy/sandbox-cluster/warming-rbac.yaml).
func (s *Service) copyProjectPullSecret(ctx context.Context, project, targetNS, name string) (bool, error) {
	if !(s.cfg.ImportPolicy().ManagedRepository(s.cfg.TemplateRegistry+"/"+project+"/00000000000000000000", project)) {
		return false, badBuild("invalid project registry scope")
	}
	data, err := s.api.GetSecretData(ctx, NamespaceFor(project), TemplatePullSecret)
	if err != nil {
		return false, fmt.Errorf("project pull identity is unavailable")
	}
	dc := data[".dockerconfigjson"]
	if len(dc) == 0 {
		return false, fmt.Errorf("project pull identity is unavailable")
	}
	host, _, _ := strings.Cut(s.cfg.TemplateRegistry, "/")
	if _, err := sandboximport.DockerCredential(dc, host); err != nil {
		return false, fmt.Errorf("project pull identity is invalid")
	}
	err = s.api.ApplyCore(ctx, "secrets", map[string]any{"apiVersion": "v1", "kind": "Secret", "type": "kubernetes.io/dockerconfigjson", "metadata": map[string]any{"name": name, "namespace": targetNS, "labels": map[string]any{LabelManagedBy: ManagedByValue, LabelService: s.serviceID, LabelProject: project}}, "data": map[string]any{".dockerconfigjson": base64.StdEncoding.EncodeToString(dc)}})
	return err == nil, err
}
