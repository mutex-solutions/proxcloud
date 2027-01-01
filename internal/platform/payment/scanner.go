package payment

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	stripe "github.com/stripe/stripe-go/v82"

	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// scanner.go is the PENDING-transaction reconciler (a distributed-locked scheduled job running
// every 20 minutes: scanAccountCreditTransactions +
// scanCollectTransactions). Without it, an async/redirect deposit whose callback never landed —
// or a collect the pod died mid-processing — stays PENDING forever and the credit never
// materializes. The scan window: status PENDING, createdAt in
// (now-24h, now-20min) — old enough to not race the live flow, young enough to still matter.
//
// A failed re-check says nothing about the payment, so it does not close the transaction: the money may
// have moved, and a FAILED deposit that did succeed takes a manual repair. Only the gateway saying it has
// no such intent is terminal. Everything else stays PENDING with the reason on the row, re-checked until
// it ages out of the window, except a payment of another amount than it asked for (metaAmountMismatch), which an operator has
// to look at. That window is the bound: past it the scanner stops asking and the row stays
// PENDING, where a late gateway callback or an operator re-check can still settle it. A bill charge in that state keeps
// blocking new charges for the bill (chargeBusy): the money may have moved, so only an answer may lift the guard. A gateway
// answer of cancelled ends a charge by itself. One of declined or never confirmed has the scan cancel the payment at the
// gateway and fail the charge (endUnfinishedCharge); past the window an operator's re-check does that, or a close.

// TransactionScanner re-drives stuck PENDING transactions through the same Process paths the
// callbacks use (ProcessAddFunds / processCollect — both idempotent; a still-pending gateway
// status leaves the txn PENDING for the next pass).
type TransactionScanner struct {
	billing  *billing.Repo
	addFunds *AddFundsService
	collect  *CollectService
	now      func() time.Time
	log      *slog.Logger
}

func NewTransactionScanner(b *billing.Repo, af *AddFundsService, c *CollectService, log *slog.Logger) *TransactionScanner {
	if log == nil {
		log = slog.Default()
	}
	return &TransactionScanner{
		billing: b, addFunds: af, collect: c,
		now: func() time.Time { return time.Now().UTC() }, log: log,
	}
}

func (s *TransactionScanner) WithNow(now func() time.Time) *TransactionScanner { s.now = now; return s }

const (
	scanMaxAge   = 24 * time.Hour
	scanMinAge   = 20 * time.Minute
	scanInterval = 20 * time.Minute
)

// intentGone reports the gateway answering that it has no such payment intent. Any other error (network,
// 5xx, rate limit, rejected credentials, a removed integration) leaves the outcome unknown.
func intentGone(err error) bool {
	var se *stripe.Error
	if errors.As(err, &se) {
		return se.HTTPStatusCode == 404
	}
	var ae *AirwallexError
	return errors.As(err, &ae) && ae.HTTPStatus == 404
}

// retryNote is the reason kept on a transaction whose re-check failed, and logs the failure: an error
// once the row is about to leave the window, since nothing retries it after that.
func (s *TransactionScanner) retryNote(id string, createdAt *time.Time, err error) string {
	if errors.Is(err, errBillChargeBaseCurrency) {
		s.log.Warn("txn-scan: billing configuration prevents settlement", "txn", id, "err", err)
		return errBillChargeBaseCurrency.Error()
	}
	if errors.Is(err, ErrCreditAmount) || errors.Is(err, errBillChargeExchangeRate) {
		s.log.Warn("txn-scan: stored payment details prevent settlement", "txn", id, "err", err)
		return err.Error()
	}
	if createdAt == nil {
		s.log.Warn("txn-scan: re-check failed", "txn", id, "err", err)
		return "Could not confirm with the payment gateway: " + err.Error()
	}
	stop := createdAt.Add(scanMaxAge)
	if s.now().After(stop) {
		s.log.Warn("txn-scan: operator re-check failed", "txn", id, "err", err)
		return fmt.Sprintf("Could not confirm with the payment gateway: %v. Automatic re-checks have ended; an operator can re-check it.", err)
	}
	if s.now().Add(2 * scanInterval).After(stop) {
		s.log.Error("txn-scan: re-checks are ending with the outcome unknown", "txn", id, "stop", stop, "err", err)
	} else {
		s.log.Warn("txn-scan: re-check failed", "txn", id, "err", err)
	}
	return fmt.Sprintf("Could not confirm with the payment gateway: %v. Re-checked automatically until %s.", err, stop.UTC().Format(time.RFC3339))
}

