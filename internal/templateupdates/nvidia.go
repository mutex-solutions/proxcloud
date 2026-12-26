package templateupdates

// nvidia.go: "Add NVIDIA driver" (docs/template-updates.md, "Images with the NVIDIA driver"). A durable, fenced job of kind
// templateupdate.nvidia/v1 makes one image on one Proxmox node, from a plain image that is published there and the packages
// of Ubuntu and NVIDIA: a server image, or a Kubernetes node image.
//
//  1. A full clone of the plain template boots on the smoke-test network. It is a test VM of the smoke test (smoke.go) under
//     an id of its own (nvidiaBuildID), with its name, tags, checks and cleanup.
//  2. In it run the scripts that Packer runs for the same image (package images), then those that clean a template.
//  3. The VM gets the Proxmox config of an import (templateConfig) and becomes a template, with this job's tag and no other.
//  4. A fresh clone of that template is smoke-tested, with what a machine without a card can show of the driver.
//  5. Only then one write gives the template its name and the tags by which customers and node groups find it.
//
// Until that write nothing uses the template, so a job that is cut off keeps nothing: the next acquisition removes what is
// there and starts over, from step 4 when the template was made. Every mutation comes right after a fence check, and the
// job destroys only what carries its mark in pool pc-templates.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mutex-solutions/proxcloud/images"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

const (
	// nvidiaSuffix makes the slug of the image with the driver from the plain one's (images/build.py; pve.NvidiaImage).
	nvidiaSuffix = "-nvidia"
	// nvidiaDiskGiB is the disk of the made template, when the plain one's is smaller (docs/template-build-disk.md).
	nvidiaDiskGiB = 10
	// nvidiaTestGrowGiB is what the disk of the clone that tests the template grows by (SmokeExecutor.GrowGiB).
	nvidiaTestGrowGiB = 4
	// nvidiaKeep is how many server images of one line stay on a node (images/build.py --keep).
	nvidiaKeep = 2
)

// Codes of a driver image job, beside those of the smoke test, whose steps it shares.
const (
	NvidiaBaseGone  = "base_gone"
	NvidiaNoRoom    = "no_room"
	NvidiaNoArchive = "archive_unreachable"
	NvidiaInstall   = "install_failed"
	NvidiaCleanup   = "cleanup_failed"
	NvidiaConfig    = "config_failed"
	NvidiaCheck     = "driver_check_failed"
	NvidiaChanged   = "template_changed"
	NvidiaMissing   = "template_missing"
	NvidiaNotWanted = "not_followed"
)

// nvidiaFollowUp is who asked for a run that follows a newer plain image (FollowNvidia).
const nvidiaFollowUp = "system:plain-image"

// NvidiaImagesLock serializes deletes, publishes, changes to config.templates and follow-up decisions.
func NvidiaImagesLock(serviceID string) string { return "templateupdate-nvidia-images:" + serviceID }

// NvidiaNodeImagesLock also covers a delete through another registration of the same Proxmox cluster.
// ponytail: serialize by Kubernetes version across sites until Proxmox exposes a stable cluster ID.
func NvidiaNodeImagesLock(version string) string { return "templateupdate-nvidia-nodes:" + version }

func HoldNvidiaNodeImages(ctx context.Context, db *pgdoc.DB, version string) (release func(), err error) {
	return holdLock(ctx, db.TryAdvisoryLock, NvidiaNodeImagesLock(version))
}

// NvidiaPayload is the frozen, secret-free job payload: one plain template on one node, and the version of what is made.
type NvidiaPayload struct {
	Version           int    `json:"version"`
	ServiceID         string `json:"serviceId"`
	Node              string `json:"node"`
	OS                string `json:"os"`      // the plain image's slug
	Variant           string `json:"variant"` // "os" (a server) or "kubernetes", as VMPayload's
	KubernetesVersion string `json:"kubernetesVersion,omitempty"`
	BaseVMID          int    `json:"baseVmid"`
	BaseName          string `json:"baseName"`
	BaseVersion       string `json:"baseVersion,omitempty"` // its pc-v- ("" for a node image of images/k8s-node-template.sh)
	BuildVersion      string `json:"buildVersion"`          // pc-v- of the made template, UTC yyyymmddhhmm
}

var (
	nvidiaStampRE   = regexp.MustCompile(`^[0-9]{12}$`)
	nvidiaVersionRE = regexp.MustCompile(`^[1-9][0-9]*\.[0-9]+\.[0-9]+$`)
	templateNameRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,127}$`)
	nvidiaPackageRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.+-]+=[A-Za-z0-9.+:~-]+$`)
	nvidiaDriverRE  = regexp.MustCompile(`^[0-9]+(\.[0-9]+)+$`)
)

// plain is the line of the image it is made from, as servesLine and slugOf know it.
func (p NvidiaPayload) plain() VMPayload {
	return VMPayload{OS: p.OS, Variant: p.Variant, KubernetesVersion: p.KubernetesVersion}
}

// made is the line of the image with the driver.
func (p NvidiaPayload) made() VMPayload {
	m := p.plain()
	m.OS += nvidiaSuffix
	return m
}

// Line is the plain line's slug: "ubuntu-2604", "ubuntu-2604-k8s-1.37.4".
func (p NvidiaPayload) Line() string { return slugOf(p.plain()) }

func (p NvidiaPayload) line() NvidiaLine {
	return NvidiaLine{Line: p.Line(), OS: p.OS, Variant: p.Variant, KubernetesVersion: p.KubernetesVersion}
}

// Name is the made template's name.
func (p NvidiaPayload) Name() string {
	if p.Variant == "kubernetes" {
		return fmt.Sprintf("%s%s-kube-v%s-%s", p.OS, nvidiaSuffix, p.KubernetesVersion, p.BuildVersion)
	}
	return fmt.Sprintf("%s%s-%s", p.OS, nvidiaSuffix, p.BuildVersion)
}

// Tags are the made template's tags: those of images/build.py for a server image and of images/k8s-node-template.sh for a node
// image. A node image's OS tag is not the plain line's, or every node group would get the driver.
func (p NvidiaPayload) Tags() string {
	os := p.OS + nvidiaSuffix
	tags := []string{pve.TagManaged, pve.TagTemplatePub, pve.TagTemplateImage + os}
	if p.Variant == "kubernetes" {
		tags = []string{pve.TagManaged, "pc-k8s", "pc-k8s-" + strings.ReplaceAll(p.KubernetesVersion, ".", "-"), "pc-k8s-os-" + os}
	}
	return strings.Join(append(tags, pve.TagTemplateVersion+p.BuildVersion), ";")
}

