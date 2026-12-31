package platformlife

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

const (
	// What the active voter says of another one is up to ten seconds old, also
	// of one that has stopped. A pod that is ready for longer than this has
	// answered since its start.
	vaultVoterSettles = 30 * time.Second
	// The snapshot before a change of the voters may be this old.
	vaultChangeSnapshot = time.Hour

	// Kubernetes makes the disk of a waiting claim on the machine named here.
	selectedNodeKey = "volume.kubernetes.io/selected-node"

	vaultRestarting = "restarting_voters"
	vaultRestarted  = "voters_current"
)

// vaultRaft is what the active voter says of all voters, with an evidence token.
type vaultRaft interface {
	RaftServers(context.Context, string) ([]vault.RaftServer, error)
	RaftHealth(context.Context, string) (map[string]bool, error)
}

// vaultJoinVoter is what a join asks of the active voter.
type vaultJoinVoter interface {
	VerifyActive(context.Context, string) error
	WithVaultEvidence(context.Context, string, string, func(string) error) error
	vaultRaft
}

type vaultPodReader interface {
	GetCore(context.Context, string, string, string) (map[string]any, error)
}

// VaultVoter is one voter as Kubernetes and the active voter see it now.
type VaultVoter struct {
	Name    string `json:"name"`
	Machine string `json:"machine,omitempty"` // Kubernetes node
	Host    string `json:"host,omitempty"`    // Proxmox node of its disk
	Leader  bool   `json:"leader"`
	Ready   bool   `json:"ready"`   // unsealed, says its pod
	Voter   bool   `json:"voter"`   // in the Raft configuration
	Healthy bool   `json:"healthy"` // heard from and caught up, says the active voter

	settled bool
	pod     map[string]any
}

// problem is why this voter does not count yet, else empty.
func (v VaultVoter) problem() string {
	switch {
	case !v.Ready:
		return "its pod is not ready."
	case !v.Voter:
		return "the active voter does not count it as a voter yet."
	case !v.Healthy:
		return "the active voter has not heard from it lately, or it has not caught up."
	case !v.settled:
		return "its pod started less than 30 seconds ago."
	}
	return ""
}

// podVaultVoter is what Kubernetes alone says of a voter.
func podVaultVoter(ctx context.Context, wl vaultPodReader, name string) (v VaultVoter, err error) {
	v.Name = name
	if v.pod, err = wl.GetCore(ctx, "pods", FeatureVault, name); err != nil {
		return v, vault.ErrUnavailable
	}
	ready := cond(v.pod, "Ready")
	since, bad := time.Parse(time.RFC3339, str(ready, "lastTransitionTime"))
	v.Machine = str(v.pod, "spec", "nodeName")
	v.Ready = str(ready, "status") == "True" && dig(v.pod, "metadata", "deletionTimestamp") == nil
	v.settled = bad == nil && time.Since(since) >= vaultVoterSettles
	return v, nil
}

// readVaultVoters looks at the first count voters. A member of the Raft
// configuration that is none of them is an error: this Vault did not make it.
func readVaultVoters(ctx context.Context, wl vaultPodReader, raft vaultRaft, token string, names vaultNames, count int) ([]VaultVoter, error) {
	servers, err := raft.RaftServers(ctx, token)
	if err != nil {
		return nil, err
	}
	healthy, err := raft.RaftHealth(ctx, token)
	if err != nil {
		return nil, err
	}
	voters := make([]VaultVoter, count)
	for i := range voters {
		if voters[i], err = podVaultVoter(ctx, wl, names.pod(i)); err != nil {
			return nil, err
		}
		voters[i].Healthy = healthy[names.pod(i)]
	}
	for _, s := range servers {
		i := slices.IndexFunc(voters, func(v VaultVoter) bool { return v.Name == s.NodeID })
		if i < 0 {
			return nil, VaultInstallStop("The Raft configuration has the member " + clip(s.NodeID) + ", which is not a voter that this Vault has now. Nothing was changed.")
		}
		voters[i].Voter, voters[i].Leader = s.Voter, s.Leader
	}
	return voters, nil
}

