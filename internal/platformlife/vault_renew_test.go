package platformlife

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

// renewSite is the enrolled Vault of recoveryFixture without a case. Its voters
// and its edge use the certificate that their Secret had when they started.
type renewSite struct {
	*recoveryFixture
	loaded  map[string][]byte // StatefulSet or Deployment -> certificate in use
	pods    []map[string]any
	leader  int
	rolling bool // the edge restarts until the next look
	silent  bool // nothing answers, for another reason
	changes []string
}

func newRenewSite(t *testing.T, voters int, ends time.Time) *renewSite {
	t.Helper()
	i := newInstallFixture(t, "")
	if voters == 3 {
		i = newHAInstallFixture(t, "")
	}
	f := &renewSite{recoveryFixture: recoveryFixtureOf(t, i), loaded: map[string][]byte{}, pods: make([]map[string]any, voters)}
	in, sec := f.load()
	r := f.record()
	r.Recovery = vaultRecovery{}

	// The same authorities signed the certificates two years before their end.
	m := f.bootstrap()
	if err := m.issueLeaves(in, ends.AddDate(-vaultLeafYears, 0, 0)); err != nil {
		t.Fatal(err)
	}
	next, st := *in, *in.Status.Vault
	st.Workload.ClientCertSum = certSum(m.Client.Cert)
	next.Status.Vault = &st
	old, after, err := r.resealVault(f.keys, in, &next, sec, &m.Client)
	if err != nil {
		t.Fatal(err)
	}
	f.commit(&next, &old)
	f.job = must(json.Marshal(&after))

	names := in.vaultNames()
	for name, data := range m.certificateFiles(names) {
		f.core["secrets/"+name]["data"] = secretData(data)
		f.core["secrets/"+name]["metadata"].(map[string]any)["resourceVersion"] = "1"
	}
	workload := func(key string, replicas float64) {
		f.core[key] = map[string]any{"metadata": map[string]any{"generation": 1.0}, "spec": map[string]any{"replicas": replicas, "template": map[string]any{}},
			"status": map[string]any{"observedGeneration": 1.0, "updateRevision": "first", "replicas": replicas, "updatedReplicas": replicas, "readyReplicas": replicas}}
	}
	workload("deployments/"+names.service()+"-edge", 1)
	f.start("edge", names.edgeTLS())
	for i := range f.pods {
		workload("statefulsets/"+names.set(i), 1)
		f.boot(i, true)
	}
	return f
}

func certSum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func (f *renewSite) bootstrap() (m vaultBootstrap) {
	in, sec := f.load()
	if err := in.openVaultCredential(f.keys, vaultBootstrapPurpose, sec.Vault.Bootstrap, &m); err != nil {
		f.t.Fatal(err)
	}
	return m
}

func (f *renewSite) start(what, secret string) {
	f.loaded[what] = must(base64.StdEncoding.DecodeString(str(f.core["secrets/"+secret], "data", "tls.crt")))
}

func (f *renewSite) boot(i int, ready bool) {
	names := f.names(0)
	f.start(names.set(i), names.tls(i))
	f.pods[i] = map[string]any{"metadata": map[string]any{"uid": f.uid(), "labels": map[string]any{"controller-revision-hash": str(f.core["statefulsets/"+names.set(i)], "status", "updateRevision")}},
		"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": map[bool]string{true: "True", false: "False"}[ready], "lastTransitionTime": "2026-01-02T03:04:05Z"}}}}
}

func (f *renewSite) settle() {
	for _, p := range f.pods {
		dig(p, "status", "conditions").([]any)[0].(map[string]any)["status"] = "True"
	}
}

func (f *renewSite) GetCore(ctx context.Context, plural, ns, name string) (map[string]any, error) {
	if plural == "pods" {
		for i, p := range f.pods {
			if f.names(0).pod(i) == name {
				return p, nil
			}
		}
	}
	return f.recoveryFixture.GetCore(ctx, plural, ns, name)
}

func (f *renewSite) GetCR(_ context.Context, _, _, plural, _, name string) (map[string]any, error) {
	live := f.core[plural+"/"+name]
	if plural == "deployments" && f.rolling {
		f.rolling = false
		live["status"].(map[string]any)["observedGeneration"] = dig(live, "metadata", "generation")
		f.start("edge", f.names(0).edgeTLS())
	}
	return live, nil
}