// Validate checks every field; a decoded payload that fails is permanent.
func (p NvidiaPayload) Validate() error {
	f := familyOf(p.OS)
	switch {
	case p.Version != 1, f == nil, !pve.NvidiaImage(p.OS + nvidiaSuffix), !nvidiaStampRE.MatchString(p.BuildVersion):
		return errors.New("driver image payload identity malformed")
	case p.Variant != "os" && p.Variant != "kubernetes", (p.Variant == "kubernetes") != nvidiaVersionRE.MatchString(p.KubernetesVersion), p.Variant == "os" && p.KubernetesVersion != "",
		p.Variant == "kubernetes" && !slices.Contains(f.builtinK8s, p.OS):
		return errors.New("driver image payload line malformed")
	case !serviceRE.MatchString(p.ServiceID), !nodeRE.MatchString(p.Node), p.BaseVMID < 100 || p.BaseVMID > 999999999, !templateNameRE.MatchString(p.BaseName):
		return errors.New("driver image payload base malformed")
	}
	return nil
}

// DecodeNvidiaPayload strictly decodes a payload (unknown fields refused).
func DecodeNvidiaPayload(raw []byte) (NvidiaPayload, error) {
	var p NvidiaPayload
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return p, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return p, errors.New("trailing payload")
	}
	return p, p.Validate()
}

// LockKey is the smoke test's: both boot VMs on the provider's smoke-test network, which can have one address.
func (p NvidiaPayload) LockKey() string { return SmokePayload{ServiceID: p.ServiceID}.LockKey() }

// NvidiaStep is a receipt's position.
type NvidiaStep string

const (
	NvidiaQueued     NvidiaStep = "queued"
	NvidiaBuilding   NvidiaStep = "building"   // the clone of the plain image is made and boots
	NvidiaInstalling NvidiaStep = "installing" // the scripts run in it
	NvidiaCleaning   NvidiaStep = "cleaning"   // the guest and its config are cleaned, and it becomes a template
	NvidiaTesting    NvidiaStep = "testing"    // the template is made (VMID), a clone of it is tested
	NvidiaPublished  NvidiaStep = "published"
	NvidiaSucceeded  NvidiaStep = "succeeded"
	NvidiaFailed     NvidiaStep = "failed"
)

// NvidiaReceipt is the durable record of one job (collection templateNvidia, id = job id), and what is known of the image it
// made: Payload names the plain template, Scripts the sha256 of what ran, Packages the versions it brought.
type NvidiaReceipt struct {
	ID          string        `json:"id"`
	Payload     NvidiaPayload `json:"payload"`
	RequestedBy string        `json:"requestedBy"`
	CreatedAt   time.Time     `json:"createdAt"`
	UpdatedAt   time.Time     `json:"updatedAt"`
	Step        NvidiaStep    `json:"step"`
	Epoch       int64         `json:"epoch"`
	VMID        int           `json:"vmid,omitempty"` // the made template, from NvidiaTesting on
	Scripts     string        `json:"scripts,omitempty"`
	Driver      string        `json:"driver,omitempty"`
	Packages    []string      `json:"packages,omitempty"`
	Build       SmokeReceipt  `json:"build"` // the VM it is made in
	Smoke       SmokeReceipt  `json:"smoke"` // the test of the made template
	Code        string        `json:"code,omitempty"`
	Message     string        `json:"message,omitempty"`
	Warnings    []string      `json:"warnings,omitempty"`
	Cleaned     bool          `json:"cleaned,omitempty"` // a failed job's leftovers are removed
	Gone        bool          `json:"gone,omitempty"`    // the template was deleted since
}

// done tells whether the job's template was published.
func (r *NvidiaReceipt) done() bool { return r.Step == NvidiaPublished || r.Step == NvidiaSucceeded }

// NvidiaStore persists receipts (inside the Fence transaction when called from Checkpoint).
type NvidiaStore interface {
	LoadNvidia(ctx context.Context, id string) (*NvidiaReceipt, error)
	// SaveNvidia writes the whole record but RequestedBy, which it reads into r: that changes beside the job (enqueueNvidia).
	SaveNvidia(ctx context.Context, r *NvidiaReceipt) error
	// NvidiaOf lists a provider's receipts, newest first.
	NvidiaOf(ctx context.Context, serviceID string) ([]NvidiaReceipt, error)
}

// nvidiaPart is the SmokeStore of one of a receipt's two VMs: its record is a part of the job's.
type nvidiaPart struct {
	store NvidiaStore
	rec   *NvidiaReceipt
	part  func(*NvidiaReceipt) *SmokeReceipt
}

func nvidiaBuildPart(r *NvidiaReceipt) *SmokeReceipt { return &r.Build }
func nvidiaSmokePart(r *NvidiaReceipt) *SmokeReceipt { return &r.Smoke }

func (s nvidiaPart) LoadSmoke(context.Context, string) (*SmokeReceipt, error) {
	r := *s.part(s.rec)
	return &r, nil
}

func (s nvidiaPart) SaveSmoke(ctx context.Context, r *SmokeReceipt) error {
	next := *s.rec
	*s.part(&next), next.Epoch, next.UpdatedAt = *r, r.Epoch, r.UpdatedAt
	if err := s.store.SaveNvidia(ctx, &next); err != nil {
		return err
	}
	*s.rec = next
	return nil
}

// NvidiaPVE is the subset of *pve.Client the executor uses.
type NvidiaPVE interface {
	SmokePVE
	BridgeReader
	ClusterResources(ctx context.Context, kind string) ([]pve.ClusterResource, error)
	DetectStorage(ctx context.Context) (map[string]pve.StorageCapability, error)
	GuestWriteFile(ctx context.Context, node string, vmid int, path, content string) error
	ShutdownVM(ctx context.Context, node string, vmid int, timeoutSeconds int) (pve.UPID, error)
	ToTemplate(ctx context.Context, node string, vmid int) (pve.UPID, error)
}

