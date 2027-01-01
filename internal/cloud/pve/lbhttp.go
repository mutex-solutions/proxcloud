package pve

import (
	"cmp"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
)

// LBHTTPRule matches all supplied conditions. Host is a lowercase DNS name compared to the request
// authority without its port, not SNI. Path and PathPrefix are mutually exclusive and match the raw,
// case-sensitive path without the query. A prefix matches whole segments, so /api does not match /apix.
type LBHTTPRule struct {
	Host       string `json:"host,omitempty"`
	Path       string `json:"path,omitempty"`
	PathPrefix string `json:"pathPrefix,omitempty"`
	Action     string `json:"action"`           // forward | redirect_https (308 to Host on port 443) | fixed
	Pool       string `json:"pool,omitempty"`   // forward only: an HTTP pool on this load balancer
	Status     int    `json:"status,omitempty"` // fixed only: 200, 403, 404 or 503
}

var lbHTTPPathRe = regexp.MustCompile(`^/[A-Za-z0-9._~/-]{0,199}$`)

// HasHTTPPolicy reports whether any listener has rules or any pool uses cookie persistence.
func (s LBSpec) HasHTTPPolicy() bool {
	return slices.ContainsFunc(s.Listeners, func(l LBListener) bool { return len(l.Rules) != 0 }) ||
		slices.ContainsFunc(s.Pools, func(p LBPool) bool {
			return p.SessionPersistence != nil && p.SessionPersistence.Type == LBCookiePersistence
		})
}

// CheckHTTPPolicy checks a defaulted request or a resolved spec without clearing platform fields or
// applying tenant limits to cluster balancers. Specs without rules or cookies keep their old behavior.
func (s LBSpec) CheckHTTPPolicy() string {
	if !s.HasHTTPPolicy() {
		return ""
	}
	pools := make(map[string]string, len(s.Pools))
	for i, p := range s.Pools {
		if !LBNameOK(p.Name) || pools[p.Name] != "" || !slices.Contains(lbPoolProtocols, p.Protocol) {
			return fmt.Sprintf("Pool %d needs a valid, unique name and a supported protocol", i+1)
		}
		pools[p.Name] = p.Protocol
	}
	https443 := slices.ContainsFunc(s.Listeners, func(l LBListener) bool { return l.Protocol == "https" && l.Port == 443 })
	for i, l := range s.Listeners {
		if need := lbPoolProtocolOf[l.Protocol]; need == "" || pools[l.Pool] != need {
			return fmt.Sprintf("Listener %d needs a compatible default pool on this load balancer", i+1)
		}
		if len(l.Rules) == 0 {
			continue
		}
		if pools[l.Pool] != "http" || len(l.Rules) > 16 {
			return fmt.Sprintf("Listener %d: only HTTP and HTTPS listeners take rules, at most 16 each", i+1)
		}
		seen := map[[3]string]bool{}
		for j, r := range l.Rules {
			if why := r.check(l.Protocol, https443, pools); why != "" {
				return fmt.Sprintf("Listener %d, rule %d: %s", i+1, j+1, why)
			}
			key := [3]string{r.Host, r.Path, r.PathPrefix}
			if seen[key] {
				return fmt.Sprintf("Listener %d, rule %d repeats an earlier rule's conditions", i+1, j+1)
			}
			seen[key] = true
		}
	}
	for i, p := range s.Pools {
		sp := p.SessionPersistence
		if why := sp.check(); why != "" {
			return fmt.Sprintf("Pool %d: %s", i+1, why)
		}
		if sp != nil && sp.Type == LBCookiePersistence && (p.Protocol != "http" || LBCookieScheme(s, p.Name) == "") {
			return fmt.Sprintf("Pool %d: cookies need an HTTP pool used by HTTP listeners only or HTTPS listeners only", i+1)
		}
	}
	return ""
}

func (r LBHTTPRule) check(protocol string, https443 bool, pools map[string]string) string {
	if r.Host != "" {
		_, ipErr := netip.ParseAddr(r.Host)
		if ipErr == nil || !ValidVMName(r.Host) || strings.ToLower(r.Host) != r.Host {
			return "host must be a lowercase DNS name without a wildcard, port or trailing dot"
		}
	}
	if r.Path != "" && r.PathPrefix != "" {
		return "use either path or pathPrefix, not both"
	}
	path := cmp.Or(r.Path, r.PathPrefix)
	if path == "" && r.Host == "" {
		return "give a host, path or pathPrefix"
	}
	if path != "" {
		if !lbHTTPPathRe.MatchString(path) || strings.Contains(path, "//") {
			return "use a path starting with /, at most 200 ASCII letters, digits or /._~- and no double slash"
		}
		for part := range strings.SplitSeq(path, "/") {
			if part == "." || part == ".." {
				return "a path cannot contain . or .. segments"
			}
		}
		if len(r.PathPrefix) > 1 && strings.HasSuffix(r.PathPrefix, "/") {
			return "only the root pathPrefix can end in /"
		}
	}
	switch r.Action {
	case "forward":
		if pools[r.Pool] != "http" || r.Status != 0 {
			return "forward takes only an HTTP pool on this load balancer"
		}
	case "redirect_https":
		if protocol != "http" || r.Host == "" || !https443 || r.Pool != "" || r.Status != 0 {
			return "redirect_https needs HTTP, a host, HTTPS on port 443 and no pool or status"
		}
	case "fixed":
		if r.Pool != "" || !slices.Contains([]int{200, 403, 404, 503}, r.Status) {
			return "fixed takes only a status of 200, 403, 404 or 503"
		}
	default:
		return "action must be forward, redirect_https or fixed"
	}
	return ""
}

// LBCookieScheme returns the common client scheme, or "" for an unused pool or mixed schemes.
func LBCookieScheme(s LBSpec, pool string) string {
	var scheme string
	for _, l := range s.Listeners {
		if l.Pool != pool && !slices.ContainsFunc(l.Rules, func(r LBHTTPRule) bool { return r.Action == "forward" && r.Pool == pool }) {
			continue
		}
		if scheme != "" && scheme != l.Protocol {
			return ""
		}
		scheme = l.Protocol
	}
	return scheme
}

// lbCookieSecure reports whether to set Secure for a checked cookie pool.
func lbCookieSecure(s LBSpec, pool string) bool { return LBCookieScheme(s, pool) == "https" }

// LBHTTPFits checks both the rendered HAProxy file and the form body GuestWriteFile sends to PVE.
func LBHTTPFits(config string) bool {
	return config != "" && len(config) <= LBMaxConfig && len(guestWriteForm(haproxyConfig+".new", config).Encode()) <= 64<<10
}
