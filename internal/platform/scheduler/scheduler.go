// Package scheduler runs cron jobs guarded by a distributed lock (over the `shedLock`
// collection) so a job runs once across the fleet. robfig/cron/v3 (seconds-enabled, 6-field
// crons) is the trigger; internal/platform/lock is the cross-pod guard.
package scheduler

import (
	"context"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/mutex-solutions/proxcloud/internal/observability"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
)

// Charge cron specs (6-field, seconds-first).
// NOTE: monthlyCharge uses the SAME expression as hourly (top of hour).
const (
	MinutelyChargeSpec = "30 * * * * *" // every minute at :30
	HourlyChargeSpec   = "0 0 * * * *"  // top of every hour
	MonthlyChargeSpec  = "0 0 * * * *"  // == hourly (intentional)
	UsageMetricsSpec   = "0 0 * * * *"  // top of every hour (usage metrics fetch)

	// SavingsExpirationSpec — daily at 00:00 (savings-contract expiration).
	SavingsExpirationSpec = "0 0 0 * * *"

	// SavingsExpiryRemindersSpec — daily at 00:00 (savings-contract expiry reminders):
	// SCHEDULE reminder docs for ACTIVE contracts nearing expiry.
	SavingsExpiryRemindersSpec = "0 0 0 * * *"

	// ReminderNotificationsSpec — hourly at :00 (reminder notifications): DISPATCH the due
	// reminders scheduled above (re-evaluates days-until-expiry each run → sends within the hour).
	ReminderNotificationsSpec = "0 0 * * * *"

	// TransactionScanSpec — every 20 minutes (payment-gateway transaction scanning):
	// reconcile stuck PENDING payment transactions.
	TransactionScanSpec = "0 */20 * * * *"

	// MonthlyBillSpec — daily at 00:30 (send bills): finalize each profile's previous-month
	// OPEN bill (OPEN→SENT/PAID) so it becomes collectable + dunnable. Not at 00:00: the charges at
	// 00:00 and 00:00:30 on the 1st still bill the month's last hour and minute onto that bill.
	MonthlyBillSpec = "0 30 0 * * *"

	// S3PeriodPostingSpec — hourly at :10 (off by default): posts the S3 periods an operator approved, so one approved
	// by midnight is on the invoice that is sent at 00:30.
	S3PeriodPostingSpec = "0 10 * * * *"

	// AutoSuspensionSpec — every 30 minutes (auto-suspension job).
	AutoSuspensionSpec = "0 */30 * * * *"

	// MonthlyCollectSpec — 07:00 on the 1st/5th/9th/13th/16th (collect job).
	MonthlyCollectSpec = "0 0 7 1,5,9,13,16 * *"

	// ServicesSyncSpec — every 15 minutes (services sync): sync every ENABLED project's cloud
	// resources.
	ServicesSyncSpec = "0 */15 * * * *"

	// PVEStateSyncSpec — every minute at :15 (Proxmox state sampler), clear of the charge at :30.
	PVEStateSyncSpec = "15 * * * * *"

	// SandboxStateSyncSpec — every minute at :10 (sandbox rows off the sandbox cluster), before the charge at :30.
	SandboxStateSyncSpec = "10 * * * * *"
	// SandboxTemplateAdoptSpec — every 5 minutes: built-in templates follow the prepull DaemonSet (imageAdoption).
	SandboxTemplateAdoptSpec = "0 */5 * * * *"
	// SandboxBuildSyncSpec — every minute at :40: finished template builds nobody polls are recorded.
	SandboxBuildSyncSpec = "40 * * * * *"
	// SandboxAutoPauseSpec — every minute at :05: autoPause sandboxes past their end are paused.
	SandboxAutoPauseSpec = "5 * * * * *"
	// SandboxRegistryPruneSpec — hourly at :17: unreferenced template images (registryPrune).
	SandboxRegistryPruneSpec = "0 17 * * * *"

	// FunctionReaperSpec — every 15 seconds: idle functions go down to their floor, and every function of a provider
	// that no longer offers them to zero. Its lock is held 10 s at least, below its period, so the next fire runs.
	FunctionReaperSpec = "*/15 * * * * *"
	// FunctionDeploySyncSpec — every minute at :20, after the sandbox read at :10 and before the charge at :30:
	// function records, cloud rows and the cluster are brought in line, so the charge reads rows that are true.
	FunctionDeploySyncSpec = "20 * * * * *"
	// FunctionFollowSpec — every 30 seconds at :25 and :55, clear of the deploy sync at :20 and the charge at :30: the
	// tags that functions follow are read, and a function whose tag moved is rolled out.
	FunctionFollowSpec = "25,55 * * * * *"

	// RegistryUsageSpec — every 5 minutes, at :50 of minute 4, 9, …: what each project has stored in the container
	// registry, which measures itself as often. The last run before the hour is read by the hourly charge.
	RegistryUsageSpec = "50 4/5 * * * *"
	// RegistryLifecycleSpec starts after a usage poll. A project is due once a day or an hour after a change.
	RegistryLifecycleSpec = "30 1/10 * * * *"

	// DatabaseDiskSpec: every 5 minutes, at :35 of minute 2, 7, …: how full the disk of each managed database is. Beside
	// the services sync, not in it: neither waits for the other.
	DatabaseDiskSpec = "35 2/5 * * * *"

	// PVETaskPollSpec — every 20 seconds (Proxmox task log poller).
	PVETaskPollSpec = "*/20 * * * * *"

	// PVETrafficSpec — every minute at :45 (Proxmox public-NIC counters).
	PVETrafficSpec = "45 * * * * *"

	// ProjectDeletionSpec — every minute at :30 (project deletion): delete projects past their
	// deletion grace window (cascade cloud delete → remove the doc).
	ProjectDeletionSpec = "30 * * * * *"

	// DNSTokenCleanupSpec: every minute at :50, a maintenance job: test records a check of a DNS token left behind.
	DNSTokenCleanupSpec = "50 * * * * *"
	// ReverseNamesSpec: every minute at :50, a maintenance job: reverse names of public addresses.
	ReverseNamesSpec = "50 * * * * *"
	// LostMachinesSpec: every 15 seconds, a maintenance job: machines of a managed platform that Proxmox says are off.
	LostMachinesSpec = "*/15 * * * * *"

	// DNSNamesSpec: every minute at :10, two maintenance jobs, for each group of zones one: DNS records the portal wants that do not stand yet.
	DNSNamesSpec = "10 * * * * *"

	// CertificatesSpec: every minute at :20, a maintenance job: certificates the portal gets by itself are ordered and
	// renewed. Before the places at :35, so that a new one is on its way in the same minute.
	CertificatesSpec = "20 * * * * *"
	// CertificatePlacesSpec: every minute at :35, a maintenance job: places that do not run the certificate of now yet.
	CertificatePlacesSpec = "35 * * * * *"
	// LoadBalancerResumeSpec: every 30 seconds, a maintenance job: load balancers that a stopped portal was bringing in line.
	LoadBalancerResumeSpec = "25,55 * * * * *"
	// PausedServersSpec: every minute at :40, a maintenance job: servers that an interrupted enable of a project left paused.
	PausedServersSpec = "40 * * * * *"
	// FunctionDomainsSpec refreshes DNS proof and the public edge snapshot once a minute.
	FunctionDomainsSpec = "42 * * * * *"

	// DatabaseSweepSpec: every 15 minutes, a maintenance job: what a deleted managed database leaves on its cluster.
	DatabaseSweepSpec = "5 4/15 * * * *"
	// DatabaseUsersSpec: every minute at :50, a maintenance job: users that were removed from managed PostgreSQL databases.
	DatabaseUsersSpec = "50 * * * * *"
	// BackupExpirySpec: every 15 minutes, a maintenance job: the lifecycle rules of the backup buckets on the platform's store.
	BackupExpirySpec = "5 9/15 * * * *"
	// GPUQuotaHoldsSpec: every five minutes, a maintenance job: the GPUs that a failed create of a cluster still holds.
	GPUQuotaHoldsSpec = "40 3/5 * * * *"
	// ClusterAPIAccessSpec: every minute at :55, a maintenance job: Cluster API is let into clusters with Allowed API CIDRs.
	ClusterAPIAccessSpec = "55 * * * * *"
	// NetworkPeeringsSpec retries applying, withdrawing and checking peering rules every minute.
	NetworkPeeringsSpec = "45 * * * * *"
	// JobCleanupSpec: every five minutes, a maintenance job: finished jobs leave the job queue.
	JobCleanupSpec = "45 1/5 * * * *"
	// VaultSnapshotsSpec checks six-hour due times and age alarms every 15 minutes.
	VaultSnapshotsSpec = "5 12/15 * * * *"
	// VaultRemovalsSpec goes on with the confirmed removals of project Vaults.
	VaultRemovalsSpec = "40 * * * * *"
	// VaultPendingSpec checks pending inventory without billing.
	VaultPendingSpec = "20 */5 * * * *"
	// Retry blocked accessors independently of snapshots, within the five-minute app token lifetime.
	VaultRevocationsSpec = "25 * * * * *"
	// VaultRemindersSpec: every hour at :08, mails about application logins that expire soon.
	VaultRemindersSpec = "15 8 * * * *"
)