// NvidiaExecutor runs one acquisition of a job.
type NvidiaExecutor struct {
	PVE      NvidiaPVE
	Receipts NvidiaStore
	// Network is the provider's smoke-test network (config.templateSmoke). It must reach Ubuntu's archive and NVIDIA's.
	Network SmokeNetwork
	// HeadroomPct is the provider's storage headroom.
	HeadroomPct float64
	// Pinned tells a server image that the provider's config names by its VMID now: it is not pruned (nil: none is).
	Pinned func(ctx context.Context, node string, vmid int) (bool, error)
	// Lock takes a lock that all replicas share (pgdoc.DB.TryAdvisoryLock; nil: there is nobody else).
	Lock tryLock
	// Import keeps the withdraw of the plain image away until release, and tells whether it was withdrawn (Service.HoldImport).
	// source is its tag pc-src-.
	Import func(ctx context.Context, source string) (release func(), withdrawn bool, err error)
	// ScriptTimeout bounds one script in the guest (default 45m).
	ScriptTimeout time.Duration
	// Bounds are those of the two VMs' boots (zero: the smoke test's).
	Bounds SmokeExecutor
}

// nvidiaBuildID is the id by which the VM that the image is made in is named and tagged as a smoke test's VM: not the job's,
// which the test of the made template has.
func nvidiaBuildID(jobID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("nvidia-build/"+jobID)).String()
}

// NvidiaOwnerTag marks a made template that is not published. With the name of the VM it was made in, it is this job's.
func NvidiaOwnerTag(jobID string) string {
	return "pc-tu-nvidia-" + strings.ReplaceAll(jobID, "-", "")[:16]
}

// engine is the smoke test's executor for one of the job's two VMs.
func (x *NvidiaExecutor) engine(r *NvidiaReceipt, part func(*NvidiaReceipt) *SmokeReceipt) *SmokeExecutor {
	e := x.Bounds
	e.PVE, e.Receipts = x.PVE, nvidiaPart{store: x.Receipts, rec: r, part: part}
	e.defaults()
	return &e
}

func (p NvidiaPayload) smoke(source string, vmid int, storage string, net SmokeNetwork) SmokePayload {
	return SmokePayload{Version: 1, Tag: source, OS: p.OS, Variant: p.Variant, KubernetesVersion: p.KubernetesVersion, ServiceID: p.ServiceID, Node: p.Node,
		TemplateVMID: vmid, DiskStorage: storage, Network: net}
}

func (x *NvidiaExecutor) checkpoint(ctx context.Context, f Fence, r *NvidiaReceipt, step NvidiaStep, mut func(*NvidiaReceipt)) error {
	next := *r
	next.Step, next.Epoch, next.UpdatedAt = step, f.Epoch(), time.Now().UTC()
	if mut != nil {
		mut(&next)
	}
	if err := f.Checkpoint(ctx, func(tc context.Context) error { return x.Receipts.SaveNvidia(tc, &next) }); err != nil {
		return fmt.Errorf("%w: %v", ErrStopped, err)
	}
	*r = next
	return nil
}

// Run executes the job from its receipt. nil = the image is published (the runner completes the job); *Permanent = terminal;
// ErrStopped = the lease was lost; any other error is retried.
func (x *NvidiaExecutor) Run(ctx context.Context, jobID string, p NvidiaPayload, f Fence) error {
	if x.ScriptTimeout <= 0 {
		x.ScriptTimeout = 45 * time.Minute
	}
	if err := p.Validate(); err != nil {
		return permanent(SmokeInvalidPayload, "the job payload failed validation")
	}
	r, err := x.Receipts.LoadNvidia(ctx, jobID)
	if err != nil {
		return err
	}
	if r == nil || r.Payload != p {
		return permanent("receipt_mismatch", "the job receipt is missing or belongs to another payload")
	}
	if r.Step == NvidiaFailed {
		return permanent(r.Code, r.Message)
	}
	if !r.done() {
		// Asked again at every acquisition: the bridge may have become the node's own since.
		if err := CheckSmokeNetwork(ctx, x.PVE, p.Node, x.Network); err != nil {
			return lifecyclePermanent(err)
		}
		if r.Step != NvidiaTesting {
			if err := x.wanted(ctx, p, r, f); err != nil {
				return err
			}
			if err := x.build(ctx, jobID, p, r, f); err != nil {
				return err
			}
		}
		if err := x.publish(ctx, jobID, p, r, f); err != nil {
			return err
		}
	}
	// A template that an acquisition finished after it had lost its lease.
	if err := x.dropTemplate(ctx, jobID, p, r, x.engine(r, nvidiaBuildPart), f); err != nil {
		return err
	}
	return x.prune(ctx, p, r, f)
}

// lifecyclePermanent makes a refusal that trying again does not change terminal, with its own code and text.
func lifecyclePermanent(err error) error {
	var le *LifecycleError
	if errors.As(err, &le) && le.Status == http.StatusConflict {
		return permanent(le.Code, le.Message)
	}
	return err
}

func baseGone(p NvidiaPayload) error {
	return lcErr(http.StatusConflict, NvidiaBaseGone, fmt.Sprintf("The plain image %s (VM %d on %s) is not offered any more: replaced by a newer one, withdrawn or deleted. "+
		"Add the driver again to use the one that is", p.BaseName, p.BaseVMID, p.Node))
}

// base reads the plain template and proves that it is still the one, and still offered.
func (x *NvidiaExecutor) base(ctx context.Context, p NvidiaPayload) (pve.VMConfig, error) {
	cfg, err := poolMember(ctx, x.PVE, p.Node, p.BaseVMID)
	var le *LifecycleError
	if errors.As(err, &le) || err == nil && (!isTemplate(cfg) || cfg.Str("name") != p.BaseName || pve.TagValue(cfg.Str("tags"), pve.TagTemplateVersion) != p.BaseVersion ||
		!servesLine(pve.ClusterResource{Type: "qemu", Template: 1, Pool: pve.TemplatePool, Name: cfg.Str("name"), Tags: cfg.Str("tags")}, p.plain())) {
		return nil, baseGone(p)
	}
	return cfg, err
}

