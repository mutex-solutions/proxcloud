package metal

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

// GPUInventory is a complete snapshot that the operator recorded. For a machine without cards the machine job records it.
// An explicit empty cards array is a CPU-only attestation; null is unknown.
type GPUInventory struct {
	Identity         Identity                 `json:"identity"`
	Platform         GPUPlatform              `json:"platform"`
	Cards            []GPUCard                `json:"cards"`
	BIOSInterface    string                   `json:"bios_interface"`
	RegistryRef      string                   `json:"registry_ref,omitempty"`
	NoPendingChanges *bool                    `json:"no_pending_changes"`
	Attributes       map[string]BIOSAttribute `json:"attributes,omitempty"`
	EvidenceRef      string                   `json:"evidence_ref"`
}

type GPUPlatform struct {
	Manufacturer  string `json:"manufacturer"`
	Model         string `json:"model"`
	BIOSVersion   string `json:"bios_version"`
	BMCVersion    string `json:"bmc_version"`
	CPUGeneration string `json:"cpu_generation"`
	Sockets       int    `json:"sockets"`
}

type GPUCard struct {
	Serial   string `json:"serial"`
	Model    string `json:"model"`
	PCIID    string `json:"pci_id"`
	Bus      string `json:"bus"`
	NUMA     *int   `json:"numa"`
	Firmware string `json:"firmware"`
}

type BIOSAttribute struct {
	Current string   `json:"current"`
	Pending string   `json:"pending,omitempty"`
	Allowed []string `json:"allowed"`
}

type GPUProfile struct {
	Name           string            `json:"name"`
	Version        int               `json:"version"`
	Role           string            `json:"role"`
	Platform       GPUPlatform       `json:"platform"`
	CardModel      string            `json:"card_model"`
	CardCount      int               `json:"card_count"`
	PCIID          string            `json:"pci_id"`
	Firmware       string            `json:"firmware"`
	LinkGeneration int               `json:"link_generation"`
	LinkWidth      int               `json:"link_width"`
	FabricRequired *bool             `json:"fabric_required"`
	Settings       map[string]string `json:"settings"`
	BaselineRef    string            `json:"baseline_ref"`
	RecoveryRef    string            `json:"recovery_ref"`
}

type CardCheck struct {
	Serial           string `json:"serial"`
	Bus              string `json:"bus"`
	LoadedGeneration int    `json:"loaded_generation"`
	LoadedWidth      int    `json:"loaded_width"`
	Diagnostics      string `json:"diagnostics"` // passed, failed, skipped
	Throttling       string `json:"throttling"`  // none, present, unknown
	Fabric           string `json:"fabric"`      // registered, failed, not_applicable
	EvidenceRef      string `json:"evidence_ref"`
}

type ProfileCheck struct {
	Name         string      `json:"name"`
	Version      int         `json:"version"`
	Role         string      `json:"role"`
	InventoryRef string      `json:"inventory_ref"`
	EvidenceRef  string      `json:"evidence_ref"`
	Cards        []CardCheck `json:"cards"`
}

type AttributeComparison struct {
	Current string `json:"current"`
	Pending string `json:"pending,omitempty"`
	Profile string `json:"profile"`
}
type ProfileResult struct {
	Outcome    string                         `json:"outcome"`
	Cards      map[string]string              `json:"cards,omitempty"`
	Attributes map[string]AttributeComparison `json:"attributes,omitempty"`
}

const cardMatches = "evidence_matches"

// unhealthy names what speaks against handing the cards over, or "". BIOS values that differ are tuning, not a fault.
func (r ProfileResult) unhealthy() string {
	if len(r.Cards) == 0 {
		return r.Outcome
	}
	var bad []string
	for _, serial := range slices.Sorted(maps.Keys(r.Cards)) {
		if r.Cards[serial] != cardMatches {
			bad = append(bad, serial+": "+r.Cards[serial])
		}
	}
	return strings.Join(bad[:min(len(bad), 8)], ", ")
}

type GPURecord[T any] struct {
	Data       T         `json:"data"`
	RecordedAt time.Time `json:"recorded_at"`
	RecordedBy string    `json:"recorded_by"`
}
type ProfileComparison struct {
	MachineID string        `json:"machine_id"`
	Check     ProfileCheck  `json:"check"`
	Result    ProfileResult `json:"result"`
}

