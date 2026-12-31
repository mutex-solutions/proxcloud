package platformlife

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// vault_remove.go — a Vault that goes with its platform. WithdrawVault takes a published one out of service, the operator
// exports a snapshot that was taken after that, and only then does a Remove start. The run closes the record (phase
// abandoning), deletes the voters and exactly the recorded disks (vaultAbandon) and ends every record in one commit.

// vaultWithdrawnKey is the config key on a published provider row that WithdrawVault took out of service, with the time.
// It is written under the exclusive site lock, so nothing was written into the Vault after it.
const vaultWithdrawnKey = "vaultWithdrawnAt"

const (
	errVaultRemove = VaultInstallStop("This platform has a Vault: a Remove deletes its disks with every secret and key of every project. A published Vault is first taken out of service with vault/withdraw and exported with vault/export. " +
		"Then start the Remove with the approval (deleteData) \"" + DeleteDataApproval + "\"")
)

// LostPlatformConfirm is what the operator types to remove a platform whose seed VM and platform cluster are lost for
// good, with the Vault that nothing can export any more.
func LostPlatformConfirm(name string) string { return "remove " + name + " and its lost platform" }

// lostPlatformItem is the item of a Remove that has proven the loss.
const lostPlatformItem = "platform"

// lossUnproven: a Remove of a lost platform that has not proven the loss yet, so it wrote and deleted nothing.
func (run *Run) lossUnproven(in *Installation) bool {
	return run.LostPlatform && in.vaultRecorded() && !slices.ContainsFunc(run.Stages, func(s Stage) bool {
		return slices.ContainsFunc(s.Items, func(it StageItem) bool { return it.ID == lostPlatformItem })
	})
}

func lostPlatformHint(name string) string {
	return fmt.Sprintf("If the seed VM and the platform cluster are lost for good, delete the seed VM in Proxmox when it still exists, then start the Remove with deleteData %q and confirm %q: the Vault goes without an export.", DeleteDataApproval, LostPlatformConfirm(name))
}

func vaultUnreached(name string) string {
	return "This platform has a Vault, and its cluster does not answer or is being deleted, so nothing can say which disks the Vault has. Nothing of it was deleted. Bring the seed VM and the platform cluster back, then start the Remove again. " + lostPlatformHint(name)
}

// VaultRemoveRefused says what a Remove of a platform with a published Vault still needs. Confirm is set when only the
// typed confirmation is missing.
type VaultRemoveRefused struct {
	Reason   string
	Projects []string
	Confirm  string
}

func (e *VaultRemoveRefused) Error() string {
	if len(e.Projects) == 0 {
		return e.Reason
	}
	names := strings.Join(e.Projects[:min(len(e.Projects), 20)], ", ")
	if more := len(e.Projects) - 20; more > 0 {
		names += fmt.Sprintf(" and %d more", more)
	}
	return e.Reason + " Projects with a Vault here: " + names + "."
}

func (*VaultRemoveRefused) Is(target error) bool { return target == ErrVaultPreserved }

// vaultWithdrawn is when the published provider was taken out of service, zero while it serves.
func (s *Store) vaultWithdrawn(ctx context.Context, in *Installation) (time.Time, error) {
	if in.Status.Providers == nil || in.Status.Providers.Vault == "" {
		return time.Time{}, nil
	}
	var row map[string]any
	if found, err := s.DB.C("externalService").Get(ctx, in.Status.Providers.Vault, &row); err != nil {
		return time.Time{}, ErrVaultUnavailable
	} else if !found || str(row, "status") != externalservice.StatusDisabled {
		return time.Time{}, nil
	}
	at, _ := time.Parse(time.RFC3339Nano, str(row, "config", vaultWithdrawnKey))
	return at, nil
}

// WithdrawVault takes a published Vault out of service for a Remove. It drains the requests that run, and from then on
// no project can use it. The data stays; publishing it again brings it back (ReturnVaultProvider).
func (j *VaultJobs) WithdrawVault(ctx context.Context, id string, rev int64, audit VaultAudit) error {
	if j == nil || j.Store == nil || audit == nil {
		return ErrVaultJobsState
	}
	return j.Store.withVaultJob(ctx, id, vaultMutation, func(ctx context.Context, in *Installation, _ *vaultJobRecord) error {
		switch {
		case in.Rev != rev:
			return VaultInstallStop("The installation has changed: read it again and use its current rev.")
		case in.Status.Providers == nil || in.Status.Providers.Vault == "":
			return VaultInstallStop("This Vault is not published. A Remove takes it away without this step.")
		}
		if audit(ctx, id, "withdraw_intent") != nil {
			return ErrVaultJobsState
		}
		return j.Store.DB.WithTx(ctx, func(tc context.Context) error {
			table, provider := j.Store.DB.C("externalService"), in.Status.Providers.Vault
			var row map[string]any
			found, err := table.GetForUpdate(tc, provider, &row)
			if err != nil {
				return ErrVaultJobsState
			}
			cfg, _ := row["config"].(map[string]any)
			if !found || !OwnsProvider(row, id) || !in.GaveConnection(&externalservice.ExternalService{ID: provider, Config: cfg, Secret: row["secret"]}, nil) {
				return ErrVaultPreserved
			}
			if str(row, "status") != externalservice.StatusDisabled || str(cfg, vaultWithdrawnKey) == "" {
				DisableProvider(row)
				cfg[vaultWithdrawnKey] = time.Now().UTC().Format(time.RFC3339Nano)
				if ok, err := table.Replace(tc, provider, row); err != nil || !ok {
					return ErrVaultJobsState
				}
			}
			return audit(tc, id, "withdraw_outcome")
		})
	})
}