// holdBase is base, and keeps it so until release: Withdraw works under the lock of the import's digest. An image that no
// import made has no withdraw.
func (x *NvidiaExecutor) holdBase(ctx context.Context, p NvidiaPayload) (release func(), err error) {
	cfg, err := x.base(ctx, p)
	if err != nil {
		return nil, err
	}
	source := pve.TagValue(cfg.Str("tags"), TagSource)
	if source == "" || x.Import == nil {
		return func() {}, nil
	}
	release, withdrawn, err := x.Import(ctx, source)
	if err != nil {
		return nil, err
	}
	if _, err = x.base(ctx, p); err == nil && withdrawn {
		err = baseGone(p)
	}
	if err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// holdImages takes NvidiaImagesLock.
func (x *NvidiaExecutor) holdImages(ctx context.Context, p NvidiaPayload) (release func(), err error) {
	if x.Lock == nil {
		return func() {}, nil
	}
	return holdLock(ctx, x.Lock, NvidiaImagesLock(p.ServiceID))
}

// wanted ends a run that follows a plain image when the operator has deleted, or taken out of the catalog, the last image of its
// kind since. A run that somebody asked for is wanted, also when he did so while it was there already (enqueueNvidia). The end is
// written together with a last look at that: a press of the button finds either a run that goes on, or one that has ended.
func (x *NvidiaExecutor) wanted(ctx context.Context, p NvidiaPayload, r *NvidiaReceipt, f Fence) error {
	if r.RequestedBy != nvidiaFollowUp {
		return nil
	}
	recs, err := x.Receipts.NvidiaOf(ctx, p.ServiceID)
	if err != nil {
		return err
	}
	rows, err := x.PVE.ClusterResources(ctx, "vm")
	if err != nil {
		return err
	}
	if nvidiaFollowed(rows, recs)(p.line()) {
		return nil
	}
	const why = "No image of this kind with the driver is offered any more, so none was made for the newer plain image. Add the driver again to have one"
	end, asked := *r, false
	end.Step, end.Code, end.Message, end.Epoch, end.UpdatedAt = NvidiaFailed, NvidiaNotWanted, why, f.Epoch(), time.Now().UTC()
	err = f.Checkpoint(ctx, func(tc context.Context) error {
		if err := x.Receipts.SaveNvidia(tc, &end); err != nil {
			return err
		}
		if asked = end.RequestedBy != nvidiaFollowUp; asked {
			return errors.New("somebody asked for it") // takes the end back
		}
		return nil
	})
	if asked {
		r.RequestedBy = end.RequestedBy
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: %v", ErrStopped, err)
	}
	*r = end
	return permanent(NvidiaNotWanted, why)
}

// build makes the template: r.VMID, at step NvidiaTesting.
func (x *NvidiaExecutor) build(ctx context.Context, jobID string, p NvidiaPayload, r *NvidiaReceipt, f Fence) error {
	base, err := x.base(ctx, p)
	if err != nil {
		return lifecyclePermanent(err)
	}
	size, ok := pve.DiskSizeBytes(base.Str("scsi0"))
	storage := storageOf(base.Str("scsi0"))
	if !ok || !storageRE.MatchString(storage) {
		return permanent(NvidiaBaseGone, fmt.Sprintf("the plain image %s has no scsi0 disk with a readable size", p.BaseName))
	}
	buildID, e := nvidiaBuildID(jobID), x.engine(r, nvidiaBuildPart)
	if r.Build.Result == "" {
		// What an attempt that was cut off had made goes before the room is measured: it takes some of it.
		if err := x.dropTemplate(ctx, jobID, p, r, e, f); err != nil {
			return err
		}
		earlier := r.Build
		if err := e.dropEarlier(ctx, f, buildID, earlier.Payload, &earlier); err != nil {
			return err
		}
	}
	e.GrowGiB = -1
	disk := size
	if size < nvidiaDiskGiB<<30 {
		e.GrowGiB = max(nvidiaDiskGiB-int(size>>30), 2) // 2: more than a partition table and /boot hide of it (SmokeDiskNotGrown)
		disk += int64(e.GrowGiB) << 30
	}
	if r.Build.Result == "" {
		caps, err := x.PVE.DetectStorage(ctx)
		if err != nil {
			return err
		}
		// Two disks at a time: the template and the clone that tests it. A thin store writes a part of that.
		need := 2*disk + nvidiaTestGrowGiB<<30
		if !pve.StorageHasRoom(caps[storage].Nodes[p.Node], need, x.HeadroomPct) {
			return permanent(NvidiaNoRoom, fmt.Sprintf("storage %s on %s has no room for it: the image and the copy that tests it take up to %d GiB, beside the %.0f%% that the provider keeps free",
				storage, p.Node, need>>30, x.HeadroomPct))
		}
	}
	sp := p.smoke(p.BaseName, p.BaseVMID, storage, x.Network)
	if err := x.checkpoint(ctx, f, r, NvidiaBuilding, func(n *NvidiaReceipt) {
		// The payload of this attempt: the operator may have changed the network since the last one. Its VM stays known.
		n.Build.ID, n.Build.Payload, n.Scripts = buildID, sp, nvidiaScriptsSum(p.Variant)
	}); err != nil {
		return err
	}
	e.Template = func(ctx context.Context) (pve.VMConfig, error) { return x.base(ctx, p) }
	e.Then = func(ctx context.Context, f Fence, vmid int) error { return x.install(ctx, jobID, p, r, e, f, vmid) }
	if err := e.Run(ctx, buildID, sp, f); err != nil {
		return err
	}
	if r.Build.Result != SmokePass {
		return permanent(r.Build.Code, r.Build.Message)
	}
	return x.checkpoint(ctx, f, r, NvidiaTesting, func(n *NvidiaReceipt) { n.VMID = n.Build.VMID })
}

// install runs in the VM once it has booted as the plain image does: scripts, clean state, power-off, config, template. What
// fails in it is a result (failed), and the engine removes the VM.
func (x *NvidiaExecutor) install(ctx context.Context, jobID string, p NvidiaPayload, r *NvidiaReceipt, e *SmokeExecutor, f Fence, vmid int) error {
	if err := x.checkpoint(ctx, f, r, NvidiaInstalling, nil); err != nil {
		return err
	}
	exit, _, why, err := x.guest(ctx, e, f, p, vmid, "sh", "-c", nvidiaUpdate)
	if err != nil {
		return err
	}
	if exit != 0 {
		return failed(NvidiaNoArchive, "The smoke-test network cannot reach Ubuntu's archive, and the driver comes from there. Give the network of config.templateSmoke on the provider a way "+
			"to archive.ubuntu.com, security.ubuntu.com and nvidia.github.io, and a nameserver. apt says: "+why)
	}
	for _, s := range nvidiaScripts(p.Variant) {
		if r.Step != s.step {
			if err := x.checkpoint(ctx, f, r, s.step, nil); err != nil {
				return err
			}
		}
		args := s.args
		if s.text != "" {
			path := "/run/proxcloud-" + s.name // gone at the power-off; cleanup.sh empties /tmp while it runs
			if err := e.guard(ctx, f); err != nil {
				return err
			}
			if err := x.PVE.GuestWriteFile(ctx, p.Node, vmid, path, s.text); pve.IsForbidden(err) {
				return permanent(SmokeExecForbidden, "the provider token may not write files through the guest agent (VM.GuestAgent.Unrestricted on /pool/pc-templates)")
			} else if err != nil {
				return err
			}
			args = append(slices.Clone(s.args), path)
		}
		exit, _, why, err := x.guest(ctx, e, f, p, vmid, args...)
		if err != nil {
			return err
		}
		if exit != 0 {
			code := NvidiaInstall
			if s.step == NvidiaCleaning {
				code = NvidiaCleanup
			}
			return failed(code, fmt.Sprintf("%s ended with %d in the build VM: %s", s.name, exit, why))
		}
	}
	// After the clean-up, which removes a kernel that nothing needs any more.
	exit, out, why, err := x.guest(ctx, e, f, p, vmid, "sh", "-c", nvidiaPackages)
	if err != nil {
		return err
	}
	if exit != 0 {
		return failed(NvidiaCleanup, "The installed packages could not be listed: "+why)
	}
	if err := x.checkpoint(ctx, f, r, NvidiaCleaning, func(n *NvidiaReceipt) { n.Packages = packageLines(out) }); err != nil {
		return err
	}
	return x.convert(ctx, jobID, p, e, f, vmid)
}

// nvidiaUpdate asks whether the archive can be reached. The nightly jobs of apt would hold its lock. apt-get update alone answers
// 0 when it reached nothing; with this mode it fails for each source that does not answer, so the Kubernetes package source of a
// node image, of which nothing is fetched here, is left out.
const nvidiaUpdate = `systemctl stop apt-daily.timer apt-daily-upgrade.timer apt-daily.service apt-daily-upgrade.service unattended-upgrades.service || true
sources=$(mktemp -d) || exit 1
for f in /etc/apt/sources.list.d/*; do
  [ ! -f "$f" ] || grep -q 'pkgs\.k8s\.io' "$f" || cp "$f" "$sources/" || exit 1
done
apt-get update -qq -o APT::Update::Error-Mode=any -o Dir::Etc::sourceparts="$sources"`

type nvidiaScript struct {
	name string
	step NvidiaStep
	args []string
	text string // "" = args is the whole command
}

// nvidiaScripts is what runs in the build VM, in order: for a server what the driver slugs of images/packer/os run after base.sh.
func nvidiaScripts(variant string) []nvidiaScript {
	driver := nvidiaScript{"nvidia.sh", NvidiaInstalling, []string{"sh"}, images.Nvidia}
	check := nvidiaScript{"proxcloud-gpu check", NvidiaInstalling, []string{"proxcloud-gpu", "check"}, ""}
	cleanup := nvidiaScript{"cleanup.sh", NvidiaCleaning, []string{"sh", "-eu"}, images.Cleanup} // -eu: as Packer starts it
	if variant == "kubernetes" {
		// No Docker, and no hold: a node upgrades nothing by itself. Its containerd reads /etc/containerd/conf.d.
		return []nvidiaScript{driver,
			{"nvidia-ctk", NvidiaInstalling, []string{"nvidia-ctk", "runtime", "configure", "--runtime=containerd", "--nvidia-set-as-default"}, ""}, check,
			{"k8s-node-cleanup.sh", NvidiaCleaning, []string{"bash"}, images.NodeCleanup}, cleanup}
	}
	return []nvidiaScript{driver, {"nvidia-server.sh", NvidiaInstalling, []string{"sh"}, images.NvidiaServer}, check, cleanup}
}

func nvidiaScriptsSum(variant string) string {
	h := sha256.New()
	for _, s := range nvidiaScripts(variant) {
		fmt.Fprintf(h, "%s\x00%q\x00%s\x00", s.name, s.args, s.text)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// nvidiaPackages lists the packages that tell one made image from the next, held ones ("hi") too.
const nvidiaPackages = `dpkg-query -W -f '${db:Status-Abbrev}${Package}=${Version}\n' | sed -n 's/^[ih]i //p' |
grep -E '^(linux-image-[0-9][^=]*|linux-modules-nvidia-[^=]*-generic|nvidia-utils-[^=]*|nvidia-container-toolkit|docker\.io|containerd[^=]*)='`

func packageLines(out string) []string {
	var lines []string
	for _, l := range strings.Fields(out) {
		if len(lines) < 20 && len(l) < 200 && nvidiaPackageRE.MatchString(l) {
			lines = append(lines, l)
		}
	}
	return lines
}

// guest runs one command as root in one of the job's VMs, with the environment that the agent does not give it. why is what
// the command says of its failure.
func (x *NvidiaExecutor) guest(ctx context.Context, e *SmokeExecutor, f Fence, p NvidiaPayload, vmid int, args ...string) (exit int, out, why string, err error) {
	if err := e.guard(ctx, f); err != nil {
		return 0, "", "", err
	}
	// needrestart would restart services in the middle of a script, the guest agent that runs it among them.
	exit, out, stderr, err := x.PVE.GuestRun(ctx, p.Node, vmid, x.ScriptTimeout, append([]string{"/usr/bin/env",
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/root", "NEEDRESTART_SUSPEND=1"}, args...)...)
	if pve.IsForbidden(err) {
		return 0, "", "", permanent(SmokeExecForbidden, "the provider token may not run guest agent commands (VM.GuestAgent.Unrestricted on /pool/pc-templates)")
	}
	return exit, out, guestReason(stderr, out), err
}

// guestReason is what a failed command said, in at most 300 printable characters: its error lines (apt's "E: …", those of
// our scripts) with the indented lines under them, or else its last line.
func guestReason(stderr, stdout string) string {
	var errs []string
	last, under := "", false
	for _, raw := range strings.Split(stdout+"\n"+stderr, "\n") {
		l := strings.TrimSpace(printable(raw))
		if l == "" {
			continue
		}
		last = l
		under = under && strings.HasPrefix(raw, " ") || slices.ContainsFunc([]string{"E: ", "nvidia: ", "proxcloud-gpu: ", "template refused", "Refusing"},
			func(start string) bool { return strings.HasPrefix(l, start) })
		if under && !slices.Contains(errs, l) {
			errs = append(errs, l)
		}
	}
	if len(errs) == 0 {
		return clip(last, 300)
	}
	return clip(strings.Join(errs, " | "), 300)
}

// convert powers the cleaned VM off, gives it the config of an import and makes it a template.
func (x *NvidiaExecutor) convert(ctx context.Context, jobID string, p NvidiaPayload, e *SmokeExecutor, f Fence, vmid int) error {
	do := func(what string, call func() (pve.UPID, error)) error {
		if err := e.guard(ctx, f); err != nil {
			return err
		}
		up, err := call()
		if err == nil {
			err = e.wait(ctx, up)
		}
		if err != nil && refused(err) {
			return failed(NvidiaConfig, "Proxmox refused to "+what)
		}
		return err
	}
	// Two minutes for a clean power-off, then Proxmox stops it: cleanup.sh has written everything to the disk.
	if err := do("stop the VM", func() (pve.UPID, error) { return x.PVE.ShutdownVM(ctx, p.Node, vmid, 120) }); err != nil {
		return err
	}
	cfg, err := x.PVE.GetVMConfig(ctx, p.Node, vmid)
	if err != nil {
		return err
	}
	plain := p.plain()
	plain.DiskStorage = storageOf(cfg.Str("scsi0"))
	want := templateConfig(plain, templateVCPU, templateMemoryMiB)
	want["tags"] = pve.TagManaged + ";" + NvidiaOwnerTag(jobID)
	// First everything goes that an import does not have: NIC, address, key, ciupgrade, whatever the plain template had beside
	// them, and the cloud-init drive, whose volume holds the build VM's address and key.
	if extra := extraConfig(cfg, want, true); len(extra) > 0 {
		if err := do("clean the VM's config", func() (pve.UPID, error) { return x.PVE.SetVMConfig(ctx, p.Node, vmid, nil, extra...) }); err != nil {
			return err
		}
	}
	if err := do("write the template's config", func() (pve.UPID, error) { return x.PVE.SetVMConfig(ctx, p.Node, vmid, want) }); err != nil {
		return err
	}
	if cfg, err = x.PVE.GetVMConfig(ctx, p.Node, vmid); err != nil {
		return err
	}
	if left := extraConfig(cfg, want, false); len(left) > 0 {
		return failed(NvidiaConfig, "these settings of the build VM are still on it: "+strings.Join(left, ", "))
	}
	return do("make a template of the VM", func() (pve.UPID, error) { return x.PVE.ToTemplate(ctx, p.Node, vmid) })
}

func storageOf(volume string) string {
	storage, _, _ := strings.Cut(volume, ":")
	return storage
}

// extraConfig lists the keys of cfg that a template with the config want does not have, and with drives also every
// cloud-init drive. Proxmox writes the keys that are left out here by itself, or the job does later.
func extraConfig(cfg pve.VMConfig, want map[string]string, drives bool) []string {
	var out []string
	for k := range cfg {
		_, wanted := want[k]
		drive := strings.Contains(cfg.Str(k), "cloudinit") && strings.Contains(cfg.Str(k), "media=cdrom")
		if drives && drive || !wanted && !slices.Contains([]string{"scsi0", "name", "description", "digest", "meta", "smbios1", "vmgenid", "template"}, k) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// template reads the made template: published tells that it has its name and tags already.
func (x *NvidiaExecutor) template(ctx context.Context, jobID string, p NvidiaPayload, vmid int) (cfg pve.VMConfig, published bool, err error) {
	cfg, err = poolMember(ctx, x.PVE, p.Node, vmid)
	if err != nil {
		return nil, false, err
	}
	switch {
	case isTemplate(cfg) && cfg.Str("name") == p.Name() && sameTags(cfg.Str("tags"), p.Tags()):
		return cfg, true, nil
	case !x.mine(cfg, jobID):
		return nil, false, lcErr(http.StatusConflict, NvidiaMissing, fmt.Sprintf("VM %d on %s is not the template that this job made", vmid, p.Node))
	}
	return cfg, false, nil
}

// mine is the proof that a member of pc-templates is this job's template and not published: the publish takes both marks away.
func (x *NvidiaExecutor) mine(cfg pve.VMConfig, jobID string) bool {
	return isTemplate(cfg) && cfg.Str("name") == SmokeVMName(nvidiaBuildID(jobID)) && hasTagValue(cfg.Str("tags"), NvidiaOwnerTag(jobID))
}

// nvidiaChecks run in the clone of the made template, which boots with the new kernel. They print the driver's version.
const nvidiaChecks = `proxcloud-gpu check || exit 1
modinfo -k "$(uname -r)" -F version nvidia 2>/dev/null || { echo "nvidia: the running kernel $(uname -r) has no NVIDIA module" >&2; exit 1; }
`

const nvidiaServerChecks = nvidiaChecks + `docker info -f '{{range $name, $r := .Runtimes}}{{$name}} {{end}}' 2>&1 | grep -qw nvidia || { echo 'nvidia: Docker does not answer, or has no runtime for the cards' >&2; exit 1; }
apt-mark showhold | grep -q '^linux-modules-nvidia-' || { echo 'nvidia: kernel and driver are not held' >&2; exit 1; }
`

const nvidiaNodeChecks = nvidiaChecks + `containerd config dump | grep -q "default_runtime_name = .nvidia." || { echo 'nvidia: containerd does not use the NVIDIA runtime' >&2; exit 1; }
`

// publish tests a clone of the made template and gives the template its name and tags.
func (x *NvidiaExecutor) publish(ctx context.Context, jobID string, p NvidiaPayload, r *NvidiaReceipt, f Fence) error {
	cfg, published, err := x.template(ctx, jobID, p, r.VMID)
	if err != nil {
		return lifecyclePermanent(err)
	}
	if !published {
		e := x.engine(r, nvidiaSmokePart)
		sp := p.smoke(p.Name(), r.VMID, storageOf(cfg.Str("scsi0")), x.Network)
		if err := x.checkpoint(ctx, f, r, NvidiaTesting, func(n *NvidiaReceipt) { n.Smoke.ID, n.Smoke.Payload = jobID, sp }); err != nil {
			return err
		}
		e.GrowGiB = nvidiaTestGrowGiB
		e.Template = func(ctx context.Context) (pve.VMConfig, error) {
			cfg, _, err := x.template(ctx, jobID, p, r.VMID)
			return cfg, err
		}
		driver := ""
		e.Then = func(ctx context.Context, f Fence, vmid int) error {
			checks := nvidiaServerChecks
			if p.Variant == "kubernetes" {
				checks = nvidiaNodeChecks
			}
			exit, out, why, err := x.guest(ctx, e, f, p, vmid, "sh", "-c", checks)
			if err != nil {
				return err
			}
			if driver = strings.TrimSpace(firstLine(out)); exit != 0 || !nvidiaDriverRE.MatchString(driver) {
				return failed(NvidiaCheck, "A machine made from the image does not have a driver that fits: "+why)
			}
			return x.checkpoint(ctx, f, r, NvidiaTesting, func(n *NvidiaReceipt) { n.Driver = clip(driver, 32) })
		}
		if err := e.Run(ctx, jobID, sp, f); err != nil {
			return err
		}
		if r.Smoke.Result != SmokePass {
			return permanent(r.Smoke.Code, r.Smoke.Message)
		}
		// From here to the write both stay as they are read: that images of this kind are wanted, and that the plain image is
		// offered. If it was withdrawn while this ran, what is wrong with it is in here too.
		release, err := x.holdImages(ctx, p)
		if err != nil {
			return err
		}
		defer release()
		if err := x.wanted(ctx, p, r, f); err != nil {
			return err
		}
		releaseBase, err := x.holdBase(ctx, p)
		if err != nil {
			return lifecyclePermanent(err)
		}
		defer releaseBase()
		if cfg, _, err = x.template(ctx, jobID, p, r.VMID); err != nil {
			return lifecyclePermanent(err)
		}
		// The PASS is about the template as it was when the test began.
		if d := cfg.Str("digest"); d == "" || d != r.Smoke.TemplateConfigDigest {
			return permanent(NvidiaChanged, "the template was changed in Proxmox while it was tested")
		}
		if err := e.guard(ctx, f); err != nil {
			return err
		}
		up, err := x.PVE.SetVMConfig(ctx, p.Node, r.VMID, map[string]string{"name": p.Name(), "tags": p.Tags(), "digest": cfg.Str("digest"),
			"description": fmt.Sprintf("ProxCloud: %s with the NVIDIA driver %s, made on this site from %s (VM %d) by job %s. Packages: %s. Scripts: sha256 %s",
				p.Line(), r.Driver, p.BaseName, p.BaseVMID, jobID, strings.Join(r.Packages, " "), r.Scripts)})
		if err == nil {
			err = e.wait(ctx, up)
		}
		if err != nil {
			return err // it may have landed: the next attempt reads it first
		}
	}
	return x.checkpoint(ctx, f, r, NvidiaPublished, nil)
}

// destroy removes template vmid, which the caller has just proven to be the job's or one of the portal's older ones, with the
// disks its config cfg names. What Proxmox kept of them is freed as a test VM's is (freeLeft); warn names what is left.
func (x *NvidiaExecutor) destroy(ctx context.Context, e *SmokeExecutor, f Fence, node string, vmid int, cfg pve.VMConfig) (warn string, err error) {
	if err := e.guard(ctx, f); err != nil {
		return "", err
	}
	up, err := x.PVE.DeleteVMConfigDisks(ctx, node, vmid)
	if err == nil {
		err = e.wait(ctx, up)
	}
	if err != nil && strings.Contains(err.Error(), "WARNINGS") {
		err = e.freeLeft(ctx, f, "", SmokePayload{Node: node, TemplateVMID: vmid}, vmid, ownVolumes(cfg, vmid), true)
		var left *leftVolumes
		if errors.As(err, &left) {
			return left.Error(), nil
		}
		return "", err
	}
	if pve.IsNotFound(err) {
		err = nil
	}
	return "", err
}

// warn puts a warning on the job's record ("" = there is none).
func (x *NvidiaExecutor) warn(ctx context.Context, f Fence, r *NvidiaReceipt, w string) error {
	if w == "" {
		return nil
	}
	return x.checkpoint(ctx, f, r, r.Step, func(n *NvidiaReceipt) { n.Warnings = mergeWarnings(n.Warnings, []string{w}) })
}

// dropTemplate removes the template this job made and did not publish.
func (x *NvidiaExecutor) dropTemplate(ctx context.Context, jobID string, p NvidiaPayload, r *NvidiaReceipt, e *SmokeExecutor, f Fence) error {
	pool, err := x.PVE.GetPool(ctx, pve.TemplatePool)
	if err != nil || pool == nil {
		return err
	}
	for _, m := range pool.Members {
		if m.Type != "qemu" || m.Node != p.Node {
			continue
		}
		cfg, err := x.PVE.GetVMConfig(ctx, p.Node, m.VMID)
		if pve.IsNotFound(err) || pve.IsForbidden(err) { // removed since the list was read
			continue
		}
		if err != nil {
			return err
		}
		if !x.mine(cfg, jobID) {
			continue
		}
		warn, err := x.destroy(ctx, e, f, p.Node, m.VMID, cfg)
		if err != nil {
			return err
		}
		if err := x.warn(ctx, f, r, warn); err != nil {
			return err
		}
	}
	return nil
}

// prune destroys the server images of this line and node beyond the newest nvidiaKeep, of those the portal made and still
// offers. Every server is a full clone. A node image stays until the operator deletes it: a node group names it for its next
// machine. What cannot be removed is a warning, and the next job tries again. Under NvidiaImagesLock, the records and the pins
// are read again: a delete by hand frees a VMID, which the next image takes.
func (x *NvidiaExecutor) prune(ctx context.Context, p NvidiaPayload, r *NvidiaReceipt, f Fence) error {
	if p.Variant != "os" {
		return nil
	}
	release, err := x.holdImages(ctx, p)
	if err != nil {
		return err
	}
	defer release()
	all, err := x.Receipts.NvidiaOf(ctx, p.ServiceID)
	if err != nil {
		return err
	}
	slices.SortStableFunc(all, func(a, b NvidiaReceipt) int { return strings.Compare(b.Payload.BuildVersion, a.Payload.BuildVersion) })
	e, kept := x.engine(r, nvidiaSmokePart), 0
	for i := range all {
		old := &all[i]
		if q := old.Payload; !old.done() || old.Gone || q.Node != p.Node || q.Line() != p.Line() {
			continue
		}
		cfg, err := poolMember(ctx, x.PVE, p.Node, old.VMID)
		if err != nil || !isTemplate(cfg) || cfg.Str("name") != old.Payload.Name() || !isPublished(cfg.Str("tags"), "os") {
			continue // deleted by hand, or taken out of the catalog and kept
		}
		if kept++; kept <= nvidiaKeep {
			continue
		}
		pinned := false
		if x.Pinned != nil {
			pinned, err = x.Pinned(ctx, p.Node, old.VMID)
		}
		if pinned {
			continue
		}
		warn := ""
		if err == nil {
			warn, err = x.destroy(ctx, e, f, p.Node, old.VMID, cfg)
		}
		if errors.Is(err, ErrStopped) {
			return err
		}
		if err != nil {
			warn = fmt.Sprintf("the older image %s (VM %d) could not be removed; the next one made on %s tries again", old.Payload.Name(), old.VMID, p.Node)
		} else if err := x.checkpoint(ctx, f, old, old.Step, func(n *NvidiaReceipt) { n.Gone = true }); err != nil {
			return err
		}
		if err := x.warn(ctx, f, r, warn); err != nil {
			return err
		}
	}
	return nil
}

// Cleanup removes what a job that failed or died left: both VMs and the template, unless the write that publishes it had
// landed. Then the job has done its work, and the receipt says so (NvidiaPublished).
func (x *NvidiaExecutor) Cleanup(ctx context.Context, f Fence, jobID string, p NvidiaPayload, r *NvidiaReceipt) []string {
	if r == nil {
		return nil
	}
	if r.VMID > 0 && !r.done() {
		if _, published, err := x.template(ctx, jobID, p, r.VMID); err == nil && published {
			r.Step, r.Code, r.Message = NvidiaPublished, "", ""
		}
	}
	clean := func(part func(*NvidiaReceipt) *SmokeReceipt, id string, template int) []string {
		vm := part(r)
		warns := x.engine(r, part).Cleanup(ctx, f, id, p.smoke("", template, "", x.Network), vm)
		if len(warns) == 0 {
			vm.Step = SmokeFinished // the VM is gone: no other job looks for it (SmokeVMs)
		}
		return warns
	}
	warns := clean(nvidiaSmokePart, jobID, r.VMID)
	if stopped(warns) {
		return warns
	}
	warns = append(warns, clean(nvidiaBuildPart, nvidiaBuildID(jobID), p.BaseVMID)...)
	if stopped(warns) || r.done() {
		return warns
	}
	if err := x.dropTemplate(ctx, jobID, p, r, x.engine(r, nvidiaBuildPart), f); errors.Is(err, ErrStopped) {
		return append(warns, stoppedWarn)
	} else if err != nil {
		warns = append(warns, fmt.Sprintf("template %d of this job is not published and could not be removed", r.VMID))
	}
	return warns
}

// tryLock is pgdoc.DB.TryAdvisoryLock.
type tryLock = func(ctx context.Context, key string) (release func(), acquired bool, err error)

// holdLock waits for a lock whose holders keep it for a task or two of Proxmox.
func holdLock(ctx context.Context, lock tryLock, key string) (release func(), err error) {
	for deadline := time.Now().Add(5 * time.Minute); ; {
		release, ok, err := lock(ctx, key)
		if err != nil || ok {
			return release, err
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("the lock %s is busy", key)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// ── receipts on pgdoc ─────────────────────────────────────────────────────────────────────────

// NvidiaCollection holds one receipt per job (id = durable job id).
const NvidiaCollection = "templateNvidia"

// PGNvidia stores receipts in pgdoc (inside the fence transaction when called from Checkpoint).
type PGNvidia struct{ DB *pgdoc.DB }

// Ensure creates the table (at startup: the enqueue reads it inside a transaction).
func (s PGNvidia) Ensure(ctx context.Context) error { return s.DB.C(NvidiaCollection).Ensure(ctx) }

func (s PGNvidia) LoadNvidia(ctx context.Context, id string) (*NvidiaReceipt, error) {
	var r NvidiaReceipt
	found, err := s.DB.C(NvidiaCollection).Get(ctx, id, &r)
	if err != nil || !found {
		return nil, err
	}
	return &r, nil
}

func (s PGNvidia) SaveNvidia(ctx context.Context, r *NvidiaReceipt) error {
	return s.DB.WithTx(ctx, func(tc context.Context) error {
		var now NvidiaReceipt
		found, err := s.DB.C(NvidiaCollection).GetForUpdate(tc, r.ID, &now)
		if err != nil {
			return err
		}
		if found {
			r.RequestedBy = now.RequestedBy
		}
		return s.DB.C(NvidiaCollection).Upsert(tc, r.ID, r)
	})
}

func (s PGNvidia) NvidiaOf(ctx context.Context, serviceID string) ([]NvidiaReceipt, error) {
	out := []NvidiaReceipt{}
	err := s.DB.C(NvidiaCollection).Find(ctx, pgdoc.M{"payload.serviceId": serviceID}, &out, pgdoc.Sort(pgdoc.DescK("createdAt", pgdoc.KTime), pgdoc.Desc("_id")))
	return out, err
}

// DeadUncleaned lists dead jobs whose receipt is not cleaned (the runner's dead-job pass).
func (s PGNvidia) DeadUncleaned(ctx context.Context) ([]string, error) {
	return deadUncleaned(ctx, s.DB, durablejobs.TemplateUpdateNvidia, NvidiaCollection)
}
