package templateupdates

// nvidia_service.go: which images can get the NVIDIA driver, the jobs that add it, what the page shows of them, and the
// removal of a made image.

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// NvidiaLicence is what the operator confirms before the first image of a provider is made (images/build.py says the same).
const NvidiaLicence = "The NVIDIA driver is NVIDIA's software. NVIDIA's licence applies to you, who run this site: https://www.nvidia.com/en-us/drivers/nvidia-license/"

// ErrNvidiaLicence refuses a driver image while nobody has confirmed that for the provider.
var ErrNvidiaLicence = &LifecycleError{Status: http.StatusConflict, Code: "licence_not_accepted", Message: NvidiaLicence + ". Confirm it with acceptLicence: true"}

// errNvidiaBusy: another call or a job holds NvidiaImagesLock.
var errNvidiaBusy = lcErr(http.StatusConflict, "busy", "An image with the driver is being published, deleted or given to a node group. Try again in a minute")

// nvidiaRetryAfter is when a follow-up run that failed is tried once more by itself: Ubuntu publishes a kernel some hours
// before its driver module at times.
const nvidiaRetryAfter = 24 * time.Hour

// NvidiaLine is one line of plain images that can get the driver, and the nodes that have one.
type NvidiaLine struct {
	Line              string   `json:"line"`
	OS                string   `json:"os"`
	Variant           string   `json:"variant"`
	KubernetesVersion string   `json:"kubernetesVersion,omitempty"`
	Nodes             []string `json:"nodes"`
}

func (l NvidiaLine) plain() VMPayload {
	return VMPayload{OS: l.OS, Variant: l.Variant, KubernetesVersion: l.KubernetesVersion}
}

var pipelineK8sRE = regexp.MustCompile(`^pc-k8s-([0-9]+-[0-9]+-[0-9]+)$`)

// NvidiaLines lists the plain lines published in rows, newest OS and newest Kubernetes version first: the server images whose
// slug with "-nvidia" the portal knows (pve.NvidiaImage), and the Kubernetes node images of the OS that has them.
func NvidiaLines(rows []pve.ClusterResource) []NvidiaLine {
	versions := map[string]bool{}
	for _, r := range rows {
		for _, t := range splitTags(r.Tags) {
			if m := pipelineK8sRE.FindStringSubmatch(t); m != nil {
				versions[strings.ReplaceAll(m[1], "-", ".")] = true
			} else if v, ok := strings.CutPrefix(t, TagK8sVersion); ok {
				versions[strings.ReplaceAll(v, "-", ".")] = true
			}
		}
	}
	var out []NvidiaLine
	add := func(l NvidiaLine) {
		l.Line, l.Nodes = slugOf(l.plain()), []string{}
		for _, r := range rows {
			if servesLine(r, l.plain()) && !slices.Contains(l.Nodes, r.Node) {
				l.Nodes = append(l.Nodes, r.Node)
			}
		}
		if slices.Sort(l.Nodes); len(l.Nodes) > 0 {
			out = append(out, l)
		}
	}
	var servers, nodes []string
	for _, f := range families {
		for _, os := range f.builtin {
			if pve.NvidiaImage(os + nvidiaSuffix) {
				servers = append(servers, os)
			}
		}
		for _, os := range f.builtinK8s {
			if pve.NvidiaImage(os + nvidiaSuffix) {
				nodes = append(nodes, os)
			}
		}
	}
	slices.SortFunc(servers, func(a, b string) int { return strings.Compare(b, a) })
	for _, os := range servers {
		add(NvidiaLine{OS: os, Variant: "os"})
	}
	byVersion := make([]string, 0, len(versions))
	for v := range versions {
		if nvidiaVersionRE.MatchString(v) {
			byVersion = append(byVersion, v)
		}
	}
	slices.SortFunc(byVersion, func(a, b string) int { return semver.Compare("v"+b, "v"+a) })
	for _, os := range nodes {
		for _, v := range byVersion {
			add(NvidiaLine{OS: os, Variant: "kubernetes", KubernetesVersion: v})
		}
	}
	return out
}

// nvidiaBase is the plain template that a new machine of the line would get on node.
func nvidiaBase(rows []pve.ClusterResource, l NvidiaLine, node string) *pve.ClusterResource {
	id := lineDefault(rows, l.plain(), node)
	for i := range rows {
		if id > 0 && rows[i].VMID == id && rows[i].Node == node {
			return &rows[i]
		}
	}
	return nil
}

