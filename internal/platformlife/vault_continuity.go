package platformlife

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

var ErrVaultContinuity = errors.New("vault: independent continuity evidence unavailable or inconsistent")

const vaultContinuityMarker = "proxcloud-vault-continuity-v1"

// FileVaultContinuity holds an independently provisioned rollback domain.
// The operator is responsible for real separation, POSIX lock/fsync semantics,
// and consistent attachment to every serving process. Neither an ordinary
// directory nor a marker proves separation from a broader site rollback.
type FileVaultContinuity struct {
	root   *os.Root
	domain string
	path   string
	lease  *os.File
}

func (j *VaultJobs) anchor() VaultContinuity {
	j.anchorMu.RLock()
	defer j.anchorMu.RUnlock()
	return j.continuity
}

func (j *VaultJobs) anchored(ctx context.Context, r *vaultJobRecord) bool {
	a := j.anchor()
	return a != nil && a.Check(ctx, r.ID, r.ClusterID, r.SealID, r.Head) == nil
}

// StartFileContinuity runs once at startup. A rolling replacement may start
// before its predecessor drains. Publish only a fully verified, leased mount
// and hold it until shutdown, never falling back to local portal evidence.
func (j *VaultJobs) StartFileContinuity(path, domain string) func() {
	return j.startFileContinuity(func() (*FileVaultContinuity, error) {
		return OpenServingFileVaultContinuity(path, domain)
	})
}

func (j *VaultJobs) startFileContinuity(open func() (*FileVaultContinuity, error)) func() {
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for first := true; ; first = false {
			if c, err := open(); err == nil {
				j.anchorMu.Lock()
				j.continuity = c
				j.anchorMu.Unlock()
				if !first && j.Log != nil {
					j.Log.Info("Vault continuity serving lock acquired")
				}
				<-stop
				c.Close()
				return
			}
			if first && j.Log != nil {
				j.Log.Error("Vault continuity storage unavailable; Vault remains closed while retrying")
			}
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Second):
			}
		}
	}()
	return func() { close(stop); <-done }
}

// OpenFileVaultContinuity does not create a directory, trust anchor or default
// domain. The file must have been provisioned independently with the pinned
// random ID. Missing or changed storage keeps the product closed.
func OpenFileVaultContinuity(path, domain string) (*FileVaultContinuity, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" || !sha256Hex.MatchString(domain) {
		return nil, ErrVaultContinuity
	}
	before, err := os.Lstat(path)
	if err != nil || !before.IsDir() || before.Mode().Perm() != 0700 {
		return nil, ErrVaultContinuity
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, ErrVaultContinuity
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(before, opened) || !ownedVaultFile(opened, 0700) {
		root.Close()
		return nil, ErrVaultContinuity
	}
	// Restrict this adapter to Linux local ext4/XFS. Network filesystems,
	// overlayfs and tmpfs do not have an approved durability/locking contract.
	parent, pErr := os.Stat(filepath.Dir(path))
	dir, dErr := root.Open(".")
	if pErr != nil || dErr != nil || parent.Sys().(*syscall.Stat_t).Dev == opened.Sys().(*syscall.Stat_t).Dev {
		if dir != nil {
			dir.Close()
		}
		root.Close()
		return nil, ErrVaultContinuity
	}
	var fs unix.Statfs_t
	err = unix.Fstatfs(int(dir.Fd()), &fs)
	dir.Close()
	if err != nil || fs.Type != unix.EXT4_SUPER_MAGIC && fs.Type != unix.XFS_SUPER_MAGIC {
		root.Close()
		return nil, ErrVaultContinuity
	}
	c := &FileVaultContinuity{root: root, domain: domain, path: path}
	if !c.markerMatches() {
		c.Close()
		return nil, ErrVaultContinuity
	}
	return c, nil
}

// OpenServingFileVaultContinuity accepts one serving API process on this
// volume. A second one does not serve Vault, even if it is the same host.
// Off-host replicas must have no alternate continuity mount or fallback.
func OpenServingFileVaultContinuity(path, domain string) (*FileVaultContinuity, error) {
	c, err := OpenFileVaultContinuity(path, domain)
	if err != nil {
		return nil, err
	}
	return c.acquireServingLock()
}

