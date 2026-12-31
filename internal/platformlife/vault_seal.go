package platformlife

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"reflect"
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// Even explicit generic data deletion consent does not authorize abandoning a
// Vault generation. AbandonVaultOnboarding ends one before publication, and a
// Remove after the export of a withdrawn one (vault_remove.go).
var ErrVaultPreserved = errors.New("managed Vault state is present: it cannot be changed or removed this way; preserve the seal, storage and backups. A Vault that was never published can be abandoned with vault/abandon, a published one goes with a Remove after vault/withdraw and vault/export")

type VaultStatus struct {
	SealID     string            `json:"sealId"`
	Onboarding VaultOnboarding   `json:"onboarding,omitzero"`
	Native     VaultNativeRecord `json:"native,omitzero"`
	// Workload is a protected record. ContinueVaultInstall writes it once, for the
	// claim it was given and the login it made, and a recovery replaces it with its
	// restored voter. A seal-only record stays closed.
	Workload VaultWorkload `json:"workload,omitzero"`
}

// VaultSeal belongs only in platformSecret, never in Spec, status or values.
type VaultSeal struct {
	Generation string `json:"generation"`
	KeyID      string `json:"keyId"`
	Sealed     string `json:"sealed"`
	// Independently purpose-bound blobs, never part of the static key mount.
	RuntimeTLS  vaultCredentialBlob `json:"runtimeTls,omitzero"`
	Provisioner vaultCredentialBlob `json:"provisioner,omitzero"`
	// Bootstrap exists before the workload record does, so it is bound to the
	// onboarding operation instead. See vaultBootstrap.
	Bootstrap vaultCredentialBlob `json:"bootstrap,omitzero"`
}

func (VaultSeal) String() string     { return "[sealed vault key]" }
func (v VaultSeal) GoString() string { return v.String() }

func vaultVolume(v Volume) bool {
	return v.Component == FeatureVault || strings.HasPrefix(v.PVC, FeatureVault+"/")
}

func (in *Installation) vaultRecorded() bool {
	return in.Status.Vault != nil || in.Status.Providers != nil && in.Status.Providers.Vault != "" || slices.ContainsFunc(in.Status.Volumes, vaultVolume) ||
		slices.ContainsFunc(in.Status.Components, func(c ComponentStatus) bool { return c.Name == FeatureVault })
}

// vaultHeld is why no settings are saved and no Apply runs on a platform with a
// recorded Vault, nil once all its voters run. It does not ask for the platform's
// phase: the retry of a failed Apply must pass as well. An open recovery is
// not in this record (Store.vaultFenced).
func (in *Installation) vaultHeld() error {
	if in.Status.Vault == nil {
		return ErrVaultPreserved
	}
	switch phase := in.Status.Vault.Onboarding.Phase; phase {
	case vaultRunning, vaultEnrolling, vaultAwaitingCustody:
	case vaultNamespaceReady:
		return VaultInstallStop("The Vault setup is at " + phase + ". Go on with vault/prepare-claim, then with vault/continue until the voter runs (phase " + vaultRunning + " or later). Until then no settings are saved and no run starts.")
	case vaultClaimPending, vaultStarting, vaultVerifying, vaultRemovingBootstrap:
		return VaultInstallStop("The Vault setup is at " + phase + ". Send vault/continue until the voter runs (phase " + vaultRunning + " or later). Until then no settings are saved and no run starts.")
	case vaultJoining:
		return VaultInstallStop("The Vault setup is at " + phase + ": the first of the three voters runs, and this version cannot start the other two. Keep the namespace and its claims. Until all three run no settings are saved and no run starts.")
	case vaultNSIntent, vaultClaimIntent:
		return VaultInstallStop("The Vault setup stopped at " + phase + ": the answer to a create was lost, so it cannot go on by itself. Take it back with vault/abandon. Until then no settings are saved and no run starts.")
	default:
		return ErrVaultPreserved
	}
	rows := 0
	for _, c := range in.Status.Components {
		if c.Name != FeatureVault {
			continue
		}
		if rows++; c.Cluster != ClusterWorkload || !c.Managed || c.Version == "" || !sha256Digest.MatchString(c.Digest) {
			return ErrVaultPreserved
		}
	}
	if rows != 1 || in.completeVault() == nil {
		return ErrVaultPreserved
	}
	return nil
}

// vaultSealKept: the sealed key and the status name the same generation, or
// there is neither.
func (in *Installation) vaultSealKept(sec *Secrets) bool {
	if sec == nil || sec.Vault == nil {
		return in.Status.Vault == nil
	}
	return in.Status.Vault != nil && in.Status.Vault.SealID == sec.Vault.Generation
}

const vaultNoDeleteData = VaultInstallStop("deleteData does not go with a platform that has a Vault: the internal object store keeps its backups. Send the request without it.")

func vaultAAD(id, generation string) []byte {
	return []byte("vault-seal\x00" + id + "\x00" + generation)
}

// withKey limits plaintext lifetime to the synchronous consumer of the binary
// Secret mount. The callback must not retain, persist or log its argument.
func (v *VaultSeal) withKey(keys *textcrypt.BlobKeys, id, generation string, use func([]byte) error) error {
	if v == nil || !vaultInstallationID.MatchString(id) || !vaultSealID.MatchString(generation) || v.Generation != generation || use == nil {
		return textcrypt.ErrBlob
	}
	blob, err := base64.StdEncoding.Strict().DecodeString(v.Sealed)
	if err != nil || base64.StdEncoding.EncodeToString(blob) != v.Sealed {
		return textcrypt.ErrBlob
	}
	plain, err := keys.Open(v.KeyID, blob, vaultAAD(id, generation))
	if err != nil {
		return err
	}
	defer clear(plain)
	if len(plain) != 32 {
		return textcrypt.ErrBlob
	}
	return use(plain)
}

