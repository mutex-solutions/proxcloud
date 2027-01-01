package pve

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"
)

// SpeedLookup answers the wanted speed in Mbps (0 = no limit); nil = not managed.
type SpeedLookup func(projectID string, vmid int, vmUUID, tags string) *int

func (s *Service) speeds(ctx context.Context) (SpeedLookup, error) {
	if s.NetworkSpeeds == nil {
		return nil, nil
	}
	return s.NetworkSpeeds(ctx)
}

// Proxmox multiplies rate by 1024*1024 bytes/s. The catalog uses decimal megabits.
const mibPerMbps = 125000.0 / 1048576

func rateOf(mbps int) string {
	if mbps == 0 {
		return ""
	}
	rate := strconv.FormatFloat(float64(mbps)*mibPerMbps, 'f', 6, 64)
	return strings.TrimSuffix(strings.TrimRight(rate, "0"), ".")
}

func nicRate(val string) (string, bool) {
	for part := range strings.SplitSeq(val, ",") {
		if rate, ok := strings.CutPrefix(part, "rate="); ok {
			return rate, true
		}
	}
	return "", false
}

func nicWithRate(val, rate string) string {
	parts := strings.Split(val, ",")
	for i, part := range parts {
		if strings.HasPrefix(part, "rate=") {
			if rate == "" {
				return strings.Join(append(parts[:i], parts[i+1:]...), ",")
			}
			parts[i] = "rate=" + rate
			return strings.Join(parts, ",")
		}
	}
	if rate == "" {
		return val
	}
	return val + ",rate=" + rate
}

// nicMbps returns -1 when the rate is not a whole Mbps. Check the candidate in
// native units: rounding alone would accept e.g. 0.05 MiB/s as unlimited.
func nicMbps(val string) int {
	raw, ok := nicRate(val)
	if !ok {
		return 0
	}
	rate, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return -1
	}
	if rate == 0 {
		return 0
	}
	mbps := int(math.Round(rate / mibPerMbps))
	if mbps > 0 && math.Abs(rate-float64(mbps)*mibPerMbps) <= 0.000001 {
		return mbps
	}
	return -1
}

func observedSpeed(cfg VMConfig) string {
	keys := nicKeys(cfg)
	if len(keys) == 0 {
		return "none"
	}
	var observed int
	for i, key := range keys {
		mbps := nicMbps(cfg.Str(key))
		if mbps < 0 || i > 0 && mbps != observed {
			return "mixed"
		}
		observed = mbps
	}
	return strconv.Itoa(observed)
}

var errCardUnsupported = errors.New("pve: cannot change the rate of a network card without a bridge and MAC address")

func speedParams(cfg VMConfig, mbps int) (map[string]string, error) {
	params := map[string]string{}
	for _, key := range nicKeys(cfg) {
		val := cfg.Str(key)
		if nicMbps(val) == mbps {
			continue
		}
		// Without a bridge Proxmox unplugs the card; without a MAC it generates a new one.
		if nicBridge(val) == "" || nicMAC(val) == "" {
			return nil, errCardUnsupported
		}
		params[key] = nicWithRate(val, rateOf(mbps))
	}
	return params, nil
}

// newServerNIC uses only the requested tags: the new VM has no identity yet.
func (s *Service) newServerNIC(ctx context.Context, req CreateServerReq, model string) (string, error) {
	lookup, err := s.speeds(ctx)
	if err != nil {
		return "", err
	}
	val := model + ",bridge=" + req.Bridge + ",firewall=1"
	if lookup != nil {
		if speed := lookup(req.ProjectID, 0, "", req.vmTags()); speed != nil && *speed > 0 {
			val = nicWithRate(val, rateOf(*speed))
		}
	}
	return val, nil
}

// NewNIC applies the server's speed to a new card before its address or filter is allocated.
func (s *Service) NewNIC(ctx context.Context, projectID, node string, vmid int, val string) (string, error) {
	lookup, err := s.speeds(ctx)
	if err != nil || lookup == nil {
		return val, err
	}
	cfg, err := s.C.GetVMConfigCurrent(ctx, node, vmid)
	if err != nil {
		return "", err
	}
	if len(cfg) == 0 {
		return "", errors.New("pve: missing VM configuration for new network card")
	}
	if speed := lookup(projectID, vmid, vmConfigUUID(cfg), cfg.Str("tags")); speed != nil {
		val = nicWithRate(val, rateOf(*speed))
	}
	return val, nil
}

