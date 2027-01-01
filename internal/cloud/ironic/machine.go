package ironic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// The calls that enrol, inspect, erase, install and release one machine. Each answers once the engine accepted it; what became of it is
// read from Record, Inventory and History, never from the answer or from the node's last_error, which the engine empties.

// ErrNoRecord: the engine answered and holds no such record.
var ErrNoRecord = errors.New("Ironic holds no such record")

// ManualCleanEnd is the event the engine writes when every step of a clean on request succeeded.
const ManualCleanEnd = "manual_cleaning_end"

const recordFields = "uuid,name,driver,driver_info,provision_state,target_provision_state,power_state,target_power_state,maintenance,fault,reservation,instance_uuid,inspection_finished_at,properties,inspect_interface"

// Record is what the engine says of a node. BMC and SystemID are what it talks to; the login is never read.
type Record struct {
	UUID, Name, Driver, BMC, SystemID string
	Provision, Power, Fault           string
	Maintenance                       bool
	Instance                          string // the assignment that the machine is installed for; "" = none
	Pending                           bool   // a change of the provision or power state is under way
	Switching                         bool   // of the power state, or the engine works on the node: its power state may be old
	Inspected                         string // when the last inspection succeeded, by the engine's clock; "" = never or running
	SkipsDisks                        bool   // an erase would leave disks out
	Vendor                            string // as the BMC names it; "" = the engine has not read it yet
	OffOnly                           bool   // an inspection leaves a machine that is on alone
}

// Record reads a node by its UUID. ErrNoRecord is the engine's own answer, ErrRead anything uncertain.
func (c *Client) Record(ctx context.Context, id string) (Record, error) {
	var w struct {
		UUID, Name, Driver string
		DriverInfo         struct {
			Address string `json:"redfish_address"`
			System  string `json:"redfish_system_id"`
		} `json:"driver_info"`
		Provision       string          `json:"provision_state"`
		TargetProvision json.RawMessage `json:"target_provision_state"`
		Power           string          `json:"power_state"`
		TargetPower     json.RawMessage `json:"target_power_state"`
		Maintenance     *bool           `json:"maintenance"`
		Fault           string          `json:"fault"`
		Reservation     json.RawMessage `json:"reservation"`
		Instance        json.RawMessage `json:"instance_uuid"`
		Inspected       string          `json:"inspection_finished_at"`
		Properties      map[string]any  `json:"properties"`
		Inspect         string          `json:"inspect_interface"`
	}
	if !ValidUUID(id) {
		return Record{}, ErrRead
	}
	if err := c.fetch(ctx, "/v1/nodes/"+id+"?fields="+recordFields, 256<<10, &w); err != nil {
		return Record{}, err
	}
	if w.UUID != id || w.Name == "" || w.Provision == "" || w.Maintenance == nil || w.TargetProvision == nil || w.TargetPower == nil || w.Reservation == nil || w.Properties == nil {
		return Record{}, ErrRead
	}
	instance, ok := assignment(w.Instance)
	if !ok {
		return Record{}, ErrRead
	}
	_, skips := w.Properties["skip_block_devices"]
	vendor, _ := w.Properties["vendor"].(string)
	// A power request holds the node from the engine's 202 until the BMC was read or switched. The target shows later.
	switching := string(w.TargetPower) != "null" || string(w.Reservation) != "null"
	// A failed state keeps the target it did not reach: the engine has stopped there and waits for a request.
	moving := string(w.TargetProvision) != "null" && !strings.HasSuffix(w.Provision, " failed")
	return Record{UUID: w.UUID, Name: w.Name, Driver: w.Driver, BMC: w.DriverInfo.Address, SystemID: w.DriverInfo.System,
		Provision: w.Provision, Power: w.Power, Fault: w.Fault, Maintenance: *w.Maintenance,
		Pending: moving || switching, Switching: switching,
		Instance: instance, Inspected: w.Inspected, SkipsDisks: skips, Vendor: vendor, OffOnly: w.Inspect == OffOnly}, nil
}

func (c *Client) fetch(ctx context.Context, path string, limit int64, out any) error {
	status, b, err := c.send(ctx, http.MethodGet, path, nil, limit)
	switch {
	case err == nil && status == http.StatusNotFound:
		return ErrNoRecord
	case err != nil || status != http.StatusOK || json.Unmarshal(b, out) != nil:
		return ErrRead
	}
	return nil
}