// Scan runs both halves. Returns the number of transactions
// examined (attempted), not necessarily advanced — a still-pending gateway status is a no-op.
func (s *TransactionScanner) Scan(ctx context.Context) (int, error) {
	now := s.now()
	from, to := now.Add(-scanMaxAge), now.Add(-scanMinAge)
	n1, err1 := s.scanAccountCredits(ctx, from, to)
	n2, err2 := s.scanCollects(ctx, from, to)
	n3 := s.scanRefunds(ctx, now)
	n4 := s.scanBillDeposits(ctx, from, to)
	s.scanActivations(ctx, from, to)
	if err1 != nil {
		return n1 + n2 + n3 + n4, err1
	}
	return n1 + n2 + n3 + n4, err2
}

// scanBillDeposits repeats what follows a deposit (afterDeposit) for one made for a bill that is still SENT: the process
// stopped, or the store failed, between the credit and the bill.
func (s *TransactionScanner) scanBillDeposits(ctx context.Context, from, to time.Time) int {
	txns, err := s.billing.SettledBillDeposits(ctx, from, to)
	if err != nil {
		s.log.Error("txn-scan: list settled bill deposits", "err", err)
		return 0
	}
	n := 0
	for i := range txns {
		did, err := s.finishBillDepositSafe(ctx, &txns[i])
		if err != nil {
			s.log.Error("txn-scan: settle the bill of a deposit", "txn", txns[i].ID, "err", err)
		}
		if did {
			n++
		}
	}
	return n
}

// scanActivations repeats the activation that follows a settled deposit or a saved card: the process stopped, or the store
// failed, after the payment was saved. Only a NEW profile that meets the constraints changes, and nothing is settled again.
func (s *TransactionScanner) scanActivations(ctx context.Context, from, to time.Time) {
	payers, err := s.billing.RecentPayers(ctx, from, to)
	if err != nil {
		s.log.Error("txn-scan: list recent payers", "err", err)
		return
	}
	for id, source := range payers {
		s.billing.ActivateOnPayment(ctx, id, source)
	}
}

// finishBillDepositSafe reports whether the deposit's bill was still open, with a per-record panic guard.
func (s *TransactionScanner) finishBillDepositSafe(ctx context.Context, t *billing.AccountCreditTransaction) (did bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("the stored record could not be settled (%v)", r)
		}
	}()
	if t.BillID == "" {
		return false, nil
	}
	bill, err := s.billing.BillByID(ctx, t.BillID)
	if err != nil || bill == nil || bill.Status != pricing.BillStatusSent {
		return false, err
	}
	profile, err := s.billing.FindByID(ctx, t.BillingProfileID)
	if err != nil {
		return false, err
	}
	s.addFunds.afterDeposit(billing.WithoutNewPayment(ctx), profile, t)
	return true, nil
}

// scanRefunds asks the gateway about the refunds that are due (refundDue): the ones it has not settled, or not answered
// about, and the ones a bank can still return. See AddFundsService.recordRefund for what the answer does.
func (s *TransactionScanner) scanRefunds(ctx context.Context, now time.Time) int {
	txns, err := s.billing.RefundedAccountCreditTransactions(ctx, now.Add(-refundFollowed))
	if err != nil {
		s.log.Error("txn-scan: list refunded txns", "err", err)
		return 0
	}
	n := 0
	for i := range txns {
		t := &txns[i]
		if !refundDue(billing.RefundState(t), now) {
			continue
		}
		n++
		if err := s.reconcileRefundSafe(ctx, t); err != nil {
			s.log.Error("txn-scan: reconcile refund", "txn", t.ID, "err", err)
		}
	}
	return n
}

