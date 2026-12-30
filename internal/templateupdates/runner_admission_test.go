package templateupdates

import (
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

func TestRunnerAdmissionRequiresExactImportAndCleanLinkedSmoke(t *testing.T) {
	now := time.Now().UTC()
	p := VMPayload{Version: 1, Package: "proxcloud-vm-ubuntu-2404-runner", OS: pve.RunnerImageSlug, Variant: "os", BuildVersion: "20261230120000", Tag: "ubuntu-2404-runner-os-20261230120000-0123456789ab", Digest: "sha256:" + strings.Repeat("a", 64), DiskDigest: "sha256:" + strings.Repeat("b", 64), DiskBytes: 1 << 30, VirtualSizeBytes: 10 << 30, ServiceID: "compute", Node: "node1", ImportStorage: "staging", DiskStorage: "fast"}
	r := Receipt{ID: "import", Kind: "vm", Payload: p, Step: StepSucceeded, VMID: 9200, CreatedAt: now.Add(-2 * time.Hour)}
	w := RunnerImageEvidence{Service: p.ServiceID, Node: p.Node, Store: p.DiskStorage, Manifest: p.Digest, Version: p.BuildVersion[:12], SmokeConfigDigest: strings.Repeat("c", 40), ConfigDigest: strings.Repeat("d", 40), Template: r.VMID}
	s := SmokeReceipt{ID: "smoke", ImportID: r.ID, Payload: SmokePayload{ImportID: r.ID, ServiceID: w.Service, Node: w.Node, DiskStorage: w.Store, Digest: w.Manifest, OS: p.OS, TemplateVMID: w.Template}, Result: SmokePass, Step: SmokeFinished, Cleaned: true, TemplateConfigDigest: w.SmokeConfigDigest, CreatedAt: now.Add(-time.Hour), FinishedAt: &now, CleanedAt: &now, Checks: SmokeChecks{RunnerLinked: true}}
	cfg := pve.VMConfig{"template": "1", "digest": w.ConfigDigest, "name": TemplateName(p), "scsi0": "fast:base-9200-disk-0,size=10G", "scsihw": "virtio-scsi-single", "tags": publishedTags("", p)}
	if !runnerConfigMatches(w, cfg) || !runnerSmokeMatches(w, &s) || !runnerImportMatches(w, []Receipt{r}, &s, cfg) {
		t.Fatalf("valid synthetic receipt refused: payload=%v tags=%q", p.Validate(), cfg.Str("tags"))
	}
	wrong := s
	wrong.CleanedAt = nil
	if runnerSmokeMatches(w, &wrong) {
		t.Fatal("smoke without positive cleanup passed")
	}
	wrong = s
	wrong.TemplateConfigDigest = w.ConfigDigest
	if runnerSmokeMatches(w, &wrong) {
		t.Fatal("substituted the independently approved published digest for pre-publication smoke")
	}
	wrong = s
	wrong.ImportID = "different-receipt"
	if runnerImportMatches(w, []Receipt{r}, &wrong, cfg) {
		t.Fatal("same node/digest but foreign receipt adopted")
	}
	if runnerImportMatches(w, []Receipt{r, r}, &s, cfg) {
		t.Fatal("ambiguous import accepted")
	}
	cfg["tags"] = cfg.Str("tags") + ";pc-public"
	if runnerConfigMatches(w, cfg) {
		t.Fatal("public template accepted")
	}
	if err := (&Service{}).VerifyRunnerImage(t.Context(), w, cfg); err == nil {
		t.Fatal("fixture was mistaken for a released artifact")
	}
}
