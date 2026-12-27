package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// The price of the container registry. Every rule of every plan that covers its provider is charged, one on top of the
// other, and two places write them: the settings that switch the registry on, and the price plans' own routes. Both take
// registryPriceLock and look again under it, so that neither puts a second rate on the first by accident.
const registryPriceLock = "registry-price"

// registryRates are the plans every customer's stored images are billed by, as pricing.Repo.ChargeRules selects them for a
// billing profile without plans of its own, and their rules for the registry. provider is the id of the registry's provider,
// empty until a run has registered it: then only a plan for all providers counts.
func (h *Handler) registryRates(ctx context.Context, provider string) (plans []string, rules []pgdoc.M, err error) {
	public, err := pricing.NewRepo(h.repo.db).PublicPricePlans(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, p := range public {
		if !p.IsServiceProviderScoped(provider) {
			continue
		}
		plans = append(plans, p.ID)
		all, err := h.repo.PricePlanRulesByPlanID(ctx, p.ID)
		if err != nil {
			return nil, nil, err
		}
		for _, rule := range all {
			if t, _ := rule["resourceType"].(string); strings.EqualFold(t, "registry") {
				rules = append(rules, rule)
			}
		}
	}
	return plans, rules, nil
}

// saveRegistryPrice stores the price rule that came with the settings in, inside their transaction. The page read the plans
// before, so what it chose is checked again: the plan must bill this registry, and none may have a price for it already.
func (h *Handler) saveRegistryPrice(ctx context.Context, req *pricePlanRuleReq, in *platformlife.Installation) (pgdoc.M, error) {
	if reg := in.Spec.Registry; req.ResourceType != "registry" || reg == nil || !reg.Enabled {
		return nil, httpx.BadRequest("registryPrice is a price rule for resourceType registry, sent with settings that have the container registry on")
	}
	if !flatRegistryPrice(req) {
		return nil, httpx.BadRequest("registryPrice is one price by the hour for each GB stored: timeUnit hour, applyMethod ADD_TO_TOTAL, no filters and no modifiers, " +
			"and one price of size_gb with one tier that has only a value, a decimal of 0 or more")
	}
	if err := h.repo.db.LockXact(ctx, registryPriceLock); err != nil {
		return nil, err
	}
	if plan, err := h.repo.PricePlanByID(ctx, req.PricePlanID); err != nil {
		return nil, err
	} else if plan == nil {
		return nil, pricePlanNotFound(req.PricePlanID)
	}
	provider := ""
	if in.Status.Providers != nil {
		provider = in.Status.Providers.Registry
	}
	plans, rules, err := h.registryRates(ctx, provider)
	switch {
	case err != nil:
		return nil, err
	case len(rules) > 0:
		return nil, registryPriceConflict("The container registry has a price already (%s): a second one would be charged on top of it. Nothing was saved: read the page again", ruleNames(rules))
	case !slices.Contains(plans, req.PricePlanID):
		return nil, registryPriceConflict("The price plan %s does not bill the container registry: it is disabled, not public, or for other providers. Nothing was saved: read the page again", req.PricePlanID)
	}
	if verr := validatePricePlanRule(req); verr != nil {
		return nil, verr
	}
	return h.insertPricePlanRule(ctx, req)
}

// flatRegistryPrice: the one form of price the settings write. The engine stops a customer's whole charge at a tier without
// a value, so what cannot be rated is not stored.
func flatRegistryPrice(req *pricePlanRuleReq) bool {
	none := func(raw *json.RawMessage) bool {
		var list []any
		return raw == nil || json.Unmarshal(*raw, &list) == nil && len(list) == 0
	}
	var prices []pricing.PricePlanRulePrice
	if req.TimeUnit != pricing.TimeUnitHour || req.ApplyMethod != nil && *req.ApplyMethod != pricing.ApplyAddToTotal || !none(req.Filters) || !none(req.Modifiers) ||
		req.Prices == nil || json.Unmarshal(*req.Prices, &prices) != nil || len(prices) != 1 || prices[0].AttributeName != "size_gb" || len(prices[0].Tiers) != 1 {
		return false
	}
	t := prices[0].Tiers[0]
	return t.From == nil && t.To == nil && t.Value != nil && !t.Value.IsNegative()
}

// Plan changes and profile assignments must see each other's writes, even without a managed platform.
func (h *Handler) withPricePlanLock(ctx context.Context, write func(context.Context) error) error {
	// Inside a transaction a statement on a missing table fails the transaction, so the tables come first.
	for _, c := range []string{pricePlanCollection, pricePlanRuleCollection, billingProfileCollection} {
		if err := h.repo.c(c).Ensure(ctx); err != nil {
			return err
		}
	}
	return h.repo.db.WithTx(ctx, func(ctx context.Context) error {
		if err := h.repo.db.LockXact(ctx, registryPriceLock); err != nil {
			return err
		}
		return write(ctx)
	})
}

// pricePlanWrite runs a change of the price plans or their rules. On a site whose settings have a container registry on it
// goes one at a time with the settings' own price, and a change after which every customer would pay more than once for what
// is stored is refused (409) and undone. Two rules stay possible where one has a filter; so does every change that adds no
// rate, also where there are two already.
func (h *Handler) pricePlanWrite(ctx context.Context, write func(ctx context.Context) error) error {
	return h.withPricePlanLock(ctx, func(ctx context.Context) error {
		if h.platform == nil {
			return write(ctx)
		}
		all, err := h.platform.List(ctx)
		if err != nil {
			return err
		}
		flat := func() (out [][]pgdoc.M, err error) {
			for i := range all {
				if reg := all[i].Spec.Registry; reg == nil || !reg.Enabled {
					continue
				}
				provider := ""
				if all[i].Status.Providers != nil {
					provider = all[i].Status.Providers.Registry
				}
				_, rules, err := h.registryRates(ctx, provider)
				if err != nil {
					return nil, err
				}
				out = append(out, slices.DeleteFunc(rules, func(rule pgdoc.M) bool { return !pricesEveryGB(rule) }))
			}
			return out, nil
		}
		before, err := flat()
		if err != nil {
			return err
		}
		if err := write(ctx); err != nil {
			return err
		}
		after, err := flat()
		if err != nil {
			return err
		}
		for i := range after {
			if n := len(after[i]); n > 1 && n > len(before[i]) {
				return registryPriceConflict("Every customer would pay %d times for what the container registry stores (%s): the rules of all enabled public price plans that cover it are added up. "+
					"Nothing was changed: change the price that is there", n, ruleNames(after[i]))
			}
		}
		return nil
	})
}

// pricesEveryGB: a rule that charges what is stored without a condition.
func pricesEveryGB(rule pgdoc.M) bool {
	if filters, _ := rule["filters"].([]any); len(filters) > 0 {
		return false
	}
	prices, _ := rule["prices"].([]any)
	return slices.ContainsFunc(prices, func(p any) bool {
		m, _ := p.(map[string]any)
		return m["attributeName"] == "size_gb"
	})
}

func registryPriceConflict(format string, args ...any) *httpx.HTTPError {
	return httpx.NewError(http.StatusConflict, http.StatusConflict, fmt.Sprintf(format, args...))
}

func ruleNames(rules []pgdoc.M) string {
	names := make([]string, len(rules))
	for i, rule := range rules {
		name, _ := rule["name"].(string)
		names[i] = "“" + name + "”"
	}
	return strings.Join(names, ", ")
}