// peerDisk is the disk of the voter after the recorded ones, checked before
// anything of that voter is rendered. The class makes a disk only for a
// consumer, and the voter itself would be one that has already joined. So the
// portal names the machine, as the scheduler does for a pod.
func (v *vaultInstall) peerDisk(ctx context.Context, i int) (m VaultMember, waiting string, err error) {
	name, claim, o := v.in.vaultNames().pod(i), v.in.vaultNames().claim(i).Name(), v.in.Status.Vault.Onboarding
	pvc, err := v.wl.GetCore(ctx, "persistentvolumeclaims", FeatureVault, claim)
	if err != nil {
		return m, "", ErrVaultUnavailable
	}
	if str(pvc, "metadata", "uid") != o.claim(i).ClaimUID {
		return m, "", VaultInstallStop("The claim vault/" + claim + " is gone or was replaced: it is not the one that the portal created for this voter.")
	}
	if str(pvc, "status", "phase") == "Pending" {
		machine := str(pvc, "metadata", "annotations", selectedNodeKey)
		if machine == "" {
			if machine, err = v.peerMachine(ctx); err != nil {
				return m, "", err
			}
			if machine == "" {
				return m, fmt.Sprintf("Waiting for a machine for the voter %s: a system machine that is Ready and takes pods, on a Proxmox host without a voter, with %dm of CPU and %d MiB of memory left.", name, vaultMemberMilliCPU, vaultMemberMiB), nil
			}
			annotations, _ := dig(pvc, "metadata", "annotations").(map[string]any)
			if annotations == nil {
				return m, "", ErrVaultPreserved
			}
			annotations[selectedNodeKey] = machine
			if v.wl.ReplaceCore(ctx, "persistentvolumeclaims", pvc) != nil {
				return m, "", VaultInstallStop("The claim vault/" + claim + " could not be given to the machine " + machine + ". Continue again.")
			}
		}
		return m, "Waiting for the disk of the voter " + name + " on the machine " + machine + ". If this stays for minutes, look at the events of the claim vault/" + claim + ".", nil
	}
	pv, err := v.wl.GetClusterScoped(ctx, "", "v1", "persistentvolumes", "pvc-"+o.claim(i).ClaimUID)
	if err != nil {
		return m, "", ErrVaultUnavailable
	}
	volumeUID, handle, ok := v.in.vaultDisk(v.es.PVERegion(), i, pvc, pv)
	if !ok {
		return m, "", VaultInstallStop("The disk bound to the claim vault/" + claim + " is not the one the platform's storage driver makes for it. The voter was not started.")
	}
	if _, host := vaultDiskHost(handle); slices.Contains(v.in.vaultNodes(), host) {
		return m, "", VaultInstallStop("The disk of the voter " + name + " is on the Proxmox host " + host + ", which has another voter, so the loss of one host could stop Vault. The voter was not started. " + v.startOver())
	}
	return VaultMember{ClaimUID: o.claim(i).ClaimUID, VolumeUID: volumeUID, VolumeHandle: handle}, "", nil
}

// startOver is how a set of voters on the wrong machines is given up.
func (v *vaultInstall) startOver() string {
	if v.operation != "" {
		return "Correct the system machines, replace this recovery case with vault-continuity and open the recovery again."
	}
	return "Abandon this onboarding, correct the system machines and prepare Vault again."
}

// peerMachine is a system machine with room for a voter on a host that has none, else empty.
func (v *vaultInstall) peerMachine(ctx context.Context) (string, error) {
	nodes, err := v.wl.ListNodes(ctx)
	if err != nil {
		return "", ErrVaultUnavailable
	}
	pods, err := v.wl.ListPodsAllNamespaces(ctx, "")
	if err != nil {
		return "", ErrVaultUnavailable
	}
	used := v.in.vaultNodes()
	for _, n := range nodes {
		host := str(n, "metadata", "labels", storeZoneKey)
		cpu, memory, ok := systemRoom(n, pods)
		if ok && host != "" && !slices.Contains(used, host) && cpu >= vaultMemberMilliCPU && memory >= vaultMemberMiB<<20 {
			return str(n, "metadata", "name"), nil
		}
	}
	return "", nil
}

// join records the next voter once it has joined. The commit of the third one
// also records the component and leaves the phase: nothing opens with fewer.
func (v *vaultInstall) join(ctx context.Context) (string, error) {
	m, err := v.in.prepareVaultBootstrap(v.keys, v.sec, time.Now())
	if err != nil {
		return "", err
	}
	c, err := v.dial(m.ServerCA.Cert, m.Client.Cert, m.Client.Key)
	if err != nil {
		return "", ErrVaultPreserved
	}
	defer c.CloseIdleConnections()
	next, waiting, err := v.joinNext(ctx, c, m.Roles.Evidence)
	if err != nil || waiting != "" {
		return waiting, err
	}
	phase, set := vaultJoining, pgdoc.M{"status.vault.workload": next}
	components := v.in.Status.Components
	if next.HAStage == vaultStageThree {
		components = v.withComponent()
		phase, set["status.components"] = vaultRunning, components
	}
	if err := v.enter(ctx, phase, set); err != nil {
		return "", err
	}
	v.in.Status.Vault.Workload, v.in.Status.Components = next, components
	return "", nil
}

