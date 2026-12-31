package platformlife

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// The phases after raft_claim_pending. Each is committed before its work
// starts, and its work is safe to repeat.
const (
	vaultStarting          = "starting_voter"
	vaultVerifying         = "verifying_voter"
	vaultRemovingBootstrap = "removing_bootstrap"
	vaultRunning           = "running"
)

// VaultInstallStop is why an onboarding step does not go on. It names objects
// and numbers, never a credential, so an operator may read it.
type VaultInstallStop string

func (e VaultInstallStop) Error() string { return string(e) }

// VaultRefusal is err when an operator may read it, else closed.
func VaultRefusal(err, closed error) error {
	var stop VaultInstallStop
	if errors.As(err, &stop) {
		return stop
	}
	if errors.Is(err, ErrVaultSpace) || errors.Is(err, ErrRunActive) {
		return err
	}
	return closed
}

// VaultInstallProgress is where an onboarding stands. Waiting is empty at the
// end of it; else it says what the next call looks for.
type VaultInstallProgress struct {
	Phase   string `json:"phase"`
	Waiting string `json:"waiting,omitempty"`
}

type vaultInstallCluster interface {
	vaultWorkloadReader
	GetCR(context.Context, string, string, string, string, string) (map[string]any, error)
	CreateCoreUID(context.Context, string, map[string]any) (string, error)
	DeleteCoreUID(context.Context, string, string, string, string) error
	DryRunCreatePod(context.Context, string, map[string]any) error
}

type vaultInstallSeed interface {
	GetApplication(context.Context, string, string) (map[string]any, error)
	ApplyApplication(context.Context, map[string]any) error
}

// vaultVoter is what the installation asks of the voter through the private edge.
type vaultVoter interface {
	ActiveCluster(context.Context) (string, error)
	VerifyActive(context.Context, string) error
	WithProvisioner(context.Context, string, string, func(string) error) error
	WithVaultEvidence(context.Context, string, string, func(string) error) error
	CaptureRecoveryControl(context.Context, string, vault.RecoveryControl) (vault.RecoveryControl, error)
	CloseIdleConnections()
}

// vaultInstall brings one onboarding from its pending claim to a running voter,
// under the platform-run lock.
type vaultInstall struct {
	in   *Installation
	sec  *Secrets
	es   *externalservice.ExternalService
	bom  *BOM
	keys *textcrypt.BlobKeys
	seed vaultInstallSeed
	wl   vaultInstallCluster
	room func(context.Context) error
	dial func(ca, cert, key []byte) (vaultVoter, error)
	// save commits the next phase, together with set and the sealed bootstrap material.
	save func(ctx context.Context, next VaultOnboarding, set pgdoc.M) error
}

// ContinueVaultInstall takes an onboarding from its pending claim as far as it
// can go now and returns the phase. It does not wait for a machine: the same
// call again looks further. It runs no platform run and applies only Vault.
func (s *Store) ContinueVaultInstall(ctx context.Context, id, operation string, space VaultOnboardingSpace, claimCap VaultClaimCapacity) (VaultInstallProgress, error) {
	if s == nil || s.DB == nil || s.Keys == nil || s.enc == nil || !s.enc.HasKey() || !vaultInstallationID.MatchString(id) || space == nil || claimCap == nil {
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
		if in.Status.Vault == nil || !vaultUUIDs(operation) || in.Status.Vault.Onboarding.Operation != operation {
			return VaultInstallStop("This installation has no Vault onboarding with this operation ID.")
		}
		if progress.Phase = in.Status.Vault.Onboarding.Phase; progress.Phase == vaultRunning {
			return nil
		}
		bom, sec, err := s.vaultOnboardingSite(lc, in)
		if err != nil {
			return err
		}
		es, err := externalservice.NewRepo(s.DB).FindByID(lc, in.ServiceID)
		if err != nil || es == nil || !es.IsProxmox() {
			return ErrVaultUnavailable
		}
		seed, wl := RollClients(lc, in, sec)
		if seed == nil || wl == nil {
			return VaultInstallStop("The platform cluster could not be reached.")
		}
		v := &vaultInstall{in: in, sec: sec, es: es, bom: bom.For(in.Spec), keys: s.Keys, seed: seed, wl: wl,
			room: func(ctx context.Context) error {
				if err := space.CheckVaultOnboardingSpace(ctx, in, wl); err != nil {
					return err
				}
				return vaultDiskPreflight(ctx, in, seed, wl, claimCap, sec.CAPI)
			},
			dial: func(ca, cert, key []byte) (vaultVoter, error) {
				return in.newRenderVault(false).PrivateClient(ca, cert, key)
			},
			save: func(ctx context.Context, next VaultOnboarding, set pgdoc.M) error {
				return s.saveVaultInstall(ctx, in, sec, next, set)
			}}
		progress, err = v.run(lc)
		return err
	})
	if err == nil && !ran {
		err = ErrRunActive
	}
	return progress, err
}

