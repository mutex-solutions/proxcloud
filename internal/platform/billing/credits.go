package billing

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// ErrAmountSize refuses an amount with more digits than money here can hold.
var ErrAmountSize = httpx.BadRequest("Invalid amount: a number can have at most 34 digits.")

// CheckAmount answers ErrAmountSize for an amount of a request with more than 34 digits (the decimal128 precision of the
// stored amounts) or an exponent that only a mistake has. Call it before any arithmetic, whose cost grows with both. A nil
// amount is fine.
func CheckAmount(amounts ...*decimal.Decimal) error {
	for _, a := range amounts {
		if a != nil && (a.Exponent() < -64 || a.Exponent() > 34 || a.NumDigits() > 34) {
			return ErrAmountSize
		}
	}
	return nil
}

// ParseAmount reads an amount of a request and checks it (CheckAmount).
func ParseAmount(s string) (decimal.Decimal, error) {
	d, err := decimal.NewFromString(s)
	if err == nil {
		err = CheckAmount(&d)
	}
	if err != nil {
		return decimal.Zero, err
	}
	return d, nil
}

// ErrCreditDecimals refuses an account credit an operator grants or edits with a fraction of a cent, which no bill can use.
var ErrCreditDecimals = httpx.BadRequest("Invalid amount: a credit can have at most 2 decimals.")

// CheckCreditDecimals answers ErrCreditDecimals for an amount of more than 2 decimals; trailing zeros do not count.
func CheckCreditDecimals(amount decimal.Decimal) error {
	if err := CheckAmount(&amount); err != nil {
		return err
	}
	if !amount.Equal(amount.Truncate(2)) {
		return ErrCreditDecimals
	}
	return nil
}

// Repo access for the credit-settlement pay path: the bill, the
// spendable account-credit balance docs (accountCredit) + promotional credits, and the
// write-backs the settlement mutates. Account credits are ordered createdAt DESC
// (the settle query sorts by createdAt, newest first).

// BillByID loads a bill by _id (nil when absent / malformed id).
func (r *Repo) BillByID(ctx context.Context, id string) (*pricing.Bill, error) {
	var b pricing.Bill
	found, err := r.bills.Get(ctx, id, &b)
	if err != nil || !found {
		return nil, err
	}
	return &b, nil
}

// SaveBillDoc replaces a bill by _id (the id column is preserved; the codec strips
// _id from the stored body). Mirrors pricing.Repo.SaveBill.
func (r *Repo) SaveBillDoc(ctx context.Context, bill *pricing.Bill) error {
	return replaceByID(ctx, r.bills, bill.ID, bill)
}

// AccountCreditsByProfile returns the profile's spendable account credits in insertion
// order — the order the settle path consumes them
// (filtered by billing-profile id, NO sort — natural order). ids are time-prefixed +
// counter-tailed, so _id ASC reproduces insertion order deterministically. NOTE: the
// DESC-sorted by-profile lookup is a DIFFERENT query used elsewhere; the settle
// path must NOT sort by date DESC, else multi-credit bills exhaust a different credit
// first → different applied sub-docs/residuals.
func (r *Repo) AccountCreditsByProfile(ctx context.Context, billingProfileID string) ([]*pricing.AccountCredit, error) {
	var out []pricing.AccountCredit
	err := r.acctCredits.Find(ctx, pgdoc.M{"billingProfileId": billingProfileID}, &out,
		pgdoc.Sort(pgdoc.Asc("_id")))
	if err != nil {
		return nil, err
	}
	return ptrs(out), nil
}

// PromotionalCreditCandidates returns the profile's NON-EXPIRED promotional credits with a
// positive remaining balance (the take candidates). The filter is
// remaining amount > 0 AND expiration date after `now` — an expired promo must NOT be
// applied to a bill. `now` is the moment the expiry is judged at: the bill send passes the start
// of the bill's cycle, so a credit that was valid during the cycle still pays for it; paying a
// SENT bill from credit passes the present. (Minted credits carry the NO_EXPIRATION sentinel 9999-01-01, which passes
// `> now`; same filter as AvailablePromotionalTotal.) _id ASC keeps consumption order
// deterministic (insertion order, like the unsorted original).
func (r *Repo) PromotionalCreditCandidates(ctx context.Context, billingProfileID string, now time.Time) ([]*pricing.PromotionalCredit, error) {
	var all []pricing.PromotionalCredit
	err := r.promoCredit.Find(ctx, pgdoc.M{
		"billingProfileId": billingProfileID,
		"expirationDate":   pgdoc.M{"$gt": now},
	}, &all, pgdoc.Sort(pgdoc.Asc("_id")))
	if err != nil {
		return nil, err
	}
	out := make([]*pricing.PromotionalCredit, 0, len(all))
	for i := range all {
		if all[i].RemainingAmount != nil && all[i].RemainingAmount.IsPositive() {
			out = append(out, &all[i])
		}
	}
	return out, nil
}

