package pve

// nvidia.go: which cards go with the image that has the NVIDIA driver inside (images/README.md, "The NVIDIA driver").

import (
	"cmp"
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The slugs one by one: an operator's own "ubuntu-2204-nvidia" has a driver that nothing is known of here.
var nvidiaImage = regexp.MustCompile(`^ubuntu-(2404|2604)-nvidia$`)

// NvidiaImage reports a catalog slug of images/build.py with the NVIDIA driver inside ("ubuntu-2604-nvidia").
func NvidiaImage(slug string) bool { return nvidiaImage.MatchString(slug) }

// firstTuring is the PCI device id from which on the image's driver supports a card: its open module knows no card with a
// lower id, and every card with a higher one.
const firstTuring = 0x1e02

// geForce is the word in a card's name that says NVIDIA's rule for GeForce software is about it (its licence, clause 2.8,
// names both).
var geForce = regexp.MustCompile(`(?i)\b(geforce|titan)\b`)

// DriverCards are the cards behind some mappings as the NVIDIA driver image sees them. A card is named "node address (mapping)".
type DriverCards struct {
	Unsupported []string // older than Turing, or not of NVIDIA
	GeForce     []string // by the name its node has for it; a card without a name is one too
	Other       []string
	Silent      []string // the nodes that did not answer: their cards are in Unsupported, or nowhere
	// Unknown are the mappings without an entry, on node if one is named: Proxmox leaves one that the token has no right on
	// out of its list, without an error.
	Unknown []string
}

// GPUMappings are the mappings of a server's GPUs.
func GPUMappings(cfg VMConfig, aliasOf GPUAliasFunc) []string {
	var out []string
	for _, d := range gpuDevs(cfg, aliasOf) {
		if d.mapping != "" {
			out = append(out, d.mapping)
		}
	}
	return out
}

// DriverCards sorts the cards of the mappings, those on node alone if one is named. Their names are asked for only with
// names: one read per node, for at most gpuReadTimeout.
func (s *Service) DriverCards(ctx context.Context, mappingIDs []string, node string, names bool) (DriverCards, error) {
	var out DriverCards
	maps, err := s.C.ListPCIMappings(ctx)
	if err != nil {
		return out, err
	}
	known := map[string]map[string]string{} // node → address → name, nil = it did not answer
	seen := map[string]bool{}
	for _, m := range maps {
		if !slices.Contains(mappingIDs, m.ID) {
			continue
		}
		for _, entry := range m.Map {
			g := slotOf(m.ID, "", entry)
			if g.Node == "" || node != "" && g.Node != node {
				continue
			}
			seen[m.ID] = true
			card := g.Node + " " + strings.Join(g.Addrs, ";") + " (" + m.ID + ")"
			if !driverSupports(entry) {
				out.Unsupported = append(out.Unsupported, card)
				continue
			}
			if !names {
				continue
			}
			byAddr, asked := known[g.Node]
			if !asked {
				if byAddr, err = s.pciNames(ctx, g.Node); err != nil {
					return out, err
				}
				if known[g.Node] = byAddr; byAddr == nil {
					out.Silent = append(out.Silent, g.Node)
				}
			}
			switch {
			case byAddr == nil:
			case len(g.Addrs) == 0 || slices.ContainsFunc(g.Addrs, func(a string) bool { return byAddr[a] == "" || geForce.MatchString(byAddr[a]) }):
				out.GeForce = append(out.GeForce, card)
			default:
				out.Other = append(out.Other, card)
			}
		}
	}
	for _, id := range mappingIDs {
		if !seen[id] {
			out.Unknown = append(out.Unknown, id)
		}
	}
	return out, nil
}

// driverSupports reads the id of a mapping entry ("10de:2204"). An entry without a readable one is not refused for its age.
func driverSupports(entry string) bool {
	for _, kv := range splitCommaKV(entry) {
		if kv[0] != "id" {
			continue
		}
		vendor, device, _ := strings.Cut(strings.ToLower(kv[1]), ":")
		id, err := strconv.ParseUint(device, 16, 32)
		return err != nil || vendor == "10de" && id >= firstTuring
	}
	return true
}

// pciNames are the names of a node's PCI devices by address, nil when the node does not answer.
func (s *Service) pciNames(ctx context.Context, node string) (map[string]string, error) {
	read, cancel := context.WithTimeout(ctx, gpuReadTimeout)
	defer cancel()
	rows, err := s.C.NodeHardwarePCI(read, node)
	if IsNodeUnreachable(err) || err != nil && read.Err() != nil && ctx.Err() == nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for _, r := range rows {
		id, _ := r["id"].(string)
		name, _ := r["device_name"].(string)
		for _, a := range pciAddrs(id) {
			out[a] = cmp.Or(name, out[a])
		}
	}
	return out, nil
}
