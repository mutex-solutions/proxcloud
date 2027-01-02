package project

import (
	"context"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/acme"
	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/pkg/safeurl"
)

const (
	vpnOwnName    = "Sign-in with an external provider needs a hostname of your own, which you register there. Turn off the cloud name."
	vpnIssuerAway = "The provider's host name has no public IPv4 address. The VPN's server can only reach a provider on the Internet."
)

// vpnExternalSignIn: people sign in at a provider where the customer registers the callback address.
func vpnExternalSignIn(app string, values map[string]any) bool {
	signIn := strAny(values["signIn"])
	return app == "vpn-headscale" && signIn != "" && signIn != "none"
}

// vpnSignInProblems checks what the form cannot say of one field alone. It asks nobody: vpnIssuerUnreachable asks the DNS,
// and where a provider's own documents lead is a matter of the server's firewall (apps/vpn-headscale/server/vpn-auth).
func vpnSignInProblems(values map[string]any) []apps.Problem {
	var problems []apps.Problem
	add := func(field, message string) { problems = append(problems, apps.Problem{Field: field, Message: message}) }
	people := strAny(values["people"])
	switch strAny(values["signIn"]) {
	case "microsoft":
		if strAny(values["who"]) == "domain" {
			add("who", "Microsoft sign-in needs a list of people: a domain does not prove who owns an address.")
		}
		if strings.Contains(strings.ToLower(people), "#ext#") {
			add("people", "List members of your tenant by their user principal name. Guests cannot join.")
		}
	case "oidc":
		if s := strAny(values["issuer"]); s != "" && vpnIssuerHost(s, strAny(values["hostname"])) == "" {
			add("issuer", "Enter the provider's public HTTPS address, with a domain name, port 443 and no query.")
		}
	}
	if strings.Count(people, ",") >= 200 || len(people) > 16<<10 {
		add("people", "List at most 200 people.")
	}
	return problems
}

// vpnIssuerHost is the host name of an issuer, "" when the address is not one to accept.
func vpnIssuerHost(s, own string) string {
	u, err := url.Parse(s)
	if err != nil || len(s) > 512 || u.Scheme != "https" || u.User != nil || u.Port() != "" && u.Port() != "443" ||
		strings.ContainsAny(s, "?# ") {
		return ""
	}
	// Refuses addresses and names without a public suffix.
	names, _, err := acme.CleanNames([]string{u.Hostname()})
	if err != nil || strings.ContainsAny(names[0], "*_") || names[0] == own {
		return ""
	}
	return names[0]
}

// vpnIssuerUnreachable: the public DNS answers and has no public IPv4 address for the issuer, so the server's firewall
// would keep the sign-in service from it. A name that only a company's own DNS knows is such a one too. Without any
// answer nothing is refused: the firewall stands either way.
func (h *Handler) vpnIssuerUnreachable(ctx context.Context, projectID, app string, values map[string]any) bool {
	if app != "vpn-headscale" || strAny(values["signIn"]) != "oidc" {
		return false
	}
	host := vpnIssuerHost(strAny(values["issuer"]), strAny(values["hostname"]))
	if host == "" {
		return false
	}
	resolvers, err := h.mailResolvers(ctx, projectID)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	found, err := dnsnames.Resolve(ctx, resolvers, host, "A")
	return err == nil && !slices.ContainsFunc(found, func(s string) bool {
		ip, err := netip.ParseAddr(s)
		return err == nil && !safeurl.Blocked(ip)
	})
}

// vpnHeadscaleView is what only the self-hosted way adds to vpnView. hideLinks stands until the public DNS leads to this
// server and nowhere else: behind another address somebody else's sign-in page could wait. A missing access rule hides
// nothing, it is put right in the dashboard.
func (h *Handler) vpnHeadscaleView(ctx context.Context, row *cloud.CloudResource, a *appRow, in *appInstance) (policy []vpnRoutePolicy, hideLinks bool) {
	if !a.Installed || len(a.Roles) != 1 {
		return nil, true
	}
	known := map[string]string{}
	if a.Status == "RUNNING" && in.Run.JobID == "" {
		known = h.vpnPolicy(ctx, row, a)
	}
	if a.VPN != nil {
		for _, cidr := range a.VPN.AppliedCIDRs {
			state := known[cidr]
			if state == "" {
				state = "unknown"
			}
			policy = append(policy, vpnRoutePolicy{CIDR: cidr, State: state})
		}
	}
	return policy, !h.vpnNameLeadsHere(ctx, row.ProjectID, strAny(a.Values["hostname"]), a.Roles[0].PublicIP)
}

// vpnPolicy asks the server under the app's lock, so that no run starts meanwhile and a suspension waits for the answer
// (WaitForApps). What the caller read may be over by then, so the app and its project are read again. Whatever is in the
// way leaves the states unknown.
func (h *Handler) vpnPolicy(ctx context.Context, row *cloud.CloudResource, a *appRow) map[string]string {
	known := map[string]string{}
	ctx, release, held, err := h.appLock(ctx, a.ID, 0)
	if err != nil || !held {
		return known
	}
	defer release()
	row, live, in, err := h.appRead(ctx, row.ProjectID, row.ID)
	if err != nil || live.ID != a.ID || !live.Installed || live.Status != "RUNNING" || in.Run.JobID != "" || len(live.Roles) != 1 {
		return known
	}
	if p, err := h.lbEnabledProject(ctx, &Project{ID: row.ProjectID}); err != nil || p == nil {
		return known
	}
	es, err := h.esSvc.Get(ctx, row.ServiceID)
	if err != nil {
		return known
	}
	ps, err := h.pveFor(es)
	if err != nil || ps == nil {
		return known
	}
	r := live.Roles[0]
	rules, err := ps.AppVPNPolicy(ctx, pve.AppGuest{ProjectID: row.ProjectID, ServerID: r.ServerID, UUID: r.UUID})
	if err != nil {
		return known
	}
	for _, rule := range rules {
		known[rule.CIDR] = rule.State
	}
	return known
}

// vpnNameLeadsHere: every resolver that answers names this address alone, and no IPv6 address, which the server has not.
func (h *Handler) vpnNameLeadsHere(ctx context.Context, projectID, name, ip string) bool {
	if name == "" || ip == "" {
		return false
	}
	resolvers, err := h.mailResolvers(ctx, projectID)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	v4, err := dnsnames.Resolve(ctx, resolvers, name, "A")
	if err != nil || !slices.Equal(v4, []string{ip}) {
		return false
	}
	v6, err := dnsnames.Resolve(ctx, resolvers, name, "AAAA")
	return err == nil && len(v6) == 0
}
