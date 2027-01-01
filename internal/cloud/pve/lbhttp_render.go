package pve

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"strings"
)

func lbHTTPRenderOK(s LBSpec) bool {
	if !s.HasHTTPPolicy() {
		return true
	}
	if s.CheckHTTPPolicy() != "" {
		return false
	}
	// A resolved policy must not silently lose rules to an invalid or ambiguous frontend.
	seen := map[string]bool{}
	for _, l := range s.Listeners {
		if l.Protocol == "udp" {
			continue
		}
		name, _, ok := lbFrontend(l)
		if !ok || l.Port < 1 || l.Port > 65535 || seen[name] {
			return false
		}
		seen[name] = true
	}
	return true
}

// lbRenderHTTPRules uses only checked literals. Terminal actions run in separate backends: frontend request
// actions would run before every use_backend, regardless of their order in the config.
func lbRenderHTTPRules(front, terminal *strings.Builder, name string, rules []LBHTTPRule, idx map[string]int, backends []string) {
	front.WriteString("  http-request deny deny_status 400 if { req.fhdr_cnt(host) gt 1 }\n")
	for i, r := range rules {
		var conditions []string
		if r.Host != "" {
			host := fmt.Sprintf("h%d", i)
			fmt.Fprintf(front, "  acl %s req.fhdr(host),host_only -m str -i -- %s\n", host, r.Host)
			conditions = append(conditions, host)
		}
		if path := cmp.Or(r.Path, r.PathPrefix); path != "" {
			acl := fmt.Sprintf("p%d", i)
			if r.PathPrefix != "/" {
				fmt.Fprintf(front, "  acl %s path -m str -- %s\n", acl, path)
			}
			if r.PathPrefix != "" {
				// Multiple definitions of the same ACL are ORed; /api matches /api and /api/..., not /apix.
				fmt.Fprintf(front, "  acl %s path_beg -- %s/\n", acl, strings.TrimSuffix(path, "/"))
			}
			conditions = append(conditions, acl)
		}
		var backend string
		if r.Action == "forward" {
			backend = backends[idx[r.Pool]]
		} else {
			backend = fmt.Sprintf("r-%s-%d", name, i)
			fmt.Fprintf(terminal, "\nbackend %s\n  mode http\n", backend)
			switch r.Action {
			case "redirect_https":
				fmt.Fprintf(terminal, "  http-request redirect prefix https://%s code 308 if { path_beg -- / }\n", r.Host)
			case "fixed":
				body := map[int]string{200: "OK", 403: "Forbidden", 404: "NotFound", 503: "Maintenance"}[r.Status]
				fmt.Fprintf(terminal, "  http-request return status %d content-type text/plain string %s\n", r.Status, body)
			}
		}
		fmt.Fprintf(front, "  use_backend %s if %s\n", backend, strings.Join(conditions, " "))
	}
}

func lbRenderCookie(b *strings.Builder, p LBPool, secure bool) {
	fmt.Fprintf(b, "  cookie PCLB_%s insert indirect nocache httponly maxidle %ds", p.Name, cmp.Or(p.SessionPersistence.Timeout, lbPersistenceTimeout))
	if secure {
		b.WriteString(" secure")
	}
	b.WriteByte('\n')
}

func lbServerCookie(backend, server, stamp string) string {
	sum := sha256.Sum256([]byte(backend + "\x00" + server + "\x00" + stamp))
	return fmt.Sprintf("%x", sum[:8])
}