// joinNext makes the disk of the voter after the recorded ones, starts that
// voter and returns the workload with it, once the active one counts it as a
// healthy voter. The caller commits that.
func (v *vaultInstall) joinNext(ctx context.Context, c vaultJoinVoter, evidence vault.AppRole) (next VaultWorkload, waiting string, err error) {
	stop := func(err error) (VaultWorkload, string, error) { return VaultWorkload{}, "", err }
	wait := func(why string) (VaultWorkload, string, error) { return VaultWorkload{}, why, nil }
	r, w := v.in.recordedVault(), v.in.Status.Vault.Workload
	names, i := v.in.vaultNames(), len(w.members())
	if r == nil || i >= vaultHAVoters || v.in.verifyVaultMounts(ctx, v.wl, v.sec, v.keys, r) != nil {
		return stop(VaultInstallStop("The recorded namespace, disks or seal are not what the platform cluster has now, or could not be read."))
	}
	name := names.pod(i)
	switch err := c.VerifyActive(ctx, w.ClusterID); {
	case errors.Is(err, vault.ErrUnavailable):
		return wait(v.waitingFor(ctx, i, "Waiting for an active voter to answer on the private address. Two voters need each other: if one does not come back, look at its pod."))
	case err != nil:
		return stop(VaultInstallStop("What answers on Vault's private address is not the recorded Vault cluster. No further voter is started. Keep the disks and look at the log of each voter."))
	}
	var voters []VaultVoter
	err = c.WithVaultEvidence(ctx, evidence.RoleID, evidence.SecretID, func(token string) (err error) {
		voters, err = readVaultVoters(ctx, v.wl, c, token, names, i+1)
		return err
	})
	var refused VaultInstallStop
	if errors.As(err, &refused) {
		return stop(refused)
	}
	if err != nil {
		return wait("Waiting for the active voter to say which voters it has.")
	}
	for k, old := range voters[:i] {
		if why := old.problem(); why != "" {
			return wait(v.waitingFor(ctx, k, "Waiting for the voter "+old.Name+": "+why))
		}
	}
	disk, waiting, err := v.peerDisk(ctx, i)
	if err != nil || waiting != "" {
		return VaultWorkload{}, waiting, err
	}
	r.HAStage = vaultStages[i]
	if err := v.applyVault(ctx, r); err != nil {
		return stop(err)
	}
	if why := voters[i].problem(); why != "" {
		return wait(v.waitingFor(ctx, i, "Waiting for the voter "+name+": "+why))
	}
	if slices.ContainsFunc(voters[:i], func(old VaultVoter) bool { return old.Machine == voters[i].Machine }) {
		return stop(VaultInstallStop("The voter " + name + " shares its machine " + voters[i].Machine + " with another voter, so the loss of one host could stop Vault. It was not recorded. " + v.startOver()))
	}
	next = w
	next.Peers[i-1], next.HAStage = disk, vaultStages[i]
	v.in.Status.Vault.Workload = next
	defer func() { v.in.Status.Vault.Workload = w }()
	if r := v.in.recordedVault(); r == nil || v.in.verifyVaultMounts(ctx, v.wl, v.sec, v.keys, r) != nil {
		return stop(ErrVaultPreserved)
	}
	return next, "", nil
}

