package platformlife

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"maps"
	"reflect"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// vault_renew.go — new certificates for the voters, the private edge and the portal. Every party trusts an authority
// and not a certificate, so old and new ones work next to each other while the pods restart one after the other.

const (
	vaultRenewing = "renewing_certificates"
	vaultRenewed  = "certificates_current"

	// The Check asks for a renewal this long before the end.
	vaultCertRenewWarn = 60 * 24 * time.Hour

	// This annotation of a pod template changes with the certificates: the
	// programs read their files only at a start.
	vaultCertificateKey = "proxcloud.io/vault-certificate"
)

// vaultRenewCluster is the platform cluster as a renewal uses it.
type vaultRenewCluster interface {
	vaultInstallCluster
	EvictPod(context.Context, string, string, string) error
}

func certificateEnd(cert []byte) time.Time {
	if block, _ := pem.Decode(cert); block != nil {
		if c, err := x509.ParseCertificate(block.Bytes); err == nil {
			return c.NotAfter
		}
	}
	return time.Time{}
}

// RenewCertificates signs new private certificates with the kept authorities and
// brings them to the edge and then to one voter at a time, also when the old ones
// have ended. It does not wait for a pod: the same call again looks further, and
// after the last one a further call is a further renewal.
func (j *VaultJobs) RenewCertificates(ctx context.Context, id string) (VaultInstallProgress, error) {
	p := VaultInstallProgress{Phase: vaultRenewing}
	if j == nil || !j.Enabled || j.Store == nil || j.Store.DB == nil {
		return p, ErrVaultRuntime
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := j.Store.issueVaultLeaves(ctx, id); err != nil {
		return p, err
	}
	return j.snapshotFirst(ctx, id, &p, func(fresh bool) (needSnapshot bool, err error) {
		err = j.Store.withVaultJob(ctx, id, vaultTransfer, func(ctx context.Context, in *Installation, r *vaultJobRecord) error {
			if err := r.renewable(in); err != nil {
				return err
			}
			sec, m, err := j.Store.vaultLeaves(ctx, in)
			if err != nil {
				return err
			}
			if m.Replaces.IsZero() { // another request finished it
				p = VaultInstallProgress{Phase: vaultRenewed}
				return nil
			}
			wl := j.renewCluster(ctx, in, sec)
			if wl == nil {
				return VaultInstallStop("The platform cluster could not be reached.")
			}
			done := false
			if done, needSnapshot, err = j.bringCertificates(ctx, &vaultInstall{in: in, sec: sec, keys: j.Store.Keys, wl: wl}, r, m, wl, fresh, &p); err != nil || !done {
				return err
			}
			if err := j.Store.recordVaultChart(ctx, in); err != nil {
				return err
			}
			m.Server, m.Edge, m.Peers, m.Replaces = vaultKeyPair{}, vaultKeyPair{}, [vaultHAVoters - 1]vaultKeyPair{}, time.Time{}
			if sec.Vault.Bootstrap, err = in.sealVaultCredential(j.Store.Keys, vaultBootstrapPurpose, m); err != nil {
				return ErrVaultPreserved
			}
			if err := j.Store.saveRecoveryLogins(ctx, sec); err != nil {
				return err
			}
			p = VaultInstallProgress{Phase: vaultRenewed}
			return nil
		})
		return needSnapshot, err
	})
}

func (j *VaultJobs) renewCluster(ctx context.Context, in *Installation, sec *Secrets) vaultRenewCluster {
	if j.cluster != nil {
		return j.cluster
	}
	if _, wl := RollClients(ctx, in, sec); wl != nil {
		return wl
	}
	return nil
}

// renewable is why the certificates of this Vault are not renewed now. A journal
// entry that waits does not hold a renewal: with ended certificates only the
// renewal lets the portal confirm it.
func (r *vaultJobRecord) renewable(in *Installation) error {
	if err := in.vaultHeld(); err != nil {
		return err
	}
	switch {
	case in.Status.Phase != PhaseReady || in.Status.TargetBOM != nil:
		return VaultInstallStop("The last run of this platform did not finish. Apply again first.")
	case !r.matchesSite(in):
		return ErrVaultAccessClosed
	case r.Recovery.Phase != "":
		return VaultInstallStop("A recovery case of this Vault is open. Finish it first, then renew the certificates.")
	}
	return nil
}

// vaultLeaves opens the kept authorities, with the certificates of an open renewal.
func (s *Store) vaultLeaves(ctx context.Context, in *Installation) (*Secrets, vaultBootstrap, error) {
	var m vaultBootstrap
	sec, err := s.Secrets(ctx, in.ID)
	if err != nil || in.checkVaultBootstrap(s.Keys, sec) != nil || in.openVaultCredential(s.Keys, vaultBootstrapPurpose, sec.Vault.Bootstrap, &m) != nil {
		return nil, m, VaultInstallStop("The kept authorities of this Vault do not open. Look at the blob keys of the portal.")
	}
	return sec, m, nil
}

// issueVaultLeaves makes the new certificates and commits them before any of
// them leaves the portal. An open renewal keeps the ones it has.
func (s *Store) issueVaultLeaves(ctx context.Context, id string) error {
	in, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if in.Status.Vault == nil || in.Status.Vault.Onboarding.Phase != vaultAwaitingCustody {
		return VaultInstallStop("This installation has no enrolled Vault yet, so there is nothing to renew.")
	}
	if _, m, err := s.vaultLeaves(ctx, in); err != nil || !m.Replaces.IsZero() {
		return err
	}
	return s.withVaultJob(ctx, id, vaultMutation, func(ctx context.Context, in *Installation, r *vaultJobRecord) error {
		if err := r.renewable(in); err != nil {
			return err
		}
		sec, m, err := s.vaultLeaves(ctx, in)
		if err != nil || !m.Replaces.IsZero() {
			return err
		}
		next, renewed, after, err := r.renewVaultLeaves(s.Keys, in, sec, m, time.Now().UTC())
		if err != nil {
			return err
		}
		return s.saveResealedVault(ctx, in.Status.Vault.Workload, next, &renewed, &after)
	})
}

// renewVaultLeaves returns the records with new certificates. The portal's own
// one counts from their commit; the others wait in the sealed set for their pods.
func (r *vaultJobRecord) renewVaultLeaves(keys *textcrypt.BlobKeys, in *Installation, sec *Secrets, m vaultBootstrap, now time.Time) (*Installation, Secrets, vaultJobRecord, error) {
	fail := func(err error) (*Installation, Secrets, vaultJobRecord, error) {
		return nil, Secrets{}, vaultJobRecord{}, err
	}
	var old vaultTLSIdentity
	defer func() { clear(old.Key) }()
	if in.openVaultCredential(keys, vaultTLSPurpose, sec.Vault.RuntimeTLS, &old) != nil || m.issueLeaves(in, now) != nil {
		return fail(ErrVaultPreserved)
	}
	ended, client := certificateEnd(old.Cert), m.Client
	defer func() { clear(client.Key) }()
	next, st := *in, *in.Status.Vault
	digest := sha256.Sum256(client.Cert)
	st.Workload.ClientCertSum = hex.EncodeToString(digest[:])
	next.Status.Vault = &st
	// An authority signs nothing that outlives it.
	if ends := certificateEnd(client.Cert); ended.IsZero() || !ends.After(ended) || !now.Before(ends) {
		return fail(VaultInstallStop("The authorities of this Vault end on " + ends.Format(time.DateOnly) + ", and no new certificate can last longer. Nothing was changed."))
	}
	if !(vaultTLSIdentity{m.ServerCA.Cert, client.Cert, client.Key}).matches(st.Workload, now) {
		return fail(ErrVaultPreserved)
	}
	renewed, after, err := r.resealVault(keys, in, &next, sec, &client)
	if err != nil {
		return fail(err)
	}
	m.Client, m.Replaces = vaultKeyPair{}, ended
	if renewed.Vault.Bootstrap, err = next.sealVaultCredential(keys, vaultBootstrapPurpose, m); err != nil {
		return fail(ErrVaultPreserved)
	}
	return &next, renewed, after, nil
}

// portalIdentity is what the portal shows the private edge, while it is good.
func (v *vaultInstall) portalIdentity() (m vaultTLSIdentity, err error) {
	if v.in.openVaultCredential(v.keys, vaultTLSPurpose, v.sec.Vault.RuntimeTLS, &m) != nil || !m.matches(v.in.Status.Vault.Workload, time.Now()) {
		return vaultTLSIdentity{}, VaultInstallStop("The portal's certificate for Vault does not open or has ended.")
	}
	return m, nil
}

// placeCertificates writes the certificates of an open renewal to the cluster
// and restarts the private edge, which Kubernetes rolls by itself. Safe to repeat.
func (v *vaultInstall) placeCertificates(ctx context.Context, m vaultBootstrap) (waiting string, err error) {
	if err := v.checkNamespace(ctx); err != nil {
		return "", err
	}
	names := v.in.vaultNames()
	for name, data := range m.certificateFiles(names) {
		if err := v.replaceSecret(ctx, name, data); err != nil {
			return "", err
		}
	}
	edge, err := v.markCertificate(ctx, "deployments", names.service()+"-edge", m)
	if err != nil {
		return "", err
	}
	n := func(path ...string) float64 { v, _ := dig(edge, path...).(float64); return v }
	want := n("spec", "replicas")
	if want < 1 || n("status", "observedGeneration") != n("metadata", "generation") || n("status", "updatedReplicas") != want || n("status", "readyReplicas") != want || n("status", "replicas") != want {
		return "Waiting for the private edge to restart with its new certificate. If this stays for minutes, look at the Deployment vault/" + names.service() + "-edge.", nil
	}
	return "", nil
}

// replaceSecret gives one of our Secrets new content. A missing one is made again.
func (v *vaultInstall) replaceSecret(ctx context.Context, name string, data map[string][]byte) error {
	live, err := v.wl.GetCore(ctx, "secrets", FeatureVault, name)
	if err != nil {
		return ErrVaultUnavailable
	}
	if want := secretData(data); live != nil && !reflect.DeepEqual(live["data"], want) {
		if l := dig(live, "metadata", "labels"); dig(l, "installation") != v.in.ID || dig(l, "app.kubernetes.io/managed-by") != ManagedBy || live["type"] != "Opaque" || dig(live, "metadata", "deletionTimestamp") != nil {
			return VaultInstallStop("The Secret vault/" + name + " was not made by the portal. It was not changed.")
		}
		live = maps.Clone(live)
		live["data"] = want
		if v.wl.ReplaceCore(ctx, "secrets", live) != nil {
			return VaultInstallStop("The Secret vault/" + name + " could not be changed. Send the request again.")
		}
	}
	_, err = v.secret(ctx, name, false, data)
	return err
}

// markCertificate makes the pods of one workload old until they have started
// with the certificates of m.
func (v *vaultInstall) markCertificate(ctx context.Context, plural, name string, m vaultBootstrap) (map[string]any, error) {
	digest := sha256.Sum256(m.Server.Cert)
	mark := hex.EncodeToString(digest[:])
	live, err := v.wl.GetCR(ctx, "apps", "v1", plural, FeatureVault, name)
	if err != nil {
		return nil, ErrVaultUnavailable
	}
	if live == nil {
		return nil, VaultInstallStop("The workload vault/" + name + " is not there. Apply this platform, then send the request again.")
	}
	if str(live, "spec", "template", "metadata", "annotations", vaultCertificateKey) == mark {
		return live, nil
	}
	live, err = v.wl.MergePatchCR(ctx, "apps", "v1", plural, FeatureVault, name, map[string]any{"spec": map[string]any{"template": map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{vaultCertificateKey: mark}}}}})
	if err != nil {
		return nil, VaultInstallStop("The workload vault/" + name + " could not be changed. Send the request again.")
	}
	return live, nil
}