// Job is a lock-guarded scheduled task.
type Job struct {
	Name       string // the distributed-lock name
	Spec       string // cron expression (seconds-first)
	AtMostFor  time.Duration
	AtLeastFor time.Duration
	Fn         func(ctx context.Context)
}

type Scheduler struct {
	c    *cron.Cron
	lock *lock.ShedLock
	// base is the parent of every run's context: Shutdown cancels it, so a job that is running when the process is
	// told to stop is told too.
	base   context.Context
	cancel context.CancelFunc
}

func New(l *lock.ShedLock) *Scheduler {
	base, cancel := context.WithCancel(context.Background())
	return &Scheduler{c: cron.New(cron.WithSeconds()), lock: l, base: base, cancel: cancel}
}

// Register schedules a job; each fire runs under its distributed lock (skipped on a fleet-mate).
func (s *Scheduler) Register(j Job) error {
	_, err := s.c.AddFunc(j.Spec, func() {
		_, _ = s.RunLocked(s.base, j.Name, j.AtMostFor, j.AtLeastFor, s.lock.Now(s.base), j.Fn)
	})
	return err
}

// Next is when a job with this spec (one of the constants above) is due after t.
func Next(spec string, t time.Time) time.Time {
	due, err := cron.NewParser(cron.Second | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow).Parse(spec)
	if err != nil {
		panic(err) // a constant: Register refuses it too
	}
	return due.Next(t)
}

