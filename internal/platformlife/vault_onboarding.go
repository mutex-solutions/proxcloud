package platformlife

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// Only a successful create response can advance an empty UID. A lost POST
// leaves the intent visible for operator reconciliation; no takeover or delete.
type VaultOnboarding struct {
	Operation    string `json:"operation"`
	Phase        string `json:"phase"`
	NamespaceUID string `json:"namespaceUid,omitempty"`
	ClassUID     string `json:"classUid,omitempty"`
	ClaimUID     string `json:"claimUid,omitempty"`
	ClaimVersion string `json:"claimVersion,omitempty"`
	ClaimGiB     int    `json:"claimGiB,omitempty"`
	// Only for an installation that begins with three voters: 3, and the claims
	// of the second and the third.
	Replicas int                                  `json:"replicas,omitempty"`
	Peers    [vaultHAVoters - 1]VaultClaimReceipt `json:"peers,omitzero"`
}
type VaultOnboardingSpace interface {
	CheckVaultOnboardingSpace(context.Context, *Installation, *kamajik8s.Client) error
}

// vaultStandaloneOnly refuses a distributed store: what its four drives leave to a backup is not measured.
const vaultStandaloneOnly = VaultInstallStop("Vault keeps its backups in the internal object store and needs a store of mode standalone. The store of this site is distributed, so Vault cannot be prepared here.")

const (
	vaultNSIntent       = "creating_namespace"
	vaultNamespaceReady = "namespace_prepared"
)

// VaultCheck is the Check row of what Vault alone needs, while this release has Vault or the settings do. guard is
// whether the organization SSO guard is on. The row never fails, and warns only a site that has Vault.
func (in *Installation) VaultCheck(guard bool) []Check {
	offered, err := Current()
	if err != nil {
		return nil
	}
	installed := offered
	if ref := in.Status.BOM; ref != nil {
		if b, ok := Lookup(ref.SHA256); ok {
			installed = b
		}
	}
	return in.vaultCheck(offered.BOM, installed.BOM, guard)
}

func (in *Installation) vaultCheck(offered, installed *BOM, guard bool) []Check {
	has := offered.Feature(FeatureVault) != nil
	if !has && !in.Spec.Vault.enabled() {
		return nil
	}
	var needs []string
	if !guard {
		needs = append(needs, "Vault needs the organization SSO guard, also when customers use only the console or application logins: without it every Vault request of a customer answers 503. Set auth.sso.enabled with its Keycloak service credential on Helm, or PROXCLOUD_SSO_KC_CLIENT_SECRET on other installs, and restart the API.")
	}
	if installed.Feature(FeatureVault) == nil {
		needs = append(needs, "The platform runs release "+installed.Release+", which has no Vault. An update of the portal does not bring it: upgrade the platform too.")
	}
	if s := in.Spec.ObjectStore; !s.enabled() {
		needs = append(needs, "Vault keeps its backups in the internal object store: enable the managed object store first, in mode standalone.")
	} else if s.distributed() {
		needs = append(needs, string(vaultStandaloneOnly))
	}
	c := Check{ID: "vault-site", Status: CheckOK, Message: "The SSO guard is on, and the platform's release and its object store can take Vault."}
	if len(needs) > 0 {
		c.Message = strings.Join(needs, "\n")
		if in.Spec.Vault.enabled() {
			c.Status = CheckWarn
		} else {
			c.Message = "Only if you want to offer Vault:\n" + c.Message
		}
	}
	return []Check{c}
}

func vaultFreshSpec(in *Installation, sec *Secrets, v VaultSpec, b *BOM) error {
	if in != nil && in.Spec.ObjectStore.distributed() {
		return vaultStandaloneOnly
	}
	if in == nil || sec == nil || sec.ID != in.ID || !vaultInstallationID.MatchString(in.ID) || in.ProvisionedBy != ByPortal || !in.Installed() || in.Status.TargetBOM != nil || in.Status.Phase != PhaseReady ||
		!in.Spec.ObjectStore.enabled() || !in.Status.StoreBootstrapDone || in.Status.Providers == nil || in.Status.Providers.ObjectStorage == "" || !v.Enabled || sec.Vault != nil || in.vaultRecorded() || in.Spec.Vault.enabled() || b == nil {
		return ErrVaultUnavailable
	}
	c := b.Feature(FeatureVault)
	if c == nil || b.validateVaultComponent(*c) != nil {
		return ErrVaultUnavailable
	}
	// Validate also wants three hosts for three voters.
	next := *in
	next.Spec.Vault = &v
	if err := next.Validate(); err != nil {
		return ErrVaultUnavailable
	}
	return nil
}