// Assignments lists the name, the assignment and the last known power state of every node of the engine, by UUID.
func (c *Client) Assignments(ctx context.Context) (map[string]Record, error) {
	out := map[string]Record{}
	for marker := ""; ; {
		var w struct {
			Nodes []struct {
				UUID, Name string
				Provision  string          `json:"provision_state"`
				Power      string          `json:"power_state"`
				Instance   json.RawMessage `json:"instance_uuid"`
			}
			Next string
		}
		if err := c.fetch(ctx, "/v1/nodes?fields=uuid,name,provision_state,power_state,instance_uuid&sort_key=uuid&limit=500"+marker, 4<<20, &w); err != nil {
			return nil, err
		}
		if w.Nodes == nil {
			return nil, ErrRead
		}
		for _, n := range w.Nodes {
			instance, ok := assignment(n.Instance)
			if _, twice := out[n.UUID]; twice || !ok || !ValidUUID(n.UUID) || n.Provision == "" {
				return nil, ErrRead
			}
			out[n.UUID] = Record{UUID: n.UUID, Name: n.Name, Provision: n.Provision, Power: n.Power, Instance: instance}
			marker = "&marker=" + n.UUID
		}
		if w.Next == "" || len(w.Nodes) == 0 {
			return out, nil
		}
	}
}

// markRecord is a chassis without machines. The engine uses none, so its free field keeps the portal's mark.
const (
	markRecord = "/v1/chassis/5d3c0f6e-7f0b-4c43-9a35-6f1f6a0f2f61"
	markField  = "proxcloud_mark"
)

// Mark reads what SetMark wrote last, "" when this database of the engine never got one.
func (c *Client) Mark(ctx context.Context) (string, error) {
	var w struct {
		Extra map[string]any `json:"extra"`
	}
	if err := c.fetch(ctx, markRecord+"?fields=uuid,extra", 8<<10, &w); err != nil && !errors.Is(err, ErrNoRecord) {
		return "", err
	}
	mark, _ := w.Extra[markField].(string)
	return mark, nil
}

// SetMark saves a value in the engine's database, to tell later whether that database was restored.
func (c *Client) SetMark(ctx context.Context, mark string) error {
	_, err := c.write(ctx, http.MethodPatch, markRecord, []any{map[string]any{"op": "add", "path": "/extra/" + markField, "value": mark}}, http.StatusOK)
	if errors.Is(err, ErrRefused) { // there is no record yet
		id := strings.TrimPrefix(markRecord, "/v1/chassis/")
		err = c.create(ctx, "/v1/chassis", id, map[string]any{"uuid": id, "description": "ProxCloud: do not change or delete", "extra": map[string]any{markField: mark}})
	}
	return err
}

// assignment reads an instance_uuid. null means none; a value that is left out or malformed is no answer.
func assignment(raw json.RawMessage) (id string, ok bool) {
	if string(raw) == "null" {
		return "", true
	}
	err := json.Unmarshal(raw, &id)
	return id, err == nil && ValidUUID(id)
}

// PatchNode brings the record of an enrolled machine to n: the login, the address of the agent, the root disk.
func (c *Client) PatchNode(ctx context.Context, n NodeSpec) error {
	if !n.valid() {
		return fmt.Errorf("%w: incomplete node", ErrRefused)
	}
	set := func(path string, v any) map[string]any { return map[string]any{"op": "add", "path": path, "value": v} }
	_, err := c.write(ctx, http.MethodPatch, "/v1/nodes/"+n.UUID, []any{
		set("/driver_info/redfish_address", n.BMC), set("/driver_info/redfish_system_id", n.SystemID),
		set("/driver_info/redfish_username", n.Username), set("/driver_info/redfish_password", n.Password),
		set("/driver_info/deploy_forces_oob_reboot", true),
		set("/properties", n.properties()), set("/network_data", n.networkData()),
	}, http.StatusOK)
	return err
}

