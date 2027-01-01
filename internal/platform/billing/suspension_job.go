package billing

import (
	"context"
	"log/slog"
	"math"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
)

// SuspensionJob is the auto-suspension/dunning orchestration
// (autoSuspensionJob → autoSuspension). It is the
// billing-level state machine: an ACTIVE profile that has crossed its suspension limit gets
// a SuspensionProcess and is flipped to SUSPENDED; a profile that has recovered is RESOLVED
// and flipped back to ACTIVE.
//
// Before-suspension dunning emails + their SentAt/balance bookkeeping ARE now wired
// (executeBillingProfile). The live cloud suspend/resume runs through the
// CloudSuspender seam (nil → DB-only). The persisted profile-status flip + the process record ARE the billing effect.
type SuspensionJob struct {
	repo     *Repo
	balance  *BalanceService
	now      func() time.Time
	log      *slog.Logger
	notifier WarningNotifier
	audit    *audit.Service
	clouds   CloudSuspender
}

func NewSuspensionJob(repo *Repo, log *slog.Logger) *SuspensionJob {
	if log == nil {
		log = slog.Default()
	}
	return &SuspensionJob{repo: repo, balance: NewBalanceService(repo), now: func() time.Time { return time.Now().UTC() }, log: log}
}

// SetNotifier wires the email hook (warnings, suspend/resume notifications). Nil → notifications skipped.
func (j *SuspensionJob) SetNotifier(n WarningNotifier) { j.notifier = n }

// SetAudit wires the SYSTEM audit trail (auditSystem CREATE/NOTIFY/SUSPEND/UNSUSPEND on the
// SUSPENSION resource, ORGANIZATION context). Nil → no audit events.
func (j *SuspensionJob) SetAudit(a *audit.Service) { j.audit = a }

// CloudSuspender is the live cloud suspend/resume integration point
// (PVE suspend/resume each project server +
// project status DISABLED/ENABLED). Best-effort: cloud errors never block the billing state flip
// (cloud errors are swallowed). Nil → DB-only flips (the old behavior).
//
// EXTRACTION SEAM: the implementation is cloud-specific and stays in proxcloud when billing moves
// out; this becomes a billing→proxcloud HTTP callback
// (POST /internal/v1/billing-profiles/{id}/{suspend,resume}-clouds). The signature is already
// wire-ready — context-first, and at most a profile id as argument. Keep it that way.
//
// FinishResumes is the retry of the resume leg, across profiles: only the cloud side knows which VMs a suspension paused.
type CloudSuspender interface {
	SuspendBillingProfileClouds(ctx context.Context, billingProfileID string) error
	ResumeBillingProfileClouds(ctx context.Context, billingProfileID string) error
	FinishResumes(ctx context.Context) error
}

// warningTime is the longest that one warning takes: the mail service gives a mail 30 seconds, also when the pass ends before.
const warningTime = 30 * time.Second

// mayWarn says whether one more warning fits into what is left of warnFor, and leaves as much again to suspend.
func mayWarn(ctx context.Context, warnFor time.Duration) bool {
	end, limited := ctx.Deadline()
	return warnFor >= warningTime && (!limited || time.Until(end) >= 2*warningTime)
}

func (j *SuspensionJob) SetCloudSuspender(cs CloudSuspender) { j.clouds = cs }

// auditEvent emits one system suspension event (best-effort). Metadata carries the profile id +
// the caller's snapshot scalars (a lean snapshot — the full
// profile-object dump is omitted; the id resolves it).
func (j *SuspensionJob) auditEvent(action, procID string, profile *BillingProfile, meta map[string]any) {
	if j.audit == nil {
		return
	}
	if meta == nil {
		meta = map[string]any{}
	}
	meta["billingProfileId"] = profile.ID
	ev := audit.SystemEvent()
	ev.EventContext = audit.ContextOrganization
	ev.Action = action
	ev.ResourceType = audit.ResourceSuspension
	ev.ResourceID = procID
	ev.ResourceMetadata = meta
	ev.Outcome = audit.OutcomeSuccess
	now := j.now()
	ev.Timestamp = &now
	j.audit.LogAsync(ev)
}