func freshSystemNode(nodes []map[string]any) bool {
	for _, n := range nodes {
		if str(n, "metadata", "labels", GroupLabel) != GroupSystem || dig(n, "metadata", "deletionTimestamp") != nil || dig(n, "spec", "unschedulable") == true {
			continue
		}
		ts, _ := dig(n, "spec", "taints").([]any)
		if slices.ContainsFunc(ts, func(t any) bool { return dig(t, "effect") == "NoSchedule" || dig(t, "effect") == "NoExecute" }) {
			continue
		}
		cs, _ := dig(n, "status", "conditions").([]any)
		if slices.ContainsFunc(cs, func(c any) bool { return dig(c, "type") == "Ready" && dig(c, "status") == "True" }) {
			return true
		}
	}
	return false
}

func vaultFreshSpace(ctx context.Context, in *Installation, seed, wl *kamajik8s.Client, space VaultOnboardingSpace, claimCap VaultClaimCapacity, capi *TokenCredential) error {
	if seed == nil || wl == nil || space == nil {
		return ErrVaultUnavailable
	}
	app, err := seed.GetApplication(ctx, argoNamespace, applicationName(Component{Name: FeatureVault, Cluster: ClusterWorkload}))
	if err != nil || app != nil {
		return ErrVaultPreserved
	}
	ns, err := wl.GetNamespace(ctx, FeatureVault)
	if err != nil || ns != nil {
		return ErrVaultPreserved
	}
	invent, err := wl.ReadVolumeInventory(ctx, [2]string{FeatureVault, "kube-system"})
	if err != nil || invent == nil || invent.PVs == nil {
		return ErrVaultUnavailable
	}
	// The recorded settings cannot change later, so refuse a class that the
	// claim preparation would refuse before there is a seal or a namespace.
	if !vaultStdClass(ctx, wl, str(invent.Class, "metadata", "uid"), in.Spec.Storage.Boot) {
		return ErrVaultUnavailable
	}
	for _, claim := range invent.Claims {
		if str(claim, "metadata", "namespace") == FeatureVault {
			return ErrVaultPreserved
		}
	}
	for _, pv := range invent.PVs {
		if str(pv, "spec", "claimRef", "namespace") == FeatureVault || str(pv, "status", "phase") != "Bound" {
			return ErrVaultPreserved
		}
	}
	svcs, err := wl.ListServicesAllNamespaces(ctx)
	if err != nil {
		return ErrVaultUnavailable
	}
	v := in.Spec.Vault
	for _, svc := range svcs {
		if serviceHolds(svc, v.Address) || v.Native != nil && serviceHolds(svc, v.Native.PublicAddress) {
			return ErrVaultUnavailable
		}
	}
	if err := space.CheckVaultOnboardingSpace(ctx, in, wl); err != nil {
		return err
	}
	return vaultDiskPreflight(ctx, in, seed, wl, claimCap, capi)
}

