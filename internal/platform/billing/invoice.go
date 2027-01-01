package billing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// invoice.go — the issuer identity printed on bill documents (the billingConfiguration
// company/address block) + the sequential invoice numbering stamped when a bill leaves OPEN.

// IssuerInfo is the seller identity a tax invoice must carry (ACRA s144 / IRAS tax-invoice
// elements): legal name, address, UEN and — when GST-registered — the GST registration number.
// Missing configuration → empty fields (the renderer skips blank lines).
type IssuerInfo struct {
	BusinessName          string
	UEN                   string
	GSTRegistrationNumber string
	GSTRegistered         bool
	Address               string
	City                  string
	ZipCode               string
	Country               string // alpha-2
	BaseCurrency          string
}

// issuerConfig is the slice of the billingConfiguration the issuer read needs. A write is checked with
// plain strings (CheckConfiguration), a stored one is read with storedText.
type issuerConfig[text ~string] struct {
	BaseCurrency string `json:"baseCurrency"`
	Company      struct {
		BusinessName          text `json:"businessName"`
		UEN                   text `json:"uen"`
		GSTRegistrationNumber text `json:"gstRegistrationNumber"`
		GSTRegistered         bool `json:"gstRegistered"`
		FinanceEmail          text `json:"financeEmail"`
	} `json:"company"`
	Address struct {
		Address text `json:"address"`
		City    text `json:"city"`
		ZipCode text `json:"zipCode"`
		Country text `json:"country"`
	} `json:"address"`
}

// storedText reads a number as its digits: before 0.20.0 a zip code or a UEN could be saved as one.
type storedText string

func (t *storedText) UnmarshalJSON(b []byte) error {
	var n json.Number
	if b[0] != '"' && json.Unmarshal(b, &n) == nil {
		*t = storedText(n)
		return nil
	}
	return json.Unmarshal(b, (*string)(t))
}

// CheckConfiguration refuses a billing configuration with a value of a type its readers cannot decode: one such
// value takes the seller off every invoice, or stops the suspension or the activation of customers.
// settings.timeUnitLimits has a check of its own (admin.validateTimeUnitLimits).
func CheckConfiguration(doc map[string]any) error {
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	var rest struct {
		SuspensionConfiguration *pricing.BillingAutomaticSuspensionConfig `json:"suspensionConfiguration"`
		AutoActivationFlow      *AutoActivationFlow                       `json:"autoActivationFlow"`
		ProvisioningSettings    provisioningSettings                      `json:"provisioningSettings"`
		SavingsNotification     savingsNotificationConfig                 `json:"savingsContractNotificationConfig"`
	}
	for _, out := range []any{&issuerConfig[string]{}, &rest} {
		err := json.Unmarshal(raw, out)
		var wrong *json.UnmarshalTypeError
		if errors.As(err, &wrong) {
			return httpx.BadRequest(fmt.Sprintf("%s has the wrong type (%s)", wrong.Field, wrong.Value))
		}
		if err != nil {
			return httpx.BadRequest("The billing configuration holds a value that cannot be read: " + err.Error())
		}
	}
	var amounts []*decimal.Decimal
	if s := rest.SuspensionConfiguration; s != nil {
		if s.SuspendedAt != nil {
			amounts = append(amounts, s.SuspendedAt.Balance)
		}
		for _, n := range s.Notifications {
			amounts = append(amounts, n.Balance)
		}
	}
	for i := range rest.ProvisioningSettings.Promotionals {
		amounts = append(amounts, &rest.ProvisioningSettings.Promotionals[i].Amount)
	}
	if rest.AutoActivationFlow != nil {
		minimum, ok := rest.AutoActivationFlow.minimumDeposit()
		if !ok {
			return httpx.BadRequest("autoActivationFlow.minimumDepositAmount must be a number")
		}
		amounts = append(amounts, &minimum)
	}
	return CheckAmount(amounts...)
}

// FinanceEmail is the operator mailbox (`company.financeEmail`) that receives customer bank-transfer
// submissions; "" when unset. Read alone: another field that cannot be read must not stop these mails.
func (r *Repo) FinanceEmail(ctx context.Context) (string, error) {
	var cfg struct {
		Company struct {
			FinanceEmail string `json:"financeEmail"`
		} `json:"company"`
	}
	_, err := r.currentConfig(ctx, &cfg)
	return cfg.Company.FinanceEmail, err
}

// IssuerInfo reads the default billingConfiguration (else the first), zero value when none. Without the seller a
// document is no tax invoice, so a caller that renders one must stop on an error.
func (r *Repo) IssuerInfo(ctx context.Context) (IssuerInfo, error) {
	var cfg issuerConfig[storedText]
	found, err := r.currentConfig(ctx, &cfg)
	if err != nil || !found {
		return IssuerInfo{}, err
	}
	return IssuerInfo{
		BusinessName:          string(cfg.Company.BusinessName),
		UEN:                   string(cfg.Company.UEN),
		GSTRegistrationNumber: string(cfg.Company.GSTRegistrationNumber),
		GSTRegistered:         cfg.Company.GSTRegistered,
		Address:               string(cfg.Address.Address),
		City:                  string(cfg.Address.City),
		ZipCode:               string(cfg.Address.ZipCode),
		Country:               string(cfg.Address.Country),
		BaseCurrency:          cfg.BaseCurrency,
	}, nil
}

// FormatInvoiceNumber renders INV-<YYYY>-<6-digit zero-padded seq>.
func FormatInvoiceNumber(year int, seq int64) string {
	return fmt.Sprintf("INV-%04d-%06d", year, seq)
}

// NextInvoiceNumber mints the next sequential invoice number for the year of `now` (UTC), from
// the per-year "counters" doc via one atomic upsert → unique even with concurrent senders.
func (r *Repo) NextInvoiceNumber(ctx context.Context, now time.Time) (string, error) {
	year := now.UTC().Year()
	seq, err := r.counters.Increment(ctx, fmt.Sprintf("invoice-%04d", year), "seq")
	if err != nil {
		return "", err
	}
	return FormatInvoiceNumber(year, seq), nil
}