// offered tells whether the image r made is there and in its catalog.
func (r *NvidiaReceipt) offered(rows []pve.ClusterResource) bool {
	return r.done() && !r.Gone && slices.ContainsFunc(rows, func(row pve.ClusterResource) bool {
		return row.VMID == r.VMID && row.Node == r.Payload.Node && row.Name == r.Payload.Name() && servesLine(row, r.Payload.made())
	})
}

// CheckNvidia refuses what EnqueueNvidia would refuse, and what no job could do: a site without the job, no word about the
// licence, a line that has no plain image, a node whose smoke-test network cannot be used (netFor).
func (s *Service) CheckNvidia(rows []pve.ClusterResource, lines []string, licence bool, netFor func(node string) error) error {
	if !s.VMEnabled {
		return errVMDisabled
	}
	if !licence {
		return ErrNvidiaLicence
	}
	want, err := nvidiaLines(rows, lines)
	if err != nil {
		return err
	}
	asked := map[string]bool{}
	for _, l := range want {
		for _, node := range l.Nodes {
			if asked[node] {
				continue
			}
			asked[node] = true
			if err := netFor(node); err != nil {
				return err
			}
		}
	}
	return nil
}

// nvidiaLines are the lines of rows with these names.
func nvidiaLines(rows []pve.ClusterResource, names []string) ([]NvidiaLine, error) {
	var out []NvidiaLine
	all := NvidiaLines(rows)
	for _, name := range names {
		i := slices.IndexFunc(all, func(l NvidiaLine) bool { return l.Line == name })
		if i < 0 {
			return nil, lcErr(http.StatusConflict, "line_missing", fmt.Sprintf("No plain image %q is published on this provider", name))
		}
		out = append(out, all[i])
	}
	if len(out) == 0 {
		return nil, lcErr(http.StatusBadRequest, "no_lines", "Name at least one image in lines")
	}
	return out, nil
}