// ReturnVaultProvider undoes WithdrawVault on a row that the publisher has read. false: it was not withdrawn.
func ReturnVaultProvider(es *externalservice.ExternalService) bool {
	if !es.IsDisabled() || str(es.Config, vaultWithdrawnKey) == "" {
		return false
	}
	delete(es.Config, vaultWithdrawnKey)
	delete(es.Config, providerStatusBefore)
	es.Status = externalservice.StatusPrivate
	return true
}

// vaultRemovable is nil when a Remove may delete the recorded Vault: it was never published, an earlier Remove has begun
// to delete it, or a complete export has everything in it. confirm is what the operator types when projects use it.
func (s *Store) vaultRemovable(ctx context.Context, in *Installation) (confirm string, err error) {
	if in.Status.Vault == nil {
		return "", ErrVaultPreserved
	}
	if in.Status.Vault.Onboarding.Phase == vaultAbandoning {
		return "", nil
	}
	if err := s.DB.C("vault_bindings").Ensure(ctx); err != nil {
		return "", ErrVaultUnavailable
	}
	var published VaultInstallStop
	if err := s.vaultNeverPublished(ctx, in); !errors.As(err, &published) {
		return "", err
	}
	projects, err := s.vaultProjects(ctx, in.ID)
	if err != nil {
		return "", ErrVaultUnavailable
	}
	withdrawn, err := s.vaultWithdrawn(ctx, in)
	if err != nil {
		return "", err
	}
	r, err := s.vaultJob(ctx, in.ID)
	if err != nil {
		return "", err
	}
	if missing := r.removeNeeds(in, withdrawn, time.Now().UTC()); missing != "" {
		return "", &VaultRemoveRefused{Reason: missing, Projects: projects}
	}
	if len(projects) > 0 {
		confirm = fmt.Sprintf("remove %s with the Vault of %d projects", in.Name, len(projects))
		if len(projects) == 1 {
			confirm = strings.TrimSuffix(confirm, "s")
		}
	}
	return confirm, nil
}

// removeNeeds is the next step before the Vault may go, "" when the operator has everything that was in it: the kit,
// and an export of a snapshot from after the last write with the journal as it is now.
func (r *vaultJobRecord) removeNeeds(in *Installation, withdrawn, now time.Time) string {
	switch {
	case !r.matchesSite(in):
		return "The protected record of this Vault is missing or belongs to another voter, seal or disk, so a Remove cannot tell what the Vault holds. Find out what was put back."
	case r.closed():
		return "A change of the revocation journal or a recovery case is open. Finish it, then start the Remove again."
	case !r.Site.Custody.matches(r.ID, r.SealID, now):
		return "The recovery kit is not confirmed, and without it no export can be opened. Take it with vault/custody."
	case withdrawn.IsZero():
		return "The Vault still serves projects. Take it out of service with vault/withdraw, then export it with vault/export."
	case !r.verifiedSnapshot() || !r.LastGood.TakenAt.After(withdrawn):
		return "There is no verified snapshot from after the Vault was taken out of service. Send vault/snapshot, then export it with vault/export."
	case r.LastExport.CompletedAt.Before(r.LastGood.TakenAt) || r.LastExport.SnapshotVersion != r.LastGood.Version || r.LastExport.Journal != r.Head:
		return "The last snapshot and the journal as they are now were not exported. Download them with vault/export and keep the file outside this site."
	}
	return ""
}

// vaultProjects names the projects that have a Vault here, in any state.
func (s *Store) vaultProjects(ctx context.Context, id string) ([]string, error) {
	var rows []struct {
		Namespace struct {
			Project string `json:"projectId"`
		} `json:"namespace"`
	}
	if err := s.DB.C("vault_bindings").Find(ctx, map[string]any{"owner.installationId": id}, &rows); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	if err := s.DB.C("project").Ensure(ctx); err != nil {
		return nil, err
	}
	var out []string
	for _, row := range rows {
		var p struct {
			Name string `json:"name"`
		}
		if _, err := s.DB.C("project").Get(ctx, row.Namespace.Project, &p); err != nil {
			return nil, err
		}
		out = append(out, strings.TrimSpace(p.Name+" ("+row.Namespace.Project+")"))
	}
	slices.Sort(out)
	return out, nil
}

