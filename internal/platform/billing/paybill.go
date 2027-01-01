package billing

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// PayService pays a SENT bill from the profile's
// credit balance (account + promotional credits), NO external gateway. Errors are sentinels
// the handler maps to 400 messages.
type PayService struct {
	repo     *Repo
	pricing  *pricing.Repo // tax rates for the account-credit gross legs (nil-safe → no tax)
	notifier Notifier
	reviewer ProfileReviewer
	billLink BillLinkFunc // {{billUrl}} in the bill_is_paid mail (nil → "")
}

// ProfileReviewer re-evaluates a profile's suspension after its balance changes.
// *SuspensionJob implements it.
//
// EXTRACTION SEAM: unlike the other three hooks this one does NOT become a network call — both
// sides (PayService and SuspensionJob) move into the billing service together, so it stays an
// in-process call. That is why it can keep taking a *BillingProfile rather than an id.
type ProfileReviewer interface {
	ReviewBillingProfile(ctx context.Context, profile *BillingProfile) error
}

func NewPayService(repo *Repo, pricingRepo *pricing.Repo) *PayService {
	return &PayService{repo: repo, pricing: pricingRepo}
}

// SetNotifier wires the email hook (bill-paid notification). Nil → no-op.
func (s *PayService) SetNotifier(n Notifier) { s.notifier = n }

// SetReviewer wires the suspension auto-resume hook (called after a bill flips PAID). Nil → no-op.
func (s *PayService) SetReviewer(r ProfileReviewer) { s.reviewer = r }

// SetBillLink wires the console deep-link resolver for {{billUrl}}. Nil → empty link.
func (s *PayService) SetBillLink(fn BillLinkFunc) { s.billLink = fn }

// Sentinel errors (the canonical messages).
var (
	ErrBillNotFound      = errors.New("Bill not found")
	ErrBillAlreadyPaid   = errors.New("Bill is already paid")
	ErrCannotPayOpenBill = errors.New("Cannot pay an open bill")
	ErrNotEnoughCredit   = errors.New("Not enough credit")
	ErrBillNotIssued     = errors.New("bill is not issued yet")
	ErrInvalidAmount     = errors.New("amount must be positive")
	// ErrPaymentRecorded: the operation id was used for another amount.
	ErrPaymentRecorded = httpx.NewError(http.StatusConflict, http.StatusConflict, "This payment was already recorded with another amount. Reload the bill before you record another payment.")
	// ErrBillMoved: the bill went to another customer while its writer waited for the lock, which is the previous one's.
	ErrBillMoved = httpx.NewError(http.StatusConflict, http.StatusConflict, "The bill was moved to another customer a moment ago. Reload the page and try again.")
)