// EnqueueNvidia queues one job for each node of each of the lines, or none at all. A job of the same line and node that is queued
// or running is answered instead of a second one, and is the actor's when it was a follow-up run. licence is the caller's word that ErrNvidiaLicence is settled for the provider.
// Called in a transaction it joins that.
func (s *Service) EnqueueNvidia(ctx context.Context, serviceID string, rows []pve.ClusterResource, lines []string, licence bool, actor string) ([]NvidiaReceipt, error) {
	if err := s.CheckNvidia(rows, lines, licence, func(string) error { return nil }); err != nil {
		return nil, err
	}
	want, err := nvidiaLines(rows, lines)
	if err != nil {
		return nil, err
	}
	out := []NvidiaReceipt{}
	if err := s.DB.WithTx(ctx, func(tc context.Context) error {
		for _, l := range want {
			for _, node := range l.Nodes {
				rec, err := s.enqueueNvidia(tc, serviceID, rows, l, node, actor)
				if err != nil {
					return err
				}
				out = append(out, *rec)
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Service) enqueueNvidia(ctx context.Context, serviceID string, rows []pve.ClusterResource, l NvidiaLine, node, actor string) (*NvidiaReceipt, error) {
	base := nvidiaBase(rows, l, node)
	if base == nil {
		return nil, lcErr(http.StatusConflict, "line_missing", fmt.Sprintf("No plain image %q is published on %s", l.Line, node))
	}
	now := time.Now().UTC()
	p := NvidiaPayload{Version: 1, ServiceID: serviceID, Node: node, OS: l.OS, Variant: l.Variant, KubernetesVersion: l.KubernetesVersion,
		BaseVMID: base.VMID, BaseName: base.Name, BaseVersion: pve.TagValue(base.Tags, pve.TagTemplateVersion), BuildVersion: now.Format("200601021504")}
	if err := p.Validate(); err != nil {
		return nil, lcErr(http.StatusBadRequest, "base_unusable", fmt.Sprintf("The driver cannot be added to the plain image VM %d (name %q) on %s: %s", base.VMID, base.Name, node, err))
	}
	raw, _ := json.Marshal(p)
	sum := sha256.Sum256([]byte(serviceID + "\x00" + node + "\x00" + l.Line))
	rec := &NvidiaReceipt{Payload: p, RequestedBy: actor, CreatedAt: now, UpdatedAt: now, Step: NvidiaQueued}
	err := s.DB.WithTx(ctx, func(tc context.Context) error {
		if err := s.DB.LockXact(tc, "templateupdate-nvidia-enqueue:"+serviceID); err != nil {
			return err
		}
		prior, err := s.Nvidia.NvidiaOf(tc, serviceID)
		if err != nil {
			return err
		}
		n := 0
		for i := range prior {
			if q := prior[i].Payload; q.Node != node || q.Line() != l.Line {
				continue
			}
			n++
			active, err := s.nvidiaActive(tc, &prior[i])
			if err == nil && active && prior[i].RequestedBy == nvidiaFollowUp && actor != nvidiaFollowUp {
				// The follow-up run is the operator's from here on: it makes its image also when the last one of its kind is deleted.
				// Unless it has just ended because of that (wanted): then he gets a run of his own.
				prior[i].RequestedBy = actor
				active, err = s.DB.C(NvidiaCollection).SetFieldsOne(tc, pgdoc.M{"_id": prior[i].ID, "step": pgdoc.M{"$ne": NvidiaFailed}}, pgdoc.M{"requestedBy": actor}, nil)
			}
			if err != nil {
				return err
			}
			if active {
				rec = &prior[i]
				return nil
			}
		}
		id, err := s.Jobs.EnqueueTx(tc, durablejobs.TemplateUpdateNvidia, fmt.Sprintf("tu-nvidia-%s-%d", hex.EncodeToString(sum[:]), n), raw, 3)
		if err != nil {
			return err
		}
		rec.ID = id
		return s.Nvidia.SaveNvidia(tc, rec)
	})
	if err != nil {
		return nil, err
	}
	return rec, nil
}

// nvidiaActive tells whether a receipt's job is still to end.
func (s *Service) nvidiaActive(ctx context.Context, r *NvidiaReceipt) (bool, error) {
	if r.Step == NvidiaSucceeded || r.Step == NvidiaFailed {
		return false, nil
	}
	state, err := s.JobState(ctx, r.ID)
	return state == "pending" || state == "running", err
}

// FollowNvidia queues the runs that follow a plain image: on each node whose plain image is another one than the driver was
// last added to, for the lines that the operator had made (nvidiaDue). netFor asks whether the smoke-test network of a node
// can be used; a node where it cannot is left out. It answers what it queued. While an image is being deleted nothing is decided:
// it may be the last one, and the next look sees that.
func (s *Service) FollowNvidia(ctx context.Context, serviceID string, rows []pve.ClusterResource, netFor func(ctx context.Context, node string) error) ([]NvidiaReceipt, error) {
	release, ok, err := s.DB.TryAdvisoryLock(ctx, NvidiaImagesLock(serviceID))
	if err != nil || !ok {
		return nil, err
	}
	defer release()
	recs, err := s.Nvidia.NvidiaOf(ctx, serviceID)
	if err != nil || len(recs) == 0 {
		return nil, err
	}
	var out []NvidiaReceipt
	var errs []error
	for _, d := range nvidiaDue(rows, recs, time.Now()) {
		if err := netFor(ctx, d.node); err != nil {
			errs = append(errs, fmt.Errorf("%s on %s: %w", d.line.Line, d.node, err))
			continue
		}
		rec, err := s.enqueueNvidia(ctx, serviceID, rows, d.line, d.node, nvidiaFollowUp)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		out = append(out, *rec)
	}
	return out, errors.Join(errs...)
}

type nvidiaRun struct {
	line NvidiaLine
	node string
}

// nvidiaFollowed tells the lines whose plain images are followed. A server line is as long as one image with the driver that the
// portal made of it is offered: deleting them all, or taking them out of the catalog, ends it. For Kubernetes these are the versions
// that have such an image, and every version newer than the newest of them. An image on a node that is down counts: nobody can say
// that it is gone.
func nvidiaFollowed(rows []pve.ClusterResource, recs []NvidiaReceipt) func(NvidiaLine) bool {
	followed, newest := map[string]bool{}, map[string]string{}
	for i := range recs {
		r, p := &recs[i], recs[i].Payload
		if !r.offered(rows) && !(r.done() && !r.Gone && slices.ContainsFunc(rows, func(row pve.ClusterResource) bool { return row.NodeDown && row.VMID == r.VMID && row.Node == p.Node })) {
			continue
		}
		followed[p.Line()] = true
		if p.Variant == "kubernetes" && semver.Compare("v"+p.KubernetesVersion, "v"+cmp.Or(newest[p.OS], "0")) > 0 {
			newest[p.OS] = p.KubernetesVersion
		}
	}
	return func(l NvidiaLine) bool {
		has := newest[l.OS]
		return followed[l.Line] || l.Variant == "kubernetes" && has != "" && semver.Compare("v"+l.KubernetesVersion, "v"+has) > 0
	}
}

// nvidiaDue lists the runs that the plain images in rows ask for, of the lines that are followed (nvidiaFollowed). On a node that
// has none yet the plain image that new machines get is due, and after that one with a newer pc-v- than any that the driver was
// added to, in the catalog's order (lineDefault): not the older one that is left when a plain image is withdrawn. An image
// without pc-v- (images/k8s-node-template.sh) is older than all others, and which of two such is newer nobody can say: both wait for the
// button. A plain image that a job already ran on is left alone, except once more after nvidiaRetryAfter when that job failed.
func nvidiaDue(rows []pve.ClusterResource, recs []NvidiaReceipt, now time.Time) []nvidiaRun {
	followed := nvidiaFollowed(rows, recs)
	var out []nvidiaRun
	for _, l := range NvidiaLines(rows) {
		if !followed(l) {
			continue
		}
		for _, node := range l.Nodes {
			base, tries, last := nvidiaBase(rows, l, node), 0, time.Time{}
			done := base == nil
			for i := range recs {
				r := &recs[i]
				p := r.Payload
				if done || p.Node != node || p.Line() != l.Line {
					continue
				}
				if done = r.Step != NvidiaSucceeded && r.Step != NvidiaFailed; done { // one at a time: the next look sees its end
					continue
				}
				if r.Step == NvidiaSucceeded {
					done = pve.TagValue(base.Tags, pve.TagTemplateVersion) <= p.BaseVersion
				} else if p.BaseVMID == base.VMID && p.BaseName == base.Name {
					if tries++; r.CreatedAt.After(last) {
						last = r.CreatedAt
					}
				}
			}
			if !done && (tries == 0 || tries == 1 && now.Sub(last) >= nvidiaRetryAfter) {
				out = append(out, nvidiaRun{l, node})
			}
		}
	}
	return out
}

// NvidiaImage is one job, and the image it made, as the page shows it.
type NvidiaImage struct {
	ID          string    `json:"id"`
	Line        string    `json:"line"`
	Variant     string    `json:"variant"`
	Node        string    `json:"node"`
	State       string    `json:"state"` // running, failed, offered, not_offered, gone
	Step        string    `json:"step"`
	Code        string    `json:"code,omitempty"`
	Message     string    `json:"message,omitempty"`
	VMID        int       `json:"vmid,omitempty"`
	Name        string    `json:"templateName,omitempty"`
	Version     string    `json:"version"`
	Driver      string    `json:"driver,omitempty"`
	Packages    []string  `json:"packages,omitempty"`
	BaseName    string    `json:"baseName"`
	BaseVMID    int       `json:"baseVmid"`
	RequestedBy string    `json:"requestedBy"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
	Warnings    []string  `json:"warnings,omitempty"`
	// Users name what still clones from the template (TemplateUsers): it cannot be deleted.
	Users        []string `json:"users"`
	UsageProblem string   `json:"usageProblem,omitempty"` // the users could not be checked; deletion is unsafe
}

// nvidiaListed bounds the jobs without an image that the page shows; an image that is there is always listed.
const nvidiaListed = 50

// NvidiaImages lists a provider's jobs, newest first.
func (s *Service) NvidiaImages(ctx context.Context, serviceID string, pr ProviderRows, serverUsers, nodeUsers TemplateUsers) ([]NvidiaImage, error) {
	recs, err := s.Nvidia.NvidiaOf(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	out, others := []NvidiaImage{}, 0
	for i := range recs {
		r := &recs[i]
		p := r.Payload
		v := NvidiaImage{ID: r.ID, Line: p.Line(), Variant: p.Variant, Node: p.Node, Step: string(r.Step), Code: r.Code, Message: r.Message, Version: p.BuildVersion,
			Driver: r.Driver, Packages: r.Packages, BaseName: p.BaseName, BaseVMID: p.BaseVMID, RequestedBy: r.RequestedBy, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
			Warnings: mergeWarnings(mergeWarnings(slices.Clone(r.Warnings), r.Build.Warnings), r.Smoke.Warnings), Users: []string{}}
		active, err := s.nvidiaActive(ctx, r)
		if err != nil {
			return nil, err
		}
		there := slices.ContainsFunc(pr.Rows, func(row pve.ClusterResource) bool {
			return row.VMID == r.VMID && row.Node == p.Node && (row.Name == p.Name() || row.NodeDown)
		})
		switch {
		case active:
			v.State = "running"
		case !r.done():
			v.State = "failed"
			if r.Step != NvidiaFailed { // its last lease ran out: the dead-job pass will say so on the receipt
				v.Code, v.Message = SmokeJobDead, "The job ended without a result; what it left is being removed"
			}
		case r.Gone || !there && pr.showsSince(r.UpdatedAt):
			v.State = "gone"
		case !there:
			v.State = "running"
		default:
			v.State, v.VMID, v.Name = "not_offered", r.VMID, p.Name()
			if r.offered(pr.Rows) {
				v.State = "offered"
			}
			users := serverUsers
			if p.Variant == "kubernetes" {
				users = nodeUsers
			}
			names, err := users(ctx, serviceID, p.Node, r.VMID)
			var le *LifecycleError
			switch {
			case err == nil:
				v.Users = names
			case p.Variant == "kubernetes" && errors.As(err, &le) && le.Code == "clusters_unreadable":
				v.UsageProblem = le.Message
			default:
				return nil, err
			}
		}
		if v.VMID == 0 {
			if others++; others > nvidiaListed {
				continue
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// DeleteNvidia destroys an image that the portal made, with the disks its config names. It is refused while something still
// clones from it (users, linkedClones). An image that is gone already only frees its record (Unchanged). Everything is read under
// NvidiaImagesLock, and the template once more right before the delete: another one frees the VMID, and the next image takes it.
func (s *Service) DeleteNvidia(ctx context.Context, pv DeletePVE, users TemplateUsers, id string) (*LifecycleResult, error) {
	if !s.VMEnabled {
		return nil, errVMDisabled
	}
	missing := lcErr(http.StatusNotFound, "not_found", "No driver image with that id")
	r, err := s.Nvidia.LoadNvidia(ctx, id)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, missing
	}
	p := r.Payload
	release, ok, err := s.DB.TryAdvisoryLock(ctx, NvidiaImagesLock(p.ServiceID))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errNvidiaBusy
	}
	defer release()
	if p.Variant == "kubernetes" {
		// Bound the second connection wait even if the advisory lock pool is full.
		wait, cancel := context.WithTimeout(ctx, time.Second)
		unlock, ok, err := s.DB.TryAdvisoryLock(wait, NvidiaNodeImagesLock(p.KubernetesVersion))
		cancel()
		if errors.Is(err, context.DeadlineExceeded) || err == nil && !ok {
			return nil, errNvidiaBusy
		}
		if err != nil {
			return nil, err
		}
		defer unlock()
	}
	if r, err = s.Nvidia.LoadNvidia(ctx, id); err != nil {
		return nil, err
	}
	if r == nil {
		return nil, missing
	}
	out := &LifecycleResult{ID: id, Action: "delete", Slug: slugOf(p.made()), ServiceID: p.ServiceID, Changed: []int{}, Complete: true}
	if r.Gone {
		out.Unchanged, out.NoOp = true, true
		return out, nil
	}
	if !r.done() {
		return nil, lcErr(http.StatusConflict, "not_made", "This job has made no image: there is nothing to delete")
	}
	if active, err := s.nvidiaActive(ctx, r); err != nil {
		return nil, err
	} else if active {
		return nil, lcErr(http.StatusConflict, "job_running", "The job that made this image has not ended; try again when it has")
	}
	// gone: nothing of ours is there, because it was deleted, renamed or moved by hand.
	read := func() (cfg pve.VMConfig, gone bool, err error) {
		cfg, err = poolMember(ctx, pv, p.Node, r.VMID)
		var le *LifecycleError
		if errors.As(err, &le) || err == nil && (!isTemplate(cfg) || cfg.Str("name") != p.Name()) {
			return nil, true, nil
		}
		return cfg, false, err
	}
	set := pgdoc.M{"gone": true, "updatedAt": time.Now().UTC()}
	cfg, gone, err := read()
	if err != nil {
		return nil, err
	}
	if !gone {
		clones, err := linkedClones(ctx, pv, p.Node, r.VMID, cfg)
		if err != nil {
			return nil, err
		}
		if len(clones) > 0 {
			e := lcErr(http.StatusConflict, "linked_clones", fmt.Sprintf("Template %d on %s is the base disk of linked clones (VM %s): delete or fully clone them first", r.VMID, p.Node, joinInts(clones)))
			e.Details = map[string]any{"vmids": clones}
			return nil, e
		}
		names, err := users(ctx, p.ServiceID, p.Node, r.VMID)
		if err != nil {
			return nil, err
		}
		if len(names) > 0 {
			e := lcErr(http.StatusConflict, "template_in_use", fmt.Sprintf("Template %d on %s is still named by: %s. New machines would be cloned from it: move them to another image first", r.VMID, p.Node, strings.Join(names, "; ")))
			e.Details = map[string]any{"users": names}
			return nil, e
		}
		if cfg, gone, err = read(); err != nil {
			return nil, err
		}
	}
	// A lost destroy response or an interrupted wait does not stop the task. Take the image out of
	// selection on the node first. A retry can finish the delete even if this process dies.
	if !gone && p.Variant == "kubernetes" && !hasTagValue(cfg.Str("tags"), pve.TagTemplateWithdrawn) {
		tags := editTags(cfg.Str("tags"), nil, []string{pve.TagTemplateWithdrawn})
		if err := setTags(ctx, pv, p.Node, r.VMID, cfg, tags); err != nil {
			return nil, err
		}
		if cfg, gone, err = read(); err != nil {
			return nil, err
		}
		if !gone && !hasTagValue(cfg.Str("tags"), pve.TagTemplateWithdrawn) {
			return nil, lcErr(http.StatusConflict, "template_mismatch", "The template changed during deletion. Check it and try again.")
		}
	}
	if gone {
		out.Unchanged = true
	} else {
		up, err := pv.DeleteVMConfigDisks(ctx, p.Node, r.VMID)
		if err == nil {
			err = pv.WaitTask(ctx, up)
		}
		if err != nil && strings.Contains(err.Error(), "WARNINGS") { // the template is gone, and Proxmox kept what it could not free
			out.Warnings = []string{(&leftVolumes{node: p.Node, vmid: r.VMID, vols: ownVolumes(cfg, r.VMID)}).Error()}
			set["warnings"] = mergeWarnings(r.Warnings, out.Warnings)
		} else if err != nil && !pve.IsNotFound(err) {
			return nil, err
		}
		out.Changed = append(out.Changed, r.VMID)
	}
	_, err = s.DB.C(NvidiaCollection).SetByID(ctx, id, set, nil)
	return out, err
}

// HoldImport keeps Withdraw away from the import with the source tag pc-src-<source> until release, and tells whether it was
// withdrawn. An image that no import of this portal made is not withdrawn by it: there is nothing to hold.
func (s *Service) HoldImport(ctx context.Context, source string) (release func(), withdrawn bool, err error) {
	var recs []Receipt
	if err := s.DB.C(ReceiptCollection).Find(ctx, nil, &recs); err != nil {
		return nil, false, err
	}
	i := slices.IndexFunc(recs, func(r Receipt) bool {
		return digestRE.MatchString(r.Payload.Digest) && digestPrefix(r.Payload.Digest) == source
	})
	if i < 0 {
		return func() {}, false, nil
	}
	digest := recs[i].Payload.Digest
	if release, err = holdLock(ctx, s.DB.TryAdvisoryLock, lifecycleLock(digest)); err != nil {
		return nil, false, err
	}
	b, err := s.Receipts.Blocked(ctx, digest)
	if err != nil {
		release()
		return nil, false, err
	}
	return release, b != nil, nil
}
