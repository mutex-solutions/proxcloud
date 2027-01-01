package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// billingconfigmut.go serves the MUTATIONS of the billing-configuration surface
// (/api/v1/admin/billing/configuration) — create / update / delete / updateInvoiceGateway.
// The plain reads (GET list / GET {id} / GET current / GET countries) are already registered in
// handler.go and are out of scope here. Follows custommenu.go: id-aware CRUD via the crud.go
// helpers, exact perms / error strings / response envelopes, `_id`→`id` shaping on the way out.
//
// All mutations gate on ADMIN_BILLING_CONFIG_UPDATE (admin:billing_config:update); the reads use
// ADMIN_BILLING_CONFIG_READ. create/update/delete also write audit events — deferred this pass
// (// TODO(audit)); the state + response are faithful, which is what the admin UI exercises.

const billingConfigUpdatePerm = "admin:billing_config:update"

const billingConfigCollection = "billingConfiguration"

// Exact error messages (resolved translation values, incl. trailing spaces):
//
//	billingConfigurationNotFound → "Billing configuration not found " (badRequest → 400)
//	billingNotConfigured         → "Billing is not configured "       (badRequest → 400)
//	baseCurrencyRequired         → "Base Currency is required "        (required-field assert → 400)
//	countryNotValid              → "Country is not valid "             (validity assert → 400)
const (
	msgBillingConfigNotFound = "Billing configuration not found "
	msgBillingNotConfigured  = "Billing is not configured "
	msgBaseCurrencyRequired  = "Base Currency is required "
	msgCountryNotValid       = "Country is not valid "
)

// routeBillingConfigMut registers ONLY the billing-configuration admin mutation routes.
// (The reads at /billing/configuration[/{id}|/current|/countries] are already in handler.go.)
// The PUT /invoice-gateway static route precedes the PUT /{id} param route — chi matches the
// static segment first, so there is no conflict.
func (h *Handler) routeBillingConfigMut(r chi.Router) {
	r.Post("/billing/configuration", h.billingConfigCreate)
	r.Put("/billing/configuration/invoice-gateway", h.billingConfigUpdateInvoiceGateway)
	r.Put("/billing/configuration/{id}", h.billingConfigUpdate)
	r.Delete("/billing/configuration/{id}", h.billingConfigDelete)
}

// billingConfigReq is the mutable fields of the BillingConfiguration domain (the request body).
// Nested objects/config blocks (address, company, settings, provisioning/auto-activation/suspension/
// savings notification) are kept as raw pgdoc.M passthrough — deserialized + re-saved
// verbatim once their readers can decode them (billing.CheckConfiguration). promotionCodesEnabled is a nullable boolean (*bool: omitted when absent).
type billingConfigReq struct {
	Name                              string  `json:"name"`
	Address                           pgdoc.M `json:"address"`
	Company                           pgdoc.M `json:"company"`
	BaseCurrency                      string  `json:"baseCurrency"`
	MailGatewayID                     string  `json:"mailGatewayId"`
	InvoiceGatewayID                  string  `json:"invoiceGatewayId"`
	Settings                          pgdoc.M `json:"settings"`
	DefaultConfiguration              bool    `json:"defaultConfiguration"`
	PromotionCodesEnabled             *bool   `json:"promotionCodesEnabled"`
	ProvisioningSettings              pgdoc.M `json:"provisioningSettings"`
	AutoActivationFlow                pgdoc.M `json:"autoActivationFlow"`
	SuspensionConfiguration           pgdoc.M `json:"suspensionConfiguration"`
	SavingsContractNotificationConfig pgdoc.M `json:"savingsContractNotificationConfig"`
}