// removes: an approved Remove closes the recorded Vault, and once it is closed takes every record of it away. Nothing
// between the two may be written.
func (before sealCheckpoint) removes(run *Run, after sealCheckpoint) bool {
	if run.Kind != RunRemove || !run.DeleteData || run.InstallationID != before.id || !before.hasStatus {
		return false
	}
	want := before
	if want.status.Onboarding.Phase = vaultAbandoning; before.status.Onboarding.Phase == vaultAbandoning {
		want = sealCheckpoint{id: before.id}
	}
	return reflect.DeepEqual(want, after)
}

// vaultRemovals is what a Remove asks of the store about the Vault. *Store has it.
type vaultRemovals interface {
	vaultRemovable(ctx context.Context, in *Installation) (string, error)
	archiveVaultJob(ctx context.Context, id string) error
}

// removeVault deletes the recorded Vault before anything else of the platform goes. seed and wl answer: without them
// nothing proves which disks are the Vault's.
func (x *acq) removeVault(ctx context.Context, seed vaultAbandonSeed, wl vaultAbandonCluster) error {
	records, ok := x.r.State.(vaultRemovals)
	if !ok {
		return permanent(CodeVaultPreserved, "%s", ErrVaultPreserved.Error())
	}
	// Since StartRun nothing else could write to the Vault, its journal or its provider: each refuses while a run is active.
	if _, err := records.vaultRemovable(ctx, x.in); errors.Is(err, ErrVaultPreserved) {
		return permanent(CodeVaultPreserved, "%s", err.Error())
	} else if err != nil {
		return transient(CodeVaultPreserved, err)
	}
	retained, err := x.r.State.RetainedVaultDisks(ctx, x.in.ID)
	if err != nil {
		return transient(CodeVaultPreserved, err)
	}
	provider, err := x.takeVaultProvider(ctx)
	if err != nil {
		return err
	}
	p, err := (&vaultAbandon{in: x.in, sec: x.sec, seed: seed, wl: wl, platformGoes: true, retained: retained,
		disk: func(ctx context.Context, volume string) (string, error) {
			csi, err := TokenClient(x.es, x.sec.CSI)
			if err != nil || csi == nil {
				return "", errors.New("the storage driver's token is not usable")
			}
			return findVolume(ctx, csi, "", x.in.Spec.Storage.Boot, volume)
		},
		users: func(ctx context.Context) error {
			// They go with the internal object store. Only if this Remove stops before that would a new onboarding meet them.
			if roots := x.sec.StoreRoots; roots != nil && roots.Internal != nil {
				_ = x.in.removeVaultBackupUsers(ctx, *roots.Internal, client.RemoveBackupUser)
			}
			return nil
		},
		begin: x.closeVault,
		clear: func(ctx context.Context) error { return x.endVault(ctx, records, provider) },
	}).run(ctx)
	var stop VaultInstallStop
	switch {
	case errors.As(err, &stop) && p.Phase == vaultAbandoning: // begun: whatever is in the way now may answer later
		return &stageErr{kindRetry, CodeVaultPreserved, clip(stop.Error())}
	case errors.As(err, &stop):
		return permanent(CodeVaultPreserved, "%s", stop.Error())
	case err != nil:
		return err
	case p.Waiting != "":
		return waiting(CodeVolumeDeleteFailed, "The Vault goes first. %s", p.Waiting)
	}
	return x.note(ctx, StageItem{ID: FeatureVault, State: "deleted", Message: "The Vault with its voters and recorded disks. Its snapshots go with the internal object store; the export and the recovery kit are the only copy."})
}

// takeVaultProvider disables the published provider of the Vault and returns its ID, "" when there is none.
func (x *acq) takeVaultProvider(ctx context.Context) (string, error) {
	if x.in.Status.Providers == nil || x.in.Status.Providers.Vault == "" {
		return "", nil
	}
	provider := x.in.Status.Providers.Vault
	if err := x.check(ctx); err != nil {
		return "", err
	}
	took, err := x.r.Disable(ctx, x.in, x.sec, FeatureVault)
	if err != nil {
		return "", err
	}
	if took[provider] == "" {
		return "", permanent(CodeVaultPreserved, "The provider %s is not the one this installation published for its Vault any more. Nothing was deleted.", provider)
	}
	return provider, nil
}