func (c *FileVaultContinuity) acquireServingLock() (*FileVaultContinuity, error) {
	lease, err := c.open("vault-serving.lock", os.O_RDWR)
	if err != nil || unix.Flock(int(lease.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		if lease != nil {
			lease.Close()
		}
		c.Close()
		return nil, ErrVaultContinuity
	}
	c.lease = lease
	return c, nil
}

func (c *FileVaultContinuity) Close() error {
	if c.lease != nil {
		return errors.Join(c.lease.Close(), c.root.Close())
	}
	return c.root.Close()
}

// PrepareIndependentVaultAnchor is an explicit operator command, not the
// application startup path. The named scope must belong to a fresh, isolated
// installation verified out of band. Never use it to repair missing state or
// after recovery. Refuse both existing locks and existing state.
func PrepareIndependentVaultAnchor(directory, domain, id, cluster, seal string) error {
	if !vaultInstallationID.MatchString(id) || !vaultClusterID.MatchString(cluster) || !vaultSealID.MatchString(seal) {
		return ErrVaultContinuity
	}
	c, err := OpenFileVaultContinuity(directory, domain)
	if err != nil {
		return ErrVaultContinuity
	}
	defer c.Close()
	return c.prepareIndependentVaultAnchor(id, cluster, seal)
}

func (c *FileVaultContinuity) prepareIndependentVaultAnchor(id, cluster, seal string) error {
	name := "vault-" + id
	if _, err := c.root.Lstat(name + ".json"); !errors.Is(err, os.ErrNotExist) {
		return ErrVaultContinuity
	}
	lock, err := c.open(name+".lock", os.O_RDWR|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return ErrVaultContinuity
	}
	defer lock.Close()
	if unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil || lock.Sync() != nil || !c.markerMatches() {
		return ErrVaultContinuity
	}
	// A crash before publishing the prepared row leaves a lock without
	// evidence. Neither startup nor a second prepare repairs that condition.
	state := vaultContinuityState{Version: 1, Domain: c.domain, Installation: id, Cluster: cluster, Seal: seal}
	return c.save(name+".json", state)
}

type vaultContinuityState struct {
	Version                             int
	Domain, Installation, Cluster, Seal string
	Head                                VaultJournalHead
	Previous                            VaultJournalHead
	RecoveryCase                        string                `json:",omitempty"`
	DispatchVersion                     int                   `json:",omitempty"`
	RestoreDispatch                     *vaultRestoreDispatch `json:",omitempty"`
}

func ownedVaultFile(info os.FileInfo, perm os.FileMode) bool {
	s, ok := info.Sys().(*syscall.Stat_t)
	return ok && s.Uid == uint32(os.Geteuid()) && info.Mode().Perm() == perm && info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) == 0
}

func (c *FileVaultContinuity) open(name string, flags int) (*os.File, error) {
	return openPrivateVaultFile(c.root, name, flags)
}

func openPrivateVaultFile(root *os.Root, name string, flags int) (*os.File, error) {
	f, err := root.OpenFile(name, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !ownedVaultFile(info, 0600) || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		f.Close()
		return nil, ErrVaultContinuity
	}
	return f, nil
}