// reconcileRefundSafe is ReconcileRefund with a per-record panic guard: a bad stored record is logged and the
// pass goes on to the refunds after it.
func (s *TransactionScanner) reconcileRefundSafe(ctx context.Context, t *billing.AccountCreditTransaction) (err error) {
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("txn-scan: reconcile refund panicked", "txn", t.ID, "panic", r)
			err = fmt.Errorf("the stored record could not be reconciled (%v)", r)
		}
	}()
	return s.addFunds.ReconcileRefund(ctx, t)
}

// scanAccountCredits re-drives each stuck PENDING deposit with an externalId through ProcessAddFunds. A
// processing error never aborts the batch: see the file comment for what it does to the row.
func (s *TransactionScanner) scanAccountCredits(ctx context.Context, from, to time.Time) (int, error) {
	txns, err := s.billing.PendingAccountCreditTransactions(ctx, from, to)
	if err != nil {
		return 0, err
	}
	// A settle that died after its claim: put it back and re-drive it like any other. The settle is
	// idempotent, so even a claim still in flight here only risks a second thank-you mail.
	stuck, err := s.billing.StuckAccountCreditTransactions(ctx, to)
	if err != nil {
		return 0, err
	}
	for i := range stuck {
		if err := s.billing.ReleaseAccountCreditTransaction(ctx, stuck[i].ID); err != nil {
			s.log.Error("txn-scan: release stuck txn", "txn", stuck[i].ID, "err", err)
			continue
		}
		stuck[i].Status = "PENDING"
		txns = append(txns, stuck[i])
	}
	n := 0
	for i := range txns {
		t := &txns[i]
		if t.ExternalID == "" || t.Metadata[metaAmountMismatch] != nil {
			continue // blank externalId — nothing to poll at the gateway; a mismatch waits for an operator
		}
		n++
		if _, err := s.processAddFundsSafe(ctx, t.ID); err != nil {
			status, msg := "PENDING", ""
			if intentGone(err) {
				status, msg = "FAILED", err.Error()
				s.log.Error("txn-scan: deposit has no intent at the gateway", "txn", t.ID, "err", err)
			} else {
				msg = s.retryNote(t.ID, t.CreatedAt, err)
			}
			if serr := s.billing.UpdatePendingAccountCreditTransaction(ctx, t.ID, status, msg); serr != nil {
				s.log.Error("txn-scan: save account-credit txn", "txn", t.ID, "err", serr)
			}
		}
	}
	return n, nil
}

// scanCollects: bill already PAID → the charge becomes credit if it succeeded, else CANCELLED (a late
// duplicate collect must not double-settle); a missing bill → FAILED; else re-drive processCollect. A
// processing error never aborts the batch: see the file comment for what it does to the row.
func (s *TransactionScanner) scanCollects(ctx context.Context, from, to time.Time) (int, error) {
	txns, err := s.billing.PendingCollectTransactions(ctx, from, to)
	if err != nil {
		return 0, err
	}
	n := 0
	for i := range txns {
		t := &txns[i]
		if t.ExternalID == "" || t.Metadata[metaAmountMismatch] != nil {
			continue
		}
		n++
		s.scanOneCollectSafe(ctx, t)
	}
	return n, nil
}

// processAddFundsSafe calls ProcessAddFunds and turns a panic on one stored record into an error, so the
// record stays PENDING with the reason and the pass goes on to the records after it. A panic after the
// PENDING→PROCESSING claim is released back to PENDING so the caller records the reason on it.
func (s *TransactionScanner) processAddFundsSafe(ctx context.Context, id string) (txn *billing.AccountCreditTransaction, err error) {
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("txn-scan: deposit settle panicked", "txn", id, "panic", r)
			if rerr := s.billing.ReleaseAccountCreditTransaction(ctx, id); rerr != nil {
				s.log.Error("txn-scan: release panicked txn", "txn", id, "err", rerr)
			}
			err = fmt.Errorf("the stored record could not be settled (%v)", r)
		}
	}()
	return s.addFunds.ProcessAddFunds(ctx, id)
}