// WithProfileLock runs fn in one transaction holding the profile's credit lock. Everything that reads
// a credit balance or a bill's unpaid amount and then writes it goes through here: two payers otherwise
// both read the same state, and one spends the same balance twice or overwrites the other's payment.
// Keep gateway calls out where you can, it blocks that profile's other credit operations.
//
// Reads inside fn must hit tables that exist: an undefined table aborts the transaction, so the ones
// a fresh install may not have yet are created first.
func (r *Repo) WithProfileLock(ctx context.Context, profileID string, fn func(ctx context.Context) error) error {
	for _, t := range []*pgdoc.Store{r.acctCredits, r.promoCredit, r.counters, r.bills, r.collects, r.profiles} {
		if err := t.Ensure(ctx); err != nil {
			return err
		}
	}
	return r.lockProfile(ctx, profileID, fn)
}

// lockProfile is WithProfileLock for a caller that made sure of the tables itself.
func (r *Repo) lockProfile(ctx context.Context, profileID string, fn func(ctx context.Context) error) error {
	db := r.acctCredits.DB()
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := db.LockXact(ctx, pricing.ProfileLockKey(profileID)); err != nil {
			return err
		}
		return fn(ctx)
	})
}

// SaveAccountCredit / SavePromotionalCredit persist a credit whose balance the settlement
// consumed (replace by _id).
func (r *Repo) SaveAccountCredit(ctx context.Context, ac *pricing.AccountCredit) error {
	return replaceByID(ctx, r.acctCredits, ac.ID, ac)
}

// PendingAccountCreditTransactions / PendingCollectTransactions back the transaction scanner
// (status PENDING with createdAt between now-24h and now-20min — exclusive bounds): stuck
// PENDING transactions old enough to not race the live flow but young enough to still matter.
func (r *Repo) PendingAccountCreditTransactions(ctx context.Context, from, to time.Time) ([]AccountCreditTransaction, error) {
	return findTyped[AccountCreditTransaction](ctx, r.credits, pgdoc.M{
		"status": "PENDING", "createdAt": pgdoc.M{"$gt": from, "$lt": to},
	})
}

// StuckAccountCreditTransactions lists deposits left PROCESSING since before `before`: a settle
// claims the row for seconds, so these are a pod that died mid-settle. Nothing else picks them up.
func (r *Repo) StuckAccountCreditTransactions(ctx context.Context, before time.Time) ([]AccountCreditTransaction, error) {
	return findTyped[AccountCreditTransaction](ctx, r.credits, pgdoc.M{"status": "PROCESSING", "updatedAt": pgdoc.M{"$lt": before}})
}

func (r *Repo) PendingCollectTransactions(ctx context.Context, from, to time.Time) ([]pricing.CollectTransaction, error) {
	return findTyped[pricing.CollectTransaction](ctx, r.collects, pgdoc.M{
		"status": string(pricing.CollectTransactionStatusPending), "createdAt": pgdoc.M{"$gt": from, "$lt": to},
	})
}

// PendingCollectForBill returns the bill's PENDING collect transactions, however old: a charge whose outcome is
// unknown. A new charge for the bill must not start while one exists, or the customer may be charged twice.
func (r *Repo) PendingCollectForBill(ctx context.Context, billID string) ([]pricing.CollectTransaction, error) {
	return findTyped[pricing.CollectTransaction](ctx, r.collects, pgdoc.M{
		"billId": billID, "status": string(pricing.CollectTransactionStatusPending),
	})
}