// saveVaultInstall commits a phase with what it reached: set on the
// installation, and the sealed bootstrap material.
func (s *Store) saveVaultInstall(ctx context.Context, in *Installation, sec *Secrets, next VaultOnboarding, set pgdoc.M) error {
	return s.DB.WithTx(ctx, func(tc context.Context) error {
		old := in.Status.Vault.Onboarding
		set["status.vault.onboarding"], set["updatedAt"] = next, time.Now().UTC()
		ok, err := s.installations().SetFieldsOne(tc, pgdoc.M{"_id": in.ID, "status.vault.onboarding.phase": old.Phase, "status.vault.onboarding.operation": old.Operation, "status.vault.sealId": in.Status.Vault.SealID}, set, nil)
		if err != nil || !ok {
			return ErrVaultPreserved
		}
		ok, err = s.secrets().SetByID(tc, in.ID, pgdoc.M{"vault.bootstrap": sec.Vault.Bootstrap, "updatedAt": time.Now().UTC()}, nil)
		if err != nil || !ok {
			return ErrVaultPreserved
		}
		return nil
	})
}

// vaultOnboardingSite is what every step after the namespace needs, under the
// installation lock: an installed, idle platform with the pinned chart and the
// seal of this onboarding.
func (s *Store) vaultOnboardingSite(ctx context.Context, in *Installation) (*BOM, *Secrets, error) {
	if in.ProvisionedBy != ByPortal || !in.Installed() || in.Status.TargetBOM != nil || in.Status.Phase != PhaseReady || in.Status.Vault == nil || in.Status.Vault.Native != (VaultNativeRecord{}) || in.Status.Providers == nil || in.Status.Providers.ObjectStorage == "" || in.Status.Providers.Vault != "" || !in.Status.StoreBootstrapDone || !in.Spec.ObjectStore.enabled() || in.Validate() != nil {
		return nil, nil, ErrVaultPreserved
	}
	if run, err := s.ActiveRun(ctx, in.ID); err != nil || run != nil {
		return nil, nil, ErrRunActive
	}
	if jobs, err := s.vaultJob(ctx, in.ID); err != nil || jobs != nil {
		return nil, nil, ErrVaultPreserved
	}
	b, ok := Lookup(in.Status.BOM.SHA256)
	if !ok || b.Release != in.Status.BOM.Release {
		return nil, nil, ErrVaultUnavailable
	}
	c := b.Feature(FeatureVault)
	if c == nil || b.validateVaultComponent(*c) != nil {
		return nil, nil, ErrVaultUnavailable
	}
	sec, err := s.Secrets(ctx, in.ID)
	if err != nil || sec == nil || sec.ID != in.ID || sec.Vault.withKey(s.Keys, in.ID, in.Status.Vault.SealID, func([]byte) error { return nil }) != nil {
		return nil, nil, ErrVaultPreserved
	}
	return b.BOM, sec, nil
}

// newRenderVault is the render input before the workload is recorded. The
// native edge waits until the voter runs without its first-start file.
func (in *Installation) newRenderVault(bootstrap bool) *RenderVault {
	v := in.Spec.Vault
	return &RenderVault{Host: v.Host, Address: v.Address, SizeGiB: v.SizeGiB, TLS: v.TLS, SealID: in.Status.Vault.SealID, PortalSources: slices.Clone(v.PortalSources), Bootstrap: bootstrap}
}

func (v *vaultInstall) run(ctx context.Context) (VaultInstallProgress, error) {
	if err := v.checkStoredKeys(); err != nil {
		return VaultInstallProgress{Phase: v.in.Status.Vault.Onboarding.Phase}, err
	}
	for {
		p := VaultInstallProgress{Phase: v.in.Status.Vault.Onboarding.Phase}
		var step func(context.Context) (string, error)
		switch p.Phase {
		case vaultClaimPending:
			step = v.prepare
		case vaultStarting:
			step = v.start
		case vaultVerifying:
			step = v.verify
		case vaultRemovingBootstrap:
			step = v.removeBootstrap
		case vaultRunning:
			return p, nil
		default:
			return p, VaultInstallStop("An onboarding in phase " + p.Phase + " cannot continue: it needs a prepared Raft claim.")
		}
		var err error
		if p.Waiting, err = step(ctx); err != nil || p.Waiting != "" {
			return p, err
		}
	}
}

