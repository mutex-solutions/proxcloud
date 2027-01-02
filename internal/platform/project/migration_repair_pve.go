package project

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type MigrationNetwork struct {
	MAC     string   `json:"mac"`
	Address string   `json:"address"`
	Prefix  int      `json:"prefix"`
	Gateway string   `json:"gateway"`
	DNS     []string `json:"dns"`
}

type migrationRepair struct {
	Status     string               `json:"status"`
	ISO        string               `json:"iso,omitempty"`
	SHA256     string               `json:"sha256,omitempty"`
	Network    *MigrationNetwork    `json:"network,omitempty"`
	Deadline   time.Time            `json:"deadline,omitzero"`
	PID        int                  `json:"pid,omitempty"`
	Inspection *migrationInspection `json:"inspection,omitempty"`
	Agent      string               `json:"agent,omitempty"`
}

type migrationInspection struct {
	Version        int    `json:"version"`
	OS             string `json:"os"`
	BootDisk       *int   `json:"bootDisk"`
	Clean          *bool  `json:"clean"`
	CloudInit      *bool  `json:"cloudInit"`
	AgentInstalled *bool  `json:"agentInstalled"`
	NICs           []struct {
		Name      string   `json:"name"`
		Addresses []string `json:"addresses"`
	} `json:"nics"`
}

var (
	toolName       = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*\.iso$`)
	toolNIC        = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,14}$`)
	toolMAC        = regexp.MustCompile(`^[0-9a-f][02468ace](:[0-9a-f]{2}){5}$`)
	errToolISO     = errors.New("Cannot verify the repair ISO. Check the store and SHA-256")
	errToolTimeout = errors.New("The guest repair timed out")
)

func (n MigrationNetwork) valid() bool {
	if n.Prefix < 1 || n.Prefix > 30 || len(n.DNS) > 3 || !toolMAC.MatchString(n.MAC) || n.MAC == "00:00:00:00:00:00" {
		return false
	}
	for _, raw := range append([]string{n.Address, n.Gateway}, n.DNS...) {
		ip, err := netip.ParseAddr(raw)
		if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || ip.As4()[0] >= 240 {
			return false
		}
	}
	ip, gw := netip.MustParseAddr(n.Address), netip.MustParseAddr(n.Gateway)
	subnet := netip.PrefixFrom(ip, n.Prefix).Masked()
	return ip != gw && subnet.Contains(gw) && ip != subnet.Addr() && gw != subnet.Addr() && subnet.Contains(ip.Next()) && subnet.Contains(gw.Next())
}

// Pin the operator's choice at admission. Enabling repair does not change
// jobs admitted by a previous version or already copying on another worker.
func (m *Migration) planRepair(es *externalservice.ExternalService, network *MigrationNetwork) error {
	if err := m.pinRepairCD(es); err != nil || m.Repair.ISO == "" {
		return err
	}
	return m.setRepairNetwork(network)
}

func (m *Migration) pinRepairCD(es *externalservice.ExternalService) error {
	cfg, _ := es.Config["migration"].(map[string]any)
	name, _ := cfg["toolISO"].(string)
	sum, _ := cfg["toolISOSHA256"].(string)
	if (cfg["toolISO"] == nil || cfg["toolISO"] == "") && (cfg["toolISOSHA256"] == nil || cfg["toolISOSHA256"] == "") {
		m.Repair = migrationRepair{Status: "skipped"}
		return nil
	}
	store := es.PVEBootISOStorage()
	digest, err := hex.DecodeString(sum)
	if !filepath.IsLocal(m.ServiceID) || filepath.Base(m.ServiceID) != m.ServiceID || !migrationStore.MatchString(store) ||
		!toolName.MatchString(name) || err != nil || len(digest) != sha256.Size {
		return httpx.BadRequest(errToolISO.Error())
	}
	m.Repair = migrationRepair{Status: "pending", ISO: store + ":iso/" + name, SHA256: strings.ToLower(sum)}
	return nil
}

func (m *Migration) setRepairNetwork(network *MigrationNetwork) error {
	if network == nil {
		return httpx.BadRequest("Guest repair needs a fixed IPv4 network")
	}
	n := *network
	if n.MAC == "" {
		mac := make(net.HardwareAddr, 6)
		rand.Read(mac)
		mac[0] = 2
		n.MAC = mac.String()
	}
	if !n.valid() {
		return httpx.BadRequest("Check the MAC, IPv4 address, prefix, gateway and DNS servers")
	}
	n.DNS = append([]string{}, n.DNS...) // Pin an array, never null.
	m.Repair.Network = &n
	return nil
}