func (x *acq) closeVault(ctx context.Context) error {
	return x.write(ctx, true, func(_ *Run, in *Installation, _ *Secrets) { in.Status.Vault.Onboarding.Phase = vaultAbandoning })
}

// endVault takes every record of the Vault away in one commit.
func (x *acq) endVault(ctx context.Context, records vaultRemovals, provider string) error {
	return x.write(ctx, false, func(_ *Run, in *Installation, sec *Secrets) {
		in.dropVaultRecords()
		in.Rev++ // spec.vault is gone
		sec.Vault = nil
	}, func(tc context.Context) error { return records.archiveVaultJob(tc, x.in.ID) }, func(tc context.Context) error {
		if provider == "" || x.r.VaultGone == nil {
			return nil
		}
		return x.r.VaultGone(tc, x.in.ID, provider, x.actor(), time.Now().UTC())
	})
}

// removeLostVault is removeVault for a platform that is lost for good. The caller has seen in Proxmox that the seed VM is
// gone. It deletes the VMs with this installation's tag, which ran the voters, and then the disks that are named after
// the claims the portal recorded. What it cannot see it lists.
func (x *acq) removeLostVault(ctx context.Context) error {
	records, ok := x.r.State.(vaultRemovals)
	if !ok || x.in.Status.Vault == nil {
		return permanent(CodeVaultPreserved, "%s", ErrVaultPreserved.Error())
	}
	if !x.run.LostPlatform {
		return permanent(CodeVaultPreserved, "%s", vaultUnreached(x.in.Name))
	}
	if x.in.Status.Vault.Onboarding.Phase != vaultAbandoning {
		dial, address := x.r.Dial, strings.TrimPrefix(WorkloadServer(x.renderInput().Cluster.Endpoint), "https://")
		if dial == nil {
			dial = dialTCP
		}
		for range 3 { // one lost packet is not a lost cluster
			if dial(ctx, address) == nil {
				return permanent(CodeVaultPreserved, "The seed VM is gone, but the platform cluster still answers at %s, so its Vault may still serve. Nothing was deleted. If the cluster is not needed any more, stop its control plane VMs in Proxmox, then start the Remove again.", address)
			}
		}
	}
	retained, err := x.r.State.RetainedVaultDisks(ctx, x.in.ID)
	if err != nil {
		return transient(CodeVaultPreserved, err)
	}
	// Before the first write anywhere: from here on the platform is not what it was (lossUnproven).
	if err := x.note(ctx, StageItem{ID: lostPlatformItem, State: "lost", Message: "The seed VM is gone from Proxmox and the platform cluster does not answer."}); err != nil {
		return err
	}
	provider, err := x.takeVaultProvider(ctx)
	if err != nil {
		return err
	}
	if err := x.closeVault(ctx); err != nil {
		return err
	}
	if _, err := x.disableProviders(ctx); err != nil {
		return err
	}
	if err := x.deleteTagged(ctx); err != nil {
		return err
	}
	handles := map[string]string{}
	for _, w := range append([]VaultWorkload{x.in.Status.Vault.Workload}, retained...) {
		for _, m := range w.members() {
			if m.VolumeHandle != "" {
				handles[m.ClaimUID] = m.VolumeHandle
			}
		}
	}
	var disks []Volume
	for _, uid := range (&vaultAbandon{in: x.in, retained: retained}).claims() {
		// Without a recorded volume, and also when a record is wrong, the name decides: the driver makes it of the claim's UID.
		handle := x.es.PVERegion() + "//" + x.in.Spec.Storage.Boot + "/" + vaultDiskName(uid)
		if h := handles[uid]; strings.HasSuffix(h, "/"+x.in.Spec.Storage.Boot+"/"+vaultDiskName(uid)) {
			handle = h
		}
		disks = append(disks, Volume{Handle: handle, Component: FeatureVault, PVC: FeatureVault + "/" + uid})
	}
	if err := x.deleteRecordedVolumes(ctx, disks); err != nil {
		return err
	}
	if err := x.endVault(ctx, records, provider); err != nil {
		return err
	}
	return x.note(ctx, StageItem{ID: FeatureVault, State: "deleted", Message: "The records of the Vault of a lost platform, with its provider and the bindings of every project. The items volume-* say which of its disks were deleted and which could not be checked."})
}

// dropVaultRecords leaves an installation without a Vault, whose settings can ask for a new one.
func (in *Installation) dropVaultRecords() {
	in.Spec.Vault, in.Status.Vault = nil, nil
	in.Status.Components = slices.DeleteFunc(in.Status.Components, func(c ComponentStatus) bool { return c.Name == FeatureVault })
	in.Status.Volumes = slices.DeleteFunc(in.Status.Volumes, vaultVolume)
	if in.Status.Providers != nil {
		in.Status.Providers.Vault = ""
	}
}