// doc builds the stored JSON for a BillingConfiguration. defaultConfiguration is a primitive bool
// (always stored). Optional strings are omitted when blank and nested objects are omitted when nil
// so the JSON of the saved doc drops them (a null field is dropped, not emitted).
func (req billingConfigReq) doc() pgdoc.M {
	d := pgdoc.M{"defaultConfiguration": req.DefaultConfiguration}
	if req.Name != "" {
		d["name"] = req.Name
	}
	if req.Address != nil {
		d["address"] = req.Address
	}
	if req.Company != nil {
		d["company"] = req.Company
	}
	if req.BaseCurrency != "" {
		d["baseCurrency"] = req.BaseCurrency
	}
	if req.MailGatewayID != "" {
		d["mailGatewayId"] = req.MailGatewayID
	}
	if req.InvoiceGatewayID != "" {
		d["invoiceGatewayId"] = req.InvoiceGatewayID
	}
	if req.Settings != nil {
		d["settings"] = req.Settings
	}
	if req.PromotionCodesEnabled != nil {
		d["promotionCodesEnabled"] = *req.PromotionCodesEnabled
	}
	if req.ProvisioningSettings != nil {
		d["provisioningSettings"] = req.ProvisioningSettings
	}
	if req.AutoActivationFlow != nil {
		d["autoActivationFlow"] = req.AutoActivationFlow
	}
	if req.SuspensionConfiguration != nil {
		d["suspensionConfiguration"] = req.SuspensionConfiguration
	}
	if req.SavingsContractNotificationConfig != nil {
		d["savingsContractNotificationConfig"] = req.SavingsContractNotificationConfig
	}
	return d
}

// mutableKeys are the 13 BillingConfiguration fields update() overwrites from the request body.
// On update we drop each from the existing doc first so an omitted field becomes null (matching
// setting it to the request's null), then re-apply whatever the request supplied.
var billingConfigMutableKeys = []string{
	"name", "address", "company", "baseCurrency", "mailGatewayId", "invoiceGatewayId",
	"settings", "defaultConfiguration", "promotionCodesEnabled", "provisioningSettings",
	"autoActivationFlow", "suspensionConfiguration", "savingsContractNotificationConfig",
}

// billingConfigCreate checks the currency, the time unit limits and the types of the blocks before saving the configuration.
func (h *Handler) billingConfigCreate(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, billingConfigUpdatePerm) {
		return
	}
	var req billingConfigReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteError(w, httpx.BadRequest("Invalid request body"))
		return
	}
	if err := validateBaseCurrency(req.BaseCurrency); err != nil {
		httpx.WriteError(w, err)
		return
	}
	if err := validateTimeUnitLimits(req.Settings); err != nil {
		httpx.WriteError(w, err)
		return
	}
	if err := billing.CheckConfiguration(req.doc()); err != nil {
		httpx.WriteError(w, err)
		return
	}
	var saved pgdoc.M
	err := h.repo.changeBillingConfig(r.Context(), func(ctx context.Context) (err error) {
		saved, err = h.repo.InsertDoc(ctx, billingConfigCollection, req.doc())
		return err
	})
	if httpx.WriteError(w, err) {
		return
	}
	// TODO(audit): auditAdmin(result, CREATE, PLATFORM)
	httpx.OK(w, shapeDoc(saved))
}

// billingConfigUpdate replaces the mutable fields under the base-currency lock.
// Gated ADMIN_BILLING_CONFIG_UPDATE.
func (h *Handler) billingConfigUpdate(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, billingConfigUpdatePerm) {
		return
	}
	id := chi.URLParam(r, "id")
	var req billingConfigReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteError(w, httpx.BadRequest("Invalid request body"))
		return
	}
	var before, existing pgdoc.M
	if err := h.repo.changeBillingConfig(r.Context(), func(ctx context.Context) error {
		var err error
		existing, err = h.repo.FindDoc(ctx, billingConfigCollection, id)
		if err != nil {
			return err
		}
		if existing == nil {
			return httpx.BadRequest(msgBillingConfigNotFound)
		}
		storedCurrency, _ := existing["baseCurrency"].(string)
		if err := h.validateBillingConfig(req, storedCurrency); err != nil {
			return err
		}
		if err := billing.CheckConfiguration(req.doc()); err != nil {
			return err
		}
		before = maps.Clone(existing)
		for _, k := range billingConfigMutableKeys {
			delete(existing, k) // omitted fields are cleared
		}
		maps.Copy(existing, req.doc())
		return h.repo.ReplaceDoc(ctx, billingConfigCollection, id, existing)
	}); httpx.WriteError(w, err) {
		return
	}
	// UPDATE audit: field-level diff (middleware computes diffSnapshots(before, after)).
	after, _ := h.repo.FindDoc(r.Context(), billingConfigCollection, id)
	audit.RecordSnapshots(r.Context(), before, after)
	httpx.OK(w, shapeDoc(existing))
}