func (m *Migration) verifyToolISO(ctx context.Context, c *pve.Client) error {
	store, name, _ := strings.Cut(m.Repair.ISO, ":iso/")
	stores, err := c.NodeStorages(ctx, m.Node)
	if pve.Unanswered(err) {
		return err
	}
	if err != nil {
		return errToolISO
	}
	i := slices.IndexFunc(stores, func(s pve.NodeStorage) bool {
		return s.Storage == store && s.Enabled == 1 && s.Active == 1 && slices.Contains(strings.Split(s.Content, ","), "iso")
	})
	if i < 0 {
		return errToolISO
	}
	rows, err := c.StorageContents(ctx, m.Node, store, "iso", 0)
	if pve.Unanswered(err) {
		return err
	}
	if err != nil {
		return errToolISO
	}
	for _, row := range rows {
		if row.VolID != m.Repair.ISO || row.Content != "iso" || row.Size <= 0 {
			continue
		}
		if row.SHA256 != "" {
			if strings.EqualFold(row.SHA256, m.Repair.SHA256) {
				return nil
			}
			return errToolISO
		}
		// Standard PVE listings have no digest. Read the same store through
		// its read-only mount, never a path or URL from a migration request.
		node := m.Node
		if stores[i].Shared == 1 {
			node = "shared"
		}
		return m.Repair.verifyFile(ctx, filepath.Join("/var/lib/proxcloud/migration", m.ServiceID, node, store), name, row.Size)
	}
	return errToolISO
}