// DepositsForBill returns the deposits made for the bill that are not over (PENDING, PROCESSING) or went through.
func (r *Repo) DepositsForBill(ctx context.Context, billID string) ([]AccountCreditTransaction, error) {
	return findTyped[AccountCreditTransaction](ctx, r.credits, pgdoc.M{
		"billId": billID, "status": pgdoc.M{"$in": []string{"PENDING", "PROCESSING", "SUCCESS"}},
	})
}

// SettledBillDeposits returns the SUCCESS deposits made for a bill and last written between from and to.
func (r *Repo) SettledBillDeposits(ctx context.Context, from, to time.Time) ([]AccountCreditTransaction, error) {
	return findTyped[AccountCreditTransaction](ctx, r.credits, pgdoc.M{
		"status": "SUCCESS", "billId": pgdoc.M{"$exists": true}, "updatedAt": pgdoc.M{"$gt": from, "$lt": to},
	})
}

// RecentPayers maps each profile with a deposit that settled or a card that was stored between from and to, to the source
// of an activation it can have waited for (ActivateOnPayment). The card itself counts, not its registration, which is
// closed in a later write.
func (r *Repo) RecentPayers(ctx context.Context, from, to time.Time) (map[string]string, error) {
	out := map[string]string{}
	settled := func() pgdoc.M {
		return pgdoc.M{"status": "SUCCESS", "updatedAt": pgdoc.M{"$gt": from, "$lt": to}}
	}
	stored := pgdoc.M{"createdAt": pgdoc.M{"$gt": from, "$lt": to}}
	byCard := settled() // a charge with a bill is no deposit
	byCard["billId"] = pgdoc.M{"$exists": false}
	for _, q := range []struct {
		store  *pgdoc.Store
		filter pgdoc.M
		source string
	}{{r.cards, stored, SourceCard}, {r.credits, settled(), SourceDeposit}, {r.collects, byCard, SourceDeposit}} {
		rows, err := findTyped[struct {
			BillingProfileID string `json:"billingProfileId"`
		}](ctx, q.store, q.filter)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			out[row.BillingProfileID] = q.source
		}
	}
	return out, nil
}

// collectBelowMinimum is the metadata.failure of a charge below what the gateway charges at all.
const collectBelowMinimum = "below_minimum"

// MarkCollectBelowMinimum tags a charge the gateway refused because the amount is too small: no card can pay it.
func MarkCollectBelowMinimum(t *pricing.CollectTransaction) {
	if t.Metadata == nil {
		t.Metadata = map[string]any{}
	}
	t.Metadata["failure"] = collectBelowMinimum
}

// belowMinimum reports a charge the gateway refused as too small. Before 0.20.0 it was not marked, and only the stored
// error of the gateway says so: Stripe's code in its JSON, or Airwallex's after its message.
func belowMinimum(t *pricing.CollectTransaction) bool {
	return t.Metadata["failure"] == collectBelowMinimum || t.Status == pricing.CollectTransactionStatusFailed &&
		(strings.Contains(t.ErrorMessage, `"amount_too_small"`) || strings.Contains(t.ErrorMessage, "(amount_below_limit)"))
}

// BelowMinimumCollect returns the bill's last charge when the gateway refused it as too small, else nil.
func (r *Repo) BelowMinimumCollect(ctx context.Context, billID string) (*pricing.CollectTransaction, error) {
	var t pricing.CollectTransaction
	found, err := r.collects.FindOne(ctx, pgdoc.M{"billId": billID, "status": pgdoc.M{"$ne": string(pricing.CollectTransactionStatusCancelled)}},
		&t, pgdoc.Sort(pgdoc.Desc("_id")))
	if err != nil || !found || !belowMinimum(&t) {
		return nil, err
	}
	return &t, nil
}

// CreditCardByToken finds a profile's stored card by its gateway token (nil if absent) — the
// card-confirm callback's duplicate guard.
func (r *Repo) CreditCardByToken(ctx context.Context, bpID, tokenID string) (*CreditCard, error) {
	var c CreditCard
	found, err := r.cards.FindOne(ctx, pgdoc.M{"billingProfileId": bpID, "tokenId": tokenID}, &c)
	if err != nil || !found {
		return nil, err
	}
	return &c, nil
}