// billingConfigDelete handles deleteConfiguration (DELETE /{id}): getById-or-400 → delete →
// success("Successful operation"). Gated ADMIN_BILLING_CONFIG_UPDATE.
func (h *Handler) billingConfigDelete(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, billingConfigUpdatePerm) {
		return
	}
	id := chi.URLParam(r, "id")
	existing, err := h.repo.FindDoc(r.Context(), billingConfigCollection, id)
	if httpx.WriteError(w, err) {
		return
	}
	if existing == nil {
		httpx.WriteError(w, httpx.BadRequest(msgBillingConfigNotFound))
		return
	}
	if err := h.repo.changeBillingConfig(r.Context(), func(ctx context.Context) error {
		_, err := h.repo.DeleteDoc(ctx, billingConfigCollection, id)
		return err
	}); httpx.WriteError(w, err) {
		return
	}
	// TODO(audit): auditAdmin(existing, DELETE, PLATFORM)
	httpx.OK(w, "Successful operation")
}

// currencyRecords are the documents that hold an amount in the base currency. Prices are not among them: they are the
// operator's own settings, which he can still correct.
var currencyRecords = []string{"bill", "accountCredit", "accountCreditTransaction", "promotionalCredit", "collectTransaction", "savingsContract", "order"}

// changeBillingConfig runs one write of a billing configuration and takes it back when it changes or removes the base
// currency while something is stored in it: nothing converts those amounts, and a card is not collected across
// currencies. Compared is the currency in effect (billing.Repo.BaseCurrency, the first configuration's), so a write
// that puts another configuration first counts too. While nothing is stored the currency is free, and the customers
// who have not started yet follow it. A write that puts the currency into use shares the lock
// (billing.Repo.WithBaseCurrency), so it is either seen here or made in the new currency.
func (r *Repo) changeBillingConfig(ctx context.Context, write func(ctx context.Context) error) error {
	// A missing table would abort the transaction.
	for _, c := range append([]string{billingConfigCollection, "billingProfile"}, currencyRecords...) {
		if err := r.c(c).Ensure(ctx); err != nil {
			return err
		}
	}
	return r.db.WithTx(ctx, func(ctx context.Context) error {
		if err := r.db.LockXact(ctx, billing.BaseCurrencyLock); err != nil {
			return err
		}
		before, err := r.AccountCreditBaseCurrency(ctx)
		if err != nil {
			return err
		}
		if err := write(ctx); err != nil {
			return err
		}
		after, err := r.AccountCreditBaseCurrency(ctx)
		if err != nil || before == "" || after == before {
			return err
		}
		// Moved first: this locks their rows, so one that is activated meanwhile is either counted below or already moved.
		if _, err := r.c("billingProfile").SetFields(ctx, pgdoc.M{"status": billing.StatusNew, "currency": before}, pgdoc.M{"currency": after}, nil); err != nil {
			return err
		}
		used, err := r.c("billingProfile").Exists(ctx, pgdoc.M{"status": pgdoc.M{"$ne": billing.StatusNew}, "currency": before})
		for _, c := range currencyRecords {
			if err != nil || used {
				break
			}
			used, err = r.c(c).Exists(ctx, nil)
		}
		if err != nil {
			return err
		}
		if used {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf(
				"The base currency %s is in use and cannot be changed or removed: there are active customers, bills, payments or credits in it, and nothing converts them", before))
		}
		return nil
	})
}

// updateInvoiceGatewayReq is the updateInvoiceGateway request body (single field).
type updateInvoiceGatewayReq struct {
	InvoiceGatewayID string `json:"invoiceGatewayId"`
}

// billingConfigUpdateInvoiceGateway handles updateInvoiceGateway (PUT /invoice-gateway):
// the configuration the console edits (the default one, else the first; 400 "Billing is not configured " when none) → set
// invoiceGatewayId → save → single. Gated ADMIN_BILLING_CONFIG_UPDATE.
func (h *Handler) billingConfigUpdateInvoiceGateway(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, billingConfigUpdatePerm) {
		return
	}
	var req updateInvoiceGatewayReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteError(w, httpx.BadRequest("Invalid request body"))
		return
	}
	existing, err := h.repo.currentConfigDoc(r.Context(), billingConfigCollection)
	if httpx.WriteError(w, err) {
		return
	}
	if existing == nil {
		httpx.WriteError(w, httpx.BadRequest(msgBillingNotConfigured))
		return
	}
	id, ok := docID(existing)
	if !ok {
		httpx.WriteError(w, httpx.BadRequest(msgBillingNotConfigured))
		return
	}
	// Only this field is written: the rest of the configuration may have been changed since the read above. A blank id
	// drops it from the doc.
	set, unset := pgdoc.M{}, pgdoc.M{"invoiceGatewayId": true}
	if req.InvoiceGatewayID != "" {
		set, unset = pgdoc.M{"invoiceGatewayId": req.InvoiceGatewayID}, nil
	}
	if _, err := h.repo.SetAndUnsetFields(r.Context(), billingConfigCollection, id, set, unset); httpx.WriteError(w, err) {
		return
	}
	existing, err = h.repo.FindDoc(r.Context(), billingConfigCollection, id)
	if err == nil && existing == nil { // deleted meanwhile
		err = httpx.BadRequest(msgBillingNotConfigured)
	}
	if httpx.WriteError(w, err) {
		return
	}
	// TODO(audit): CONFIGURE audit event
	httpx.OK(w, shapeDoc(existing))
}

