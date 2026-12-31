package ironic

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// BIOSSetting is one attribute as the engine last read it from the BMC, with what the maker's registry says of it.
// Without a registry entry Type is empty.
type BIOSSetting struct {
	Name      string   `json:"name"`
	Value     *string  `json:"value"`
	Type      string   `json:"attribute_type,omitempty"`
	Allowed   []string `json:"allowable_values,omitempty"`
	Lower     *int64   `json:"lower_bound,omitempty"`
	Upper     *int64   `json:"upper_bound,omitempty"`
	MinLength *int64   `json:"min_length,omitempty"`
	MaxLength *int64   `json:"max_length,omitempty"`
	ReadOnly  bool     `json:"read_only,omitempty"`
}

var secretSetting = regexp.MustCompile(`(?i)passw|passphrase|secret`)

// BIOS lists the engine's copy of the attributes. The engine renews it at the start and the end of every clean. It is
// empty for a BMC without the BIOS resource. Passwords are left out: no caller may see, store or write one.
func (c *Client) BIOS(ctx context.Context, id string) ([]BIOSSetting, error) {
	if !ValidUUID(id) {
		return nil, ErrRead
	}
	var w struct {
		BIOS []BIOSSetting `json:"bios"`
	}
	if err := c.fetch(ctx, "/v1/nodes/"+id+"/bios?detail=true", 8<<20, &w); err != nil {
		return nil, err
	}
	if w.BIOS == nil {
		return nil, ErrRead
	}
	return slices.DeleteFunc(w.BIOS, func(s BIOSSetting) bool {
		return s.Name == "" || strings.EqualFold(s.Type, "password") || secretSetting.MatchString(s.Name)
	}), nil
}

// ConfigureBIOS writes these attributes and no other, and restarts the machine for them. Without any it writes nothing and
// needs no restart: the engine then only reads the BIOS again and, unlike at other times, fails when it cannot.
func (c *Client) ConfigureBIOS(ctx context.Context, id string, settings map[string]string) error {
	list := []any{}
	for _, name := range slices.Sorted(maps.Keys(settings)) {
		list = append(list, map[string]any{"name": name, "value": settings[name]})
	}
	steps := []any{map[string]any{"interface": "bios", "step": "apply_configuration", "args": map[string]any{"settings": list}}}
	if len(list) > 0 {
		// A step of the agent makes the engine start the agent after the change. Without one it would wait until the BMC
		// reports a started system, which a machine with empty disks never does. This one clears the crash records of
		// the kernel and touches no disk.
		steps = append(steps, map[string]any{"interface": "deploy", "step": "erase_pstore"})
	}
	return c.put(ctx, id, "/states/provision", map[string]any{"target": "clean", "clean_steps": steps})
}

// PCIDevice is a device by its numbers in lowercase hex.
type PCIDevice struct {
	Vendor, Device, Class, Bus string
	NUMA                       *int // nil = the machine does not say
}

// Hardware is what the agent found at the last inspection. An empty field was not reported. PCI is nil when the agent did
// not collect the devices.
type Hardware struct {
	Manufacturer, Model, BIOSVersion, CPU string
	Sockets                               int
	PCI                                   []PCIDevice
}

func (c *Client) Hardware(ctx context.Context, id string) (Hardware, error) {
	if !ValidUUID(id) {
		return Hardware{}, ErrRead
	}
	var w struct {
		Inventory struct {
			Vendor struct {
				Manufacturer string `json:"manufacturer"`
				Product      string `json:"product_name"`
				Firmware     struct {
					Version string `json:"version"`
				} `json:"firmware"`
			} `json:"system_vendor"`
			CPU struct {
				Model   string `json:"model_name"`
				Sockets int    `json:"socket_count"`
			} `json:"cpu"`
		} `json:"inventory"`
		Plugin struct {
			PCI []struct {
				Vendor string `json:"vendor_id"`
				Device string `json:"product_id"`
				Class  string `json:"class"`
				Bus    string `json:"bus"`
				NUMA   any    `json:"numa_node_id"`
			} `json:"pci_devices"`
		} `json:"plugin_data"`
	}
	if err := c.fetch(ctx, "/v1/nodes/"+id+"/inventory", 16<<20, &w); err != nil {
		return Hardware{}, err
	}
	v := w.Inventory.Vendor
	out := Hardware{Manufacturer: v.Manufacturer, Model: v.Product, BIOSVersion: v.Firmware.Version, CPU: w.Inventory.CPU.Model, Sockets: w.Inventory.CPU.Sockets}
	for _, p := range w.Plugin.PCI {
		d := PCIDevice{Vendor: strings.ToLower(p.Vendor), Device: strings.ToLower(p.Device), Class: strings.ToLower(p.Class), Bus: strings.ToLower(p.Bus)}
		if n, err := strconv.Atoi(fmt.Sprint(p.NUMA)); err == nil && n >= 0 { // the kernel says -1 for none
			d.NUMA = &n
		}
		out.PCI = append(out.PCI, d)
	}
	return out, nil
}
