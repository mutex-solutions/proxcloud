package ironic

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestBIOSAndHardware(t *testing.T) {
	bios := `{"bios":[{"name":"Turbo","value":"On","attribute_type":"Enumeration","allowable_values":["On","Off"],"lower_bound":null,"upper_bound":null,"min_length":null,"max_length":null,"read_only":false,"reset_required":true,"unique":null},
{"name":"Cores","value":"4","attribute_type":"Integer","allowable_values":null,"lower_bound":0,"upper_bound":64,"read_only":null},{"name":"Asset","value":null,"attribute_type":null,"read_only":true},
{"name":"SysPwd","value":"` + bmcLogin + `","attribute_type":"Password"},{"name":"AdminPassword","value":"` + bmcLogin + `","attribute_type":"String"}]}`
	c, _, _ := direct(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch strings.TrimPrefix(r.URL.String(), "/v1/nodes/"+nodeID) {
		case "/bios?detail=true":
			io.WriteString(w, bios)
		case "/inventory":
			io.WriteString(w, `{"inventory":{"system_vendor":{"manufacturer":"Example Inc.","product_name":"Rack","firmware":{"vendor":"v","version":"2.1.0"}},"cpu":{"model_name":"CPU","socket_count":2}},
"plugin_data":{"pci_devices":[{"vendor_id":"10DE","product_id":"2330","class":"030200","bus":"0000:18:00.0","numa_node_id":"1"},{"vendor_id":"8086","product_id":"1572","class":"020000","bus":"0000:04:00.0","numa_node_id":"-1"}]}}`)
		default:
			t.Error(r.URL)
		}
	})
	got, err := c.BIOS(t.Context(), nodeID)
	if err != nil || len(got) != 3 || *got[0].Value != "On" || got[0].Allowed[1] != "Off" || *got[1].Upper != 64 || got[1].ReadOnly || got[2].Value != nil || !got[2].ReadOnly {
		t.Fatalf("%+v %v", got, err)
	}
	h, err := c.Hardware(t.Context(), nodeID)
	if err != nil || h.Manufacturer != "Example Inc." || h.BIOSVersion != "2.1.0" || h.Sockets != 2 || len(h.PCI) != 2 || h.PCI[0].Vendor != "10de" || *h.PCI[0].NUMA != 1 || h.PCI[1].NUMA != nil {
		t.Fatalf("%+v %v", h, err)
	}
	bios = `{}`
	if _, err := c.BIOS(t.Context(), nodeID); !errors.Is(err, ErrRead) {
		t.Fatal("an answer without a list is not an empty BIOS", err)
	}
}

func TestConfigureBIOS(t *testing.T) {
	var got string
	c, _, _ := direct(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		got = r.Method + " " + strings.TrimPrefix(r.URL.Path, "/v1/nodes/"+nodeID) + " " + string(b)
		w.WriteHeader(202)
	})
	for want, settings := range map[string]map[string]string{
		`{"clean_steps":[{"args":{"settings":[]},"interface":"bios","step":"apply_configuration"}],"target":"clean"}`:                                                                                               nil,
		`{"clean_steps":[{"args":{"settings":[{"name":"A","value":"1"},{"name":"B","value":"x"}]},"interface":"bios","step":"apply_configuration"},{"interface":"deploy","step":"erase_pstore"}],"target":"clean"}`: {"B": "x", "A": "1"},
	} {
		if err := c.ConfigureBIOS(t.Context(), nodeID, settings); err != nil || got != "PUT /states/provision "+want {
			t.Errorf("%v\n%s", err, got)
		}
	}
}
