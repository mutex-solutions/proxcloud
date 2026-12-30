package admin

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// A pass applies only to the configuration it checked. An ordinary provider
// save cannot move an open offer to another storage or connection.
func mediaCheckInputChanged(was, now pgdoc.M) bool {
	a, _ := was["config"].(map[string]any)
	b, _ := now["config"].(map[string]any)
	for _, key := range []string{"media", "apiUrl", "apiUrls", "caCert", "fingerprint", "insecureTls", "tokenId", "metadata", "isoStorage", "importStorage", "backupStorage"} {
		if !reflect.DeepEqual(a[key], b[key]) {
			return true
		}
	}
	return !reflect.DeepEqual(was["secret"], now["secret"])
}

// pveMediaChecks is side-effect free when probe is false, including preview
// connection tests with unsaved credentials and calls by read-only operators.
func pveMediaChecks(ctx context.Context, c *pve.Client, es *externalservice.ExternalService, probe bool) []PVECheck {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	store, err := es.PVEMediaStore()
	if err != nil {
		return []PVECheck{{ID: "media-store", Status: checkFail, Message: err.Error()}}
	}
	var checks []PVECheck
	add := func(id, problem, passed string) {
		status := checkOK
		if problem != "" {
			status, passed = checkFail, problem
		}
		checks = append(checks, PVECheck{ID: id, Status: status, Message: passed})
	}
	add("media-store", c.MediaStoreProblem(ctx, store), "The customer ISO storage has its own configured directory.")
	cfg := es.PVEConfig()
	var kube, seed *pve.Client
	if k := es.PVEMediaFenceConfig(); k.Secret != "" {
		kube, _ = pve.New(k)
	}
	if cfg.SeedInventoryTokenID != "" || cfg.SeedInventorySecret != "" {
		cfg.TokenID, cfg.Secret = cfg.SeedInventoryTokenID, cfg.SeedInventorySecret
		if cfg.TokenID != "" && cfg.Secret != "" {
			seed, _ = pve.New(cfg)
		}
		if seed == nil {
			add("media-seed-token", "A configured seed inventory token could not be checked.", "")
		}
	}
	if err := c.MediaStorePrivileges(ctx, store, kube, seed); err != nil {
		add("media-privileges", err.Error(), "")
	} else {
		add("media-privileges", "", "The portal can manage this store and the checked Kubernetes and seed tokens cannot see it.")
	}
	nodes, err := c.MediaNodes(ctx, store)
	if err != nil {
		add("media-nodes", "Could not list Proxmox nodes.", "")
		return checks
	}
	var qualified, excluded []string
	for _, n := range nodes {
		if n.Problem != "" {
			excluded = append(excluded, fmt.Sprintf("%s: %s", n.Node, n.Problem))
		} else {
			qualified = append(qualified, n.Node)
		}
	}
	if len(qualified) == 0 {
		add("media-nodes", "No node qualifies for customer ISOs. "+strings.Join(excluded, "; "), "")
	} else {
		add("media-nodes", "", "Qualified nodes: "+strings.Join(qualified, ", ")+". "+strings.Join(excluded, "; "))
	}
	if probe && !slices.ContainsFunc(checks, func(c PVECheck) bool { return c.Status == checkFail }) {
		if err := c.ProbeMediaStore(ctx, qualified[0], store); err != nil {
			add("media-probe", err.Error(), "")
		} else {
			add("media-probe", "", "A synthetic ISO was uploaded, listed at its expected size and deleted.")
		}
	}
	return checks
}
