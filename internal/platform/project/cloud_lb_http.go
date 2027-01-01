package project

// cloud_lb_http.go checks a tenant's host and path rules and cookie sessions before UPDATE_CONFIG saves them.
// cloud_lb_http_apply.go has the checks of their delivery.

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// lbJSONFields gives the values encoding/json reads into the field name, whose case it ignores, and whether the key is
// spelled as the API has it and is the only one: the decoder merges the values of keys that differ in case.
func lbJSONFields(object any, name string) iter.Seq2[any, bool] {
	return func(yield func(any, bool) bool) {
		fields, _ := object.(map[string]any)
		var keys []string
		for key := range fields {
			if strings.EqualFold(key, name) {
				keys = append(keys, key)
			}
		}
		for _, key := range keys {
			if !yield(fields[key], key == name && len(keys) == 1) {
				return
			}
		}
	}
}

// lbHTTPShape checks the keys of each rule and cookie in an UPDATE_CONFIG body, which the typed decoder would drop or
// take in another case. Values of the wrong type are the decoder's to refuse, and what the values say is
// LBSpec.Validate's. Other fields stay as permissive as they were. No message repeats the input.
func lbHTTPShape(data map[string]any) error {
	for listeners, exactList := range lbJSONFields(data, "listeners") {
		list, _ := listeners.([]any)
		for i, listener := range list {
			for value, exact := range lbJSONFields(listener, "rules") {
				rules, ok := value.([]any)
				if !ok || !exact || !exactList {
					return httpx.BadRequest(fmt.Sprintf("Listener %d: rules must be a list in listeners[].rules", i+1))
				}
				for j, rule := range rules {
					if why := lbHTTPRuleShape(rule); why != "" {
						return httpx.BadRequest(fmt.Sprintf("Listener %d, rule %d: %s", i+1, j+1, why))
					}
				}
			}
		}
	}
	for pools, exactList := range lbJSONFields(data, "pools") {
		list, _ := pools.([]any)
		for i, pool := range list {
			for persistence, exact := range lbJSONFields(pool, "sessionPersistence") {
				for kind, exactType := range lbJSONFields(persistence, "type") {
					if kind != pve.LBCookiePersistence {
						continue
					}
					fields, _ := persistence.(map[string]any)
					timeout, timed := fields["timeout"]
					if !exactList || !exact || !exactType || (timed && timeout == nil) || (timed && len(fields) != 2) || (!timed && len(fields) != 1) {
						return httpx.BadRequest(fmt.Sprintf("Pool %d: a cookie session takes only type and timeout, in pools[].sessionPersistence", i+1))
					}
				}
			}
		}
	}
	return nil
}

func lbHTTPRuleShape(value any) string {
	rule, ok := value.(map[string]any)
	if !ok {
		return "must be an object"
	}
	for key, v := range rule {
		if !slices.Contains([]string{"host", "path", "pathPrefix", "action", "pool", "status"}, key) || v == nil || v == "" {
			return "takes only host, path, pathPrefix, action, pool and status, and none of them null or empty"
		}
	}
	has := func(key string) bool { _, given := rule[key]; return given }
	if has("path") && has("pathPrefix") {
		return "use either path or pathPrefix, not both"
	}
	switch rule["action"] {
	case "forward":
		if !has("pool") || has("status") {
			return "forward takes a pool and no status"
		}
	case "redirect_https":
		if has("pool") || has("status") {
			return "redirect_https takes no pool and no status"
		}
	case "fixed":
		if has("pool") || !has("status") {
			return "fixed takes a status and no pool"
		}
	default:
		return "action must be forward, redirect_https or fixed"
	}
	return ""
}

// lbListenerOn is the listener of spec on a port and protocol, the zero one when there is none.
func lbListenerOn(spec pve.LBSpec, port int, protocol string) pve.LBListener {
	for _, l := range spec.Listeners {
		if l.Port == port && l.Protocol == protocol {
			return l
		}
	}
	return pve.LBListener{}
}

