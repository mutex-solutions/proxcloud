package platformlife

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

const (
	// vaultAbandoning is committed before the first delete: no other step goes
	// on from it, and recordedVault is closed. VaultAbandoned is only answered.
	vaultAbandoning = "abandoning"
	VaultAbandoned  = "abandoned"
)

type vaultAbandonSeed interface {
	GetApplication(context.Context, string, string) (map[string]any, error)
	DeleteApplicationUID(context.Context, string, string, string) error
}

type vaultAbandonCluster interface {
	GetNamespace(context.Context, string) (map[string]any, error)
	DeleteNamespaceUID(context.Context, string, string) error
	GetCore(context.Context, string, string, string) (map[string]any, error)
	ReadVolumeInventory(context.Context, [2]string) (*kamajik8s.VolumeInventory, error)
	ListSecrets(context.Context, string, string) ([]map[string]any, error)
	ListConfigMaps(context.Context, string, string) ([]map[string]any, error)
	ListPods(context.Context, string, string) ([]map[string]any, error)
	ListServices(context.Context, string) ([]map[string]any, error)
	ListCRs(context.Context, string, string, string, string, string) ([]map[string]any, error)
}

// vaultAbandon takes back one onboarding that was never published, under the
// platform-run lock. It deletes only the Application and the namespace, each by
// UID, after it has read everything in them; the recorded claim and its disk go
// with the namespace.
type vaultAbandon struct {
	in   *Installation
	sec  *Secrets
	seed vaultAbandonSeed
	wl   vaultAbandonCluster
	// disk returns the Proxmox node that still has the volume, "" when none has.
	disk func(ctx context.Context, volume string) (string, error)
	// platformGoes: a Remove deletes the whole cluster next, so only the disks are compared with the records.
	platformGoes bool
	retained     []VaultWorkload // the disks that recoveries left in the namespace
	// users removes the backup users from the internal object store.
	users func(context.Context) error
	// begin commits the phase abandoning, clear the end: no Vault on this installation.
	begin, clear func(context.Context) error
}