var pciID = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{4}$`)
var pciBus = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{2}:[01][0-9a-f]\.[0-7]$`)

func idsValid(values ...string) bool {
	for _, v := range values {
		if !validID(v) {
			return false
		}
	}
	return true
}

// valid lets a machine without cards leave out what the agent does not report: nothing depends on it there.
func (p GPUPlatform) valid(cards int) bool {
	for _, optional := range []string{p.BMCVersion, p.CPUGeneration} {
		if !validID(optional) && (cards > 0 || optional != "") {
			return false
		}
	}
	return idsValid(p.Manufacturer, p.Model, p.BIOSVersion) && p.Sockets >= 1 && p.Sockets <= 16
}
func finite(v string, allowed ...string) bool { return slices.Contains(allowed, v) }

// cpuOnly is the role of a profile for machines without cards.
const cpuOnly = "cpu_only"

func roleOK(v string) bool {
	return finite(v, "single_node_inference", "multi_node_training", "gpu_storage", cpuOnly)
}
func widthOK(w int) bool { return w == 1 || w == 2 || w == 4 || w == 8 || w == 16 || w == 32 }

func (i *GPUInventory) canonical() error {
	id, err := i.Identity.canonical()
	if err != nil {
		return err
	}
	i.Identity = id
	if !validID(i.EvidenceRef) || !i.Platform.valid(len(i.Cards)) || i.Cards == nil || len(i.Cards) > 64 || len(i.Attributes) > 64 || !finite(i.BIOSInterface, "redfish", "ipmi", "none", "unknown") || i.RegistryRef != "" && !validID(i.RegistryRef) {
		return ErrInvalid
	}
	seen, bus := map[string]bool{}, map[string]bool{}
	for _, c := range i.Cards {
		if !idsValid(c.Serial, c.Model, c.Firmware) || !pciID.MatchString(c.PCIID) || !pciBus.MatchString(c.Bus) || c.NUMA == nil || *c.NUMA < 0 || *c.NUMA > 255 || seen[c.Serial] || bus[c.Bus] {
			return ErrInvalid
		}
		seen[c.Serial], bus[c.Bus] = true, true
	}
	slices.SortFunc(i.Cards, func(a, b GPUCard) int { return strings.Compare(a.Serial, b.Serial) })
	if len(i.Attributes) == 0 {
		i.Attributes = nil
	}
	for key, a := range i.Attributes {
		if !idsValid(key, a.Current) || a.Pending != "" && !validID(a.Pending) || len(a.Allowed) == 0 || len(a.Allowed) > 64 || !slices.Contains(a.Allowed, a.Current) || !idsValid(a.Allowed...) {
			return ErrInvalid
		}
		slices.Sort(a.Allowed)
		if len(slices.Compact(slices.Clone(a.Allowed))) != len(a.Allowed) {
			return ErrInvalid
		}
	}
	return nil
}

func (p GPUProfile) valid() bool {
	for k, v := range p.Settings {
		// Makers use spaces, slashes and brackets in values.
		if !validID(k) || v == "" || len(v) > 256 || strings.ContainsFunc(v, func(c rune) bool { return !unicode.IsPrint(c) }) {
			return false
		}
	}
	cards := idsValid(p.CardModel, p.Firmware) && p.CardCount >= 1 && p.CardCount <= 64 && pciID.MatchString(p.PCIID) && p.LinkGeneration >= 1 && p.LinkGeneration <= 7 && widthOK(p.LinkWidth)
	if p.Role == cpuOnly {
		cards = p.CardModel == "" && p.Firmware == "" && p.CardCount == 0 && p.PCIID == "" && p.LinkGeneration == 0 && p.LinkWidth == 0 && p.FabricRequired != nil && !*p.FabricRequired
	}
	return cards && idsValid(p.Name, p.BaselineRef, p.RecoveryRef) && p.Version > 0 && p.Version <= 2147483647 && roleOK(p.Role) && p.Platform.valid(p.CardCount) && p.FabricRequired != nil && len(p.Settings) > 0 && len(p.Settings) <= 512
}