// Currency comparisons in billing are exact; store the same code the currency selector returns.
func validateBaseCurrency(code string) *httpx.HTTPError {
	if code == "" {
		return httpx.BadRequest(msgBaseCurrencyRequired)
	}
	if !billing.CurrencyKnown(code) {
		return httpx.BadRequest("baseCurrency must be a code from the billing currency list")
	}
	return nil
}

func (h *Handler) validateBillingConfig(req billingConfigReq, storedCurrency string) *httpx.HTTPError {
	// Allow an unchanged legacy spelling. Normalizing it would change the
	// currency of recorded amounts without converting them.
	if req.BaseCurrency == "" || req.BaseCurrency != storedCurrency {
		if err := validateBaseCurrency(req.BaseCurrency); err != nil {
			return err
		}
	}
	if country := addressCountry(req.Address); country != "" {
		if !countryExists(country) {
			return httpx.BadRequest(msgCountryNotValid)
		}
	}
	return validateTimeUnitLimits(req.Settings)
}

// timeUnitLimitMax is the largest settings.timeUnitLimits value per unit: a 31-day month.
var timeUnitLimitMax = map[string]float64{
	pricing.TimeUnitMinute: 31 * 24 * 60,
	pricing.TimeUnitHour:   31 * 24,
	pricing.TimeUnitMonth:  1,
}

// validateTimeUnitLimits refuses a settings.timeUnitLimits the charge cannot use. The charge
// (billingjob.billingContext) and the price display read it as whole numbers, so a fraction fails
// every charge pass and the forecast; the value caps each cadence, so a month above 1 charges a
// month rule that many times. Absent, null or 0 keeps the default.
func validateTimeUnitLimits(settings pgdoc.M) *httpx.HTTPError {
	raw, ok := settings["timeUnitLimits"]
	if !ok || raw == nil {
		return nil
	}
	limits, ok := raw.(map[string]any)
	if !ok {
		return httpx.BadRequest("settings.timeUnitLimits must be an object with minute, hour or month")
	}
	for unit, v := range limits {
		limit, known := timeUnitLimitMax[unit]
		if !known {
			return httpx.BadRequest(fmt.Sprintf("settings.timeUnitLimits.%s is not a time unit: use minute, hour or month", unit))
		}
		if v == nil {
			continue
		}
		if n, isNum := v.(float64); !isNum || n != math.Trunc(n) || n < 0 || n > limit {
			want := fmt.Sprintf("a whole number from 1 to %d", int(limit))
			if limit == 1 {
				want = "1"
			}
			return httpx.BadRequest(fmt.Sprintf("settings.timeUnitLimits.%s must be %s, or 0 for the default", unit, want))
		}
	}
	return nil
}

// addressCountry reads a non-blank address.country from the raw address doc (case-insensitive
// match is done by countryExists). Returns "" when address or country is absent/blank.
func addressCountry(address pgdoc.M) string {
	if address == nil {
		return ""
	}
	c, _ := address["country"].(string)
	return c
}

// countryExists reports whether an alpha2 code is present in the country catalog
// (case-insensitive).
func countryExists(country string) bool {
	for _, c := range billing.Countries() {
		if equalFold(c.Alpha2, country) {
			return true
		}
	}
	return false
}

// docID extracts the string id from a raw doc's _id (a plain string; a legacy Hex() type is
// rendered as its hex), for ReplaceDoc.
func docID(doc pgdoc.M) (string, bool) {
	v, ok := doc["_id"]
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

// equalFold is a tiny case-insensitive ASCII compare (avoids importing strings just for one call;
// country codes are ASCII alpha2).
func equalFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}