// UpdatePendingCollectTransaction is how the scanner writes the status and message of a charge still PENDING, and reports
// whether it did. A settle or a hold (RecordCollectAnswer) that won meanwhile is left alone: the scanner's answer is older.
func (r *Repo) UpdatePendingCollectTransaction(ctx context.Context, id string, status pricing.CollectTransactionStatus, message string) (bool, error) {
	return r.collects.SetFieldsOne(ctx, pendingNotHeld(id),
		pgdoc.M{"status": string(status), "errorMessage": message, "updatedAt": time.Now().UTC()}, nil)
}

// EndPendingCollectTransaction writes the end of a charge that took no money, or that an operator closes, and returns the
// row as it then stands and whether this call ended it. A settle or a hold that won since t was read is left alone
// (pendingHeldAs).
func (r *Repo) EndPendingCollectTransaction(ctx context.Context, t *pricing.CollectTransaction) (row *pricing.CollectTransaction, won bool, err error) {
	return r.updateCollectTransaction(ctx, pendingHeldAs(t.ID, t.Metadata), t)
}

// RecordCollectAnswer writes what the gateway said about a charge that it took money for, or still may: PENDING, its
// reference, and the hold if t has one. It returns the row as it then stands and whether this call wrote it. One that was
// settled or cancelled meanwhile is left alone, and without a hold in t one that was held too. FAILED is not final here
// (pendingOrFailed).
func (r *Repo) RecordCollectAnswer(ctx context.Context, t *pricing.CollectTransaction) (row *pricing.CollectTransaction, won bool, err error) {
	where := pgdoc.M{"_id": t.ID}
	if t.Metadata[MetaAmountMismatch] == nil {
		where = pendingNotHeld(t.ID)
	}
	where["status"] = pendingOrFailed
	t.Status = pricing.CollectTransactionStatusPending
	return r.updateCollectTransaction(ctx, where, t)
}

// updateCollectTransaction writes what a gateway's answer changes on t, if the row still matches.
func (r *Repo) updateCollectTransaction(ctx context.Context, where pgdoc.M, t *pricing.CollectTransaction) (*pricing.CollectTransaction, bool, error) {
	now := time.Now().UTC()
	t.UpdatedAt = &now
	set := pgdoc.M{"status": string(t.Status), "errorMessage": t.ErrorMessage, "externalId": t.ExternalID, "updatedAt": now}
	if t.Metadata != nil {
		set["metadata"] = t.Metadata
	}
	if won, err := r.collects.SetFieldsOne(ctx, where, set, nil); err != nil || won {
		return t, won, err
	}
	row, err := r.CurrentCollectTransaction(ctx, t)
	return row, false, err
}

// CurrentCollectTransaction is the row of t as it stands now, or t when it is gone.
func (r *Repo) CurrentCollectTransaction(ctx context.Context, t *pricing.CollectTransaction) (*pricing.CollectTransaction, error) {
	cur, err := r.CollectTransactionByID(ctx, t.ID)
	if err != nil || cur == nil {
		return t, err
	}
	return cur, nil
}