func (r *migrationRepair) verifyFile(ctx context.Context, root, path string, size int64) error {
	f, err := os.OpenInRoot(root, path)
	if err != nil {
		return errToolISO
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() || st.Size() != size {
		return errToolISO
	}
	h := sha256.New()
	for left := size; left > 0; {
		n, err := io.CopyN(h, f, min(left, 4<<20))
		if err != nil || ctx.Err() != nil {
			return errToolISO
		}
		left -= n
	}
	if _, err := f.Read(make([]byte, 1)); err != io.EOF || hex.EncodeToString(h.Sum(nil)) != r.SHA256 {
		return errToolISO
	}
	return nil
}

// One command at a time. An intent with no PID is ambiguous, even for a
// read-only inspection. A failed command never runs again on these disks.
func (m *Migration) repairGuest(ctx context.Context, s *pve.Staging) error {
	r, v, c := &m.Repair, s.VM, s.Service.C
	ctx, cancel := context.WithDeadline(ctx, r.Deadline)
	defer cancel()
	if r.Status == "repaired" || r.Status == "failed" {
		if ctx.Err() != nil {
			return errToolTimeout
		}
		if err := s.FinishTools(ctx, false); err != nil {
			return err
		}
		r.Deadline = time.Time{}
		if r.Status == "failed" {
			m.State = "attention"
		} else if s.VM.Task.Action == "tool-remove" && s.VM.Task.Result == "ok" {
			m.State, m.WasReady = "ready", true
		} else {
			return pve.ErrStagingUnresolved
		}
		return nil
	}
	fail := func(reason string) error {
		r.Status, m.Reason, r.Deadline = "failed", reason, time.Now().UTC().Add(5*time.Minute)
		return nil
	}
	if ctx.Err() != nil {
		return fail(errToolTimeout.Error())
	}
	if r.Status == "pending" {
		if v.Task.Action == "copy" || v.Task.Action == "tools" {
			if err := m.verifyToolISO(ctx, c); pve.Unanswered(err) {
				return err
			} else if err != nil {
				return fail(err.Error())
			}
		}
		if err := s.BootTools(ctx, r.ISO, ""); err != nil {
			return err
		}
		if err := c.AgentPing(ctx, v.Node, v.VMID); err != nil {
			return pve.ErrStagingRunning
		}
	}
	if r.Status == "pending" || r.Status == "inspected" {
		status, deadline := r.Status, r.Deadline
		// The command did not run. With the old status the next turn sends it.
		unsent := func(err error) error {
			r.Status, r.Deadline = status, deadline
			return errors.Join(err, s.Save(ctx, s.VM))
		}
		input := map[string]any{"version": 1, "disks": len(m.Disks)}
		if r.Status == "inspected" {
			r.Status = "repair"
			input["os"], input["network"] = "linux", r.Network
		} else {
			r.Status = "inspect"
		}
		args, err := json.Marshal(input)
		if err != nil || len(args) > 4096 {
			return fail("Invalid repair request")
		}
		r.Deadline = time.Now().UTC().Add(40 * time.Minute)
		if err := s.Save(ctx, s.VM); err != nil {
			return err
		}
		if err := s.CheckTools(ctx, r.ISO); pve.Unanswered(err) {
			return unsent(err)
		} else if err != nil {
			return err
		}
		pid, err := c.GuestStart(ctx, v.Node, v.VMID, "/usr/local/bin/pc-migrate", r.Status, string(args))
		if pve.Unanswered(err) && pve.NeverSent(err) {
			return unsent(err)
		}
		if err != nil || pid <= 0 {
			return fail("The repair command did not return a process ID")
		}
		r.PID = pid
		if err := s.Save(ctx, s.VM); err != nil {
			return err
		}
		return pve.ErrStagingRunning
	}
	if r.PID <= 0 || r.Status != "inspect" && r.Status != "repair" {
		return fail("The repair command outcome is unknown")
	}
	if err := s.CheckTools(ctx, r.ISO); err != nil {
		return err
	}
	exit, out, err := s.ToolResult(ctx, r.PID)
	// Reading again repeats no command. A result that was lost on its way is an error then.
	if errors.Is(err, pve.ErrStagingRunning) || pve.Unanswered(err) {
		return err
	}
	if err != nil {
		return fail("The repair command outcome is unknown")
	}
	if ctx.Err() != nil {
		return fail(errToolTimeout.Error())
	}
	if reason := r.answer(exit, out); reason != "" {
		return fail(reason)
	}
	r.PID, r.Deadline = 0, time.Now().UTC().Add(5*time.Minute)
	return nil
}

// The CD contract is closed, including the field names, duplicate keys and
// exit code. Never relay arbitrary guest output to the operator.
func (r *migrationRepair) answer(exit int, out string) string {
	const invalid = "The repair CD returned an invalid answer"
	if len(out) > 65536 {
		return invalid
	}
	strict := json.RejectUnknownMembers(true)
	if exit != 0 {
		var e struct {
			Version int    `json:"version"`
			Error   string `json:"error"`
		}
		if json.Unmarshal([]byte(out), &e, strict) != nil || e.Version != 1 {
			return invalid
		}
		switch {
		case exit == 3 && e.Error == "dirty":
			return "The guest file system is dirty. Shut down the source cleanly before copying again"
		case exit == 3 && e.Error == "unsupported":
			return "The guest system is not supported. Only Linux can be repaired"
		case exit == 3 && slices.Contains([]string{"disks", "unsafe", "boot", "network", "drivers"}, e.Error),
			exit == 2 && e.Error == "request",
			exit == 4 && slices.Contains([]string{
				"inspect", "convert", "verify", "repair", "verify-os", "verify-boot", "verify-write",
				"verify-grub", "verify-default", "verify-menu", "verify-initrd", "verify-list",
				"verify-kernel", "verify-blk", "verify-net", "verify-pci",
			}, e.Error):
			return "The repair CD reported an error: " + e.Error
		}
		return invalid
	}
	if r.Status == "inspect" {
		var i migrationInspection
		if json.Unmarshal([]byte(out), &i, strict) != nil || i.Version != 1 || i.Clean == nil || i.CloudInit == nil || i.AgentInstalled == nil || i.NICs == nil || len(i.NICs) > 16 {
			return invalid
		}
		for _, nic := range i.NICs {
			if !toolNIC.MatchString(nic.Name) || nic.Addresses == nil || len(nic.Addresses) > 16 {
				return invalid
			}
			for _, raw := range nic.Addresses {
				if ip, err := netip.ParseAddr(raw); err != nil || !ip.Is4() {
					return invalid
				}
			}
		}
		if i.OS != "linux" && i.OS != "windows" {
			return "The guest system is unknown. Only Linux can be repaired"
		}
		r.Inspection = &i
		switch {
		case i.OS == "windows":
			return "Windows guest repair is not supported. Only Linux can be repaired"
		case !*i.Clean:
			return "The guest file system is dirty"
		case i.BootDisk == nil || *i.BootDisk != 0:
			return "The first disk is not a confirmed boot disk"
		case len(i.NICs) == 0:
			return "Guest repair found no network card configuration. If this cloud image has never booted, start it once with one network card, shut it down and export the disk again, or import it as an image instead"
		case len(i.NICs) != 1:
			return "Guest repair needs exactly one network card"
		}
		r.Status = "inspected"
		return ""
	}
	var a struct {
		Version int    `json:"version"`
		OS      string `json:"os"`
		Agent   string `json:"agent"`
	}
	if json.Unmarshal([]byte(out), &a, strict) != nil || a.Version != 1 || a.OS != "linux" || !slices.Contains([]string{"installed", "firstBoot", "absent"}, a.Agent) {
		return invalid
	}
	r.Status, r.Agent = "repaired", a.Agent
	return ""
}