// PrepareVaultSeal is for an explicit fresh-install checkpoint under the
// platform-run lock, after the lifecycle owner has proved the disk is new.
// No runner invokes it automatically. Reuse requires both records and a
// successful authenticated open; never infer freshness from missing keys.
func (in *Installation) PrepareVaultSeal(keys *textcrypt.BlobKeys, sec *Secrets, fresh bool) error {
	if sec == nil || sec.ID != in.ID || !vaultInstallationID.MatchString(in.ID) {
		return ErrVaultPreserved
	}
	if in.Status.Vault != nil {
		return sec.Vault.withKey(keys, in.ID, in.Status.Vault.SealID, func([]byte) error { return nil })
	}
	if !fresh || sec.Vault != nil || in.vaultRecorded() || !in.Spec.ObjectStore.enabled() || in.Spec.ObjectStore.InternalCapacityGiB <= 0 {
		return ErrVaultPreserved
	}
	var generation [16]byte
	rand.Read(generation[:])
	sealID := hex.EncodeToString(generation[:])
	var key [32]byte
	defer clear(key[:])
	rand.Read(key[:])
	keyID, blob, err := keys.Seal(key[:], vaultAAD(in.ID, sealID))
	if err != nil {
		return err
	}
	sec.Vault = &VaultSeal{Generation: sealID, KeyID: keyID, Sealed: base64.StdEncoding.EncodeToString(blob)}
	in.Status.Vault = &VaultStatus{SealID: sealID}
	return nil
}

// Snapshot by value: callbacks may edit pointed-to fields in place. Allow
// unchanged records even without the key so a refused run can end cleanly.
type sealCheckpoint struct {
	id                           string
	provider                     string
	spec                         *VaultSpec
	recorded, hasStatus, hasSeal bool
	status                       VaultStatus
	seal                         VaultSeal
	components                   []ComponentStatus
	volumes                      []Volume
}

func vaultCheckpoint(in *Installation, sec *Secrets) sealCheckpoint {
	v := sealCheckpoint{id: in.ID, recorded: in.vaultRecorded(), hasStatus: in.Status.Vault != nil, hasSeal: sec.Vault != nil}
	var snapshot Spec
	KeepVault(&in.Spec, &snapshot)
	v.spec = snapshot.Vault
	if in.Status.Providers != nil {
		v.provider = in.Status.Providers.Vault
	}
	if v.hasStatus {
		v.status = *in.Status.Vault
	}
	if v.hasSeal {
		v.seal = *sec.Vault
	}
	for _, c := range in.Status.Components {
		if c.Name != FeatureVault {
			continue
		}
		if c.AppliedAt != nil {
			applied := *c.AppliedAt
			c.AppliedAt = &applied
		}
		v.components = append(v.components, c)
	}
	for _, vol := range in.Status.Volumes {
		if vaultVolume(vol) {
			v.volumes = append(v.volumes, vol)
		}
	}
	return v
}

func (before sealCheckpoint) sameButChart(after sealCheckpoint) error {
	for _, v := range []*sealCheckpoint{&before, &after} {
		v.components = slices.Clone(v.components)
		for i := range v.components {
			c := &v.components[i]
			c.Version, c.Digest, c.AppliedAt = "", "", nil
		}
	}
	if !reflect.DeepEqual(before, after) {
		return ErrVaultPreserved
	}
	return nil
}

func (before sealCheckpoint) check(keys *textcrypt.BlobKeys, run *Run, in *Installation, sec *Secrets) error {
	after := vaultCheckpoint(in, sec)
	if before.id == in.ID && sec.ID == in.ID && before.removes(run, after) {
		return nil
	}
	if !reflect.DeepEqual(before.spec, after.spec) {
		return ErrVaultPreserved
	}
	if !before.recorded && !before.hasSeal && !after.recorded && !after.hasSeal {
		return nil
	}
	if before.id != in.ID || sec.ID != in.ID || run.InstallationID != in.ID {
		return ErrVaultPreserved
	}
	if reflect.DeepEqual(before, after) {
		return nil
	}
	// An Apply stamps the chart it applied, and nothing else of a running Vault.
	if run.Kind == RunApply && in.vaultHeld() == nil {
		return before.sameButChart(after)
	}
	if before.recorded || before.hasSeal || run.Kind != RunApply || !after.hasStatus || !after.hasSeal ||
		after.status.Onboarding != (VaultOnboarding{}) || after.status.Native != (VaultNativeRecord{}) ||
		after.status.Workload != (VaultWorkload{}) || after.provider != "" || after.seal.RuntimeTLS != (vaultCredentialBlob{}) || after.seal.Provisioner != (vaultCredentialBlob{}) || after.seal.Bootstrap != (vaultCredentialBlob{}) ||
		len(after.components)+len(after.volumes) > 0 || !in.Spec.ObjectStore.enabled() || in.Spec.ObjectStore.InternalCapacityGiB <= 0 {
		return ErrVaultPreserved
	}
	return in.PrepareVaultSeal(keys, sec, false)
}