// checkStoredKeys refuses keys that an earlier build made without the recovery
// login, before a step creates or changes anything with them.
func (v *vaultInstall) checkStoredKeys() error {
	if v.sec.Vault.Bootstrap == (vaultCredentialBlob{}) {
		return nil
	}
	m, err := v.in.prepareVaultBootstrap(v.keys, v.sec, time.Now())
	if err != nil {
		return err
	}
	if m.Roles.Recovery == (vault.AppRole{}) {
		return VaultInstallStop("An earlier build made the keys of this onboarding, without the recovery login that a restore needs. This onboarding cannot go on, and this call changed nothing.")
	}
	return nil
}

func (v *vaultInstall) name() string { return "bao-" + v.in.ID }

func (v *vaultInstall) enter(ctx context.Context, phase string, set pgdoc.M) error {
	next := v.in.Status.Vault.Onboarding
	next.Phase = phase
	if err := v.save(ctx, next, set); err != nil {
		return err
	}
	v.in.Status.Vault.Onboarding = next
	return nil
}

func (v *vaultInstall) checkNamespace(ctx context.Context) error {
	if !vaultClaimNamespace(ctx, v.wl, v.in.ID, v.in.Status.Vault.Onboarding) {
		return VaultInstallStop("The namespace vault is not the one this onboarding created, or could not be read.")
	}
	return nil
}

// prepare is the last step that leaves nothing behind: it checks the room and
// makes the keys, which are committed before any of them leaves the portal.
func (v *vaultInstall) prepare(ctx context.Context) (string, error) {
	if err := v.checkNamespace(ctx); err != nil {
		return "", err
	}
	app, err := v.seed.GetApplication(ctx, argoNamespace, applicationName(*v.bom.Feature(FeatureVault)))
	if err != nil {
		return "", ErrVaultUnavailable
	}
	if app != nil {
		return "", VaultInstallStop("Argo CD already has a Vault application that this onboarding did not make.")
	}
	if err := v.room(ctx); err != nil {
		return "", err
	}
	// A refusal here would otherwise only show as a pod that never appears.
	if err := v.wl.DryRunCreatePod(ctx, FeatureVault, v.probePod()); err != nil {
		var refused *kamajik8s.APIError
		if errors.As(err, &refused) && refused.Status >= http.StatusBadRequest && refused.Status < http.StatusInternalServerError {
			return "", VaultInstallStop("The platform cluster does not admit the voter's pod: " + clip(err.Error()))
		}
		return "", ErrVaultUnavailable
	}
	if _, err := v.in.prepareVaultBootstrap(v.keys, v.sec, time.Now()); err != nil {
		return "", err
	}
	return "", v.enter(ctx, vaultStarting, pgdoc.M{})
}

// probePod has what admission rules of the chart's voter look at, and no volume.
func (v *vaultInstall) probePod() map[string]any {
	return map[string]any{"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": v.name() + "-admission", "namespace": FeatureVault, "labels": map[string]any{"app": "proxcloud-vault", "installation": v.in.ID}},
		"spec": map[string]any{
			"nodeSelector": map[string]any{GroupLabel: GroupSystem}, "automountServiceAccountToken": false, "enableServiceLinks": false,
			"securityContext": map[string]any{"runAsNonRoot": true, "runAsUser": 10001, "runAsGroup": 10001, "fsGroup": 10001, "seccompProfile": map[string]any{"type": "RuntimeDefault"}},
			"containers": []any{map[string]any{"name": "openbao", "image": "docker.io/openbao/openbao",
				"securityContext": map[string]any{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "capabilities": map[string]any{"drop": []any{"ALL"}}},
				"resources":       map[string]any{"requests": map[string]any{"cpu": "500m", "memory": "1Gi"}, "limits": map[string]any{"memory": "1Gi"}}}},
		}}
}

// start sends the keys and applies only the vault Application, with the
// first-start file.
func (v *vaultInstall) start(ctx context.Context) (string, error) {
	if err := v.secrets(ctx); err != nil {
		return "", err
	}
	if err := v.apply(ctx, true); err != nil {
		return "", err
	}
	return "", v.enter(ctx, vaultVerifying, pgdoc.M{})
}