// PatchLogin gives a node another address or login of its BMC. Everything else of its record, also of one that is installed,
// stays as it is.
func (c *Client) PatchLogin(ctx context.Context, id, bmc, username, password string) error {
	if !ValidUUID(id) || bmc == "" || username == "" || password == "" {
		return fmt.Errorf("%w: incomplete login", ErrRefused)
	}
	set := func(key, v string) map[string]any {
		return map[string]any{"op": "add", "path": "/driver_info/" + key, "value": v}
	}
	_, err := c.write(ctx, http.MethodPatch, "/v1/nodes/"+id, []any{set("redfish_address", bmc), set("redfish_username", username), set("redfish_password", password)}, http.StatusOK)
	return err
}

// PortNode is the node that a port belongs to, and its hardware address.
func (c *Client) PortNode(ctx context.Context, id string) (node, mac string, err error) {
	if !ValidUUID(id) {
		return "", "", ErrRead
	}
	var w struct {
		UUID    string
		Node    string `json:"node_uuid"`
		Address string
	}
	if err := c.fetch(ctx, "/v1/ports/"+id+"?fields=uuid,node_uuid,address", 8<<10, &w); err != nil {
		return "", "", err
	}
	if w.UUID != id || !ValidUUID(w.Node) || w.Address == "" {
		return "", "", ErrRead
	}
	return w.Node, strings.ToLower(w.Address), nil
}

func (c *Client) put(ctx context.Context, id, path string, in any) error {
	if !ValidUUID(id) {
		return ErrRefused
	}
	_, err := c.write(ctx, http.MethodPut, "/v1/nodes/"+id+path, in, http.StatusAccepted)
	return err
}

// Each of these asks for a change of the provision state. Provide makes a node ready for Deploy; the package keeps the
// clean that it would run switched off. Undeploy ends an installation. Adopt takes over one that the engine did not make
// and does not touch the machine's power.
func (c *Client) Manage(ctx context.Context, id string) error { return c.provision(ctx, id, "manage") }
func (c *Client) Inspect(ctx context.Context, id string) error {
	return c.provision(ctx, id, "inspect")
}
func (c *Client) Abort(ctx context.Context, id string) error { return c.provision(ctx, id, "abort") }
func (c *Client) Provide(ctx context.Context, id string) error {
	return c.provision(ctx, id, "provide")
}
func (c *Client) Undeploy(ctx context.Context, id string) error {
	return c.provision(ctx, id, "deleted")
}
func (c *Client) Adopt(ctx context.Context, id string) error { return c.provision(ctx, id, "adopt") }

func (c *Client) provision(ctx context.Context, id, target string) error {
	return c.put(ctx, id, "/states/provision", map[string]any{"target": target})
}

// EraseDisks starts the one clean step that overwrites every disk. It must be asked for by name: the package keeps the
// clean that "provide" would run switched off.
func (c *Client) EraseDisks(ctx context.Context, id string) error {
	return c.put(ctx, id, "/states/provision", map[string]any{"target": "clean",
		"clean_steps": []any{map[string]any{"interface": "deploy", "step": "erase_devices"}}})
}

// PowerOff makes the engine read the BMC again, also when its record already says off. SoftPowerOff asks the system on
// the machine to shut down and gives up after a minute.
func (c *Client) PowerOff(ctx context.Context, id string) error {
	return c.put(ctx, id, "/states/power", map[string]any{"target": "power off"})
}
func (c *Client) PowerOn(ctx context.Context, id string) error {
	return c.put(ctx, id, "/states/power", map[string]any{"target": "power on"})
}
func (c *Client) SoftPowerOff(ctx context.Context, id string) error {
	return c.put(ctx, id, "/states/power", map[string]any{"target": "soft power off", "timeout": 60})
}

// Image is what an installation writes to the root disk.
type Image struct {
	Source, SHA256, Format, RootDisk string
	GPU                              bool // approved for machines with cards. The engine does not get this.
}

// Assign ties the node to one assignment. The zero Image is for an installation that is already there.
func (c *Client) Assign(ctx context.Context, id, instance string, i Image) error {
	if !ValidUUID(id) || !ValidUUID(instance) {
		return ErrRefused
	}
	info := map[string]any{}
	if i != (Image{}) {
		info = map[string]any{"image_source": i.Source, "image_checksum": i.SHA256, "image_disk_format": i.Format, "root_device": map[string]any{"serial": i.RootDisk}}
	}
	return c.assign(ctx, id, []any{map[string]any{"op": "add", "path": "/instance_uuid", "value": instance}, map[string]any{"op": "add", "path": "/instance_info", "value": info}})
}