func (s *Scheduler) Start() { s.c.Start() }

// Stop stops the cron and cancels the runs in progress without waiting for them.
func (s *Scheduler) Stop() {
	s.c.Stop()
	s.cancel()
}

// Shutdown stops the cron, lets the runs in progress finish until ctx ends, then cancels what still runs and waits
// a little for it to return. It reports whether every run had ended.
func (s *Scheduler) Shutdown(ctx context.Context) bool {
	done := s.c.Stop().Done() // closed once no job function is running
	select {
	case <-done:
		s.cancel()
		return true
	case <-ctx.Done():
	}
	s.cancel()
	select {
	case <-done:
		return true
	case <-time.After(cancelWait):
		return false
	}
}

// cancelWait is how long Shutdown waits for a cancelled run to return.
var cancelWait = 10 * time.Second

// runTimeout is how long one run may take: the lock's ceiling less a margin. Past atMostFor the lock is anyone's,
// and a second pod starts the same job beside this one; a run that ends before it never shares its work.
func runTimeout(atMostFor time.Duration) time.Duration {
	margin := min(10*time.Second, atMostFor/10)
	return atMostFor - margin
}

// RunLocked acquires the job's distributed lock, runs fn iff acquired, then releases honouring
// atLeastFor. Returns whether fn ran. Exposed (with an injected `now`) so the lock guard is
// deterministically testable without the cron clock.
//
// fn gets a context of its own that ends at runTimeout(atMostFor), or with ctx: a job has to pass it to everything
// it waits on. A run that is cut off logs a warning with the job's name; the lock is released either way.
//
// fn runs panic-guarded: a panicking job must not take down the process (robfig/cron
// does not recover, so an unguarded panic in any job crashes the whole API pod) — it is
// logged with its stack and the lock is still released.
func (s *Scheduler) RunLocked(ctx context.Context, name string, atMostFor, atLeastFor time.Duration, now time.Time, fn func(ctx context.Context)) (bool, error) {
	ok, err := s.lock.Lock(ctx, name, atMostFor, now)
	if err != nil || !ok {
		return false, err
	}
	// The release must go through when the run's context is over: that is when it matters most.
	defer func() {
		_ = s.lock.Unlock(context.WithoutCancel(ctx), name, atLeastFor, now, s.lock.Now(context.WithoutCancel(ctx)))
	}()
	runCtx := ctx
	if atMostFor > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, runTimeout(atMostFor))
		defer cancel()
	}
	started := time.Now()
	panicked := runRecovered(runCtx, name, fn)
	took, outcome := time.Since(started), "returned"
	switch {
	case ctx.Err() != nil:
		outcome = "cancelled"
		slog.Warn("scheduled job cancelled: the process is stopping", "job", name, "ran", took.Round(time.Second))
	case runCtx.Err() != nil:
		outcome = "timeout"
		slog.Warn("scheduled job hit its time limit and was cancelled; what it did not get to waits for its next run",
			"job", name, "limit", runTimeout(atMostFor), "atMostFor", atMostFor)
	}
	if panicked {
		outcome = "panic"
	}
	observability.Current().ObserveTask(name, outcome, took)
	return true, nil
}

// runRecovered runs fn, converting a panic into an error log (job name + stack), and reports whether there was one.
func runRecovered(ctx context.Context, name string, fn func(ctx context.Context)) (panicked bool) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			slog.Error("scheduled job panic", "job", name, "panic", r, "stack", string(debug.Stack()))
		}
	}()
	fn(ctx)
	return false
}