// An override, including an explicit exemption, replaces the platform rule.
// A malformed override authorizes neither suspension nor automatic resume. Never
// silently substitute a possibly stricter platform policy for it.
func (j *SuspensionJob) suspensionConfigFor(global *pricing.BillingAutomaticSuspensionConfig, profile *BillingProfile) *pricing.BillingAutomaticSuspensionConfig {
	cfg, err := SuspensionPolicy(global, profile)
	if err != nil {
		j.log.Warn("invalid suspension override; correct or clear it on the billing profile", "id", profile.ID, "err", err)
		return nil
	}
	return cfg
}

// A SENT invoice can remain overdue even when credits cover it. Do not start or
// prolong a profile override's suspension without net debt. Global rules, which
// can deliberately stop a profile at zero, retain their existing behaviour.
func suspensionEligible(profile *BillingProfile, cfg *pricing.BillingAutomaticSuspensionConfig, limit pricing.SuspensionLimit, balance decimal.Decimal, dueAts []time.Time, now time.Time) bool {
	return (!profile.OverwriteSuspension || balance.IsNegative()) && pricing.IsEligibleForSuspension(cfg, limit, balance, dueAts, now)
}

// ExecuteDunning is the autoSuspensionJob fan-out: it evaluates every ACTIVE profile for suspension, only those
// with a policy of their own when the global config is off. Per-profile
// errors are logged-and-skipped (per-profile failures are isolated). Returns the
// number of profiles newly suspended. First it resumes the suspended profiles that owe nothing any more, and finishes
// what earlier suspensions and resumes left, an operator's included.
func (j *SuspensionJob) ExecuteDunning(ctx context.Context) (int, error) {
	j.reviewSuspended(ctx)
	j.finishSuspensions(ctx)
	if j.clouds != nil {
		if err := j.clouds.FinishResumes(ctx); err != nil {
			j.log.Error("finishing resumes", "err", err)
		}
	}
	now := j.now()
	global, err := j.repo.SuspensionConfiguration(ctx)
	if err != nil {
		return 0, err
	}
	baseCurrency, err := j.repo.BaseCurrency(ctx)
	if err != nil {
		return 0, err
	}
	load := j.repo.FindByStatus
	if global == nil || !global.Enabled {
		load = j.repo.FindByStatusOverridingSuspension // only a profile's own policy can apply
	}
	profiles, err := load(ctx, StatusActive)
	if err != nil {
		return 0, err
	}
	// Warnings take at most half of the time that is left, and none begins that could take longer (mayWarn), so that a mail
	// server that hangs never keeps a profile from its suspension. In a new order each time, so that it is not always the same profiles whose warning has to wait.
	warnFor := time.Duration(math.MaxInt64)
	if end, ok := ctx.Deadline(); ok {
		warnFor = time.Until(end) / 2
	}
	rand.Shuffle(len(profiles), func(i, j int) { profiles[i], profiles[j] = profiles[j], profiles[i] })
	suspended := 0
	for i := range profiles {
		// isNotReseller: a reseller profile is never auto-suspended.
		if profiles[i].Reseller != nil && profiles[i].Reseller.Enabled {
			continue
		}
		did, err := j.executeBillingProfile(ctx, global, &profiles[i], baseCurrency, now, &warnFor)
		if err != nil {
			j.log.Error("dunning failed for billing profile", "id", profiles[i].ID, "err", err)
			continue
		}
		if did {
			suspended++
		}
	}
	return suspended, nil
}

// reviewSuspended reviews every SUSPENDED profile again: the review a payment runs is one try, and one that failed or never
// ran would leave a customer who owes nothing suspended for good. A suspension an operator made is the operator's to end.
func (j *SuspensionJob) reviewSuspended(ctx context.Context) {
	ctx = WithoutNewPayment(ctx)
	profiles, err := j.repo.FindByStatus(ctx, StatusSuspended)
	if err != nil {
		j.log.Error("reviewing suspensions: list profiles", "err", err)
		return
	}
	for i := range profiles {
		id := profiles[i].ID
		proc, err := j.repo.FindFirstSuspensionByStatus(ctx, id, SuspensionSuspended)
		if err == nil && proc == nil {
			continue
		}
		var fresh *BillingProfile // a resume can take minutes, and the list is older than the ones before this one
		if err == nil {
			fresh, err = j.repo.FindByID(ctx, id)
		}
		if err == nil && fresh != nil && fresh.Status == StatusSuspended {
			err = j.ReviewBillingProfile(ctx, fresh)
		}
		if err != nil {
			j.log.Error("reviewing suspension", "billingProfile", id, "err", err)
		}
	}
}