func (f *renewSite) ReplaceCore(_ context.Context, plural string, obj map[string]any) error {
	key := plural + "/" + str(obj, "metadata", "name")
	if plural != "secrets" || f.core[key] == nil || str(obj, "metadata", "resourceVersion") == "" {
		f.t.Error("replaced", key)
	}
	f.core[key], f.changes = maps.Clone(obj), append(f.changes, "write")
	return nil
}

func (f *renewSite) MergePatchCR(_ context.Context, _, _, plural, _, name string, patch map[string]any) (map[string]any, error) {
	live := f.core[plural+"/"+name]
	mark := str(patch, "spec", "template", "metadata", "annotations", vaultCertificateKey)
	live["spec"].(map[string]any)["template"] = dig(patch, "spec", "template")
	live["metadata"].(map[string]any)["generation"] = dig(live, "metadata", "generation").(float64) + 1
	if f.changes = append(f.changes, "mark "+plural); plural == "deployments" {
		f.rolling = true
		return live, nil
	}
	status := live["status"].(map[string]any)
	status["updateRevision"], status["observedGeneration"] = mark, dig(live, "metadata", "generation")
	return live, nil
}

func (f *renewSite) EvictPod(_ context.Context, _, name, uid string) error {
	for _, p := range f.pods {
		if condition(p, "Ready") != "True" {
			f.t.Error("took a second voter down")
		}
	}
	for i, p := range f.pods {
		if f.names(0).pod(i) == name && str(p, "metadata", "uid") == uid {
			f.boot(i, false)
			f.changes = append(f.changes, fmt.Sprint("restart ", i))
			if i == f.leader { // it gives the role back when it stops
				f.leader = (i + 1) % len(f.pods)
			}
			return nil
		}
	}
	return &kamajik8s.APIError{Status: 404}
}

func (f *renewSite) ListPods(context.Context, string, string) ([]map[string]any, error) {
	return f.pods, nil
}
func (f *renewSite) NodeClaims(context.Context, string) ([]kamajik8s.ClaimUse, error) {
	return nil, vault.ErrUnavailable
}

// evidence is the way of the portal to the active voter: each certificate on it has to be good now.
func (f *renewSite) evidence(context.Context, *Installation, VaultEvidenceMaterial) (vaultEvidenceRuntime, error) {
	in, sec := f.load()
	var identity vaultTLSIdentity
	if err := in.openVaultCredential(f.keys, vaultTLSPurpose, sec.Vault.RuntimeTLS, &identity); err != nil {
		f.t.Fatal(err)
	}
	m, names := f.bootstrap(), in.vaultNames()
	good := func(cert []byte, host string, ca vaultKeyPair, use x509.ExtKeyUsage) bool {
		block, _ := pem.Decode(cert)
		roots := x509.NewCertPool()
		roots.AppendCertsFromPEM(ca.Cert)
		_, err := must(x509.ParseCertificate(block.Bytes)).Verify(x509.VerifyOptions{DNSName: host, Roots: roots, KeyUsages: []x509.ExtKeyUsage{use}})
		return err == nil
	}
	if f.silent || f.rolling || !identity.matches(in.Status.Vault.Workload, time.Now()) || !good(identity.Cert, "", m.ClientCA, x509.ExtKeyUsageClientAuth) ||
		!good(f.loaded["edge"], in.Spec.Vault.Host, m.ServerCA, x509.ExtKeyUsageServerAuth) ||
		condition(f.pods[f.leader], "Ready") != "True" || !good(f.loaded[names.set(f.leader)], names.host(f.leader), m.ServerCA, x509.ExtKeyUsageServerAuth) {
		return vaultEvidenceRuntime{}, ErrVaultRuntime
	}
	v := &renewVoter{f: f}
	return vaultEvidenceRuntime{Client: v, Roles: v, Workload: f, Backup: f.backup()}, nil
}

type renewVoter struct {
	vaultSiteClient
	f *renewSite
}

