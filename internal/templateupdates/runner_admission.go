package templateupdates

import (
	"context"
	"errors"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

var ErrRunnerImageEvidence = errors.New("runner image import or linked smoke evidence unavailable")

// RunnerImageEvidence binds independent site approval to this exact published
// configuration and the pre-publication smoke. PVE's config digest changes on
// publish (the tags change), so the two digests are intentionally independent.
type RunnerImageEvidence struct {
	Service, Node, Store, Manifest, Version, SmokeConfigDigest, ConfigDigest string
	Template                                                                 int
}

func (s *Service) VerifyRunnerImage(ctx context.Context, w RunnerImageEvidence, cfg pve.VMConfig) error {
	if s == nil || !s.VMEnabled || !runnerReleaseAllowed(s.RunnerImageDigest, w.Manifest) || !runnerConfigMatches(w, cfg) {
		return ErrRunnerImageEvidence
	}
	if blocked, err := s.Receipts.Blocked(ctx, w.Manifest); err != nil || blocked != nil {
		return ErrRunnerImageEvidence
	}
	if err := s.withdrawalGate(ctx, w.Manifest); err != nil {
		return ErrRunnerImageEvidence
	}
	rows, err := s.Receipts.ByKey(ctx, w.Service, w.Node, w.Manifest)
	if err != nil {
		return ErrRunnerImageEvidence
	}
	smoke, err := s.Smokes.Latest(ctx, w.Service, w.Node, w.Template, w.Manifest)
	if err != nil || !runnerSmokeMatches(w, smoke) {
		return ErrRunnerImageEvidence
	}
	if !runnerImportMatches(w, rows, smoke, cfg) {
		return ErrRunnerImageEvidence
	}
	return nil
}

func runnerConfigMatches(w RunnerImageEvidence, cfg pve.VMConfig) bool {
	if !digestRE.MatchString(w.Manifest) || w.ConfigDigest == "" || cfg.Str("digest") != w.ConfigDigest || len(w.Version) != 12 {
		return false
	}
	tags := cfg.Str("tags")
	for _, tag := range []string{pve.TagManaged, pve.TagRunnerImage, pve.TagTemplateImage + pve.RunnerImageSlug, pve.TagTemplateVersion + w.Version, TagSource + digestPrefix(w.Manifest), TagImport} {
		if !hasTagValue(tags, tag) {
			return false
		}
	}
	for _, tag := range []string{pve.TagTemplatePub, pve.TagTemplateWithdrawn, TagStaged, TagK8sPublished} {
		if hasTagValue(tags, tag) {
			return false
		}
	}
	_, ok := pve.RunnerTemplateRoot(cfg, w.Store, w.Template)
	return ok
}

func runnerSmokeMatches(w RunnerImageEvidence, s *SmokeReceipt) bool {
	if !runnerSmokePassed(s) || s.ID == "" || s.FinishedAt == nil || s.FinishedAt.IsZero() || s.CleanedAt == nil || s.CleanedAt.Before(*s.FinishedAt) || len(s.Volumes) != 0 || s.TemplateConfigDigest != w.SmokeConfigDigest {
		return false
	}
	p := s.Payload
	return p.Digest == w.Manifest && p.ServiceID == w.Service && p.Node == w.Node && p.DiskStorage == w.Store && p.TemplateVMID == w.Template
}

func runnerImportMatches(w RunnerImageEvidence, rows []Receipt, smoke *SmokeReceipt, cfg pve.VMConfig) bool {
	var exact *Receipt
	for i := range rows {
		r := &rows[i]
		p := r.Payload
		if r.VMID != w.Template || r.TemplateGone {
			continue
		}
		if exact != nil || r.ID == "" || r.Kind != "vm" || r.Step != StepSucceeded || len(r.Warnings) != 0 || r.CreatedAt.IsZero() ||
			p.OS != pve.RunnerImageSlug || p.Package != "proxcloud-vm-"+pve.RunnerImageSlug || p.Variant != "os" || p.ServiceID != w.Service || p.Node != w.Node || p.DiskStorage != w.Store || p.Digest != w.Manifest || !strings.HasPrefix(p.BuildVersion, w.Version) || p.Validate() != nil || cfg.Str("name") != TemplateName(p) {
			return false
		}
		exact = r
	}
	return exact != nil && smoke.ImportID == exact.ID && smoke.Payload.ImportID == exact.ID && !smoke.CreatedAt.Before(exact.CreatedAt)
}