func (c *FileVaultContinuity) read(name string) ([]byte, error) {
	f, err := c.open(name, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(b) > 4096 {
		return nil, ErrVaultContinuity
	}
	return b, nil
}

func (c *FileVaultContinuity) markerMatches() bool {
	if c.path != "" {
		visible, err := os.Lstat(c.path)
		opened, openErr := c.root.Stat(".")
		if err != nil || openErr != nil || !os.SameFile(visible, opened) || !ownedVaultFile(visible, 0700) {
			return false
		}
	}
	b, err := c.read(vaultContinuityMarker)
	return err == nil && (string(b) == c.domain || string(b) == c.domain+"\n")
}

func (c *FileVaultContinuity) withState(ctx context.Context, id, cluster, seal string,
	durable bool, use func(*vaultContinuityState) error) error {
	if c == nil || ctx.Err() != nil || !vaultInstallationID.MatchString(id) || !vaultClusterID.MatchString(cluster) || !vaultSealID.MatchString(seal) || !c.markerMatches() {
		return ErrVaultContinuity
	}
	name := "vault-" + id
	lock, err := c.open(name+".lock", os.O_RDWR)
	if err != nil {
		return ErrVaultContinuity
	}
	defer lock.Close()
	mode := unix.LOCK_SH
	if durable {
		mode = unix.LOCK_EX
	}
	wait, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	for {
		err := unix.Flock(int(lock.Fd()), mode|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return ErrVaultContinuity
		}
		select {
		case <-wait.Done():
			return ErrVaultContinuity
		case <-time.After(5 * time.Millisecond):
		}
	}
	if ctx.Err() != nil {
		return ErrVaultContinuity
	}
	before, err := c.read(name + ".json")
	var state vaultContinuityState
	if err != nil || json.Unmarshal(before, &state) != nil || state.Version != 1 || state.Domain != c.domain || state.Installation != id || state.Cluster != cluster || state.Seal != seal ||
		!state.validHead() || !state.validRecovery() {
		return ErrVaultContinuity
	}
	canonical, _ := json.Marshal(state)
	if !bytes.Equal(before, canonical) {
		return ErrVaultContinuity
	}
	original := state
	if err := use(&state); err != nil || ctx.Err() != nil || !c.markerMatches() {
		return ErrVaultContinuity
	}
	if state == original {
		// A previous rename could have succeeded without its directory fsync.
		// Idempotent retry still needs a durable acknowledgement.
		if durable {
			return c.syncDirectory()
		}
		return nil
	}
	if !durable || !state.Head.valid() || c.save(name+".json", state) != nil {
		return ErrVaultContinuity
	}
	return nil
}

func (s vaultContinuityState) validRecovery() bool {
	if s.RecoveryCase == "" {
		return s.DispatchVersion == 0 && s.RestoreDispatch == nil
	}
	if !s.Head.valid() || !vaultClusterID.MatchString(s.RecoveryCase) {
		return false
	}
	switch s.DispatchVersion {
	case 0:
		return s.RestoreDispatch == nil // Legacy case: unknown dispatch history; never permit a POST.
	case 1:
		return s.RestoreDispatch == nil || s.RestoreDispatch.valid()
	default:
		return false
	}
}

func (s vaultContinuityState) validHead() bool {
	if s.Head == (VaultJournalHead{}) || s.Head.Sequence == 1 {
		return (s.Head == (VaultJournalHead{}) || s.Head.valid()) && s.Previous == (VaultJournalHead{})
	}
	return s.Head.valid() && s.Previous.valid() && s.Previous.Sequence+1 == s.Head.Sequence
}

func (c *FileVaultContinuity) save(name string, state vaultContinuityState) error {
	b, err := json.Marshal(state)
	if err != nil {
		return ErrVaultContinuity
	}
	staged := ".vault-anchor-" + rand.Text()
	f, err := c.open(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return ErrVaultContinuity
	}
	defer c.root.Remove(staged)
	_, writeErr := f.Write(b)
	if errors.Join(writeErr, f.Sync(), f.Close()) != nil || c.root.Rename(staged, name) != nil {
		return ErrVaultContinuity
	}
	return c.syncDirectory()
}

func (c *FileVaultContinuity) syncDirectory() error {
	dir, err := c.root.Open(".")
	if err != nil {
		return ErrVaultContinuity
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func (c *FileVaultContinuity) Check(ctx context.Context, id, cluster, seal string, head VaultJournalHead) error {
	return c.checkCase(ctx, id, cluster, seal, "", head)
}

// checkCase is Check while exactly this recovery case is open, "" for none.
func (c *FileVaultContinuity) checkCase(ctx context.Context, id, cluster, seal, caseID string, head VaultJournalHead) error {
	return c.withState(ctx, id, cluster, seal, false, func(state *vaultContinuityState) error {
		if !head.valid() || state.RecoveryCase != caseID || state.Head != head {
			return ErrVaultContinuity
		}
		return nil
	})
}

// Prepared says that the operator made the scope of this cluster and that no
// recovery case is open in it. It says nothing about the head.
func (c *FileVaultContinuity) Prepared(ctx context.Context, id, cluster, seal string) error {
	return c.withState(ctx, id, cluster, seal, false, func(state *vaultContinuityState) error {
		if state.RecoveryCase != "" {
			return ErrVaultContinuity
		}
		return nil
	})
}

func (c *FileVaultContinuity) Advance(ctx context.Context, id, cluster, seal string, previous, next VaultJournalHead) error {
	return c.advanceCase(ctx, id, cluster, seal, "", previous, next)
}

// advanceCase is Advance for the cutover of one open case, "" for none. Only a
// case that has used its restore has a cutover.
func (c *FileVaultContinuity) advanceCase(ctx context.Context, id, cluster, seal, caseID string, previous, next VaultJournalHead) error {
	genesis := previous == (VaultJournalHead{})
	if !next.valid() || previous.Sequence+1 != next.Sequence || !genesis && !previous.valid() {
		return ErrVaultContinuity
	}
	return c.withState(ctx, id, cluster, seal, true, func(state *vaultContinuityState) error {
		if state.RecoveryCase != caseID || caseID != "" && state.RestoreDispatch == nil || state.Head != previous && (state.Head != next || state.Previous != previous) {
			return ErrVaultContinuity
		}
		if state.Head == previous {
			state.Head, state.Previous = next, previous
		}
		return nil
	})
}

// FenceRecovery closes the scope. Only endRecovery opens it again: no
// observation, restore return, or equality between rolled-back copies does.
func (c *FileVaultContinuity) FenceRecovery(ctx context.Context, id, cluster, seal, caseID string) (VaultJournalHead, error) {
	return c.recoveryHead(ctx, id, cluster, seal, caseID, true)
}

// ReplaceRecovery puts a new case in the place of one that has used its restore
// attempt, or that cannot. Only the operator's command calls it, never the
// portal: it is the decision that another attempt on another disk is right. The
// scope stays closed, and the head does not move.
func (c *FileVaultContinuity) ReplaceRecovery(ctx context.Context, id, cluster, seal, previous, caseID string) error {
	if !vaultClusterID.MatchString(previous) || !vaultClusterID.MatchString(caseID) || previous == caseID {
		return ErrVaultContinuity
	}
	return c.withState(ctx, id, cluster, seal, true, func(state *vaultContinuityState) error {
		switch state.RecoveryCase {
		case caseID: // a repeat after a lost answer, also when the new case was used since
		case previous:
			state.RecoveryCase, state.DispatchVersion, state.RestoreDispatch = caseID, 1, nil
		default:
			return ErrVaultContinuity
		}
		return nil
	})
}

// endRecovery clears one case at the head that its cutover, or its abandonment,
// ended with. The portal's own record stays closed until this is durable. The
// same call again confirms a lost answer.
func (c *FileVaultContinuity) endRecovery(ctx context.Context, id, cluster, seal, caseID string, head VaultJournalHead) error {
	if !vaultClusterID.MatchString(caseID) || !head.valid() {
		return ErrVaultContinuity
	}
	return c.withState(ctx, id, cluster, seal, true, func(state *vaultContinuityState) error {
		if state.Head != head || state.RecoveryCase != caseID && state.RecoveryCase != "" {
			return ErrVaultContinuity
		}
		state.RecoveryCase, state.DispatchVersion, state.RestoreDispatch = "", 0, nil
		return nil
	})
}

// recoveryState returns the recorded case, "" without one, and whether its one
// restore attempt is gone. A case from before the attempts were recorded has none.
func (c *FileVaultContinuity) recoveryState(ctx context.Context, id, cluster, seal string) (caseID string, spent bool, err error) {
	err = c.withState(ctx, id, cluster, seal, false, func(state *vaultContinuityState) error {
		caseID, spent = state.RecoveryCase, state.RecoveryCase != "" && (state.DispatchVersion != 1 || state.RestoreDispatch != nil)
		return nil
	})
	return caseID, spent, err
}

func (c *FileVaultContinuity) RecoveryHead(ctx context.Context, id, cluster, seal, caseID string) (VaultJournalHead, error) {
	return c.recoveryHead(ctx, id, cluster, seal, caseID, false)
}

// consumeRecoveryDispatch is deliberately not idempotent. Once the claim is
// durable, even an identical request cannot POST again: the first process may
// have dispatched before losing a response or rolling back its portal DB.
func (c *FileVaultContinuity) consumeRecoveryDispatch(ctx context.Context, id, cluster, seal, caseID string, head VaultJournalHead, dispatch vaultRestoreDispatch) error {
	if !vaultClusterID.MatchString(caseID) || !head.valid() || !dispatch.valid() {
		return ErrVaultContinuity
	}
	return c.withState(ctx, id, cluster, seal, true, func(state *vaultContinuityState) error {
		if state.RecoveryCase != caseID || state.Head != head || state.DispatchVersion != 1 || state.RestoreDispatch != nil {
			return ErrVaultContinuity
		}
		state.RestoreDispatch = &dispatch
		return nil
	})
}

func (c *FileVaultContinuity) recoveryHead(ctx context.Context, id, cluster, seal, caseID string, create bool) (VaultJournalHead, error) {
	var result VaultJournalHead
	if !vaultClusterID.MatchString(caseID) {
		return result, ErrVaultContinuity
	}
	err := c.withState(ctx, id, cluster, seal, create, func(state *vaultContinuityState) error {
		if !state.Head.valid() || state.RecoveryCase != caseID && (!create || state.RecoveryCase != "") {
			return ErrVaultContinuity
		}
		if create && state.RecoveryCase == "" {
			state.RecoveryCase, state.DispatchVersion = caseID, 1
		}
		result = state.Head
		return nil
	})
	if err != nil {
		return VaultJournalHead{}, err
	}
	return result, nil
}