func (v *renewVoter) WithVaultEvidence(_ context.Context, _, _ string, use func(string) error) error {
	return use("evidence")
}
func (v *renewVoter) WithVaultSnapshot(context.Context, string, string, func(string) error) error {
	return vault.ErrDenied
}
func (v *renewVoter) CloseIdleConnections() {}
func (v *renewVoter) StepDown(context.Context, string) error {
	v.f.changes = append(v.f.changes, "step down")
	v.f.leader = (v.f.leader + 1) % len(v.f.pods)
	return nil
}
func (v *renewVoter) RaftServers(context.Context, string) (s []vault.RaftServer, err error) {
	for i := range v.f.pods {
		s = append(s, vault.RaftServer{NodeID: v.f.names(0).pod(i), Voter: true, Leader: i == v.f.leader})
	}
	return s, nil
}
func (v *renewVoter) RaftHealth(context.Context, string) (map[string]bool, error) {
	h := map[string]bool{}
	for i, p := range v.f.pods {
		h[v.f.names(0).pod(i)] = condition(p, "Ready") == "True"
	}
	return h, nil
}

// issue is the commit of issueVaultLeaves.
func (f *renewSite) issue(t *testing.T) {
	t.Helper()
	in, sec := f.load()
	next, renewed, after, err := f.record().renewVaultLeaves(f.keys, in, sec, f.bootstrap(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	f.commit(next, &renewed)
	f.job = must(json.Marshal(&after))
}

func (f *renewSite) step(t *testing.T, fresh bool) (done, needSnapshot bool, waiting string) {
	t.Helper()
	in, sec := f.load()
	jobs := &VaultJobs{Store: &Store{Keys: f.keys}, evidence: f.evidence}
	var p VaultInstallProgress
	done, needSnapshot, err := jobs.bringCertificates(t.Context(), &vaultInstall{in: in, sec: sec, keys: f.keys, wl: f}, f.record(), f.bootstrap(), f, fresh, &p)
	if err != nil {
		t.Fatal(err, f.changes)
	}
	return done, needSnapshot, p.Waiting
}

func TestVaultCertificatesRenewed(t *testing.T) {
	soon, gone := time.Now().Add(30*24*time.Hour), time.Now().Add(-24*time.Hour)
	writes := func(n int) []string { return append(slices.Repeat([]string{"write"}, n), "mark deployments") }
	mark := func(n int) []string { return slices.Repeat([]string{"mark statefulsets"}, n) }
	for _, tc := range []struct {
		name    string
		voters  int
		ends    time.Time
		changes []string
	}{
		{"one voter", 1, soon, slices.Concat(writes(2), mark(1), []string{"restart 0"})},
		{"one voter, ended", 1, gone, slices.Concat(writes(2), mark(1), []string{"restart 0"})},
		{"three voters", 3, soon, slices.Concat(writes(4), mark(3), []string{"restart 1", "restart 2", "step down", "restart 0"})},
		// No word of the active voter, and no snapshot: in their order. The next active one still has an ended certificate.
		{"three voters, ended", 3, gone, slices.Concat(writes(4), mark(3), []string{"restart 0", "restart 1", "restart 2"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRenewSite(t, tc.voters, tc.ends)
			before, _ := f.load()
			trust := f.bootstrap()
			if _, err := f.evidence(t.Context(), nil, VaultEvidenceMaterial{}); (err == nil) != tc.ends.After(time.Now()) {
				t.Fatal("the fixture does not look at the certificates", err)
			}
			f.issue(t)
			in, _ := f.load()
			w := before.Status.Vault.Workload
			w.ClientCertSum = in.Status.Vault.Workload.ClientCertSum
			if in.Status.Vault.Workload != w || w == before.Status.Vault.Workload || !f.record().matchesSite(in) {
				t.Fatal("more than the portal's certificate changed in the record")
			}
			asked := false
			for i := 0; ; i++ {
				done, need, waiting := f.step(t, asked)
				if done {
					break
				}
				if need {
					// The snapshot is before the first restart; without an answer there is none.
					if asked || slices.ContainsFunc(f.changes, func(c string) bool { return strings.HasPrefix(c, "restart") }) {
						t.Fatal("snapshot at the wrong time", f.changes)
					}
					asked = true
					continue
				}
				if i > 20 || waiting == "" {
					t.Fatal("does not end", waiting, f.changes)
				}
				if strings.Contains(waiting, " restarts on ") {
					// The pod is not back: nothing else changes.
					at := len(f.changes)
					if _, _, waiting := f.step(t, asked); len(f.changes) != at || !strings.Contains(waiting, "its pod is not ready") {
						t.Fatal("went on", waiting, f.changes[at:])
					}
					f.settle()
				}
			}
			if !slices.Equal(f.changes, tc.changes) {
				t.Fatal(f.changes)
			}
			// Nobody has an old certificate, and the trust is the same.
			for what, cert := range f.loaded {
				if left := time.Until(certificateEnd(cert)); left < 700*24*time.Hour {
					t.Error("old certificate in", what, left)
				}
			}
			if m := f.bootstrap(); !slices.Equal(m.ServerCA.Cert, trust.ServerCA.Cert) || !slices.Equal(m.ClientCA.Key, trust.ClientCA.Key) || m.Client.Key != nil {
				t.Error("authorities changed, or the portal's key is kept twice")
			}
			if asked != tc.ends.After(time.Now()) {
				t.Error("snapshot asked", asked)
			}
			if done, need, _ := f.step(t, false); !done || need || !slices.Equal(f.changes, tc.changes) {
				t.Error("a finished renewal changed something", f.changes)
			}
		})
	}
}

func TestVaultRenewalIsSafe(t *testing.T) {
	soon := time.Now().Add(30 * 24 * time.Hour)
	f := newRenewSite(t, 1, soon)
	names := f.names(0)
	in, sec := f.load()

	// The confirmation of the recovery kit keeps an open renewal, and drops a finished one.
	f.issue(t)
	in, sec = f.load()
	if err := in.dropVaultBootstrap(f.keys, sec, true); err != nil {
		t.Fatal(err)
	}
	was := f.bootstrap()
	f.commit(in, sec)
	if m := f.bootstrap(); !slices.Equal(m.Server.Key, was.Server.Key) || !slices.Equal(m.Edge.Key, was.Edge.Key) || !m.Replaces.Equal(was.Replaces) || m.Replaces.Sub(soon).Abs() > time.Minute {
		t.Fatal("lost the certificates of an open renewal")
	}

	// A Secret of somebody else with our name stays as it is.
	secret := f.core["secrets/"+names.tls(0)]
	labels := secret["metadata"].(map[string]any)["labels"].(map[string]any)
	labels["app.kubernetes.io/managed-by"] = "somebody"
	jobs := &VaultJobs{Store: &Store{Keys: f.keys}, evidence: f.evidence}
	var p VaultInstallProgress
	_, _, err := jobs.bringCertificates(t.Context(), &vaultInstall{in: in, sec: sec, keys: f.keys, wl: f}, f.record(), f.bootstrap(), f, true, &p)
	if VaultRefusal(err, nil) == nil || !strings.Contains(err.Error(), names.tls(0)) || slices.ContainsFunc(f.changes, func(c string) bool { return c != "write" }) {
		t.Fatal("changed a foreign Secret", err, f.changes)
	}
	labels["app.kubernetes.io/managed-by"] = ManagedBy
	// One that is gone is made again.
	delete(f.core, "secrets/"+names.tls(0))
	if f.step(t, true); f.core["secrets/"+names.tls(0)] == nil {
		t.Fatal("did not make a missing Secret")
	}

	// Good certificates and no answer: wait, and restart nothing.
	f = newRenewSite(t, 1, soon)
	f.issue(t)
	f.step(t, true)
	f.silent = true
	if _, _, waiting := f.step(t, true); !strings.Contains(waiting, "Waiting for Vault to answer") || slices.Contains(f.changes, "restart 0") {
		t.Fatal(waiting, f.changes)
	}

	// Ended certificates refuse a recovery; the first request of a renewal is enough for it.
	f = newRenewSite(t, 1, time.Now().Add(-time.Hour))
	in, sec = f.load()
	if _, err := (&vaultInstall{in: in, sec: sec, keys: f.keys}).portalIdentity(); VaultRefusal(err, nil) == nil {
		t.Fatal("an ended identity is good", err)
	}
	f.issue(t)
	in, sec = f.load()
	if _, err := (&vaultInstall{in: in, sec: sec, keys: f.keys}).portalIdentity(); err != nil {
		t.Fatal(err)
	}

	// The authorities end one day: then nothing is changed.
	f = newRenewSite(t, 1, soon)
	in, sec = f.load()
	var stop VaultInstallStop
	if _, _, _, err := f.record().renewVaultLeaves(f.keys, in, sec, f.bootstrap(), time.Now().AddDate(vaultCAYears, 0, 1)); !errors.As(err, &stop) || !strings.Contains(string(stop), "authorities") {
		t.Fatal(err)
	}

	r := f.record()
	in.Status.Phase = PhaseReady
	if err := r.renewable(in); err != nil {
		t.Fatal(err)
	}
	r.Pending = &VaultFenceEntry{}
	if err := r.renewable(in); err != nil {
		t.Fatal("a journal entry holds the renewal that it needs", err)
	}
	r.Recovery.Phase = vaultRecoveryFenced
	if err := r.renewable(in); VaultRefusal(err, nil) == nil {
		t.Fatal("renewed in a recovery case", err)
	}
	r = f.record()
	in.Status.Phase = PhaseFailed
	if err := r.renewable(in); VaultRefusal(err, nil) == nil {
		t.Fatal("renewed after a failed run", err)
	}
}

// A renewal that did not reach the cluster before a case began goes with the new voter.
func TestVaultRecoveryPlacesRenewedCertificates(t *testing.T) {
	f := newRecoveryFixture(t)
	in, sec := f.load()
	names := f.names(0)
	var m vaultBootstrap
	if err := in.openVaultCredential(f.keys, vaultBootstrapPurpose, sec.Vault.Bootstrap, &m); err != nil {
		t.Fatal(err)
	}
	next, renewed, after, err := f.record().renewVaultLeaves(f.keys, in, sec, m, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	f.commit(next, &renewed)
	f.job = must(json.Marshal(&after))
	if err := next.openVaultCredential(f.keys, vaultBootstrapPurpose, renewed.Vault.Bootstrap, &m); err != nil {
		t.Fatal(err)
	}
	// Without the Secrets and the edge it holds, and says so.
	for range 8 {
		_, err = f.next()
	}
	if err == nil || !strings.Contains(err.Error(), names.service()+"-edge") {
		t.Fatal("went on without the edge", err)
	}
	f.core["deployments/"+names.service()+"-edge"] = map[string]any{"metadata": map[string]any{"generation": 1.0},
		"spec":   map[string]any{"replicas": 1.0, "template": map[string]any{"metadata": map[string]any{"annotations": map[string]any{vaultCertificateKey: certSum(m.Server.Cert)}}}},
		"status": map[string]any{"observedGeneration": 1.0, "replicas": 1.0, "updatedReplicas": 1.0, "readyReplicas": 1.0}}
	f.ready()
	if got := str(f.core["secrets/"+names.tls(0)], "data", "tls.crt"); got != base64.StdEncoding.EncodeToString(m.Server.Cert) {
		t.Fatal("the new voter starts with the old certificate")
	}
}

func TestVaultCertificateCheck(t *testing.T) {
	for _, tc := range []struct {
		left     time.Duration
		renewing bool
		warn     bool
		says     string
	}{
		{61 * 24 * time.Hour, false, false, ""},
		{59 * 24 * time.Hour, false, true, "Its private certificates end on "},
		{-time.Hour, false, true, "ended on "},
		{300 * 24 * time.Hour, true, true, "not finished"},
	} {
		ends := time.Now().Add(tc.left)
		s := VaultSiteStatus{Phase: vaultPublished, Certificates: &VaultCertificateStatus{ExpiresAt: ends, Renewing: tc.renewing, Warn: tc.renewing || tc.left < vaultCertRenewWarn}}
		c := s.Check()
		if (c.Status == CheckWarn) != tc.warn || !strings.Contains(c.Message, tc.says) || strings.Contains(c.Message, "vault/certificates/renew") != tc.warn {
			t.Error(tc.left, c)
		}
	}
}