func stampNetworkSpeed(lookup SpeedLookup, projectID string, vmid int, cfg VMConfig, data map[string]any) {
	if lookup == nil || lookup(projectID, vmid, vmConfigUUID(cfg), cfg.Str("tags")) == nil {
		return
	}
	observed := observedSpeed(cfg)
	data["pveNetworkSpeed"] = observed
	if n, err := strconv.Atoi(observed); err == nil && n > 0 {
		data["server"].(map[string]any)["networkMbps"] = n
	}
}

func carryNetworkSpeed(stored, fresh map[string]any) {
	id, _ := stored[vmUUIDKey].(string)
	if id == "" || fresh[vmUUIDKey] != id {
		return
	}
	if observed, ok := stored["pveNetworkSpeed"]; ok {
		fresh["pveNetworkSpeed"] = observed
	}
	old, _ := stored["server"].(map[string]any)
	if n, ok := old["networkMbps"]; ok {
		fresh["server"].(map[string]any)["networkMbps"] = n
	}
}

// StampNetworkSpeed reports only the rates in force. ReadServerData also sees pending changes.
func (s *Service) StampNetworkSpeed(ctx context.Context, r ClusterResource, stored, fresh map[string]any) {
	lookup, err := s.speeds(ctx)
	if err != nil || s.NetworkSpeeds == nil {
		carryNetworkSpeed(stored, fresh)
		return
	}
	if lookup == nil {
		return
	}
	cfg, err := s.C.GetVMConfigCurrent(ctx, r.Node, r.VMID)
	if err != nil || len(cfg) == 0 {
		carryNetworkSpeed(stored, fresh)
		return
	}
	if id, _ := fresh[vmUUIDKey].(string); id != "" && vmConfigUUID(cfg) != id {
		return
	}
	projectID, _ := s.holderProjectForPool(r.Pool)
	stampNetworkSpeed(lookup, projectID, r.VMID, cfg, fresh)
}

// ReadNetworkSpeed verifies the project's VM and reads its tags and current card rates. A locked but readable VM
// is allowed here: the operator can save a new policy for the sync to apply once the VM is unlocked.
func (s *Service) ReadNetworkSpeed(ctx context.Context, projectID string, vmid int, vmUUID string) (tags, observed string, err error) {
	ctx = freshReads(ctx)
	vm, err := s.ResolveVM(ctx, projectID, strconv.Itoa(vmid))
	if err != nil {
		return "", "", err
	}
	if vm == nil || vm.NodeDown || vm.StatusErr != nil {
		return "", "", conflictf("The server cannot be read. Try again")
	}
	cfg, err := s.C.GetVMConfigCurrent(ctx, vm.Node, vmid)
	if err != nil {
		return "", "", err
	}
	if vmUUID == "" || vmConfigUUID(cfg) != vmUUID {
		return "", "", ErrOtherVM
	}
	return cfg.Str("tags"), observedSpeed(cfg), nil
}

// ApplyNetworkSpeed gives every card of a VM the wanted rate in Mbps (0 = no limit) and answers the rates in force
// (observedSpeed). want nil = what NetworkSpeeds says now; a server that is not managed is left alone, and so is a worker
// that does not run, whose card its cluster may still write. The caller holds the server (HoldServer, or the action it
// runs in). Only rate changes: no restart, no card unplugged.
func (s *Service) ApplyNetworkSpeed(ctx context.Context, projectID string, vmid int, vmUUID string, want *int) (observed string, err error) {
	ctx = freshReads(ctx)
	for range 3 {
		if observed, err = s.applyNetworkSpeed(ctx, projectID, vmid, vmUUID, want); !digestRefused(err) {
			return observed, err
		}
	}
	return "", conflictf("The configuration of this server keeps changing. Try again")
}