func (v *vaultInstall) apply(ctx context.Context, bootstrap bool) error {
	in := (&acq{in: v.in, sec: v.sec, es: v.es, bom: v.bom, run: &Run{}}).renderInput()
	in.Vault = v.in.newRenderVault(bootstrap)
	c := *v.bom.Feature(FeatureVault)
	p, err := componentPart(v.bom, c, in)
	if err != nil {
		return VaultInstallStop(clip(err.Error()))
	}
	app, err := renderApplication(v.bom, in, c, p, map[string]bool{})
	if err != nil {
		return VaultInstallStop(clip(err.Error()))
	}
	if v.seed.ApplyApplication(ctx, app) != nil {
		return VaultInstallStop("Argo CD did not take the Vault application. Continue again.")
	}
	return nil
}

// secrets creates the four Secrets of the first start.
func (v *vaultInstall) secrets(ctx context.Context) error {
	if _, err := v.sealSecret(ctx); err != nil {
		return err
	}
	m, err := v.in.prepareVaultBootstrap(v.keys, v.sec, time.Now())
	if err != nil {
		return err
	}
	initialize, err := m.Roles.SelfInit()
	if err != nil {
		return err
	}
	for suffix, data := range map[string]map[string][]byte{
		"-tls":       {"tls.crt": m.Server.Cert, "tls.key": m.Server.Key},
		"-edge-tls":  {"tls.crt": m.Edge.Cert, "tls.key": m.Edge.Key, "client-ca.crt": m.ClientCA.Cert, "server-ca.crt": m.ServerCA.Cert},
		"-bootstrap": {"initialize.json": initialize},
	} {
		if _, err := v.secret(ctx, suffix, false, data); err != nil {
			return err
		}
	}
	return nil
}

func (v *vaultInstall) sealSecret(ctx context.Context) (uid string, err error) {
	if err := v.checkNamespace(ctx); err != nil {
		return "", err
	}
	id := v.in.Status.Vault.SealID
	err = v.sec.Vault.withKey(v.keys, v.in.ID, id, func(key []byte) (err error) {
		uid, err = v.secret(ctx, "-seal-"+id, true, map[string][]byte{"current.key": key})
		return err
	})
	return uid, err
}

// secret creates one Secret, or confirms that the one there is ours byte for byte.
func (v *vaultInstall) secret(ctx context.Context, suffix string, immutable bool, data map[string][]byte) (string, error) {
	name := v.name() + suffix
	want := map[string]any{}
	for k, b := range data {
		want[k] = base64.StdEncoding.EncodeToString(b)
	}
	live, err := v.wl.GetCore(ctx, "secrets", FeatureVault, name)
	if err == nil && live == nil {
		obj := map[string]any{"apiVersion": "v1", "kind": "Secret", "type": "Opaque", "data": want,
			"metadata": map[string]any{"name": name, "namespace": FeatureVault, "labels": map[string]any{
				"installation": v.in.ID, "app.kubernetes.io/managed-by": ManagedBy, "proxcloud.io/vault-operation": v.in.Status.Vault.Onboarding.Operation}}}
		if immutable {
			obj["immutable"] = true
		}
		// Whatever the answer was: only the content read back counts.
		_, _ = v.wl.CreateCoreUID(ctx, "secrets", obj)
		live, err = v.wl.GetCore(ctx, "secrets", FeatureVault, name)
	}
	if err != nil || live == nil {
		return "", VaultInstallStop("The Secret vault/" + name + " could not be written or read. Continue again.")
	}
	uid := str(live, "metadata", "uid")
	if !vaultUUIDs(uid) || live["type"] != "Opaque" || immutable && live["immutable"] != true || dig(live, "metadata", "deletionTimestamp") != nil || !reflect.DeepEqual(live["data"], want) {
		return "", VaultInstallStop("The Secret vault/" + name + " has other content than this onboarding made.")
	}
	return uid, nil
}