// Unassign is for a node that was assigned and never deployed. Undeploy does the same for any other.
func (c *Client) Unassign(ctx context.Context, id string) error {
	if !ValidUUID(id) {
		return ErrRefused
	}
	return c.assign(ctx, id, []any{map[string]any{"op": "remove", "path": "/instance_uuid"}, map[string]any{"op": "add", "path": "/instance_info", "value": map[string]any{}}})
}

func (c *Client) assign(ctx context.Context, id string, patch []any) error {
	_, err := c.write(ctx, http.MethodPatch, "/v1/nodes/"+id, patch, http.StatusOK)
	return err
}

// Deploy writes the assigned image and the config drive. Priority 0 drops the engine's last step, the first boot: with
// deploy_forces_oob_reboot the machine is then off, and recorded off, when the node gets active.
func (c *Client) Deploy(ctx context.Context, id string, configDrive any) error {
	return c.put(ctx, id, "/states/provision", map[string]any{"target": "active", "configdrive": configDrive,
		"deploy_steps": []any{map[string]any{"interface": "deploy", "step": "boot_instance", "priority": 0, "args": map[string]any{}}}})
}

// MediaInserted asks the BMC whether any virtual medium is in a drive.
func (c *Client) MediaInserted(ctx context.Context, id string) (bool, error) {
	if !ValidUUID(id) {
		return false, ErrRead
	}
	var drives []struct {
		Inserted *bool `json:"inserted"`
	}
	if err := c.fetch(ctx, "/v1/nodes/"+id+"/vmedia", 256<<10, &drives); err != nil {
		return false, err
	}
	if drives == nil {
		return false, ErrRead
	}
	inserted := false
	for _, d := range drives {
		if d.Inserted == nil {
			return false, ErrRead
		}
		inserted = inserted || *d.Inserted
	}
	return inserted, nil
}

// EjectMedia empties every virtual drive.
func (c *Client) EjectMedia(ctx context.Context, id string) error {
	if !ValidUUID(id) {
		return ErrRefused
	}
	_, err := c.write(ctx, http.MethodDelete, "/v1/nodes/"+id+"/vmedia", nil, http.StatusNoContent)
	return err
}

// AttachISO asks the engine to put the image at url into the virtual CD drive. The engine or the BMC reads it there: which
// one depends on the engine's release. The answer only says accepted; MediaInserted says what became of it.
func (c *Client) AttachISO(ctx context.Context, id, url string) error {
	if !ValidUUID(id) || url == "" {
		return ErrRefused
	}
	_, err := c.write(ctx, http.MethodPost, "/v1/nodes/"+id+"/vmedia",
		map[string]any{"device_type": "cdrom", "image_url": url, "image_download_source": "http"}, http.StatusNoContent)
	return err
}

// SetBootDevice makes the machine start from device, "cdrom" or "disk": the next time only, or from now on.
func (c *Client) SetBootDevice(ctx context.Context, id, device string, always bool) error {
	if !ValidUUID(id) {
		return ErrRefused
	}
	_, err := c.write(ctx, http.MethodPut, "/v1/nodes/"+id+"/management/boot_device", map[string]any{"boot_device": device, "persistent": always}, http.StatusNoContent)
	return err
}

// BootDevice asks the BMC what the machine starts from next, "" when the BMC names nothing.
func (c *Client) BootDevice(ctx context.Context, id string) (string, error) {
	if !ValidUUID(id) {
		return "", ErrRead
	}
	var w struct {
		Device json.RawMessage `json:"boot_device"`
	}
	if err := c.fetch(ctx, "/v1/nodes/"+id+"/management/boot_device", 8<<10, &w); err != nil {
		return "", err
	}
	var device string
	if w.Device == nil || json.Unmarshal(w.Device, &device) != nil {
		return "", ErrRead
	}
	return device, nil
}