func (s *Service) applyNetworkSpeed(ctx context.Context, projectID string, vmid int, vmUUID string, want *int) (string, error) {
	vm, err := s.resolveOwned(ctx, projectID, strconv.Itoa(vmid))
	if err != nil {
		return "", err
	}
	if vm.NodeDown || vm.StatusErr != nil || vm.Lock != "" {
		return "", conflictf("The server is locked by a task, or its host does not answer. Try again")
	}
	// UUID and digest come from one read, so a VM that takes the number later refuses the write.
	cur, err := s.C.GetVMConfigCurrent(ctx, vm.Node, vmid)
	if err != nil {
		return "", err
	}
	if vmUUID == "" || vmConfigUUID(cur) != vmUUID || cur.Str("digest") == "" {
		return "", conflictf("The VM of this server could not be identified")
	}
	if cur.Str("lock") != "" {
		return "", conflictf("The server is locked by a task. Try again")
	}
	if IsWorkerVM(cur.Str("tags")) && vm.Status != "running" {
		return observedSpeed(cur), nil
	}
	if want == nil {
		lookup, err := s.speeds(ctx)
		if err != nil {
			return "", err
		}
		if lookup != nil {
			want = lookup(projectID, vmid, vmUUID, cur.Str("tags"))
		}
		if want == nil {
			return observedSpeed(cur), nil
		}
	}
	next, err := s.C.GetVMConfig(ctx, vm.Node, vmid)
	if err != nil {
		return "", err
	}
	if next.Str("digest") != cur.Str("digest") || !sameCards(cur, next) {
		return "", conflictf("A change of this server's network cards waits for its next stop")
	}
	params, err := speedParams(cur, *want)
	if err != nil || len(params) == 0 {
		return observedSpeed(cur), err
	}
	ours := func(row VMConfig) bool {
		sent, ok := params[row.Str("key")]
		return ok && !pendingDelete(row) && sameComponents(lowerMAC(row.Str("pending")), lowerMAC(sent))
	}
	params["digest"] = cur.Str("digest")
	if err := s.setLiveConfig(ctx, vm.Node, vmid, cur.Str("smbios1"), ours, params); err != nil {
		return "", err
	}
	after, err := s.C.GetVMConfigCurrent(ctx, vm.Node, vmid)
	if err != nil {
		return "", err
	}
	if vmConfigUUID(after) != vmUUID {
		return "", conflictf("The VM of this server could not be identified")
	}
	observed := observedSpeed(after)
	if observed != "none" && observed != strconv.Itoa(*want) {
		return observed, conflictf("The server's network cards do not have the new speed yet")
	}
	return observed, nil
}

// lowerMAC leaves the rest of a card as it is: bridge names differ by case.
func lowerMAC(val string) string { return nicMACRe.ReplaceAllStringFunc(val, strings.ToLower) }

func sameCards(a, b VMConfig) bool {
	keys := nicKeys(a)
	for _, key := range keys {
		if a.Str(key) != b.Str(key) {
			return false
		}
	}
	return len(keys) == len(nicKeys(b))
}

// speedStartTimeout is the longest that a speed holds up the start after a restore or a rollback. A var for tests.
var speedStartTimeout = 30 * time.Second

// speedBeforeStart replaces the rate that a restore or a rollback brought back, by the flavor tag that came with it. Best
// effort: the server starts either way, and the sync repairs what is left. The caller's action holds the server.
func (s *Service) speedBeforeStart(ctx context.Context, projectID string, vm *ClusterResource) {
	ctx, cancel := context.WithTimeout(freshReads(ctx), speedStartTimeout)
	defer cancel()
	lookup, err := s.speeds(ctx)
	if err == nil && lookup == nil {
		return
	}
	var cfg VMConfig
	if err == nil {
		cfg, err = s.C.GetVMConfigCurrent(ctx, vm.Node, vm.VMID)
	}
	if err == nil {
		_, err = s.ApplyNetworkSpeed(ctx, projectID, vm.VMID, vmConfigUUID(cfg), nil)
	}
	if err != nil {
		slog.Warn("pve: the network speed of a restored server is not set, retrying on the next sync", "project", projectID, "vmid", vm.VMID, "err", err)
	}
}