// SettleCollectTransaction runs pay, which gives the customer what the charge paid for, and saves t, all or nothing and
// under the profile's credit lock. It does neither when the charge was settled, cancelled or held since t was read: the
// caller's answer is older. It returns the row as it then stands, and whether this call settled it. A hold that t was read
// with ends here; after an error t no longer has it and the row still does.
func (r *Repo) SettleCollectTransaction(ctx context.Context, t *pricing.CollectTransaction, pay func(ctx context.Context) error) (row *pricing.CollectTransaction, won bool, err error) {
	asRead := pendingHeldAs(t.ID, t.Metadata)
	asRead["status"] = pendingOrFailed
	delete(t.Metadata, MetaAmountMismatch)
	err = r.WithProfileLock(ctx, t.BillingProfileID, func(ctx context.Context) error {
		// The row stays locked until the commit, so a hold waits and then finds the charge settled.
		_, found, err := r.collects.FindOneForUpdate(ctx, asRead, &pricing.CollectTransaction{})
		if err != nil || !found {
			return err
		}
		if err := pay(ctx); err != nil {
			return err
		}
		won = true
		_, err = r.SaveCollectTransaction(ctx, t)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	if won {
		return t, true, nil
	}
	row, err = r.CurrentCollectTransaction(ctx, t)
	return row, false, err
}

// SaveCollectTransaction upserts a collect transaction (insert on a blank id, else replace
// by id — same pattern as SaveAccountCreditTransaction).
func (r *Repo) SaveCollectTransaction(ctx context.Context, t *pricing.CollectTransaction) (*pricing.CollectTransaction, error) {
	now := time.Now().UTC()
	if t.CreatedAt == nil {
		t.CreatedAt = &now
	}
	t.UpdatedAt = &now
	if t.ID == "" {
		id, err := r.collects.InsertOne(ctx, t)
		if err != nil {
			return nil, err
		}
		t.ID = id
		return t, nil
	}
	if _, err := r.collects.Replace(ctx, t.ID, t); err != nil {
		return nil, err
	}
	return t, nil
}

// AccountCreditByID loads one spendable account-credit by id (the refund void path). nil if absent.
func (r *Repo) AccountCreditByID(ctx context.Context, id string) (*pricing.AccountCredit, error) {
	var ac pricing.AccountCredit
	found, err := r.acctCredits.Get(ctx, id, &ac)
	if err != nil || !found {
		return nil, err
	}
	return &ac, nil
}

// MarkAccountCreditRefunded voids a refunded deposit's credit WITHOUT deleting it: the remaining
// balance is zeroed and refundedAt stamped, initialAmount stays for the audit trail. Every balance
// reader sums Amount (AccountCreditTotal, creditBalance) and the settle path skips zero credits
// (pricing.SettleAccountCredits), so a voided credit is excluded exactly as a deleted one was.
func MarkAccountCreditRefunded(ac *pricing.AccountCredit, now time.Time) {
	zero := decimal.Zero
	ac.Amount = &zero
	ac.RefundedAt = &now
	ac.UpdatedAt = &now
}

// RestoreAccountCredit undoes MarkAccountCreditRefunded when the gateway could not complete the
// refund: the balance the customer had before the refund comes back and refundedAt is cleared.
func RestoreAccountCredit(ac *pricing.AccountCredit, amount decimal.Decimal, now time.Time) {
	ac.Amount = &amount
	ac.RefundedAt = nil
	ac.UpdatedAt = &now
}

// RefundedAccountCreditTransactions lists the REFUNDED deposits whose gateway refund is still pending, however old, and
// those updated after `since`, whose refund can still come back.
func (r *Repo) RefundedAccountCreditTransactions(ctx context.Context, since time.Time) ([]AccountCreditTransaction, error) {
	return findTyped[AccountCreditTransaction](ctx, r.credits, pgdoc.M{"status": "REFUNDED", "$or": []pgdoc.M{
		{"metadata.refund.status": "PENDING"}, {"updatedAt": pgdoc.M{"$gt": since}},
	}})
}

// CreateAccountCredit inserts a NEW spendable AccountCredit (the deposit credit)
// and back-fills its generated id.
func (r *Repo) CreateAccountCredit(ctx context.Context, ac *pricing.AccountCredit) error {
	id, err := r.acctCredits.InsertOne(ctx, ac)
	if err != nil {
		return err
	}
	ac.ID = id
	return nil
}

// CreateAccountCreditForTxn mints the credit of one money movement. Its id is the transaction's, so a
// settle retried after a failure further on finds it instead of minting a second credit. It looks first: inside a
// transaction a duplicate insert would abort everything else. Outside one, the primary key decides a race.
func (r *Repo) CreateAccountCreditForTxn(ctx context.Context, txnID string, ac *pricing.AccountCredit) error {
	ac.ID = txnID
	if there, err := r.acctCredits.Exists(ctx, pgdoc.M{"_id": txnID}); err != nil || there {
		return err
	}
	if _, err := r.acctCredits.InsertOne(ctx, ac); err != nil && !pgdoc.IsDup(err) {
		return err
	}
	return nil
}

func (r *Repo) SavePromotionalCredit(ctx context.Context, pc *pricing.PromotionalCredit) error {
	return replaceByID(ctx, r.promoCredit, pc.ID, pc)
}

// replaceByID full-replaces a document by id (the codec strips _id from the stored
// body, so the id column is preserved without clear/restore dances).
func replaceByID(ctx context.Context, col *pgdoc.Store, id string, doc any) error {
	if id == "" {
		return errors.New("billing: save requires an id")
	}
	_, err := col.Replace(ctx, id, doc)
	return err
}

func ptrs[T any](s []T) []*T {
	out := make([]*T, len(s))
	for i := range s {
		out[i] = &s[i]
	}
	return out
}