// fits says that every card is the one the profile was made for.
func (p GPUProfile) fits(cards []GPUCard) bool {
	return len(cards) == p.CardCount && !slices.ContainsFunc(cards, func(c GPUCard) bool {
		return c.Model != p.CardModel || c.Firmware != p.Firmware || c.PCIID != p.PCIID
	})
}

func (q *ProfileCheck) canonical() error {
	if !idsValid(q.Name, q.InventoryRef, q.EvidenceRef) || q.Version < 1 || q.Version > 2147483647 || !roleOK(q.Role) || len(q.Cards) > 64 || q.Cards == nil {
		return ErrInvalid
	}
	seen, buses, refs := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, c := range q.Cards {
		if !idsValid(c.Serial, c.EvidenceRef) || !pciBus.MatchString(c.Bus) || seen[c.Serial] || buses[c.Bus] || refs[c.EvidenceRef] || c.LoadedGeneration < 0 || c.LoadedGeneration > 7 || c.LoadedWidth != 0 && !widthOK(c.LoadedWidth) || !finite(c.Diagnostics, "passed", "failed", "skipped") || !finite(c.Throttling, "none", "present", "unknown") || !finite(c.Fabric, "registered", "failed", "not_applicable") {
			return ErrInvalid
		}
		seen[c.Serial], buses[c.Bus], refs[c.EvidenceRef] = true, true, true
	}
	slices.SortFunc(q.Cards, func(a, b CardCheck) int { return strings.Compare(a.Serial, b.Serial) })
	return nil
}

// compareProfile never recommends a write or qualifies a rental. Profiles are
// explicitly named; no wildcard, nearest match, implicit value or factory reset.
func compareProfile(i GPUInventory, p GPUProfile, q ProfileCheck) ProfileResult {
	r := ProfileResult{Outcome: "platform_mismatch"}
	if p.Platform != i.Platform || p.Role != q.Role || len(i.Cards) != p.CardCount {
		return r
	}
	if !p.fits(i.Cards) {
		r.Outcome = "card_model_or_firmware_mismatch"
		return r
	}
	// The cards are judged also when the BIOS cannot be compared.
	checks := map[string]CardCheck{}
	for _, c := range q.Cards {
		checks[c.Serial] = c
	}
	r.Cards = map[string]string{}
	bad := false
	for _, card := range i.Cards {
		c, ok := checks[card.Serial]
		reason := cardMatches
		switch {
		case !ok || c.Bus != card.Bus:
			reason = "missing_or_wrong_card"
		case c.LoadedGeneration != p.LinkGeneration || c.LoadedWidth != p.LinkWidth:
			reason = "link_mismatch"
		case c.Diagnostics != "passed" || c.Throttling != "none":
			reason = "diagnostics_or_throttle"
		case *p.FabricRequired && c.Fabric != "registered" || !*p.FabricRequired && c.Fabric != "not_applicable":
			reason = "fabric_mismatch"
		}
		r.Cards[card.Serial] = reason
		bad = bad || reason != cardMatches
	}
	for serial := range checks {
		if _, ok := r.Cards[serial]; !ok {
			r.Cards[serial], bad = "missing_or_wrong_card", true
		}
	}
	if i.BIOSInterface != "redfish" || i.RegistryRef == "" {
		r.Outcome = "registry_unavailable"
		return r
	}
	if i.NoPendingChanges == nil || !*i.NoPendingChanges {
		r.Outcome = "pending_or_unknown"
		return r
	}
	for _, a := range i.Attributes {
		if a.Pending != "" {
			r.Outcome = "pending_or_unknown"
			return r
		}
	}
	r.Attributes = map[string]AttributeComparison{}
	different := false
	for k, v := range p.Settings {
		a, ok := i.Attributes[k]
		if !ok || !slices.Contains(a.Allowed, v) {
			r.Outcome, r.Attributes = "registry_mismatch", nil
			return r
		}
		r.Attributes[k] = AttributeComparison{a.Current, a.Pending, v}
		different = different || a.Current != v
	}
	switch {
	case bad:
		r.Outcome = "card_evidence_incomplete"
	case different:
		r.Outcome = "settings_differ"
	default:
		r.Outcome = "profile_evidence_matches"
	}
	return r
}