// lbHTTPAdds says whether next has a rule or cookie that old does not. Each listener may keep any of its rules in the
// order they had, so a closed offer still lets a tenant remove one from the middle. An edited, moved or added rule is new.
func lbHTTPAdds(old, next pve.LBSpec) bool {
	for _, l := range next.Listeners {
		rest := l.Rules
		for _, r := range lbListenerOn(old, l.Port, l.Protocol).Rules {
			if len(rest) > 0 && rest[0] == r {
				rest = rest[1:]
			}
		}
		if len(rest) > 0 {
			return true
		}
	}
	return slices.ContainsFunc(next.Pools, func(p pve.LBPool) bool {
		return p.SessionPersistence != nil && p.SessionPersistence.Type == pve.LBCookiePersistence && !slices.ContainsFunc(old.Pools, func(o pve.LBPool) bool {
			return o.Name == p.Name && o.SessionPersistence != nil && *o.SessionPersistence == *p.SessionPersistence &&
				pve.LBCookieScheme(old, p.Name) == pve.LBCookieScheme(next, p.Name)
		})
	})
}

// lbHTTPOffered refuses new rules and cookies unless the balancer's own provider offers them now.
func (h *Handler) lbHTTPOffered(ctx context.Context, serviceID string) error {
	es, err := h.esSvc.Get(ctx, serviceID)
	if err != nil && !errors.Is(err, externalservice.ErrNotFound) {
		return err
	}
	if err != nil || es.IsDisabled() || !es.Offered(externalservice.OfferLBHTTP) {
		return httpx.NewError(http.StatusConflict, http.StatusConflict,
			"This location does not offer HTTP rules and cookie sessions now. The ones in use can stay or be removed, but none can be added, changed or moved")
	}
	return nil
}

// lbHTTPRuleStays says whether rule i of next is in old too, on the same side of every other rule both have. Rules are
// told apart by their conditions, which no two of a listener share, so one that passes an edited rule has moved as well.
func lbHTTPRuleStays(old, next []pve.LBHTTPRule, i int) bool {
	was := slices.Index(old, next[i])
	return was >= 0 && !slices.ContainsFunc(next, func(r pve.LBHTTPRule) bool {
		same := func(o pve.LBHTTPRule) bool {
			return o.Host == r.Host && o.Path == r.Path && o.PathPrefix == r.PathPrefix
		}
		before := slices.IndexFunc(old, same)
		return before >= 0 && (before < was) != (slices.IndexFunc(next, same) < i)
	})
}

// lbHTTPUncovered is why clients of a named rule would meet a certificate that is not valid for its host, "" when none
// would. It asks only about rules this save adds, changes or reorders, and rules whose listener gets other certificates,
// so an expired certificate does not hold up a removal. certs are the certificates next names.
func lbHTTPUncovered(old, next pve.LBSpec, certs map[string]*lbCertificate, now time.Time) string {
	for i, l := range next.Listeners {
		was := lbListenerOn(old, l.Port, l.Protocol)
		for j, r := range l.Rules {
			ids, before := l.Certificates, was.Certificates
			if r.Action == "redirect_https" { // it leads to this host on the HTTPS listener
				ids, before = lbListenerOn(next, 443, "https").Certificates, lbListenerOn(old, 443, "https").Certificates
			} else if l.Protocol != "https" {
				continue
			}
			if r.Host == "" || (lbHTTPRuleStays(was.Rules, l.Rules, j) && slices.Equal(ids, before)) || lbHTTPHostCovered(r.Host, ids, certs, now) {
				continue
			}
			return fmt.Sprintf("Listener %d, rule %d: no certificate of its HTTPS listener is valid for the host now. Add one that is issued, in date and names the host", i+1, j+1)
		}
	}
	return ""
}

// lbTakesEdits reads the project again: a suspension or a delete can have begun after the request was let in.
func (h *Handler) lbTakesEdits(ctx context.Context, proj *Project) error {
	if h.svc == nil {
		return nil
	}
	cur, err := h.svc.GetProjectByID(ctx, proj.ID)
	if err != nil {
		return err
	}
	return refuseNewUsage(cur)
}
