//go:build integration

package platformlife

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

type storeRoundTrip func(*http.Request) (*http.Response, error)

func (f storeRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func vaultTestDB(t *testing.T) *pgdoc.DB {
	t.Helper()
	ctx := t.Context()
	pg, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("vault"), tcpostgres.WithUsername("fixture"), tcpostgres.WithPassword("fixture"), tcpostgres.BasicWaitStrategies(),
		testcontainers.CustomizeRequest(testcontainers.GenericContainerRequest{ContainerRequest: testcontainers.ContainerRequest{Name: "vault-admission-" + pgdoc.NewID()}}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(pg) })
	dsn, err := pg.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(context.Background()) })
	return db
}

func TestVaultAdmissionDuringSnapshotAndRecovery(t *testing.T) {
	ctx := t.Context()
	db := vaultTestDB(t)
	s := NewStore(db, textcrypt.New(""))
	if err := s.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	in, r := vaultAdmissionFixture(t)
	kit := VaultCustodyChallenge{InstallationID: r.ID, SealID: r.SealID, Recipient: r.Site.Custody.Recipient, KitSHA256: r.Site.Custody.KitSHA256}
	r.Site.Custody.ChallengeSHA256 = kit.digest(kitAnswer)
	r.LastGood.Control = vault.RecoveryControl{Version: 1, Ciphertext: "vault:v1:" + base64.StdEncoding.EncodeToString(make([]byte, 32))}
	if _, err := s.installations().InsertOne(ctx, in); err != nil {
		t.Fatal(err)
	}
	if _, err := s.vaultJobs().InsertOne(ctx, r); err != nil {
		t.Fatal(err)
	}
	anchor := anchorFixture(t)
	if err := anchor.prepareIndependentVaultAnchor(in.ID, r.ClusterID, r.SealID); err != nil {
		t.Fatal(err)
	}
	if err := anchor.Advance(ctx, in.ID, r.ClusterID, r.SealID, VaultJournalHead{}, r.Head); err != nil {
		t.Fatal(err)
	}
	jobs := NewVaultJobs(s, true, nil, anchor)
	waitForLocks := func(t *testing.T, want int) {
		t.Helper()
		wait, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		for {
			var waiting int
			if err := db.Pool.QueryRow(wait, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND NOT granted`).Scan(&waiting); err != nil {
				t.Fatalf("waiting for %d advisory lock waiters: %v", want, err)
			}
			if waiting >= want {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	t.Run("expiry removes only recorded versions and reserved uploads", func(t *testing.T) {
		sec := &Secrets{ID: in.ID, StoreRoots: &StoreRoots{Internal: &S3Key{AccessKey: "store-root", SecretKey: "fixture-root-secret"}}, Vault: &VaultSeal{Generation: r.SealID}}
		if _, err := s.secrets().InsertOne(ctx, sec); err != nil {
			t.Fatal(err)
		}
		job := *r
		job.RetentionDays, job.Attempting, job.LastAttempt = 1, true, time.Now().UTC()
		capture := func(age time.Duration, run, version string) VaultSnapshot {
			m := r.LastGood
			m.TakenAt, m.Version = time.Now().UTC().Add(-age), version
			m.Object = "snapshots/" + m.ClusterID + "/" + m.SealID + "/" + m.TakenAt.Format("20060102T150405Z") + "-" + strings.Repeat(run, 32) + ".snap"
			if version == "" {
				m.Size, m.SHA256 = 0, ""
			}
			return m
		}
		old, orphan, young, running := capture(25*time.Hour, "1", "old"), capture(time.Hour, "2", ""), capture(23*time.Hour, "3", "young"), capture(time.Minute, "4", "")
		failed, failedNow := capture(time.Hour, "5", "failed"), capture(time.Minute, "6", "failed-now")
		job.Captures = []vaultCapture{{old, true}, {orphan, false}, {failed, false}, {young, true}, {running, false}, {failedNow, false}, {r.LastGood, false}}
		if err := s.saveVaultJob(ctx, &job); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := s.saveVaultJob(ctx, r); err != nil {
				t.Fatal(err)
			}
		}()
		goodStatus, writes := 404, []string{}
		store := s3.New(s3.Options{BaseEndpoint: aws.String("https://store.invalid"), Region: storeRegion, UsePathStyle: true, RetryMaxAttempts: 1,
			Credentials: credentials.NewStaticCredentialsProvider("scoped", "scoped", ""),
			HTTPClient: &http.Client{Transport: storeRoundTrip(func(req *http.Request) (*http.Response, error) {
				key, q := strings.TrimPrefix(req.URL.Path, "/"+vaultBucket(in.ID)+"/"), req.URL.Query()
				root := strings.Contains(req.Header.Get("Authorization"), "Credential=store-root/")
				resp := &http.Response{StatusCode: 204, Header: http.Header{}, Body: http.NoBody, Request: req}
				switch {
				case req.Method == "HEAD" && !root && key == r.LastGood.Object && q.Get("versionId") == r.LastGood.Version:
					resp.StatusCode, resp.ContentLength = goodStatus, r.LastGood.Size
					resp.Header.Set("x-amz-version-id", r.LastGood.Version)
					resp.Header.Set("Content-Length", fmt.Sprint(r.LastGood.Size))
				case req.Method == "GET" && root && q.Has("uploads") && q.Get("prefix") == orphan.Object:
					resp.StatusCode = 200
					resp.Body = io.NopCloser(strings.NewReader(`<ListMultipartUploadsResult><Upload><Key>` + orphan.Object + `</Key><UploadId>u1</UploadId></Upload><Upload><Key>` + orphan.Object + `x</Key><UploadId>u2</UploadId></Upload></ListMultipartUploadsResult>`))
				case req.Method == "GET" && root && q.Has("versions") && q.Get("prefix") == orphan.Object:
					resp.StatusCode = 200
					resp.Body = io.NopCloser(strings.NewReader(`<ListVersionsResult><Version><Key>` + orphan.Object + `</Key><VersionId>lost-response</VersionId></Version><Version><Key>` + orphan.Object + `x</Key><VersionId>foreign</VersionId></Version></ListVersionsResult>`))
				case req.Method == "DELETE" && root:
					writes = append(writes, key+" "+q.Get("versionId")+q.Get("uploadId"))
				default:
					t.Error("unexpected store request", req.Method, req.URL, root)
				}
				return resp, nil
			})}})
		b := &VaultBackup{id: in.ID, sealID: r.SealID, writer: store, reader: s3.New(store.Options())}
		if err := jobs.expireVaultCaptures(ctx, in, &job, b); err != ErrVaultRetention {
			t.Fatal("no warning while the last verified copy is missing", err)
		}
		// Leftovers of failed attempts must not wait for a good copy.
		if want := []string{orphan.Object + " u1", orphan.Object + " lost-response", failed.Object + " failed"}; !slices.Equal(writes, want) {
			t.Fatal("wrong deletes while the last verified copy is missing", writes)
		}
		goodStatus = 200
		if err := jobs.expireVaultCaptures(ctx, in, &job, b); err != nil {
			t.Fatal(err)
		}
		if want := []string{orphan.Object + " u1", orphan.Object + " lost-response", failed.Object + " failed", old.Object + " old"}; !slices.Equal(writes, want) {
			t.Fatal("wrong deletes", writes)
		}
		saved, err := s.vaultJob(ctx, in.ID)
		if err != nil || len(saved.Captures) != 4 || !saved.Captures[0].Verified || saved.Captures[0].Object != young.Object || saved.Captures[1].Object != running.Object {
			t.Fatal("wrong captures left", err)
		}

		// New logins of a restore are stored beside, not instead of, the rest.
		sec.Vault.Bootstrap, sec.Vault.Provisioner = vaultCredentialBlob{"k", "b"}, vaultCredentialBlob{"k", "p"}
		if err := s.saveRecoveryLogins(ctx, sec); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Secrets(ctx, in.ID); err != nil || *got.Vault != *sec.Vault || got.StoreRoots.Internal.AccessKey != "store-root" {
			t.Fatal("recovery logins not stored", err)
		}
	})
	t.Run("project waiters leave ordinary locks and snapshots available", func(t *testing.T) {
		const key = "vault:project-0"
		var group sync.WaitGroup
		defer group.Wait()
		// Hold the key on the primary pool so all eight waiting sessions queue.
		err := db.WithTx(ctx, func(tx context.Context) error {
			if err := db.LockXact(tx, key); err != nil {
				return err
			}
			for range 12 {
				group.Go(func() {
					if err := db.WithAdvisoryLockWait(ctx, key, false, 5*time.Second, func(context.Context) error { return nil }); err != nil {
						t.Error("project lock", err)
					}
				})
			}
			waitForLocks(t, 8)
			taken := false
			err := db.WithTryAdvisoryLock(ctx, "runner-vm:unrelated", func(context.Context) error {
				taken = true
				return nil
			})
			if err != nil || !taken {
				t.Error("unrelated lock unavailable", err)
			}
			// The current receipt is fresh: take the job lock, but skip transfer.
			return jobs.RunSnapshot(ctx, in.ID, false)
		})
		if err != nil {
			t.Fatal("snapshot lock unavailable", err)
		}
	})
	read := func(ctx context.Context, use func(string, string) error) error {
		return jobs.WithVaultMetadata(ctx, in.ID, in.Status.Providers.Vault, in.ServiceID, r.Site.Region, use)
	}
	// No Bao server or bucket exists here: a data read passes only on the proof
	// in memory, and one that must check the site itself is refused.
	prove := func(age time.Duration) {
		current, err := s.Get(ctx, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		record, err := s.vaultJob(ctx, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		jobs.setVaultProof(in.ID, &vaultProof{in: current, record: record, at: time.Now().Add(-age)})
	}
	dataRead := func(ctx context.Context, use func(string, string) error) error {
		return jobs.WithVaultRead(ctx, in.ID, in.Status.Providers.Vault, in.ServiceID, r.Site.Region, func(c context.Context, in *Installation, growth bool) error {
			if vaultProofOf(c, in) == nil {
				t.Error("the read did not get its proof")
			}
			return use(in.Status.Vault.Workload.ClusterID, in.Status.Vault.SealID)
		})
	}
	t.Run("backup time for the overview", func(t *testing.T) {
		current, err := s.vaultJob(ctx, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		if at, late, err := jobs.VaultBackupTaken(ctx, in.ID); err != nil || !at.Equal(current.LastGood.TakenAt) || late {
			t.Fatal("backup", at, late, err)
		}
		off := NewVaultJobs(s, false, nil, anchor)
		if _, late, err := off.VaultBackupTaken(ctx, in.ID); err != nil || !late {
			t.Fatal("no job takes the next backup, and nothing says so", err)
		}
		if _, _, err := jobs.VaultBackupTaken(ctx, "pi-00000000"); err != ErrVaultAccessClosed {
			t.Fatal("backup of an unknown Vault", err)
		}
	})
	t.Run("proof of the site", func(t *testing.T) {
		ok := func(string, string) error { return nil }
		if err := dataRead(ctx, ok); err != ErrVaultAccessClosed {
			t.Fatal("read without a proof", err)
		}
		prove(0)
		if err := dataRead(ctx, ok); err != nil {
			t.Fatal("read on a fresh proof", err)
		}
		if err := jobs.WithVaultAccess(ctx, in.ID, in.Status.Providers.Vault, in.ServiceID, r.Site.Region, func(context.Context, *Installation, bool) error {
			t.Error("a change used the proof of reads")
			return nil
		}); err != ErrVaultAccessClosed {
			t.Fatal(err)
		}
		// The record moves while a read is open, and before the next one.
		moved := *r
		moved.LastGood.Version = "another"
		if err := dataRead(ctx, func(string, string) error { return s.saveVaultJob(ctx, &moved) }); err != ErrVaultAccessClosed {
			t.Fatal("released a result over a changed record", err)
		}
		if err := dataRead(ctx, ok); err != ErrVaultAccessClosed || jobs.vaultProof(in.ID) != nil {
			t.Fatal("proof of another snapshot accepted, or kept after a failed check", err)
		}
		if err := s.saveVaultJob(ctx, r); err != nil {
			t.Fatal(err)
		}
		prove(vaultProofLife)
		if err := dataRead(ctx, ok); err != ErrVaultAccessClosed {
			t.Fatal("ended proof accepted", err)
		}
		// Half way the read still passes, and the refresh finds no site.
		prove(vaultProofRefresh)
		if err := dataRead(ctx, ok); err != nil {
			t.Fatal("read during a refresh", err)
		}
		for end := time.Now().Add(5 * time.Second); jobs.vaultProof(in.ID) != nil; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("a failed refresh left the proof")
			}
		}
	})
	prove(0)
	// Exercise the actual job marker, nested project and shared regional
	// locks and both witness checks without a live Bao server or bucket.
	err := s.withVaultJob(ctx, in.ID, vaultTransfer, func(transfer context.Context, _ *Installation, job *vaultJobRecord) error {
		return job.runSnapshot(transfer, time.Now().UTC(), true, s.saveVaultJob, func(context.Context, *vaultJobRecord) (VaultSnapshot, error) {
			var group sync.WaitGroup
			entered, release := make(chan struct{}, 20), make(chan struct{})
			start := func(project int) {
				group.Go(func() {
					admit := read
					if project == 1 {
						admit = dataRead
					}
					err := db.WithAdvisoryLockWait(ctx, fmt.Sprintf("vault:project-%d", project), false, 5*time.Second, func(locked context.Context) error {
						return admit(locked, func(cluster, seal string) error {
							entered <- struct{}{}
							<-release
							if cluster != r.ClusterID || seal != r.SealID {
								return ErrVaultAccessClosed
							}
							return nil
						})
					})
					if err != nil {
						t.Errorf("read during transfer: %v", err)
					}
				})
			}
			for i := range 2 {
				start(i)
				select {
				case <-entered:
				case <-time.After(3 * time.Second):
					close(release)
					group.Wait()
					t.Fatal("projects could not read concurrently")
				}
			}
			for i := range 18 {
				start(i % 2)
			}
			close(release)
			group.Wait()
			return VaultSnapshot{}, ErrVaultSpace
		})
	})
	if err != ErrVaultSpace {
		t.Fatal("expected simulated transfer failure", err)
	}

	// Admission during an unrelated Apply is tied to its exact run and BOM.
	in.Status.Phase, in.LastRunID = PhaseApplying, "apply"
	in.Status.BOM = &BOMRef{Release: "installed", SHA256: r.Head.SHA256}
	run := &Run{ID: in.LastRunID, InstallationID: in.ID, Kind: RunApply, State: RunRunning, FromPhase: PhaseReady, BOM: *in.Status.BOM}
	if err := s.SaveRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := s.installations().Upsert(ctx, in.ID, in); err != nil {
		t.Fatal(err)
	}
	if err := read(ctx, func(string, string) error { return nil }); err != nil {
		t.Fatal("read during unrelated apply", err)
	}
	run.State, in.Status.Phase = RunSucceeded, PhaseReady
	if err := s.SaveRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := s.installations().Upsert(ctx, in.ID, in); err != nil {
		t.Fatal(err)
	}

	// A recovery writer must wait for the read. An external fence set during
	// that read must still suppress the result before the portal enters recovery.
	request := VaultRecoveryRequest{Revision: in.Rev, Snapshot: r.LastGood.TakenAt, KitAnswer: kitAnswer, PortalUntouched: true}
	checks := 0
	begin := func(q VaultRecoveryRequest) error {
		p, err := jobs.beginVaultRecovery(ctx, in.ID, q, func(context.Context, *Installation, *vaultJobRecord, VaultSnapshot) error { checks++; return nil })
		if err == nil && (p.CaseID != restoreFixtureCase || p.Phase != vaultRecoveryFenced) {
			t.Error("the case that the operator fenced was not taken over", p)
		}
		return err
	}
	for name, change := range map[string]func(*VaultRecoveryRequest){
		"other revision": func(q *VaultRecoveryRequest) { q.Revision++ }, "no kit": func(q *VaultRecoveryRequest) { q.KitAnswer = strings.Repeat("0", 32) },
		"unknown snapshot": func(q *VaultRecoveryRequest) { q.Snapshot = q.Snapshot.Add(time.Second) },
	} {
		wrong := request
		change(&wrong)
		if err := begin(wrong); VaultRefusal(err, nil) == nil || checks != 0 {
			t.Fatal(name, "opened a case", err)
		}
	}
	if view, err := jobs.VaultRecovery(ctx, in.ID); err != nil || view.Phase != "" || len(view.Snapshots) != 1 || !view.Snapshots[0].TakenAt.Equal(request.Snapshot) || view.Rev != in.Rev {
		t.Fatal("wrong preview", view, err)
	}
	var recovery chan error
	prove(0)
	var metadata error
	err = dataRead(ctx, func(string, string) error {
		metadata = read(ctx, func(cluster, seal string) error {
			if _, err := anchor.FenceRecovery(ctx, in.ID, cluster, seal, restoreFixtureCase); err != nil {
				t.Fatal(err)
			}
			recovery = make(chan error, 1)
			go func() { recovery <- begin(request) }()
			waitForLocks(t, 1)
			return nil
		})
		select {
		case err := <-recovery:
			t.Fatal("recovery ran beside a read", err)
		case <-time.After(100 * time.Millisecond):
		}
		return nil
	})
	if recovery == nil || err != ErrVaultAccessClosed || metadata != ErrVaultAccessClosed {
		t.Fatal("read did not reach the request-end fence", err, metadata)
	}
	if err := <-recovery; err != nil {
		t.Fatal(err)
	}
	if err := read(ctx, func(string, string) error { t.Fatal("read during recovery"); return nil }); err != ErrVaultAccessClosed {
		t.Fatal("case did not close access", err)
	}
	prove(0)
	if err := dataRead(ctx, func(string, string) error { t.Fatal("read during recovery"); return nil }); err != ErrVaultAccessClosed {
		t.Fatal("a proof outlived the case", err)
	}
	if err := begin(request); err != nil || checks != 1 {
		t.Fatal("a repeat did not show the open case", err, checks)
	}
	if view, err := jobs.VaultRecovery(ctx, in.ID); err != nil || view.CaseID != restoreFixtureCase || view.Selected == nil || view.ClosedAt.IsZero() {
		t.Fatal("open case not shown", view, err)
	}
	// While its restore runs, a continue says so instead of a failure.
	if err := db.WithTryAdvisoryLock(ctx, "platform-run:"+in.ID, func(context.Context) error {
		p, err := jobs.ContinueVaultRecovery(ctx, in.ID, restoreFixtureCase)
		if err != nil || p.Phase != vaultRecoveryFenced || p.Waiting == "" {
			t.Error("busy case", p, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.ContinueVaultRecovery(ctx, in.ID, secondCase); VaultRefusal(err, nil) == nil {
		t.Fatal("another case went on", err)
	}

	// The restored voter becomes the recorded one in one commit, or not at all.
	open, err := s.vaultJob(ctx, in.ID)
	if err != nil {
		t.Fatal(err)
	}
	sec := &Secrets{ID: in.ID, Vault: &VaultSeal{RuntimeTLS: vaultCredentialBlob{"k", "tls-new"}, Provisioner: vaultCredentialBlob{"k", "login-new"}}}
	next, st, old := *in, *in.Status.Vault, in.Status.Vault.Workload
	st.Workload.DataSlot, st.Workload.ClaimUID = 1, diskOp
	next.Status.Vault = &st
	moved := *open
	moved.Recovery.Phase, moved.RetainedDisks = vaultRecoverySettling, []VaultWorkload{st.Workload}
	if err := s.saveRestoredVault(ctx, &next, sec, &moved); err == nil {
		t.Fatal("replaced a workload that is not the recorded one")
	}
	if now, err := s.vaultJob(ctx, in.ID); err != nil || now.Recovery.Phase != vaultRecoveryFenced {
		t.Fatal("half a commit", err)
	}
	moved.RetainedDisks = []VaultWorkload{old}
	if err := s.saveRestoredVault(ctx, &next, sec, &moved); err != nil {
		t.Fatal(err)
	}
	stored, err := s.Get(ctx, in.ID)
	if err != nil || stored.Status.Vault.Workload != st.Workload || stored.Status.Vault.Onboarding != in.Status.Vault.Onboarding {
		t.Fatal("wrong workload", err)
	}
	if got, err := s.Secrets(ctx, in.ID); err != nil || got.Vault.RuntimeTLS != sec.Vault.RuntimeTLS || got.Vault.Provisioner != sec.Vault.Provisioner || got.Vault.Bootstrap == (vaultCredentialBlob{}) {
		t.Fatal("wrong credentials", err)
	}

	// The end of a case has an answer, also when the one that ended it was lost.
	ended := *open
	ended.Recovery, ended.LastRecovery = vaultRecovery{}, &VaultRecoveryOutcome{CaseID: restoreFixtureCase, Snapshot: open.Recovery.Source.TakenAt, ClosedAt: open.Recovery.StartedAt, OpenedAt: time.Now().UTC()}
	if err := s.saveVaultJob(ctx, &ended); err != nil {
		t.Fatal(err)
	}
	if _, err := s.installations().SetByID(ctx, in.ID, pgdoc.M{"status.vault.workload": old}, nil); err != nil {
		t.Fatal(err)
	}
	for _, call := range []func(context.Context, string, string) (VaultInstallProgress, error){jobs.ContinueVaultRecovery, jobs.AbandonVaultRecovery} {
		if p, err := call(ctx, in.ID, restoreFixtureCase); err != nil || p.Phase != VaultRecoveryFinished {
			t.Fatal("a finished case", p, err)
		}
		if _, err := call(ctx, in.ID, secondCase); VaultRefusal(err, nil) == nil {
			t.Fatal("a case that never was", err)
		}
	}
	for id, phase := range map[string]string{"one": "ready", "two": VaultBindingReview} {
		if err := db.C("vault_bindings").Upsert(ctx, id, pgdoc.M{"id": id, "phase": phase, "owner": pgdoc.M{"installationId": in.ID}, "namespace": pgdoc.M{"projectId": id}}); err != nil {
			t.Fatal(err)
		}
	}
	if view, err := jobs.VaultRecovery(ctx, in.ID); err != nil || view.Phase != "" || view.Last == nil || view.Last.CaseID != restoreFixtureCase || len(view.Projects) != 2 || !slices.Equal(view.Review, []string{"two"}) {
		t.Fatal("the end of a case is not shown", view, err)
	}
}

func TestVaultNativeEnrollmentAndRotation(t *testing.T) {
	ctx := t.Context()
	in, sec, seed, wl := nativeSite(t)
	s := NewStore(vaultTestDB(t), textcrypt.New("fixture-native-enrollment-0123456789"))
	if err := s.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.installations().Upsert(ctx, in.ID, in); err != nil {
		t.Fatal(err)
	}
	if err := s.secrets().Upsert(ctx, in.ID, s.seal(*sec, s.enc.Encrypt)); err != nil {
		t.Fatal(err)
	}
	refresh := func() {
		current, err := s.Get(ctx, in.ID)
		if err != nil {
			t.Fatal(err)
		}
		in = current
	}
	audit := func(context.Context, bool) error { return nil }
	name := in.Spec.Vault.Native.TLSSecret
	b, _ := Current()
	app := func() map[string]any { return seed.obj(appsPath + applicationName(*b.Feature(FeatureVault))) }
	if done, err := s.EnrollVaultNative(ctx, in.ID, in.Rev, name, nil, audit); err != nil || done {
		t.Fatal("expected the first rollout", err)
	}
	refresh()
	if s.VaultNativeReady(ctx, in) == nil {
		t.Fatal("open before the edge was verified")
	}
	syncNativeApp(app())
	if done, err := s.EnrollVaultNative(ctx, in.ID, in.Rev, name, nil, audit); err != nil || !done {
		t.Fatal("initial enrollment", err)
	}
	refresh()
	old := in.Status.Vault.Native
	if s.VaultNativeReady(ctx, in) != nil || s.VaultEdgeIdentity(ctx, in.ID, old.ClientLeafSHA256) != nil {
		t.Fatal("verified edge rejected")
	}
	if _, err := s.EnrollVaultNative(ctx, in.ID, 1, "stale", nil, audit); err == nil {
		t.Fatal("accepted stale revision")
	}
	if err := s.VaultEdgeUI(ctx, in.ID, old.ClientLeafSHA256); err != vault.ErrNotFound || s.VaultUIReady(ctx, in) {
		t.Fatal("a browser console that nobody switched on", err)
	}
	const next = "next-edge-bundle"
	on := true
	if _, err := s.EnrollVaultNative(ctx, in.ID, in.Rev, next, &on, audit); err == nil {
		t.Fatal("browser console without a sign-in")
	}
	s.VaultSignIn = "https://id.example.invalid"
	if done, err := s.EnrollVaultNative(ctx, in.ID, in.Rev, next, &on, audit); err != nil || done {
		t.Fatal("expected pending rollout", err)
	}
	refresh()
	ack := in.Status.Vault.Native
	if ack.TLSSecretUID == "" || ack.TLSSecretUID == old.TLSSecretUID || ack.ClientLeafSHA256 == old.ClientLeafSHA256 || ack.DeploymentUID != "" || s.VaultNativeReady(ctx, in) == nil || s.VaultEdgeIdentity(ctx, in.ID, ack.ClientLeafSHA256) == nil {
		t.Fatal("invalid pending receipt")
	}
	// Argo compares and rolls the Deployment to the new immutable mount.
	syncNativeApp(app())
	dep := wl.obj("/apis/apps/v1/namespaces/vault/deployments/bao-" + in.ID + "-native")
	vols := dig(dep, "spec", "template", "spec", "volumes").([]any)
	dig(vols[1], "secret").(map[string]any)["secretName"] = next
	cfg, _ := renderNativeConfig(in.Spec.Vault, true)
	configName := nativeConfigName("bao-"+in.ID+"-native", cfg)
	cm := object("v1", "ConfigMap", FeatureVault, configName)
	cm["immutable"], cm["data"] = true, map[string]any{"haproxy.cfg": cfg}
	cm["metadata"].(map[string]any)["uid"] = "90000000-0000-4000-a000-00000000000a"
	wl.put("/api/v1/namespaces/vault/configmaps/"+configName, cm)
	dig(vols[0], "configMap").(map[string]any)["name"] = configName
	if _, err := s.EnrollVaultNative(ctx, in.ID, in.Rev, next, nil, func(context.Context, bool) error { return ErrVaultUnavailable }); err == nil {
		t.Fatal("lost success audit committed")
	}
	refresh()
	if in.Status.Vault.Native != ack {
		t.Fatal("failed commit changed receipt")
	}
	if done, err := s.EnrollVaultNative(ctx, in.ID, in.Rev, next, nil, audit); err != nil || !done {
		t.Fatal("rotation", err)
	}
	refresh()
	if in.Spec.Vault.Native.TLSSecret != next || in.Status.Vault.Native.TLSSecretUID != ack.TLSSecretUID || s.VaultNativeReady(ctx, in) != nil || s.VaultEdgeIdentity(ctx, in.ID, ack.ClientLeafSHA256) != nil || s.VaultEdgeIdentity(ctx, in.ID, old.ClientLeafSHA256) == nil {
		t.Fatal("wrong identity after rotation")
	}
	if s.VaultEdgeUI(ctx, in.ID, ack.ClientLeafSHA256) != nil || s.VaultEdgeUI(ctx, in.ID, old.ClientLeafSHA256) != vault.ErrDenied {
		t.Fatal("browser console at the wrong edge")
	}
	if s.VaultUIReady(ctx, in) { // no voter serves the page here
		t.Fatal("link to a page that does not answer")
	}
	if wl.obj("/api/v1/namespaces/vault/secrets/"+name) == nil || wl.writeCount() != 2 {
		t.Fatal("old Secret changed or new one recreated")
	}
}

// A platform whose Vault runs takes ordinary settings and an Apply, also after
// a failed one; an open recovery, deleteData and a change of the block do not pass.
func TestVaultSettledSettingsAndRuns(t *testing.T) {
	ctx := t.Context()
	db := vaultTestDB(t)
	s, jobs := NewStore(db, textcrypt.New("fixture-settled-0123456789")), durablejobs.New(db)
	if err := s.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	b := overrideCurrent(t, Embedded{SHA256: strings.Repeat("7", 64), BOM: vaultBOM(t)})
	in, sec := vaultSealFixture(t)
	settleVault(t, in, sec, testCertKeys(t), *b.Feature(FeatureVault))
	in.Rev, in.Status.Phase, in.Status.StoreBootstrapDone = 1, PhaseFailed, true
	in.Status.BOM, in.Status.Providers = &BOMRef{Release: b.Release, SHA256: b.SHA256}, &ProviderIDs{ObjectStorage: "s3", Vault: "vault-fixed"}
	if err := s.installations().Upsert(ctx, in.ID, in); err != nil {
		t.Fatal(err)
	}
	if err := s.secrets().Upsert(ctx, in.ID, s.seal(*sec, s.enc.Encrypt)); err != nil {
		t.Fatal(err)
	}
	rev := in.Rev
	put := func(approve bool, edit func(*Installation)) (*Installation, error) {
		_, after, err := s.Update(ctx, in.ID, rev, approve, func(next Installation) (*Installation, error) {
			edit(&next)
			return &next, nil
		})
		return after, err
	}
	start := func(deleteData bool) (*Run, error) {
		return s.StartRun(ctx, jobs, in.ID, RunApply, "admin", "", "", "", SeedBackup{}, RollRead{}, false, deleteData)
	}
	grow := func(next *Installation) { next.Spec.Clusters[0].NodeGroups[2].Count++ }

	after, err := put(false, grow)
	if err != nil || after.Rev != rev+1 || after.Spec.Clusters[0].NodeGroups[2].Count != in.Spec.Clusters[0].NodeGroups[2].Count+1 {
		t.Fatal("an ordinary save", err)
	}
	stored, err := s.Get(ctx, in.ID)
	if err != nil || !reflect.DeepEqual(vaultCheckpoint(in, sec), vaultCheckpoint(stored, must(s.Secrets(ctx, in.ID)))) {
		t.Fatal("the save changed a Vault record", err)
	}
	rev++
	for name, tc := range map[string]struct {
		approve bool
		edit    func(*Installation)
		want    string
	}{
		"host":       {false, func(n *Installation) { n.Spec.Vault.Host = "other.example.invalid" }, "spec.vault cannot change"},
		"off":        {false, func(n *Installation) { n.Spec.Vault = &VaultSpec{} }, "spec.vault cannot change"},
		"status":     {false, func(n *Installation) { n.Status.Vault.Workload.VolumeUID = diskOp }, "managed Vault state"},
		"provider":   {false, func(n *Installation) { n.Status.Providers.Vault = "" }, "managed Vault state"},
		"deleteData": {true, grow, "deleteData does not go"},
	} {
		if _, err := put(tc.approve, tc.edit); !errors.Is(err, ErrVaultPreserved) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := start(true); !errors.Is(err, ErrVaultPreserved) {
		t.Error("an Apply with deleteData", err)
	}

	r := &vaultJobRecord{ID: in.ID, ClusterID: installCluster, SealID: in.Status.Vault.SealID, Recovery: vaultRecovery{Phase: vaultRecoveryFenced}}
	if err := s.vaultJobs().Upsert(ctx, r.ID, r); err != nil {
		t.Fatal(err)
	}
	_, saved := put(false, grow)
	_, started := start(false)
	for _, err := range []error{saved, started} {
		if !errors.Is(err, ErrVaultPreserved) || !strings.Contains(err.Error(), "recovery case") {
			t.Error("passed an open recovery", err)
		}
	}
	r.Recovery, r.RetainedDisks = vaultRecovery{}, []VaultWorkload{{DataSlot: 1, ClaimUID: diskOp}}
	if err := s.vaultJobs().Upsert(ctx, r.ID, r); err != nil {
		t.Fatal(err)
	}
	if got, err := s.RetainedVaultDisks(ctx, in.ID); err != nil || !slices.Equal(got, r.RetainedDisks) {
		t.Fatal("the disks of replaced cases", got, err)
	}
	run, err := start(false)
	if err != nil || run.BOM != *in.Status.BOM || run.FromPhase != PhaseFailed {
		t.Fatal("the retry of a failed Apply", err)
	}
	// A run writes through Mutate: the row of the chart may change, the disk may not.
	if err := s.Mutate(ctx, run.ID, func(_ *Run, in *Installation, _ *Secrets) error {
		now := time.Now().UTC()
		in.Status.Components[0].AppliedAt = &now
		return nil
	}); err != nil {
		t.Error("stage done", err)
	}
	if err := s.Mutate(ctx, run.ID, func(_ *Run, in *Installation, _ *Secrets) error {
		in.Status.Vault.Workload.VolumeUID = diskOp
		return nil
	}); err != ErrVaultPreserved {
		t.Error("a run changed the disk record", err)
	}
}