// finishSuspensions walks every SUSPENDED profile again. This is what catches a walk that failed or stopped halfway: the profile
// stays SUSPENDED, so a project left ENABLED or a VM left running gets another try every pass, whatever the failure was and
// whether or not anyone saw it. The walk only touches what is not yet down, so a clean re-walk costs reads.
//
// ponytail: it cannot tell a missed project from one an operator enabled under a suspended profile, so that enable lasts until
// the next pass. A per-project override is the upgrade if operators need one.
func (j *SuspensionJob) finishSuspensions(ctx context.Context) {
	if j.clouds == nil {
		return
	}
	profiles, err := j.repo.FindByStatus(ctx, StatusSuspended)
	if err != nil {
		j.log.Error("finishing suspensions: list profiles", "err", err)
		return
	}
	for i := range profiles {
		// A walk can take minutes, and a profile resumed since the list must not go down again, even for a moment.
		fresh, err := j.repo.FindByID(ctx, profiles[i].ID)
		if err != nil {
			j.log.Error("finishing suspensions: read profile", "billingProfile", profiles[i].ID, "err", err)
			continue
		}
		if fresh != nil && fresh.Status == StatusSuspended {
			suspendClouds(ctx, j.repo, j.clouds, fresh.ID, j.log)
		}
	}
}

// suspendClouds is the cloud leg of a suspension, run once the profile is saved SUSPENDED. A failure is logged and the
// suspension stands: the customer is suspended, and finishSuspensions walks again next pass. A resume landing during the walk
// could end with what the walk passed down again, so when the profile is ACTIVE afterwards the resume leg runs once more.
func suspendClouds(ctx context.Context, repo *Repo, clouds CloudSuspender, id string, log *slog.Logger) {
	if clouds == nil {
		return
	}
	if err := clouds.SuspendBillingProfileClouds(ctx, id); err != nil {
		log.Error("cloud suspend incomplete, the next suspension pass walks again", "billingProfile", id, "err", err)
	}
	bp, err := repo.FindByID(ctx, id)
	if err != nil || bp == nil || bp.Status != StatusActive {
		return
	}
	if err := clouds.ResumeBillingProfileClouds(ctx, id); err != nil {
		log.Error("cloud resume after a suspend walk", "billingProfile", id, "err", err)
	}
}

// resumeClouds is the cloud leg of a resume, run once the profile is saved ACTIVE. Like the suspend, the walk outlives the request:
// stopping halfway would leave VMs paused on a profile that has paid. A failure is logged, and the next pass picks up what it left
// (CloudSuspender.FinishResumes).
func resumeClouds(ctx context.Context, clouds CloudSuspender, id string, log *slog.Logger) {
	if clouds == nil {
		return
	}
	if err := clouds.ResumeBillingProfileClouds(context.WithoutCancel(ctx), id); err != nil {
		log.Error("cloud resume incomplete, the next suspension pass picks it up", "billingProfile", id, "err", err)
	}
}