// Baseline is the boot mode, the secure boot state and the firmware versions that the engine read from the machine. What
// a BMC does not show is not in it.
func (c *Client) Baseline(ctx context.Context, id string) (map[string]string, error) {
	if !ValidUUID(id) {
		return nil, ErrRead
	}
	var node struct {
		BootMode   string `json:"boot_mode"`
		SecureBoot *bool  `json:"secure_boot"`
	}
	if err := c.fetch(ctx, "/v1/nodes/"+id+"?fields=boot_mode,secure_boot", 8<<10, &node); err != nil {
		return nil, err
	}
	var fw struct {
		Firmware []struct {
			Component string `json:"component"`
			Version   string `json:"current_version"`
		} `json:"firmware"`
	}
	if err := c.fetch(ctx, "/v1/nodes/"+id+"/firmware", 256<<10, &fw); err != nil {
		return nil, err
	}
	if fw.Firmware == nil {
		return nil, ErrRead
	}
	out := map[string]string{}
	if node.BootMode != "" {
		out["boot mode"] = node.BootMode
	}
	if node.SecureBoot != nil {
		out["secure boot"] = fmt.Sprint(*node.SecureBoot)
	}
	for _, f := range fw.Firmware {
		out["firmware "+f.Component] = f.Version
	}
	return out, nil
}

// EndMaintenance lifts the hold that the engine itself sets on a node whose clean failed.
func (c *Client) EndMaintenance(ctx context.Context, id string) error {
	if !ValidUUID(id) {
		return ErrRefused
	}
	_, err := c.write(ctx, http.MethodDelete, "/v1/nodes/"+id+"/maintenance", nil, http.StatusAccepted)
	return err
}

// DeleteNode removes a record whose UUID and ownership the caller has verified. Without
// maintenance, Ironic allows only enroll, manageable, adopt failed, and optionally available.
// Maintenance bypasses the state and assignment checks, not protection or conductor locks.
func (c *Client) DeleteNode(ctx context.Context, id string) error {
	if !ValidUUID(id) || c.user == "" {
		return ErrRefused
	}
	path := "/v1/nodes/" + id
	for _, call := range []struct {
		method, path string
		status       int
	}{
		{http.MethodPut, path + "/maintenance", http.StatusAccepted},
		{http.MethodDelete, path, http.StatusNoContent},
	} {
		status, _, err := c.do(ctx, call.method, call.path, nil)
		switch {
		case err != nil:
			return err
		case status == http.StatusNotFound:
			return nil
		case status == call.status:
		case status >= 400 && status < 500:
			return fmt.Errorf("%w: status %d", ErrRefused, status)
		default:
			return ErrUncertain
		}
	}
	return nil
}

type Disk struct {
	Name   string `json:"name"`
	Serial string `json:"serial"`
	Size   int64  `json:"size"`
}

// Inventory is what the agent found on the machine at the last inspection.
type Inventory struct {
	Serial string
	MACs   []string
	Disks  []Disk
}

func (c *Client) Inventory(ctx context.Context, id string) (Inventory, error) {
	if !ValidUUID(id) {
		return Inventory{}, ErrRead
	}
	var w struct {
		Inventory struct {
			Vendor struct {
				Serial string `json:"serial_number"`
			} `json:"system_vendor"`
			Interfaces []struct {
				MAC string `json:"mac_address"`
			} `json:"interfaces"`
			Disks []Disk `json:"disks"`
		} `json:"inventory"`
	}
	// The answer also holds the raw data of the inspection hooks.
	if err := c.fetch(ctx, "/v1/nodes/"+id+"/inventory", 16<<20, &w); err != nil {
		return Inventory{}, err
	}
	out := Inventory{Serial: strings.TrimSpace(w.Inventory.Vendor.Serial), Disks: w.Inventory.Disks}
	for _, i := range w.Inventory.Interfaces {
		out.MACs = append(out.MACs, strings.ToLower(i.MAC))
	}
	return out, nil
}

// Event is one entry of a node's history, without its text: that may quote the BMC.
type Event struct {
	ID       string `json:"uuid"`
	At       string `json:"created_at"`
	Type     string `json:"event_type"`
	Severity string `json:"severity"`
}

func (e Event) Failed() bool { return e.Severity != "INFO" }

// History lists the newest events of a node, newest first.
func (c *Client) History(ctx context.Context, id string) ([]Event, error) {
	if !ValidUUID(id) {
		return nil, ErrRead
	}
	var w struct {
		History []Event `json:"history"`
	}
	if err := c.fetch(ctx, "/v1/nodes/"+id+"/history?detail=true&sort_dir=desc&limit=50", 4<<20, &w); err != nil {
		return nil, err
	}
	if w.History == nil {
		return nil, ErrRead
	}
	return w.History, nil
}