// PayBillWithCredits pays a bill from the credit balance:
// the bill must be SENT (PAID → already-paid, OPEN → cannot-pay-open); the credit balance must
// cover the FULL unpaid amount (no partial); settle promos-first-then-account-credits, persist
// the consumed credits + bill, and flip → PAID when nothing is left unpaid. The mail + the
// suspension review (side-effects) are out of scope for this slice (see TODO).
func (s *PayService) PayBillWithCredits(ctx context.Context, profile *BillingProfile, billID string, now time.Time) (*pricing.Bill, error) {
	// Read before the lock's transaction: a failed read would abort it, and the base currency tolerates failure.
	baseCurrency, _ := s.repo.BaseCurrency(ctx)
	taxes, err := LoadTaxTable(ctx, s.pricing)
	if err != nil {
		return nil, err
	}
	var bill *pricing.Bill
	paid := false
	err = s.repo.WithProfileLock(ctx, profile.ID, func(ctx context.Context) error {
		var err error
		bill, err = s.repo.BillByID(ctx, billID)
		if err != nil {
			return err
		}
		if bill == nil {
			return ErrBillNotFound
		}
		// Owner guard (mirrors the by-id lookup's owner check): a bill of another profile
		// must be invisible on the pay path, else a member of profile A could settle profile B's bill.
		if !billBelongsToProfile(bill, profile.ID) {
			return ErrBillNotFound
		}
		switch bill.Status {
		case pricing.BillStatusPaid:
			return ErrBillAlreadyPaid
		case pricing.BillStatusOpen:
			return ErrCannotPayOpenBill
		}

		x := pricing.NewExchanger(nil) // same-currency identity; live FX deferred

		promoCredits, err := s.repo.PromotionalCreditCandidates(ctx, profile.ID, now)
		if err != nil {
			return err
		}
		accountCredits, err := s.repo.AccountCreditsByProfile(ctx, profile.ID)
		if err != nil {
			return err
		}

		// unpaid amount converted into the product currency.
		rates := taxes.ForBill(profile, bill, now)
		unpaid, err := x.ExchangeToProductCurrency(outstandingNet(bill, rates), bill.InvoiceCurrency, baseCurrency, now)
		if err != nil {
			return err
		}
		if creditBalance(promoCredits, accountCredits).Cmp(unpaid) < 0 {
			return ErrNotEnoughCredit
		}

		appliedPromo, acctSettlements, err := pricing.SettleBillAmount(bill, unpaid, promoCredits, accountCredits, rates, baseCurrency, profile.Currency, x, now)
		if err != nil {
			return err
		}

		// persist the consumed credits (their balances were mutated in place by the settlement)
		touched := map[string]bool{}
		for _, ap := range appliedPromo {
			touched[ap.PromotionalCreditID] = true
		}
		for _, pc := range promoCredits {
			if touched[pc.ID] {
				if err := s.repo.SavePromotionalCredit(ctx, pc); err != nil {
					return err
				}
			}
		}
		for _, as := range acctSettlements {
			if as.AccountCredit != nil {
				if err := s.repo.SaveAccountCredit(ctx, as.AccountCredit); err != nil {
					return err
				}
			}
		}

		if !outstandingNet(bill, rates).IsPositive() {
			bill.Status = pricing.BillStatusPaid
			paid = true
		}
		return s.repo.SaveBillDoc(ctx, bill)
	})
	if err != nil {
		return nil, err
	}
	if paid {
		s.afterBillPaid(ctx, profile, bill)
	}
	return bill, nil
}

// afterBillPaid runs the side-effects of a bill flipping PAID: the suspension re-review →
// auto-resume a SUSPENDED profile once its balance clears, then the bill_is_paid mail with the
// invoice PDF, which a mail server can keep waiting. Both best-effort (a failure must not fail the
// pay), and neither ends with the request.
func (s *PayService) afterBillPaid(ctx context.Context, profile *BillingProfile, bill *pricing.Bill) {
	ctx = context.WithoutCancel(ctx)
	ReviewAfterPayment(ctx, s.reviewer, profile)
	NotifyBillPaid(ctx, s.notifier, s.repo, s.pricing, s.billLink, profile, bill)
}

// ReviewAfterPayment is the suspension re-review a payment is followed by. The payment stands whatever it answers: an error
// is logged, and the next suspension pass reviews a suspended profile again (reviewSuspended). Nil reviewer → no-op.
func ReviewAfterPayment(ctx context.Context, r ProfileReviewer, profile *BillingProfile) {
	if r == nil {
		return
	}
	if err := r.ReviewBillingProfile(ctx, profile); err != nil {
		slog.Error("suspension review after a payment failed, the next suspension pass repeats it", "billingProfile", profile.ID, "err", err)
	}
}

// ManualPayment is an offline payment an operator confirms against a SENT bill (a bank
// transfer that showed up on the statement, cash, …). Amount is the GROSS amount received in
// the bill's invoice (profile) currency — what the bank statement shows; nil → the bill's
// full unpaid gross amount. PaidAt zero → now.
type ManualPayment struct {
	Amount     *decimal.Decimal
	Method     string // BANK_TRANSFER | OTHER
	Reference  string // free text (bank reference, receipt number)
	PaidAt     time.Time
	RecordedBy string // operator sub / key id (audit trail on the transaction metadata)
	// OperationID names this receipt, chosen by the caller (optional): the same one again records nothing more.
	OperationID string
}

