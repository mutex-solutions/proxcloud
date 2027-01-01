package externalservice

import "slices"

// OfferKubernetesGPUs covers new GPU node groups and increases in their count or maximum.
const OfferKubernetesGPUs = "kubernetes-gpu"

// OfferLBHTTP covers host and path rules and cookie sessions on tenant load balancers. config.lbHttpRouting opens it:
// true is offered, false was offered and is closed again, and a provider without the key never had it.
const OfferLBHTTP = "load-balancer-http"

// Offered is only for new customer resources. In particular it has no bearing on
// ServiceEnabledInRegion (inventory and metering) or the function scaler.
func (e *ExternalService) Offered(service string) bool {
	if service == "server-import" {
		// An operator's tools ISO is not consent to take customer disks.
		migration, _ := e.Config["migration"].(map[string]any)
		return migration["customerFiles"] == true
	}
	if service == OfferServerMedia {
		media, _ := e.Config["media"].(map[string]any)
		_, err := e.PVEMediaStore()
		return err == nil && media["offered"] == true
	}
	if service == OfferLBHTTP { // opt-in: notOffered would leave it on by default
		return e.IsProxmox() && e.Config["lbHttpRouting"] == true
	}
	return !slices.Contains(e.NotOffered(), service)
}

func (e *ExternalService) NotOffered() []string {
	if names, ok := e.Config["notOffered"].([]string); ok {
		return names
	}
	return strList(e.Config["notOffered"])
}

// CanSetOffer limits the operator's switch to the products of this provider.
func (e *ExternalService) CanSetOffer(service string) bool {
	switch service {
	case "compute", "volume", "load-balancer", "server-import", OfferServerMedia, OfferLBHTTP:
		return e.IsProxmox()
	case "kubernetes", OfferKubernetesGPUs:
		return e.IsKamaji()
	case "database":
		return e.IsDbaas()
	case "object-store":
		return e.IsObjectStore()
	case "sandbox", "functions":
		return e.IsSandbox()
	case "shares":
		return e.IsTrueNAS()
	case "dns":
		return e.ServesDNS()
	case "registry":
		return e.IsRegistry()
	}
	return false
}