// BeginVaultOnboarding starts an explicitly selected installation of one or three voters.
// This phase creates NO PVC, pod, service, network listener or bootstrap file.
// It cannot recover a lost disk, resume an unacknowledged object create, or
// publish a provider. PrepareVaultRaftClaim and ContinueVaultInstall go on from it.
func (s *Store) BeginVaultOnboarding(ctx context.Context, id string, rev int64, v VaultSpec, space VaultOnboardingSpace, claimCap VaultClaimCapacity, success func(context.Context) error) (VaultOnboarding, error) {
	if s == nil || s.DB == nil || s.Keys == nil || s.enc == nil || !s.enc.HasKey() || !vaultInstallationID.MatchString(id) || rev < 1 || space == nil || claimCap == nil || success == nil {
		return VaultOnboarding{}, ErrVaultUnavailable
	}
	var result VaultOnboarding
	ran := false
	err := s.DB.WithTryAdvisoryLock(ctx, "platform-run:"+id, func(lc context.Context) error {
		ran = true
		in, err := s.Get(lc, id)
		if err != nil || in == nil || in.Rev != rev || in.Status.BOM == nil {
			return ErrVaultPreserved
		}
		if run, err := s.ActiveRun(lc, id); err != nil || run != nil {
			return ErrRunActive
		}
		sec, err := s.Secrets(lc, id)
		if err != nil {
			return ErrVaultUnavailable
		}
		b, ok := Lookup(in.Status.BOM.SHA256)
		if !ok || b.Release != in.Status.BOM.Release {
			return ErrVaultUnavailable
		}
		if err := vaultFreshSpec(in, sec, v, b.BOM); err != nil {
			return err
		}
		old := *in
		in.Spec.Vault = &v
		if jobs, err := s.vaultJob(lc, id); err != nil || jobs != nil {
			return ErrVaultPreserved
		}
		seed, wl := RollClients(lc, in, sec)
		if err := vaultFreshSpace(lc, in, seed, wl, space, claimCap, sec.CAPI); err != nil {
			return err
		}
		var operation VaultOnboarding
		err = s.DB.WithTx(lc, func(tc context.Context) error {
			if err := s.DB.LockXact(tc, externalservice.PVEProvidersLock); err != nil {
				return err
			}
			rows, err := externalservice.NewRepo(s.DB).FindAll(tc)
			if err != nil {
				return err
			}
			sites, err := s.List(tc)
			if err != nil || len(in.LocationProblems(&old, sites, rows)) != 0 {
				return ErrVaultUnavailable
			}
			var found bool
			for _, es := range rows {
				if es.ID == in.ServiceID && es.IsProxmox() && (es.Status == externalservice.StatusPrivate || es.Status == externalservice.StatusPublic) {
					site := SiteOf(&es)
					found = len(in.SiteProblems(site)) == 0 && len(in.ObjectStoreSourceProblems(site)) == 0
				}
				if es.Provider() == FeatureVault && es.PlatformInstallation() == in.ID {
					return ErrVaultPreserved
				}
			}
			if !found {
				return ErrVaultUnavailable
			}
			if err := in.PrepareVaultSeal(s.Keys, sec, true); err != nil {
				return ErrVaultPreserved
			}
			operation = VaultOnboarding{Operation: uuid.NewString(), Phase: vaultNSIntent}
			if v.threeVoters() {
				operation.Replicas = vaultHAVoters
			}
			in.Status.Vault.Onboarding = operation
			ok, err := s.secrets().SetByID(tc, id, pgdoc.M{"vault": sec.Vault, "updatedAt": time.Now().UTC()}, nil)
			if err != nil || !ok {
				return ErrVaultPreserved
			}
			ok, err = s.installations().SetFieldsOne(tc, pgdoc.M{"_id": id, "rev": rev}, pgdoc.M{"spec.vault": v, "status.vault": in.Status.Vault, "rev": rev + 1, "updatedAt": time.Now().UTC()}, nil)
			if err != nil || !ok {
				return ErrVaultPreserved
			}
			return nil
		})
		if err != nil {
			return err
		}
		labels := map[string]string{"app.kubernetes.io/managed-by": ManagedBy, "installation": id, "proxcloud.io/vault-operation": operation.Operation}
		uid, err := wl.CreateNamespaceUID(lc, FeatureVault, labels)
		if err != nil || !vaultClusterID.MatchString(uid) {
			return ErrVaultPreserved
		}
		ns, err := wl.GetNamespace(lc, FeatureVault)
		if err != nil || str(ns, "metadata", "uid") != uid || str(ns, "metadata", "labels", "proxcloud.io/vault-operation") != operation.Operation || dig(ns, "metadata", "deletionTimestamp") != nil {
			return ErrVaultPreserved
		}
		next := operation
		next.Phase, next.NamespaceUID = vaultNamespaceReady, uid
		// Do not send seal material to a namespace selected by name. A namespaced
		// Secret POST has no namespace-UID precondition. No plaintext mount here.
		if err := s.DB.WithTx(lc, func(tc context.Context) error {
			if err := success(tc); err != nil {
				return err
			}
			return checkpointOnboarding(tc, s, id, in.Status.Vault.SealID, operation, next)
		}); err != nil {
			return err
		}
		result = next
		return nil
	})
	if err != nil || !ran {
		return VaultOnboarding{}, VaultRefusal(err, ErrVaultUnavailable)
	}
	return result, nil
}

func checkpointOnboarding(ctx context.Context, s *Store, id, seal string, old, next VaultOnboarding) error {
	ok, err := s.installations().SetFieldsOne(ctx, pgdoc.M{"_id": id, "status.vault.onboarding.phase": old.Phase, "status.vault.onboarding.operation": old.Operation, "status.vault.sealId": seal}, pgdoc.M{"status.vault.onboarding": next}, nil)
	if err != nil || !ok {
		return ErrVaultPreserved
	}
	return nil
}
