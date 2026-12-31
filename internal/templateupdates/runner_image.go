package templateupdates

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/images"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

const runnerPackage = "proxcloud-vm-" + pve.RunnerImageSlug

const runnerUnapproved = "This digest of the runner image is not approved: name it in PROXCLOUD_GITHUB_RUNNER_APPROVALS_FILE and restart the API"

// runnerReleaseAllowed: the image digest is embedded in this release or approved by the operator at startup (approved,
// nil = nothing). No tag or client-provided digest opens this gate.
func runnerReleaseAllowed(approved func(string) bool, digest string) bool {
	return images.ReviewedRunnerArtifact(digest) || approved != nil && approved(digest)
}

func importPublished(row pve.ClusterResource, p VMPayload) bool {
	if p.OS == pve.RunnerImageSlug {
		return servesLine(row, p)
	}
	return isPublished(row.Tags, p.Variant)
}

func runnerSmokePassed(s *SmokeReceipt) bool {
	return s != nil && s.Payload.OS == pve.RunnerImageSlug && s.Result == SmokePass && s.Step == SmokeFinished && s.Cleaned && len(s.Warnings) == 0 && s.Checks.RunnerLinked && s.TemplateConfigDigest != ""
}

// Check only the staged private template and a local linked-capable store. No
// automatic fallback to copying the disk, inheriting a seed or an external NIC.
func (x *SmokeExecutor) runnerSource(ctx context.Context, p SmokePayload, cfg pve.VMConfig) error {
	if _, ok := pve.RunnerTemplateRoot(cfg, p.DiskStorage, p.TemplateVMID); !ok || hasTagValue(cfg.Str("tags"), pve.TagTemplatePub) || hasTagValue(cfg.Str("tags"), pve.TagTemplateWithdrawn) {
		return failed("runner_template_shape", "The runner template is not detached and private")
	}
	d, ok := x.PVE.(interface {
		DetectStorage(context.Context) (map[string]pve.StorageCapability, error)
	})
	if !ok {
		return failed("runner_store_unknown", "Runner storage capabilities unavailable")
	}
	s, err := d.DetectStorage(ctx)
	if err != nil {
		return err
	}
	if !pve.RunnerLinkedStore(s[p.DiskStorage], p.Node) {
		return failed("runner_store_unsupported", "A local active LVM-thin or ZFS image store is required")
	}
	return nil
}

// A single harmless handoff to a linked smoke clone, never a github token.
// After the write, use only host observations. The guest's deadline is 30
// minutes; a stopped VM within this short window tests the launcher's poweroff.
func (x *SmokeExecutor) runnerCanary(ctx context.Context, f Fence, p SmokePayload, id int) error {
	w, ok := x.PVE.(interface {
		GuestWriteFile(context.Context, string, int, string, string) error
	})
	if !ok {
		return failed("runner_handoff_unavailable", "Runner smoke handoff unavailable")
	}
	if err := x.guard(ctx, f); err != nil {
		return err
	}
	exit, _, _, err := x.PVE.GuestRun(ctx, p.Node, id, x.ExecTimeout, "/usr/local/libexec/pc-runner-check")
	if err != nil {
		return err
	}
	if exit != 0 {
		return failed("runner_guest_check", "Guest runner readiness check failed")
	}
	if err = x.guard(ctx, f); err != nil {
		return err
	}
	if err = w.GuestWriteFile(ctx, p.Node, id, "/run/pc-runner/jit", "pc-smoke-only-v1"); err != nil {
		return err
	}
	deadline := x.now().Add(90 * time.Second)
	for {
		st, err := x.PVE.GetVMStatus(ctx, p.Node, id)
		if err != nil {
			return err
		}
		if st != nil && st.Status == "stopped" && st.Template == 0 && st.Lock == "" {
			return nil
		}
		if err = x.sleep(ctx, deadline); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return failed("runner_shutdown_timeout", "The runner did not power off after the dummy handoff")
		}
	}
}
