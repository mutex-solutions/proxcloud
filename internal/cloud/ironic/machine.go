package ironic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// The calls that enrol, inspect and erase one machine. Each answers once the engine accepted it; what became of it is
// read from Record, Inventory and History, never from the answer or from the node's last_error, which the engine empties.

// ErrNoRecord: the engine answered and holds no such record.
var ErrNoRecord = errors.New("Ironic holds no such record")

// ManualCleanEnd is the event the engine writes when every step of a clean on request succeeded.
const ManualCleanEnd = "manual_cleaning_end"

const recordFields = "uuid,name,driver,driver_info,provision_state,target_provision_state,power_state,target_power_state,maintenance,fault,instance_uuid,inspection_finished_at,properties"

// Record is what the engine says of a node. BMC and SystemID are what it talks to; the login is never read.
type Record struct {
	UUID, Name, Driver, BMC, SystemID string
	Provision, Power, Fault           string
	Maintenance, Assigned             bool
	Pending                           bool   // a change of the provision or power state is under way
	Switching                         bool   // of the power state
	Inspected                         string // when the last inspection succeeded, by the engine's clock; "" = never or running
	SkipsDisks                        bool   // an erase would leave disks out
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
		Instance        json.RawMessage `json:"instance_uuid"`
		Inspected       string          `json:"inspection_finished_at"`
		Properties      map[string]any  `json:"properties"`
	}
	if !ValidUUID(id) {
		return Record{}, ErrRead
	}
	if err := c.fetch(ctx, "/v1/nodes/"+id+"?fields="+recordFields, 256<<10, &w); err != nil {
		return Record{}, err
	}
	if w.UUID != id || w.Name == "" || w.Provision == "" || w.Maintenance == nil || w.TargetProvision == nil || w.TargetPower == nil || w.Instance == nil || w.Properties == nil {
		return Record{}, ErrRead
	}
	_, skips := w.Properties["skip_block_devices"]
	switching := string(w.TargetPower) != "null"
	// A failed state keeps the target it did not reach: the engine has stopped there and waits for a request.
	moving := string(w.TargetProvision) != "null" && !strings.HasSuffix(w.Provision, " failed")
	return Record{UUID: w.UUID, Name: w.Name, Driver: w.Driver, BMC: w.DriverInfo.Address, SystemID: w.DriverInfo.System,
		Provision: w.Provision, Power: w.Power, Fault: w.Fault, Maintenance: *w.Maintenance,
		Pending: moving || switching, Switching: switching,
		Assigned: string(w.Instance) != "null", Inspected: w.Inspected, SkipsDisks: skips}, nil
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

// Manage, Inspect and Abort ask for a change of the provision state.
func (c *Client) Manage(ctx context.Context, id string) error { return c.provision(ctx, id, "manage") }
func (c *Client) Inspect(ctx context.Context, id string) error {
	return c.provision(ctx, id, "inspect")
}
func (c *Client) Abort(ctx context.Context, id string) error { return c.provision(ctx, id, "abort") }

func (c *Client) provision(ctx context.Context, id, target string) error {
	return c.put(ctx, id, "/states/provision", map[string]any{"target": target})
}

// EraseDisks starts the one clean step that overwrites every disk. It must be asked for by name: the package keeps the
// clean that "provide" would run switched off.
func (c *Client) EraseDisks(ctx context.Context, id string) error {
	return c.put(ctx, id, "/states/provision", map[string]any{"target": "clean",
		"clean_steps": []any{map[string]any{"interface": "deploy", "step": "erase_devices"}}})
}

func (c *Client) PowerOff(ctx context.Context, id string) error {
	return c.put(ctx, id, "/states/power", map[string]any{"target": "power off"})
}

// EndMaintenance lifts the hold that the engine itself sets on a node whose clean failed.
func (c *Client) EndMaintenance(ctx context.Context, id string) error {
	if !ValidUUID(id) {
		return ErrRefused
	}
	_, err := c.write(ctx, http.MethodDelete, "/v1/nodes/"+id+"/maintenance", nil, http.StatusAccepted)
	return err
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