// Voters shows each voter of an enrolled Vault. It asks the active one, so
// one of three may be down.
func (j *VaultJobs) Voters(ctx context.Context, id string) ([]VaultVoter, error) {
	if j == nil || j.Store == nil || j.Store.DB == nil {
		return nil, ErrVaultJobsState
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	in, err := j.Store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	r, err := j.Store.vaultJob(ctx, id)
	if err != nil {
		return nil, err
	}
	if !r.matchesSite(in) {
		return nil, VaultInstallStop("This installation has no enrolled Vault. The answer of vault/continue says what a voter that starts waits for.")
	}
	if c := r.Recovery.Target.ClaimUID; r.Recovery.Phase != "" && c != "" && c != in.Status.Vault.Workload.ClaimUID {
		return nil, VaultInstallStop("A recovery case moves this Vault to new disks. The answer of vault/recovery/continue says what a voter waits for.")
	}
	rt, err := j.openVaultEvidence(ctx, in, r)
	if err != nil {
		return nil, errVaultVoterAway
	}
	defer rt.close()
	return rt.voters(ctx, in)
}

func (rt vaultEvidenceRuntime) voters(ctx context.Context, in *Installation) (voters []VaultVoter, err error) {
	members := in.Status.Vault.Workload.members()
	err = rt.Roles.WithVaultEvidence(ctx, rt.Material.EvidenceRoleID, rt.Material.EvidenceSecretID, func(token string) (err error) {
		voters, err = readVaultVoters(ctx, rt.Workload, rt.Client, token, in.vaultNames(), len(members))
		return err
	})
	if err != nil {
		return nil, VaultRefusal(err, errVaultVoterAway)
	}
	for i, m := range members {
		_, voters[i].Host = vaultDiskHost(m.VolumeHandle)
	}
	return voters, nil
}

// vaultRestartCluster is what a restart of the voters needs beside the reads of a snapshot.
type vaultRestartCluster interface {
	GetCR(context.Context, string, string, string, string, string) (map[string]any, error)
	EvictPod(context.Context, string, string, string) error
}

var _ vaultRestartCluster = (*kamajik8s.Client)(nil)

// RestartVoters replaces the pods of three voters that still run the chart
// before the applied one: a standby at a time, then the active one after it
// has handed over its role. It changes nothing unless all three are healthy.
// It does not wait for a pod: the same call again looks further.
func (j *VaultJobs) RestartVoters(ctx context.Context, id string) (VaultInstallProgress, error) {
	p := VaultInstallProgress{Phase: vaultRestarting}
	if j == nil || !j.Enabled {
		return p, ErrVaultRuntime
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	step := func(fresh bool) (needSnapshot bool, err error) {
		err = j.Store.withVaultJob(ctx, id, vaultTransfer, func(ctx context.Context, in *Installation, r *vaultJobRecord) error {
			if err := in.vaultHeld(); err != nil {
				return err
			}
			switch {
			case !in.Spec.Vault.threeVoters():
				return VaultInstallStop("This Vault has one voter, and its restart stops the service. Delete its pod in a maintenance window, then Apply again.")
			case in.Status.Phase != PhaseReady || in.Status.TargetBOM != nil:
				return VaultInstallStop("The last run of this platform did not finish. Apply again first.")
			case !r.matchesSite(in) || r.closed():
				return ErrVaultAccessClosed
			}
			rt, err := j.openVaultEvidence(ctx, in, r)
			if err != nil {
				return errVaultVoterAway
			}
			defer rt.close()
			needSnapshot = !fresh && (!r.verifiedSnapshot() || time.Since(r.LastGood.TakenAt) > vaultChangeSnapshot || !rt.Backup.holds(ctx, r.LastGood))
			if p, err = rt.restartVoter(ctx, in, &needSnapshot); err == nil && p.Phase == vaultRestarted {
				err = j.Store.recordVaultChart(ctx, in)
			}
			return err
		})
		return needSnapshot, err
	}
	return j.snapshotFirst(ctx, id, &p, step)
}

// snapshotFirst runs step, which fills p. When step stops before a change
// because it needs a snapshot, it takes one and runs step again.
func (j *VaultJobs) snapshotFirst(ctx context.Context, id string, p *VaultInstallProgress, step func(fresh bool) (needSnapshot bool, err error)) (VaultInstallProgress, error) {
	needSnapshot, err := step(false)
	if err != nil || !needSnapshot {
		return *p, err
	}
	// A big snapshot outlives this request. The next call finds it.
	done := make(chan error, 1)
	go func() { done <- j.RunSnapshot(context.WithoutCancel(ctx), id, true) }()
	select {
	case err := <-done:
		if err != nil {
			return *p, err
		}
		_, err = step(true)
		return *p, err
	case <-time.After(30 * time.Second):
		p.Waiting = "A snapshot from before the restart is running. No voter was restarted yet."
		return *p, nil
	}
}

// restartVoter makes at most one change. With needSnapshot set it stops before
// that change and leaves it set; else it clears it.
func (rt vaultEvidenceRuntime) restartVoter(ctx context.Context, in *Installation, needSnapshot *bool) (VaultInstallProgress, error) {
	p, snapshotFirst := VaultInstallProgress{Phase: vaultRestarting}, *needSnapshot
	*needSnapshot = false
	wl, ok := rt.Workload.(vaultRestartCluster)
	if !ok {
		return p, ErrVaultRuntime
	}
	voters, err := rt.voters(ctx, in)
	if err != nil {
		return p, err
	}
	next, old, waiting, err := nextVaultVoter(ctx, wl, in.vaultNames(), voters)
	if p.Waiting = waiting; err != nil || waiting != "" {
		return p, err
	}
	if next < 0 {
		p.Phase = vaultRestarted
		return p, nil
	}
	if snapshotFirst {
		*needSnapshot = true
		return p, nil
	}
	v := voters[next]
	if v.Leader && len(voters) > 1 {
		// The token is revoked through a voter that may not be there yet, and who
		// is active now is read by the next call. Only a refusal ends it.
		var refused error
		_ = rt.Roles.WithVaultEvidence(ctx, rt.Material.EvidenceRoleID, rt.Material.EvidenceSecretID, func(token string) error {
			refused = rt.Client.StepDown(ctx, token)
			return refused
		})
		if refused != nil && !errors.Is(refused, vault.ErrUnavailable) {
			return p, VaultInstallStop("The active voter " + v.Name + " refuses to hand over its role. The two others were restarted; this one was not.")
		}
		p.Waiting = "The active voter " + v.Name + " hands over its role. It is restarted when another voter is active."
		return p, nil
	}
	p.Waiting, err = evictVaultVoter(ctx, wl, v, old)
	return p, err
}

// nextVaultVoter is the voter to restart now, an active one last, and the names
// of all that still have to: -1 when each pod has the template of its set. It
// waits while a voter does not count.
func nextVaultVoter(ctx context.Context, wl vaultRestartCluster, names vaultNames, voters []VaultVoter) (next int, old []string, waiting string, err error) {
	next = -1
	for i, v := range voters {
		if why := v.problem(); why != "" && len(voters) == 1 {
			return -1, nil, "Waiting for the voter " + v.Name + ": " + why, nil
		} else if why != "" {
			return -1, nil, "No other voter is restarted while the voter " + v.Name + " is not back: " + why, nil
		}
		set, err := wl.GetCR(ctx, "apps", "v1", "statefulsets", FeatureVault, names.set(i))
		if err != nil {
			return -1, nil, "", errVaultVoterAway
		}
		if !vaultSetObserved(set) {
			return -1, nil, "Waiting for Kubernetes to take the change of the voter " + v.Name + ".", nil
		}
		if vaultPodCurrent(set, v.pod) {
			continue
		}
		if old = append(old, v.Name); next < 0 || voters[next].Leader {
			next = i
		}
	}
	return next, old, "", nil
}

// evictVaultVoter restarts v. It does not delete the pod: a drain may have taken
// another voter since the last look, and the disruption budget counts both.
func evictVaultVoter(ctx context.Context, wl vaultRestartCluster, v VaultVoter, old []string) (waiting string, err error) {
	switch err := wl.EvictPod(ctx, FeatureVault, v.Name, str(v.pod, "metadata", "uid")); {
	case kamajik8s.DisruptionRefused(err):
		return "Kubernetes does not let the voter " + v.Name + " stop now: another voter is being evicted or is not ready, and two must run.", nil
	case err != nil:
		return "", VaultInstallStop("The pod vault/" + v.Name + " could not be evicted. Send the request again.")
	}
	return "The voter " + v.Name + " restarts on the new chart or certificate. Still on the old one before it: " + strings.Join(old, ", ") + ".", nil
}

func vaultSetObserved(set map[string]any) bool {
	return str(set, "status", "updateRevision") != "" && dig(set, "metadata", "generation") == dig(set, "status", "observedGeneration")
}

// vaultPodCurrent: the pod has the template that its observed set has now.
func vaultPodCurrent(set, pod map[string]any) bool {
	return str(pod, "metadata", "labels", "controller-revision-hash") == str(set, "status", "updateRevision")
}

// recordVaultChart: every voter runs the applied chart, so its row may say so.
// The caller holds the platform-run lock.
func (s *Store) recordVaultChart(ctx context.Context, in *Installation) error {
	b, ok := Lookup(in.Status.BOM.SHA256)
	if !ok || b.Feature(FeatureVault) == nil {
		return ErrVaultUnavailable
	}
	chart, now := b.Feature(FeatureVault).Chart, time.Now().UTC()
	rows := slices.Clone(in.Status.Components)
	i := slices.IndexFunc(rows, func(c ComponentStatus) bool { return c.Name == FeatureVault })
	if i < 0 {
		return ErrVaultPreserved
	}
	if rows[i].Version == chart.Version && rows[i].Digest == chart.Digest {
		return nil
	}
	rows[i].Version, rows[i].Digest, rows[i].AppliedAt = chart.Version, chart.Digest, &now
	ok, err := s.installations().SetFieldsOne(ctx, pgdoc.M{"_id": in.ID, "rev": in.Rev, "status.vault.sealId": in.Status.Vault.SealID}, pgdoc.M{"status.components": rows, "updatedAt": now}, nil)
	if err != nil || !ok {
		return ErrVaultPreserved
	}
	return nil
}