// bringCertificates writes the certificates of an open renewal and makes at most
// one change to the voters. It is done when all of them have restarted and Vault
// answers through the new edge.
//
// Without an answer there is no snapshot and no word of the active voter. While
// the old certificates are good that means to wait. After their end it is
// expected, and what Kubernetes says of the pods has to do: a ready one is
// unsealed, and the disruption budget keeps two of three.
func (j *VaultJobs) bringCertificates(ctx context.Context, v *vaultInstall, r *vaultJobRecord, m vaultBootstrap, wl vaultRenewCluster, fresh bool, p *VaultInstallProgress) (done, needSnapshot bool, err error) {
	in, names := v.in, v.in.vaultNames()
	if p.Waiting, err = v.placeCertificates(ctx, m); err != nil || p.Waiting != "" {
		return false, false, err
	}
	voters := make([]VaultVoter, in.Spec.Vault.voters())
	for i := range voters {
		if _, err := v.markCertificate(ctx, "statefulsets", names.set(i), m); err != nil {
			return false, false, err
		}
	}
	rt, err := j.openVaultEvidence(ctx, in, r)
	if err == nil {
		defer rt.close()
		// Before the recovery kit is confirmed there is no snapshot and nothing to lose.
		needSnapshot = !fresh && r.Site.Custody != nil && (!r.verifiedSnapshot() || time.Since(r.LastGood.TakenAt) > vaultChangeSnapshot || !rt.Backup.holds(ctx, r.LastGood))
		step, err := rt.restartVoter(ctx, in, &needSnapshot)
		p.Waiting = step.Waiting
		return err == nil && step.Phase == vaultRestarted, needSnapshot, err
	}
	for i := range voters {
		if voters[i], err = podVaultVoter(ctx, wl, names.pod(i)); err != nil {
			return false, false, errVaultVoterAway
		}
		voters[i].Voter, voters[i].Healthy = true, true
	}
	next, old, waiting, err := nextVaultVoter(ctx, wl, names, voters)
	switch {
	case err != nil:
	case waiting != "":
		p.Waiting = waiting
	case next < 0 || time.Now().Before(m.Replaces):
		p.Waiting = "Waiting for Vault to answer on its private address. If this stays for minutes, look at the voters, their disks and the private edge."
	default:
		p.Waiting, err = evictVaultVoter(ctx, wl, voters[next], old)
	}
	return false, false, err
}