// scanOneCollectSafe is scanOneCollect with a per-record panic guard: a bad stored record leaves that
// charge PENDING with the reason and the pass goes on to the records after it.
func (s *TransactionScanner) scanOneCollectSafe(ctx context.Context, t *pricing.CollectTransaction) {
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("txn-scan: charge settle panicked", "txn", t.ID, "panic", r)
			if _, serr := s.billing.UpdatePendingCollectTransaction(ctx, t.ID, pricing.CollectTransactionStatusPending,
				fmt.Sprintf("the stored record could not be settled (%v)", r)); serr != nil {
				s.log.Error("txn-scan: save collect txn", "txn", t.ID, "err", serr)
			}
		}
	}()
	s.scanOneCollect(ctx, t)
}

// RecheckCollect is the operator's re-check of one charge, past the scan window too: it asks the gateway the way a scan
// pass does and returns the row as it then stands, with the gateway's answer on it. A charge with no gateway reference
// cannot be asked about (see CloseCollect). Nil when there is no such charge.
func (s *TransactionScanner) RecheckCollect(ctx context.Context, id string) (*pricing.CollectTransaction, error) {
	t, err := s.billing.CollectTransactionByID(ctx, id)
	if err != nil || t == nil || t.Status != pricing.CollectTransactionStatusPending {
		return t, err
	}
	if t.ExternalID == "" {
		return nil, httpx.NewError(409, 409, fmt.Sprintf("This charge has no gateway reference, so the gateway cannot be asked about it. Look for reference %s at the gateway. A Stripe charge made before 0.20.0 does not carry it: compare the customer, the amount and the time. If nothing was charged, close it.", id))
	}
	s.scanOneCollectSafe(ctx, t)
	return s.billing.CollectTransactionByID(ctx, id)
}

// tooRecent reports a charge whose live flow may still run.
func (s *TransactionScanner) tooRecent(t *pricing.CollectTransaction) bool {
	return t.CreatedAt != nil && s.now().Sub(*t.CreatedAt) < scanMinAge
}

// CloseCollect is the operator's way to end a PENDING charge that blocks its bill. With a gateway reference the gateway is
// asked again here, and only an answer that the charge did not succeed closes it, so nothing that may still capture is
// closed by hand: cancelling it at the gateway and re-checking ends those. A charge that took another amount than it asked for
// is the exception: only the operator who looked at it can say that it is dealt with. With no reference nothing can ask the gateway
// (the process stopped between the row and its answer), so the operator who found no charge there vouches for it. Refused
// while the live flow could still be running.
func (s *TransactionScanner) CloseCollect(ctx context.Context, id string) (*pricing.CollectTransaction, error) {
	t, err := s.billing.CollectTransactionByID(ctx, id)
	if err != nil || t == nil {
		return nil, err
	}
	if t.Status != pricing.CollectTransactionStatusPending {
		return nil, httpx.NewError(409, 409, "Only a PENDING charge can be closed.")
	}
	if s.tooRecent(t) {
		return nil, httpx.NewError(409, 409, "This charge is too recent: it may still be running. Try again later.")
	}
	msg := "Closed by an operator: no charge found at the gateway"
	if t.ExternalID != "" {
		pi, err := s.collect.retrieveCharge(ctx, t)
		if err != nil {
			return nil, httpx.NewError(409, 409, fmt.Sprintf("The gateway could not be asked, so the charge was not closed: %v", err))
		}
		note, closes := chargeNote(pi), chargeDidNotSucceed(pi.Status)
		if mapStatus(pi.Status) == "SUCCESS" {
			if !chargeKnown(pi, t.GrossAmount, t.Currency) {
				return nil, httpx.NewError(409, 409, "The gateway reports that the charge succeeded, but an amount or a currency is missing there or on the charge, so it was not closed. Correct the charge, then re-check it.")
			}
			note = chargeDiffers(pi, t.GrossAmount, t.Currency)
			closes = note != ""
		}
		if !closes {
			return nil, httpx.NewError(409, 409, fmt.Sprintf("The gateway reports %s, so the charge was not closed. Re-check records a final answer; one that may still complete has to be cancelled at the gateway first.", pi.Status))
		}
		msg = "Closed by an operator. " + note
	}
	t.Status, t.ErrorMessage = pricing.CollectTransactionStatusCancelled, msg
	t, closed, err := s.billing.EndPendingCollectTransaction(ctx, t)
	if err == nil && !closed {
		return nil, httpx.NewError(409, 409, "The charge changed meanwhile, so it was not closed. Look at it again.")
	}
	return t, err
}