// RecordManualPayment records an offline payment on a SENT bill: a SUCCESS CollectTransaction
// (paymentGatewayId = the BankTransfer integration when one is configured) is applied to the bill
// through the golden settle helper so CollectedAmounts is recorded; when nothing is left unpaid
// the bill flips PAID with the same mail + suspension review as PayBillWithCredits. A partial
// amount leaves the bill SENT with the collected amount on it.
//
// The received gross maps back to the net product-currency amount the bill tracks proportionally:
// net = unpaidNet × received ÷ unpaidGross, exact for the full-payment default. A payment above
// that settles the bill and the rest becomes credit (splitReceived). UnpaidGross is the amount the
// bill page and the mail ask for, and the received amount is taken at the currency's own decimals
// (whole yen). A rest that rounds to 0 there is closed by a payment without an amount, recorded as
// 0 received.
//
// A payment with an OperationID that the bill already has is not recorded again: the bill and that payment are returned
// as they are, also when it closed the bill.
// ponytail: proportional gross→net; per-rate reverse tax if mixed-rate bills ever need cent-exact partials.
func (s *PayService) RecordManualPayment(ctx context.Context, billID string, p ManualPayment) (*pricing.Bill, *pricing.CollectTransaction, error) {
	// This read only finds the lock to take. The decision is made on the bill read under it.
	found, err := s.repo.BillByID(ctx, billID)
	if err != nil {
		return nil, nil, err
	}
	if found == nil {
		return nil, nil, ErrBillNotFound
	}
	now := time.Now().UTC()
	if p.PaidAt.IsZero() {
		p.PaidAt = now
	}
	// Read before the lock's transaction: a failed read would abort it, and the base currency tolerates failure.
	baseCurrency, _ := s.repo.BaseCurrency(ctx)
	profile, err := s.repo.FindByID(ctx, found.BillingProfileID)
	if err != nil {
		return nil, nil, err
	}
	if profile == nil { // orphan bill: still settle it, in the base currency
		profile = &BillingProfile{ID: found.BillingProfileID, Currency: baseCurrency}
	}
	if profile.Currency == "" {
		profile.Currency = baseCurrency
	}
	taxes, err := LoadTaxTable(ctx, s.pricing)
	if err != nil {
		return nil, nil, err
	}
	rate, err := pricing.NewExchanger(nil).GetExchangeRate(baseCurrency, profile.Currency, now)
	if err != nil {
		return nil, nil, err
	}
	gatewayID, err := s.repo.BankTransferGatewayID(ctx)
	if err != nil {
		return nil, nil, err
	}

	var bill *pricing.Bill
	var txn *pricing.CollectTransaction
	repeated := false
	err = s.repo.WithProfileLock(ctx, found.BillingProfileID, func(ctx context.Context) error {
		var err error
		if bill, err = s.repo.BillByID(ctx, billID); err != nil {
			return err
		}
		if bill == nil {
			return ErrBillNotFound
		}
		if bill.BillingProfileID != found.BillingProfileID {
			return ErrBillMoved
		}
		if p.OperationID != "" {
			if txn, err = s.repo.recordedPayment(ctx, billID, p); err != nil || txn != nil {
				repeated = txn != nil
				return err
			}
		}
		switch bill.Status {
		case pricing.BillStatusPaid:
			return ErrBillAlreadyPaid
		case pricing.BillStatusOpen:
			return ErrBillNotIssued
		}
		unpaidNet := pricing.GetUnpaidAmountBillProductCurrency(bill)
		rates := taxes.ForBill(profile, bill, now)
		due := UnpaidGross(bill, rates, rate, profile.Currency)

		// No amount: the whole unpaid net, also when it is so small that due rounds to 0.
		received, netBase, excessBase := due, unpaidNet, decimal.Zero
		if p.Amount != nil {
			received = p.Amount.Round(pricing.MinorUnitExponent(profile.Currency))
			if !received.IsPositive() {
				return ErrInvalidAmount
			}
			netBase, excessBase = splitReceived(bill, rates, rate, profile.Currency, received)
		} else if !unpaidNet.IsPositive() {
			return ErrInvalidAmount
		}
		amount := rate.Mul(netBase) // net in the profile currency (ApplyPaidCollectOnBill converts it back)

		paidAt := p.PaidAt.UTC()
		txn = &pricing.CollectTransaction{
			BillID:           bill.ID,
			BillingProfileID: bill.BillingProfileID,
			Currency:         profile.Currency,
			Amount:           &amount,
			GrossAmount:      &received,
			ExchangeRate:     &rate,
			PaymentGatewayID: gatewayID,
			Status:           pricing.CollectTransactionStatusSuccess,
			Metadata: map[string]any{
				"manual": true, "method": p.Method, "reference": p.Reference,
				"paidAt": paidAt.Format(time.RFC3339), "recordedBy": p.RecordedBy,
			},
			CreatedAt: &paidAt,
		}
		if p.OperationID != "" {
			txn.Metadata["operationId"], txn.Metadata["operationAmount"] = p.OperationID, p.askedAmount()
		}
		if excessBase.IsPositive() {
			txn.Metadata["overpaymentCredited"] = excessBase.String()
		}
		if txn, err = s.repo.SaveCollectTransaction(ctx, txn); err != nil {
			return err
		}
		if excessBase.IsPositive() {
			credit := &pricing.AccountCredit{
				BillingProfileID: bill.BillingProfileID, InitialAmount: &excessBase, Amount: &excessBase,
				Currency: baseCurrency, InvoiceCurrency: profile.Currency, InvoiceExchangeRate: &rate, CreatedAt: &now,
			}
			if err := s.repo.CreateAccountCreditForTxn(ctx, txn.ID, credit); err != nil {
				return err
			}
		}
		pricing.ApplyPaidCollectOnBill(bill, txn, baseCurrency)
		return s.repo.SaveBillDoc(ctx, bill)
	})
	if err != nil {
		return nil, nil, err
	}
	if bill.Status == pricing.BillStatusPaid && !repeated {
		s.afterBillPaid(ctx, profile, bill)
	}
	return bill, txn, nil
}