// verify records the workload once the disk is the one of our claim, the voter
// takes the login that only our first-start file creates, and the last request
// of that file is done. The next phase restarts the voter: OpenBao refuses to
// open a disk again on which its first start was cut off.
func (v *vaultInstall) verify(ctx context.Context) (string, error) {
	sealUID, err := v.sealSecret(ctx)
	if err != nil {
		return "", err
	}
	o := v.in.Status.Vault.Onboarding
	pvc, err := v.wl.GetCore(ctx, "persistentvolumeclaims", FeatureVault, "raft-"+v.name()+"-0")
	if err != nil {
		return "", ErrVaultUnavailable
	}
	if str(pvc, "metadata", "uid") != o.ClaimUID {
		return "", VaultInstallStop("The Raft claim is gone or was replaced: it is not the one this onboarding created.")
	}
	if str(pvc, "status", "phase") == "Pending" {
		return v.waiting(ctx, "Waiting for the voter's disk."), nil
	}
	pv, err := v.wl.GetClusterScoped(ctx, "", "v1", "persistentvolumes", "pvc-"+o.ClaimUID)
	if err != nil {
		return "", ErrVaultUnavailable
	}
	volumeUID, handle, ok := v.in.vaultDisk(v.es.PVERegion(), pvc, pv)
	if !ok {
		return "", VaultInstallStop("The disk bound to the Raft claim is not the one the platform's storage driver makes for it. Nothing was recorded.")
	}
	m, err := v.in.prepareVaultBootstrap(v.keys, v.sec, time.Now())
	if err != nil {
		return "", err
	}
	c, err := v.dial(m.ServerCA.Cert, m.Client.Cert, m.Client.Key)
	if err != nil {
		return "", ErrVaultPreserved
	}
	defer c.CloseIdleConnections()
	cluster, err := c.ActiveCluster(ctx)
	switch {
	case errors.Is(err, vault.ErrUnavailable):
		return v.waiting(ctx, "Waiting for the voter to answer on its private address."), nil
	case err != nil:
		return "", VaultInstallStop("What answers on Vault's private address is not an active voter of the pinned version.")
	}
	login := m.Roles.Provisioner
	switch err := c.WithProvisioner(ctx, login.RoleID, login.SecretID, func(string) error { return nil }); {
	case errors.Is(err, vault.ErrDenied), errors.Is(err, vault.ErrInvalid), errors.Is(err, vault.ErrIdentity):
		return "", VaultInstallStop("The voter refuses the login that its first start creates, so the disk is not taken for new and nothing was recorded. Seconds after a start this can pass: continue again. If it stays, the first start did not finish.")
	case err != nil:
		return v.waiting(ctx, "Waiting for the voter's first start to finish."), nil
	}
	switch err := firstStartDone(ctx, c, m.Roles.Evidence); {
	case errors.Is(err, vault.ErrIdentity):
		return "", VaultInstallStop("The control data in the voter is not what its first start writes. Nothing was recorded.")
	case err != nil:
		return v.waiting(ctx, "Waiting for the voter's first start to write its control data, which it does last. If this stays for minutes, look at the voter's log."), nil
	}
	sum := func(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
	s := v.in.Spec.Vault
	v.in.Status.Vault.Workload = VaultWorkload{Host: s.Host, Address: s.Address, SizeGiB: s.SizeGiB, ClusterID: cluster,
		NamespaceUID: o.NamespaceUID, ClaimUID: o.ClaimUID, VolumeUID: volumeUID, VolumeHandle: handle, SealSecretUID: sealUID,
		ServerCASum: sum(m.ServerCA.Cert), ClientCertSum: sum(m.Client.Cert)}
	r := v.in.recordedVault()
	if r == nil || v.in.verifyVaultMounts(ctx, v.wl, v.sec, v.keys, r) != nil {
		v.in.Status.Vault.Workload = VaultWorkload{}
		return "", ErrVaultPreserved
	}
	if err := v.enter(ctx, vaultRemovingBootstrap, pgdoc.M{"status.vault.workload": v.in.Status.Vault.Workload}); err != nil {
		v.in.Status.Vault.Workload = VaultWorkload{}
		return "", err
	}
	return "", nil
}

// firstStartDone reads what vault.BootstrapRoles.SelfInit writes last, and uses
// its Transit key, with the login that may.
func firstStartDone(ctx context.Context, c vaultVoter, evidence vault.AppRole) error {
	return c.WithVaultEvidence(ctx, evidence.RoleID, evidence.SecretID, func(token string) error {
		_, err := c.CaptureRecoveryControl(ctx, token, vault.RecoveryControl{})
		return err
	})
}

// removeBootstrap takes the first-start file away and proves that the voter
// opens the same storage without it.
func (v *vaultInstall) removeBootstrap(ctx context.Context) (string, error) {
	r := v.in.recordedVault()
	if r == nil {
		return "", ErrVaultPreserved
	}
	if v.in.verifyVaultMounts(ctx, v.wl, v.sec, v.keys, r) != nil {
		return "", VaultInstallStop("The recorded namespace, disk or seal is not what the platform cluster has now, or could not be read.")
	}
	if err := v.apply(ctx, false); err != nil {
		return "", err
	}
	set, err := v.wl.GetCR(ctx, "apps", "v1", "statefulsets", FeatureVault, v.name())
	if err != nil {
		return "", ErrVaultUnavailable
	}
	if set == nil || mountsBootstrap(dig(set, "spec", "template")) || dig(set, "metadata", "generation") != dig(set, "status", "observedGeneration") {
		return v.waiting(ctx, "Waiting for Argo CD to take the first-start file out of the voter."), nil
	}
	// Only now: a pod of the old template could not start without the Secret.
	secret := v.name() + "-bootstrap"
	live, err := v.wl.GetCore(ctx, "secrets", FeatureVault, secret)
	if err != nil {
		return "", ErrVaultUnavailable
	}
	if live != nil {
		if str(live, "metadata", "labels", "proxcloud.io/vault-operation") != v.in.Status.Vault.Onboarding.Operation {
			return "", VaultInstallStop("The Secret vault/" + secret + " is not the one this onboarding created.")
		}
		if v.wl.DeleteCoreUID(ctx, "secrets", FeatureVault, secret, str(live, "metadata", "uid")) != nil {
			return "", ErrVaultUnavailable
		}
	}
	pod, err := v.wl.GetCore(ctx, "pods", FeatureVault, v.name()+"-0")
	if err != nil {
		return "", ErrVaultUnavailable
	}
	// The chart updates OnDelete: the pod takes the new template only when it is made again.
	if pod != nil && mountsBootstrap(pod) && dig(pod, "metadata", "deletionTimestamp") == nil {
		if v.wl.DeleteCoreUID(ctx, "pods", FeatureVault, v.name()+"-0", str(pod, "metadata", "uid")) != nil {
			return "", ErrVaultUnavailable
		}
	}
	if pod == nil || mountsBootstrap(pod) || dig(pod, "metadata", "deletionTimestamp") != nil || condition(pod, "Ready") != "True" {
		return v.waiting(ctx, "Waiting for the voter to restart without its first-start file."), nil
	}
	m, err := v.in.prepareVaultBootstrap(v.keys, v.sec, time.Now())
	if err != nil {
		return "", err
	}
	c, err := v.dial(m.ServerCA.Cert, m.Client.Cert, m.Client.Key)
	if err != nil {
		return "", ErrVaultPreserved
	}
	defer c.CloseIdleConnections()
	switch err := c.VerifyActive(ctx, v.in.Status.Vault.Workload.ClusterID); {
	case errors.Is(err, vault.ErrUnavailable):
		return v.waiting(ctx, "Waiting for the restarted voter to answer on its private address."), nil
	case err != nil:
		return "", VaultInstallStop("After its restart the voter is not the recorded Vault cluster. Keep the disk and look at the voter's log.")
	}
	chart, now := v.bom.Feature(FeatureVault), time.Now().UTC()
	components := append(slices.Clone(v.in.Status.Components), ComponentStatus{Name: FeatureVault, Cluster: ClusterWorkload, Version: chart.Chart.Version, Digest: chart.Chart.Digest, AppliedAt: &now, Managed: true})
	if err := v.enter(ctx, vaultRunning, pgdoc.M{"status.components": components}); err != nil {
		return "", err
	}
	v.in.Status.Components = components
	return "", nil
}

// mountsBootstrap: the pod, or pod template, has the first-start file.
func mountsBootstrap(pod any) bool {
	volumes, _ := dig(pod, "spec", "volumes").([]any)
	return slices.ContainsFunc(volumes, func(vol any) bool { return dig(vol, "name") == "bootstrap" })
}

// waiting adds to what it waits for why that may take long: what Argo CD or the scheduler says.
func (v *vaultInstall) waiting(ctx context.Context, what string) string {
	app, err := v.seed.GetApplication(ctx, argoNamespace, applicationName(*v.bom.Feature(FeatureVault)))
	if err == nil && app != nil {
		if state, detail, ok := appState(app); !ok {
			what += " Argo CD: " + clip(strings.TrimSpace(state+" "+detail))
		}
	}
	if pod, err := v.wl.GetCore(ctx, "pods", FeatureVault, v.name()+"-0"); err == nil {
		if c := cond(pod, "PodScheduled"); str(c, "status") == "False" {
			what += " Kubernetes: " + clip(str(c, "message"))
		}
	}
	return what
}