func (s *TransactionScanner) scanOneCollect(ctx context.Context, t *pricing.CollectTransaction) {
	held := t.Metadata[metaAmountMismatch]
	save := func(status pricing.CollectTransactionStatus, msg string) bool {
		saved, err := s.billing.UpdatePendingCollectTransaction(ctx, t.ID, status, msg)
		if err != nil {
			s.log.Error("txn-scan: save collect txn", "txn", t.ID, "err", err)
		}
		return saved
	}
	failed := func(err error) {
		if t.Metadata[metaAmountMismatch] != nil { // the gateway took money: no failed lookup ends that, or replaces the reason
			s.log.Warn("txn-scan: re-check of a charge of another amount failed", "txn", t.ID, "err", err)
			return
		}
		if held != nil { // the answer matches now and the settle failed on this side: say why, and keep waiting for the operator
			t.Metadata[metaAmountMismatch] = held
			t.ErrorMessage = s.retryNote(t.ID, t.CreatedAt, err)
			if _, _, err := s.billing.RecordCollectAnswer(ctx, t); err != nil {
				s.log.Error("txn-scan: save collect txn", "txn", t.ID, "err", err)
			}
			return
		}
		if intentGone(err) {
			s.log.Error("txn-scan: charge has no intent at the gateway", "txn", t.ID, "err", err)
			save(pricing.CollectTransactionStatusFailed, err.Error())
			return
		}
		save(pricing.CollectTransactionStatusPending, s.retryNote(t.ID, t.CreatedAt, err))
	}
	// A deposit-by-card (no bill) with an unknown outcome: ask the gateway — a SUCCESS mints the
	// credit the customer paid for, a decline fails it. Never fail it blind.
	process := func() {
		done, err := s.collect.processCollect(ctx, t)
		switch {
		case err != nil:
			failed(err)
		case done.Status == pricing.CollectTransactionStatusPending:
			if !save(pricing.CollectTransactionStatusPending, done.ErrorMessage) { // held, here or by another one: it took money, so there is nothing to end
				return
			}
			if s.tooRecent(t) { // an operator's re-check: the charge may be between its steps right now
				return
			}
			if err := s.collect.endUnfinishedCharge(ctx, t); err != nil {
				failed(err)
			}
		}
	}
	if t.BillID == "" {
		process()
		return
	}
	bill, err := s.billing.BillByID(ctx, t.BillID)
	if err != nil {
		failed(err)
		return
	}
	if bill == nil {
		save(pricing.CollectTransactionStatusFailed, "Bill "+t.BillID+" not found")
		return
	}
	if bill.Status == pricing.BillStatusPaid && !billHolds(bill, t.ID) {
		// The bill was settled by something else meanwhile (credits, a bank transfer, another
		// charge). Ask the gateway before closing the stuck charge: money that DID move must not
		// vanish from the books; a charge that did not succeed is CANCELLED.
		settled, err := s.collect.settleSurplus(ctx, t)
		switch {
		case settled:
		case err == nil: // the gateway's answer now is that nothing was taken
			t.Status, t.ErrorMessage = pricing.CollectTransactionStatusCancelled, ""
			if _, _, err := s.billing.EndPendingCollectTransaction(ctx, t); err != nil {
				s.log.Error("txn-scan: save collect txn", "txn", t.ID, "err", err)
			}
		case intentGone(err) && held == nil:
			save(pricing.CollectTransactionStatusCancelled, "")
		default:
			failed(err)
		}
		return
	}
	process()
}