// AbandonVaultOnboarding removes a Vault installation that was never published,
// so that the platform can be changed again and a new onboarding can start. It
// does not wait for Kubernetes: the same call again looks further. A refusal
// before the phase abandoning changes nothing.
func (s *Store) AbandonVaultOnboarding(ctx context.Context, id string, rev int64) (VaultInstallProgress, error) {
	if s == nil || s.DB == nil || !vaultInstallationID.MatchString(id) {
		return VaultInstallProgress{}, ErrVaultUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	progress, ran := VaultInstallProgress{}, false
	err := s.DB.WithTryAdvisoryLock(ctx, "platform-run:"+id, func(lc context.Context) error {
		ran = true
		in, err := s.Get(lc, id)
		if err != nil {
			return ErrVaultUnavailable
		}
		if in.Status.Vault == nil || !vaultUUIDs(in.Status.Vault.Onboarding.Operation) {
			return VaultInstallStop("This installation has no Vault onboarding.")
		}
		progress.Phase = in.Status.Vault.Onboarding.Phase
		if in.Rev != rev {
			return VaultInstallStop("The installation has changed: read it again and use its current rev.")
		}
		if run, err := s.ActiveRun(lc, id); err != nil || run != nil {
			return ErrRunActive
		}
		if err := s.vaultNeverPublished(lc, in); err != nil {
			return err
		}
		sec, err := s.Secrets(lc, id)
		if err != nil || sec == nil || sec.ID != id {
			return ErrVaultUnavailable
		}
		es, err := externalservice.NewRepo(s.DB).FindByID(lc, in.ServiceID)
		if err != nil || es == nil || !es.IsProxmox() {
			return ErrVaultUnavailable
		}
		seed, wl := RollClients(lc, in, sec)
		if seed == nil || wl == nil {
			return VaultInstallStop("The platform cluster could not be reached. Nothing was changed by this call.")
		}
		progress, err = (&vaultAbandon{in: in, sec: sec, seed: seed, wl: wl,
			disk: func(ctx context.Context, volume string) (string, error) {
				csi, err := TokenClient(es, sec.CSI)
				if err != nil || csi == nil {
					return "", errors.New("the storage driver's token is not usable")
				}
				return findVolume(ctx, csi, "", in.Spec.Storage.Boot, volume)
			},
			users: func(ctx context.Context) error {
				if sec.StoreRoots == nil || sec.StoreRoots.Internal == nil {
					return ErrVaultBackup
				}
				return in.removeVaultBackupUsers(ctx, *sec.StoreRoots.Internal, client.RemoveBackupUser)
			},
			begin: func(ctx context.Context) error {
				next := in.Status.Vault.Onboarding
				next.Phase = vaultAbandoning
				return checkpointOnboarding(ctx, s, id, in.Status.Vault.SealID, in.Status.Vault.Onboarding, next)
			},
			clear: func(ctx context.Context) error { return s.clearVault(ctx, in) },
		}).run(lc)
		return err
	})
	if err == nil && !ran {
		err = ErrRunActive
	}
	return progress, err
}

// vaultNeverPublished: no customer can have put anything into this Vault. Only
// publication makes a provider, only a provider gets a binding, and only a
// binding's grants and items follow the genesis entry of the journal.
func (s *Store) vaultNeverPublished(ctx context.Context, in *Installation) error {
	rows, err := externalservice.NewRepo(s.DB).FindAll(ctx)
	if err != nil {
		return ErrVaultUnavailable
	}
	bindings, err := s.DB.C("vault_bindings").Count(ctx, pgdoc.M{"owner.installationId": in.ID})
	if err != nil {
		return ErrVaultUnavailable
	}
	r, err := s.vaultJob(ctx, in.ID)
	if err != nil {
		return ErrVaultUnavailable
	}
	if in.Status.Providers != nil && in.Status.Providers.Vault != "" || bindings != 0 ||
		slices.ContainsFunc(rows, func(es externalservice.ExternalService) bool { // one whose data is gone is of an earlier platform
			return es.Provider() == FeatureVault && es.PlatformInstallation() == in.ID && es.Config[externalservice.DataGoneKey] == nil
		}) ||
		r != nil && (r.Head.Sequence > 1 || r.Recovery.Phase != "" || r.Pending != nil && r.Pending.Action != "genesis") {
		return VaultInstallStop("This Vault was published, used or put into recovery, so it can hold customer data. It cannot be abandoned.")
	}
	return nil
}

func (a *vaultAbandon) run(ctx context.Context) (VaultInstallProgress, error) {
	p := VaultInstallProgress{Phase: a.in.Status.Vault.Onboarding.Phase}
	app, ns, pv, err := a.survey(ctx)
	if err != nil {
		return p, err
	}
	if p.Phase != vaultAbandoning {
		if err := a.begin(ctx); err != nil {
			return p, err
		}
		p.Phase = vaultAbandoning
	}
	// First Argo CD, which would make the namespace again. The portal gives its
	// Applications no finalizer: the objects stay until the namespace goes.
	if app != nil {
		if a.seed.DeleteApplicationUID(ctx, argoNamespace, vaultApplication, str(app, "metadata", "uid")) != nil {
			return p, VaultInstallStop("Argo CD's Vault application could not be deleted: " + a.again() + ".")
		}
		if app, err = a.seed.GetApplication(ctx, argoNamespace, vaultApplication); err != nil || app != nil {
			p.Waiting = "Waiting for Argo CD's Vault application to go."
			return p, nil
		}
	}
	if ns != nil {
		if dig(ns, "metadata", "deletionTimestamp") == nil && a.wl.DeleteNamespaceUID(ctx, FeatureVault, str(ns, "metadata", "uid")) != nil {
			return p, VaultInstallStop("The namespace vault could not be deleted: " + a.again() + ".")
		}
		p.Waiting = "Waiting for Kubernetes to delete the namespace vault with everything in it."
		return p, nil
	}
	if pv != "" {
		p.Waiting = "Waiting for the storage driver to delete the disk of the volume " + pv + ". If it stays, read its events and its reclaim policy."
		return p, nil
	}
	// Kubernetes forgets a disk that was still being made when its claim went,
	// so the store itself is asked. Without a voter nothing asked for a disk.
	if a.started() {
		for _, uid := range a.claims() {
			disk := vaultDiskName(uid)
			node, err := a.disk(ctx, disk)
			if err != nil {
				return p, VaultInstallStop("Proxmox could not confirm that the disk " + disk + " is gone: " + clip(err.Error()))
			}
			if node != "" {
				p.Waiting = "Waiting for the disk " + disk + " to go from " + a.in.Spec.Storage.Boot + " on node " + node + "."
				return p, nil
			}
		}
	}
	// A new onboarding makes new passwords, and the store never changes the one
	// of a user it has. Before the voter was recorded there are no users.
	if a.in.Status.Vault.Workload != (VaultWorkload{}) && a.users(ctx) != nil {
		return p, VaultInstallStop("The backup users of this Vault could not be removed from the internal object store. Abandon again when the store answers.")
	}
	if err := a.clear(ctx); err != nil {
		return p, err
	}
	return VaultInstallProgress{Phase: VaultAbandoned}, nil
}

var vaultApplication = applicationName(Component{Name: FeatureVault, Cluster: ClusterWorkload})

// vaultDiskName is what the storage driver calls the disk of a claim.
func vaultDiskName(claimUID string) string { return "vm-9999-pvc-" + claimUID }

// claims are the UIDs of every claim that was recorded for a voter, also of the disks that recoveries left.
func (a *vaultAbandon) claims() (uids []string) {
	add := func(uid string) {
		if uid != "" && !slices.Contains(uids, uid) {
			uids = append(uids, uid)
		}
	}
	for i := range vaultHAVoters {
		add(a.in.Status.Vault.Onboarding.claim(i).ClaimUID)
	}
	for _, w := range append([]VaultWorkload{a.in.Status.Vault.Workload}, a.retained...) {
		for _, m := range w.members() {
			add(m.ClaimUID)
		}
	}
	return uids
}

// started: the keys were made, which is committed before anything can use the claim.
func (a *vaultAbandon) started() bool {
	return a.in.Status.Vault.Workload != (VaultWorkload{}) || a.sec.Vault != nil && a.sec.Vault.Bootstrap != (vaultCredentialBlob{})
}

func (a *vaultAbandon) again() string {
	if a.platformGoes {
		return "start the Remove again"
	}
	return "abandon again"
}

// survey returns what is left of this onboarding: the Application, the
// namespace and the name of the volume. Anything it did not make stops the
// action before a delete; the operator decides about that object.
func (a *vaultAbandon) survey(ctx context.Context) (app, ns map[string]any, volume string, err error) {
	id, o := a.in.ID, a.in.Status.Vault.Onboarding
	stop := func(what string) (map[string]any, map[string]any, string, error) {
		return nil, nil, "", VaultInstallStop(what)
	}
	byHand := " Nothing was deleted now. Look at it, and when it is not needed any more delete it yourself and " + a.again() + "."
	if app, err = a.seed.GetApplication(ctx, argoNamespace, vaultApplication); err != nil {
		return stop("Argo CD's applications could not be read.")
	}
	if app != nil && (!a.started() || str(app, "metadata", "uid") == "" || str(app, "metadata", "labels", "app.kubernetes.io/managed-by") != ManagedBy ||
		str(app, "metadata", "labels", "proxcloud.io/platform-installation") != id || str(app, "metadata", "labels", "proxcloud.io/component") != FeatureVault) {
		return stop("Argo CD has a Vault application that this onboarding did not make." + byHand)
	}
	if ns, err = a.wl.GetNamespace(ctx, FeatureVault); err != nil {
		return stop("The namespace vault could not be read.")
	}
	uid := str(ns, "metadata", "uid")
	if ns != nil && (uid == "" || o.NamespaceUID != "" && uid != o.NamespaceUID || str(ns, "metadata", "labels", "installation") != id ||
		str(ns, "metadata", "labels", "app.kubernetes.io/managed-by") != ManagedBy || str(ns, "metadata", "labels", "proxcloud.io/vault-operation") != o.Operation) {
		return stop("The namespace vault is not the one this onboarding created." + byHand)
	}
	inv, err := a.wl.ReadVolumeInventory(ctx, [2]string{FeatureVault, "kube-system"})
	if err != nil || inv == nil || inv.PVs == nil || inv.Claims == nil {
		return stop("The volumes of the platform cluster could not be read completely.")
	}
	recorded := a.claims()
	for _, pv := range inv.PVs {
		if str(pv, "spec", "claimRef", "namespace") != FeatureVault {
			continue
		}
		volume = str(pv, "metadata", "name")
		claim := str(pv, "spec", "claimRef", "uid")
		handle := strings.SplitN(str(pv, "spec", "csi", "volumeHandle"), "/", 4)
		if !slices.Contains(recorded, claim) || volume != "pvc-"+claim || str(pv, "spec", "csi", "driver") != csiDriver ||
			len(handle) != 4 || handle[2] != a.in.Spec.Storage.Boot || handle[3] != vaultDiskName(claim) {
			return stop("The volume " + volume + " belongs to the namespace vault, but it is not the disk of a claim this onboarding created." + byHand)
		}
	}
	if ns == nil || dig(ns, "metadata", "deletionTimestamp") != nil {
		return app, ns, volume, nil
	}
	for _, claim := range inv.Claims {
		name := str(claim, "metadata", "name")
		if str(claim, "metadata", "namespace") != FeatureVault || a.ourClaim(ctx, name, str(claim, "metadata", "uid"), str(claim, "spec", "volumeName")) {
			continue
		}
		return stop("The claim vault/" + name + " is not one this onboarding recorded, and it can have a disk." + byHand)
	}
	if a.platformGoes {
		return app, ns, volume, nil
	}
	for _, k := range []struct {
		kind string
		list func() ([]map[string]any, error)
	}{
		{"Secret", func() ([]map[string]any, error) { return a.wl.ListSecrets(ctx, FeatureVault, "") }},
		{"ConfigMap", func() ([]map[string]any, error) { return a.wl.ListConfigMaps(ctx, FeatureVault, "") }},
		{"Pod", func() ([]map[string]any, error) { return a.wl.ListPods(ctx, FeatureVault, "") }},
		{"Service", func() ([]map[string]any, error) { return a.wl.ListServices(ctx, FeatureVault) }},
		{"StatefulSet", func() ([]map[string]any, error) {
			return a.wl.ListCRs(ctx, "apps", "v1", "statefulsets", FeatureVault, "")
		}},
		{"Deployment", func() ([]map[string]any, error) {
			return a.wl.ListCRs(ctx, "apps", "v1", "deployments", FeatureVault, "")
		}},
	} {
		items, err := k.list()
		if err != nil {
			return stop("The namespace vault could not be read completely.")
		}
		for _, obj := range items {
			if !a.ourObject(k.kind, obj) {
				return stop("The " + k.kind + " vault/" + str(obj, "metadata", "name") + " was not made by this onboarding." + byHand)
			}
		}
	}
	return app, ns, volume, nil
}

// ourClaim: the claim of the recorded 201, with no volume but the one made for
// it. When that answer was lost, a claim that is still exactly what was sent
// and that no voter could use has no disk, so nothing can be lost with it.
func (a *vaultAbandon) ourClaim(ctx context.Context, name, uid, volume string) bool {
	o := a.in.Status.Vault.Onboarding
	if uid == "" || o.NamespaceUID == "" {
		return false
	}
	if recorded := a.claims(); len(recorded) != 0 {
		return slices.Contains(recorded, uid) && (volume == "" || volume == "pvc-"+uid)
	}
	i := slices.IndexFunc([]int{0, 1, 2}[:o.voters()], func(i int) bool { return a.in.vaultNames().claim(i).Name() == name })
	if o.ClassUID == "" || volume != "" || a.started() || i < 0 {
		return false
	}
	live, err := a.wl.GetCore(ctx, "persistentvolumeclaims", FeatureVault, name)
	if err != nil {
		return false
	}
	sent := a.in.vaultNames().claim(i)
	sent.Operation, sent.NamespaceUID, sent.SizeGiB = o.Operation, o.NamespaceUID, o.ClaimGiB
	got, err := sent.ConfirmPending(live)
	return err == nil && got.UID == uid
}

// ourObject: made by the portal for this operation, or by the chart, which
// names everything after the installation and makes no Secret.
func (a *vaultAbandon) ourObject(kind string, obj map[string]any) bool {
	name := str(obj, "metadata", "name")
	if str(obj, "metadata", "labels", "proxcloud.io/vault-operation") == a.in.Status.Vault.Onboarding.Operation {
		return true
	}
	if kind == "Secret" {
		uid := a.in.Status.Vault.Native.TLSSecretUID
		return uid != "" && str(obj, "metadata", "uid") == uid
	}
	base := "bao-" + a.in.ID
	return a.started() && (name == base || strings.HasPrefix(name, base+"-")) || kind == "ConfigMap" && name == "kube-root-ca.crt"
}

// removeVaultBackupUsers deletes the two users that PrepareVaultBackupStore
// makes. The bucket stays, with the journal and the snapshots of the old cluster ID.
func (in *Installation) removeVaultBackupUsers(ctx context.Context, root S3Key, remove func(context.Context, client.ObjectStoreConfig, string) error) error {
	var users [2]S3Key
	for i, prefix := range []string{"pc-vault-write-", "pc-vault-read-"} {
		k, err := newS3Key("")
		if err != nil {
			return err
		}
		users[i] = S3Key{AccessKey: prefix + in.ID, SecretKey: k.SecretKey} // the secret is not sent
	}
	_, err := in.prepareVaultBackupStore(ctx, root, users[0], users[1], func(ctx context.Context, cfg client.ObjectStoreConfig, _, user, _ string, _ map[string]any) error {
		return remove(ctx, cfg, user)
	})
	return err
}

// archiveVaultJob keeps the maintenance record, the portal's head of the old
// journal, under the old cluster's name.
func (s *Store) archiveVaultJob(tc context.Context, id string) error {
	r, err := s.vaultJob(tc, id)
	if err != nil {
		return ErrVaultPreserved
	}
	if r == nil {
		return nil
	}
	r.ID = id + "/" + r.ClusterID
	if _, err := s.vaultJobs().InsertOne(tc, r); err != nil {
		return ErrVaultPreserved
	}
	if ok, err := s.vaultJobs().DeleteByID(tc, id); err != nil || !ok {
		return ErrVaultPreserved
	}
	return nil
}

// clearVault ends the onboarding in one commit.
func (s *Store) clearVault(ctx context.Context, in *Installation) error {
	return s.DB.WithTx(ctx, func(tc context.Context) error {
		if err := s.archiveVaultJob(tc, in.ID); err != nil {
			return err
		}
		now, v := time.Now().UTC(), in.Status.Vault
		ok, err := s.installations().SetFieldsOne(tc, pgdoc.M{"_id": in.ID, "rev": in.Rev, "status.vault.onboarding.phase": vaultAbandoning, "status.vault.onboarding.operation": v.Onboarding.Operation, "status.vault.sealId": v.SealID},
			pgdoc.M{"status.components": slices.DeleteFunc(slices.Clone(in.Status.Components), func(c ComponentStatus) bool { return c.Name == FeatureVault }),
				"status.volumes": slices.DeleteFunc(slices.Clone(in.Status.Volumes), vaultVolume), "rev": in.Rev + 1, "updatedAt": now}, []string{"spec.vault", "status.vault"})
		if err != nil || !ok {
			return ErrVaultPreserved
		}
		if ok, err := s.secrets().SetByID(tc, in.ID, pgdoc.M{"updatedAt": now}, []string{"vault"}); err != nil || !ok {
			return ErrVaultPreserved
		}
		return nil
	})
}