// executeBillingProfile runs the suspension evaluation for one profile. warnFor is how long the pass may still wait for the
// mails of warnings.
func (j *SuspensionJob) executeBillingProfile(ctx context.Context, global *pricing.BillingAutomaticSuspensionConfig, profile *BillingProfile, baseCurrency string, now time.Time, warnFor *time.Duration) (bool, error) {
	cfg := j.suspensionConfigFor(global, profile)
	if cfg == nil || !cfg.Enabled {
		return false, nil
	}
	limit := cfg.StartAtSuspensionLimit()
	if limit == nil {
		return false, nil
	}
	balance, err := j.balance.CurrentBalance(ctx, profile.ID, now)
	if err != nil {
		return false, err
	}
	dueAts, err := j.balance.DueBills(ctx, profile.ID, now)
	if err != nil {
		return false, err
	}
	if profile.Status != StatusActive {
		return false, nil
	}
	proc, err := j.repo.FindFirstSuspensionByStatusIn(ctx, profile.ID, SuspensionInProgress, SuspensionSuspended)
	if err != nil {
		return false, err
	}
	if !suspensionEligible(profile, cfg, *limit, balance, dueAts, now) {
		// An older or interrupted resume can leave a SUSPENDED process on an ACTIVE profile.
		// Give a live resume an hour to finish its cloud walk and mail before closing it.
		if proc != nil && (proc.Status == SuspensionInProgress || proc.UpdatedAt == nil || now.Sub(*proc.UpdatedAt) > time.Hour) {
			_, err = j.repo.endWarning(ctx, proc)
		}
		return false, err
	}
	// A process already SUSPENDED on this ACTIVE profile is a suspend whose profile save failed: it carries on from here.
	if proc == nil {
		proc = j.createProcess(cfg, profile, baseCurrency, now)
		if ok, err := j.repo.openSuspension(ctx, proc); err != nil || !ok {
			return false, err
		}
		// create → auditSystem(CREATE, ORGANIZATION).
		j.auditEvent(audit.ActionCreate, proc.ID, profile, map[string]any{"suspensionType": cfg.Type})
	}
	// Before-suspension dunning: send + mark each not-yet-sent notification whose limit has been crossed. One that did not go
	// out (no mail gateway, the template switched off, a relay that failed, no time left for it) is not marked, and the next
	// pass tries it again.
	notifications := slices.Clone(proc.Notifications)
	if n := pricing.MarkNotificationsToSend(cfg, notifications, dueAts, balance, now); n > 0 && mayWarn(ctx, *warnFor) {
		template := "notify_customer_before_suspension" // DUE_DATE
		if cfg.Type == pricing.SuspensionTypeBalance {
			template = "notify_customer_before_suspension_balance"
		}
		sent := false
		if to := Recipients(profile); j.notifier != nil && len(to) > 0 {
			began := time.Now()
			sent, _ = j.notifier.TrySendTemplate(ctx, template, to, map[string]any{ // the mail service logs a failure
				"fullName": profileFullName(profile), "balance": balance.StringFixed(2),
				"currency": baseCurrency, "unpaidInvoices": len(dueAts),
			})
			*warnFor -= time.Since(began)
		}
		if sent {
			ok, err := j.repo.setSuspension(ctx, proc, pgdoc.M{"notifications": notifications})
			if err != nil {
				return false, err
			}
			// auditSystem(NOTIFY, ORGANIZATION, {balance, unpaidInvoices, notificationsSent, suspensionType}).
			j.auditEvent(audit.ActionNotify, proc.ID, profile, map[string]any{
				"balance": balance.StringFixed(2), "unpaidInvoices": len(dueAts),
				"notificationsSent": n, "suspensionType": cfg.Type,
			})
			if !ok { // an operator suspended the profile during the mail
				return false, nil
			}
		}
	}
	if cfg.SuspendedAt != nil && suspensionEligible(profile, cfg, *cfg.SuspendedAt, balance, dueAts, now) {
		return j.suspend(ctx, proc, profile, balance, baseCurrency)
	}
	return false, nil
}

type ctxKeyNoNewPayment struct{}

// WithoutNewPayment marks work that no payment has just settled: a repeat, a pass, a refused charge. A review under it leaves
// a suspension that an operator made; only a payment ends one of those.
func WithoutNewPayment(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxKeyNoNewPayment{}, true)
}

// NoNewPayment reports whether this is a retry or review marked with WithoutNewPayment.
func NoNewPayment(ctx context.Context) bool {
	repeat, _ := ctx.Value(ctxKeyNoNewPayment{}).(bool)
	return repeat
}