// VaultCertificateStatus is the end of the first private certificate to end.
type VaultCertificateStatus struct {
	ExpiresAt time.Time `json:"expiresAt"`
	Warn      bool      `json:"warn"`
	Renewing  bool      `json:"renewing"` // a renewal is open
}

// certificateStatus is nil without an enrolled Vault, or when its records do not open.
func (s *Store) certificateStatus(ctx context.Context, in *Installation, now time.Time) *VaultCertificateStatus {
	if in.Status.Vault == nil || in.Status.Vault.Onboarding.Phase != vaultAwaitingCustody {
		return nil
	}
	sec, m, err := s.vaultLeaves(ctx, in)
	var identity vaultTLSIdentity
	defer func() { clear(identity.Key) }()
	if err != nil || in.openVaultCredential(s.Keys, vaultTLSPurpose, sec.Vault.RuntimeTLS, &identity) != nil {
		return nil
	}
	c := VaultCertificateStatus{ExpiresAt: certificateEnd(identity.Cert), Renewing: !m.Replaces.IsZero()}
	if c.Renewing {
		c.ExpiresAt = m.Replaces
	}
	c.Warn = c.Renewing || c.ExpiresAt.Sub(now) < vaultCertRenewWarn
	return &c
}

// says is what an operator does about the certificates, for the Check.
func (c VaultCertificateStatus) says(now time.Time) string {
	switch end := c.ExpiresAt.UTC().Format(time.DateOnly); {
	case c.Renewing:
		return "The renewal of its private certificates is not finished: send vault/certificates/renew again until it is."
	case !now.Before(c.ExpiresAt):
		return "Its private certificates ended on " + end + ", so the portal cannot reach it: renew them with vault/certificates/renew."
	default:
		return "Its private certificates end on " + end + ", and Vault closes for every project then: renew them with vault/certificates/renew."
	}
}