// askedAmount is the amount as the caller gave it, "" for the whole rest of the bill.
func (p ManualPayment) askedAmount() string {
	if p.Amount == nil {
		return ""
	}
	return p.Amount.String()
}

// recordedPayment returns the payment of the bill that carries p's operation id (nil when there is none), and
// ErrPaymentRecorded when that one was of another amount. The caller holds the profile's lock.
func (r *Repo) recordedPayment(ctx context.Context, billID string, p ManualPayment) (*pricing.CollectTransaction, error) {
	var t pricing.CollectTransaction
	found, err := r.collects.FindOne(ctx, pgdoc.M{"billId": billID, "metadata.operationId": p.OperationID}, &t)
	if err != nil || !found {
		return nil, err
	}
	if asked, _ := t.Metadata["operationAmount"].(string); asked != p.askedAmount() {
		return nil, ErrPaymentRecorded
	}
	return &t, nil
}

// splitReceived splits a received gross amount into the net the bill takes and the net above what it owes, which
// becomes spendable credit. Up to the amount the bill shows (UnpaidGross), the share is taken of that, so paying it closes
// the bill. Above it the bill is closed, and only what came in above owedGross, the amount before it was rounded to whole
// units, is credited, less the tax share of the whole bill: the rest that earlier payments left carries their rounding, and
// a share of it would multiply that. A credit has 2 decimals, so a third one received above the shown amount is not credited.
func splitReceived(bill *pricing.Bill, rates []pricing.TaxRate, rate decimal.Decimal, currency string, received decimal.Decimal) (net, excess decimal.Decimal) {
	unpaidNet, owed := pricing.GetUnpaidAmountBillProductCurrency(bill), owedGross(bill, rates, rate, currency)
	if due := pricing.ChargeableAmount(owed, currency); !received.GreaterThan(due) {
		return decimal.Min(unpaidNet.Mul(received).Div(due).Round(2), unpaidNet), decimal.Zero
	}
	excess = received.Truncate(2).Sub(owed)
	// The net the invoice taxes: a percentage discount leaves fractions of a cent, which the gross does not have.
	billNet := pricing.BillTaxBase(bill.Status, pricing.GetNetAmountBillProductCurrencyWithAdjustments(bill))
	if billGross := pricing.CalculateGrossAmount(rate.Mul(billNet), rates); billGross.IsPositive() {
		excess = excess.Mul(billNet).Div(billGross).Round(2)
	}
	return unpaidNet, decimal.Max(excess, decimal.Zero)
}

// billBelongsToProfile is the pay-path owner guard (mirrors the by-id lookup): a bill of another
// profile is invisible → ErrBillNotFound, so a member of one profile can't settle another's bill.
func billBelongsToProfile(bill *pricing.Bill, profileID string) bool {
	return bill != nil && bill.BillingProfileID == profileID
}

// creditBalance sums credit + promotional credit: Σ remaining
// promotional credit + Σ account-credit balance (base currency; the multi-currency
// account-credit conversion is a refinement — exact for the same-currency case).
func creditBalance(promo []*pricing.PromotionalCredit, account []*pricing.AccountCredit) decimal.Decimal {
	total := decimal.Zero
	for _, pc := range promo {
		if pc.RemainingAmount != nil {
			total = total.Add(*pc.RemainingAmount)
		}
	}
	for _, ac := range account {
		if ac.Amount != nil {
			total = total.Add(*ac.Amount)
		}
	}
	return total
}
