package project

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

func (lb *loadBalancer) tenantHTTPPolicy() bool {
	return lb.Cluster == nil && lb.HasHTTPPolicy()
}

// mayServeHTTPPolicy stays true after the last rule or cookie left the row, until every appliance has taken the
// configuration without it (HTTPPolicyServed). The removal is delivered with the same care as the policy was.
func (lb *loadBalancer) mayServeHTTPPolicy() bool {
	return lb.Cluster == nil && (lb.HTTPPolicyServed || lb.HasHTTPPolicy())
}

// Check the stored policy before starting an appliance. Validate would erase
// the member stamps and certificate files that belong to the platform.
func (lb *loadBalancer) validHTTPPolicy() bool {
	if lb.Cluster == nil && lb.CheckHTTPPolicy() != "" {
		lb.Status, lb.StatusMessage = lbStatusError, "The HTTP policy is invalid. Check the listener rules and cookie settings, then save again."
		return false
	}
	return true
}

// Only the render after resolving members and certificates has the wire size.
// An empty render is a refusal, not an idle configuration to hash or send.
func (lb *loadBalancer) httpConfigFits(config string) bool {
	if !lb.tenantHTTPPolicy() || pve.LBHTTPFits(config) {
		return true
	}
	lb.Status, lb.StatusMessage = lbStatusError, "The HTTP configuration is too large. Reduce the number of rules or pool members and save again."
	if config == "" {
		lb.StatusMessage = "The HTTP configuration is invalid. Check the listeners and pools, then save again."
	}
	return false
}

// Match the TLS frontends omitted by HAProxy while all their certificates
// are pending, with HTTP rules or without. Keep the desired listeners intact
// for the next delivery.
func (lb *loadBalancer) listenerRules(vips []string) []pve.FirewallRule {
	listeners := lb.Listeners
	if lb.Cluster == nil && lb.HasTLS() {
		listeners = slices.DeleteFunc(slices.Clone(listeners), func(l pve.LBListener) bool {
			return (l.Protocol == "https" || l.Protocol == "tls") && len(l.CertFiles) == 0
		})
	}
	return pve.LBListenerRules(listeners, vips)
}

// Guest diagnostics can quote configuration or certificate material. Keep
// only the retry class or provider status, never the original error chain.
func (lb *loadBalancer) applianceErr(err error) error {
	if err == nil || !lb.mayServeHTTPPolicy() {
		return err
	}
	for _, safe := range []error{pve.ErrLBPackageBusy, pve.ErrLBPackageDNS, pve.ErrLBInstalling, pve.ErrLBNotReady, context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, safe) {
			return safe
		}
	}
	var answer *pve.APIError
	if errors.As(err, &answer) {
		return &pve.APIError{Status: answer.Status, Message: http.StatusText(answer.Status)}
	}
	return errors.New("The load balancer appliance could not complete the operation. Ask the operator to check its services and permissions.")
}

func (lb *loadBalancer) applianceDetail(text, fallback string) string {
	if text != "" && lb.mayServeHTTPPolicy() {
		return fallback
	}
	return text
}