// ReviewBillingProfile reviews a billing profile: when a profile with an
// open/suspended process is no longer eligible, resume it (if suspended) and mark the process
// RESOLVED. Exposed for wiring on balance-clearing events (e.g. a paid bill); every pass repeats it (reviewSuspended).
func (j *SuspensionJob) ReviewBillingProfile(ctx context.Context, profile *BillingProfile) error {
	now := j.now()
	global, err := j.repo.SuspensionConfiguration(ctx)
	if err != nil {
		return err
	}
	cfg := j.suspensionConfigFor(global, profile)
	if cfg == nil || !cfg.Enabled {
		return nil
	}
	limit := cfg.StartAtSuspensionLimit()
	if limit == nil {
		return nil
	}
	proc, err := j.repo.FindFirstSuspensionByStatusIn(ctx, profile.ID, SuspensionInProgress, SuspensionSuspended)
	if err != nil || proc == nil {
		return err
	}
	balance, err := j.balance.CurrentBalance(ctx, profile.ID, now)
	if err != nil {
		return err
	}
	dueAts, err := j.balance.DueBills(ctx, profile.ID, now)
	if err != nil {
		return err
	}
	if suspensionEligible(profile, cfg, *limit, balance, dueAts, now) {
		return nil // still eligible — leave suspended
	}
	// A suspended profile whose process is still a warning was suspended through the Admin API before v0.20.0, which left
	// no mark on the process.
	unmarked := profile.Status == StatusSuspended && proc.Status == SuspensionInProgress
	if NoNewPayment(ctx) && (unmarked || proc.Status == SuspensionSuspended && proc.SuspendedBy != "") {
		return nil
	}
	resume, ok := unmarked || proc.Status == SuspensionSuspended, false
	if resume {
		ok, err = j.repo.applySuspension(ctx, proc, profile, StatusActive)
	} else {
		ok, err = j.repo.endWarning(ctx, proc)
	}
	if err != nil {
		return err
	}
	if !ok { // changed by an operator or a pass: judge what is there now, or this payment would end nothing
		fresh, err := j.repo.FindByID(ctx, profile.ID)
		if err != nil || fresh == nil {
			return err
		}
		profile.Status = fresh.Status
		return j.ReviewBillingProfile(ctx, profile)
	}
	if resume {
		resumeClouds(ctx, j.clouds, profile.ID, j.log)
		j.log.Info("resumed billing profile (auto)", "id", profile.ID)
		notify(ctx, j.notifier, "notify_customer_is_resumed", profile, map[string]any{
			"fullName": profileFullName(profile),
		})
		if ok, err := j.repo.setSuspension(ctx, proc, pgdoc.M{"status": SuspensionResolved}); err != nil || !ok {
			return err
		}
	}
	// reviewBillingProfile → auditSystem(UNSUSPEND, ORGANIZATION, {billingProfile}).
	j.auditEvent(audit.ActionUnsuspend, proc.ID, profile, nil)
	return nil
}

// createProcess creates a new IN_PROGRESS process whose notification
// slots come from the config's notification limits, stamped with the base currency.
func (j *SuspensionJob) createProcess(cfg *pricing.BillingAutomaticSuspensionConfig, profile *BillingProfile, baseCurrency string, now time.Time) *SuspensionProcess {
	notifs := make([]pricing.SuspensionNotification, 0, len(cfg.Notifications))
	for i := range cfg.Notifications {
		n := now
		notifs = append(notifs, pricing.SuspensionNotification{
			SuspensionLimit: cfg.Notifications[i],
			Currency:        baseCurrency,
			CreatedAt:       &n,
		})
	}
	return &SuspensionProcess{
		Status:           SuspensionInProgress,
		BillingProfileID: profile.ID,
		Notifications:    notifs,
	}
}

// Commit both statuses first: a member opening a project the walk has disabled must find the profile SUSPENDED.
func (j *SuspensionJob) suspend(ctx context.Context, proc *SuspensionProcess, profile *BillingProfile, balance decimal.Decimal, currency string) (bool, error) {
	if ok, err := j.repo.applySuspension(ctx, proc, profile, StatusSuspended); err != nil || !ok {
		return false, err
	}
	suspendClouds(ctx, j.repo, j.clouds, profile.ID, j.log)
	j.log.Info("suspended billing profile (auto)", "id", profile.ID)
	notify(ctx, j.notifier, "notify_customer_is_suspended", profile, map[string]any{
		"fullName": profileFullName(profile), "balance": balance.StringFixed(2), "currency": currency,
	})
	// suspend → auditSystem(SUSPEND, ORGANIZATION, {billingProfile, balance}).
	j.auditEvent(audit.ActionSuspend, proc.ID, profile, map[string]any{"balance": balance.StringFixed(2)})
	return true, nil
}
