package ironic

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

const nodeJSON = `{"uuid":"` + nodeID + `","name":"metal-m1","driver":"redfish","driver_info":{"redfish_system_id":"/redfish/v1/Systems/1","redfish_password":"******"},
"provision_state":"clean failed","target_provision_state":"manageable","power_state":null,"target_power_state":null,"maintenance":true,"fault":"clean failure","reservation":null,
"instance_uuid":null,"inspection_finished_at":"2026-12-01T00:00:00+00:00","properties":{"skip_block_devices":[],"vendor":"Lenovo"}}`

func TestRecord(t *testing.T) {
	status, body := 200, nodeJSON
	c, _, _ := direct(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) { w.WriteHeader(status); io.WriteString(w, body) })
	n, err := c.Record(t.Context(), nodeID)
	if err != nil || n.Provision != "clean failed" || n.Pending || n.Switching || !n.Maintenance || n.Fault != "clean failure" || n.Instance != "" || !n.SkipsDisks || n.Vendor != "Lenovo" || n.Power != "" || n.SystemID != "/redfish/v1/Systems/1" || n.Inspected == "" {
		t.Fatalf("%+v %v", n, err)
	}
	body = strings.Replace(nodeJSON, `"reservation":null`, `"reservation":"conductor"`, 1)
	if n, err := c.Record(t.Context(), nodeID); err != nil || !n.Switching || !n.Pending {
		t.Errorf("a node that the engine works on: %+v %v", n, err)
	}
	body = strings.Replace(nodeJSON, `"instance_uuid":null`, `"instance_uuid":"`+portID+`"`, 1)
	if n, err := c.Record(t.Context(), nodeID); err != nil || n.Instance != portID {
		t.Errorf("assigned: %+v %v", n, err)
	}
	for old, now := range map[string]string{`"clean failed"`: `"cleaning"`, `"target_power_state":null`: `"target_power_state":"power off"`} {
		body = strings.Replace(nodeJSON, old, now, 1)
		if n, err := c.Record(t.Context(), nodeID); err != nil || !n.Pending || n.Switching != strings.Contains(now, "power") {
			t.Errorf("%s: %+v %v", now, n, err)
		}
	}
	// Only the engine's own "not found" says that there is no record. A field it leaves out is not an answer.
	for _, field := range []string{`"maintenance"`, `"instance_uuid"`, `"target_power_state"`, `"reservation"`, `"properties"`} {
		body = strings.Replace(nodeJSON, field, `"other"`, 1)
		if _, err := c.Record(t.Context(), nodeID); !errors.Is(err, ErrRead) {
			t.Errorf("without %s: %v", field, err)
		}
	}
	for _, s := range []int{404, 401, 500} {
		status = s
		if _, err := c.Record(t.Context(), nodeID); errors.Is(err, ErrNoRecord) != (s == 404) || err == nil {
			t.Errorf("status %d: %v", s, err)
		}
	}
}

func TestMachineRequests(t *testing.T) {
	var got []string
	status := 202
	c, _, _ := direct(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		got = append(got, r.Method+" "+strings.TrimPrefix(r.URL.Path, "/v1/nodes/"+nodeID)+" "+string(b))
		w.WriteHeader(status)
		io.WriteString(w, "the engine quotes "+bmcLogin)
	})
	ctx := t.Context()
	for _, call := range []func() error{
		func() error { return c.EraseDisks(ctx, nodeID) }, func() error { return c.PowerOff(ctx, nodeID) }, func() error { return c.EndMaintenance(ctx, nodeID) }, func() error { return c.Inspect(ctx, nodeID) },
	} {
		if err := call(); err != nil {
			t.Fatal(err)
		}
	}
	want := `PUT /states/provision {"clean_steps":[{"interface":"deploy","step":"erase_devices"}],"target":"clean"}` + "\n" +
		`PUT /states/power {"target":"power off"}` + "\nDELETE /maintenance \n" + `PUT /states/provision {"target":"inspect"}`
	if s := strings.Join(got, "\n"); s != want {
		t.Fatalf("requests:\n%s", s)
	}
	got = nil
	for _, call := range []func() error{
		func() error { return c.Provide(ctx, nodeID) }, func() error { return c.Undeploy(ctx, nodeID) }, func() error { return c.Adopt(ctx, nodeID) }, func() error { return c.PowerOn(ctx, nodeID) },
		func() error { return c.SoftPowerOff(ctx, nodeID) }, func() error { return c.Deploy(ctx, nodeID, map[string]any{"meta_data": map[string]any{}}) },
	} {
		if err := call(); err != nil {
			t.Fatal(err)
		}
	}
	want = `PUT /states/provision {"target":"provide"}` + "\n" + `PUT /states/provision {"target":"deleted"}` + "\n" + `PUT /states/provision {"target":"adopt"}` + "\n" +
		`PUT /states/power {"target":"power on"}` + "\n" + `PUT /states/power {"target":"soft power off","timeout":60}` + "\n" +
		`PUT /states/provision {"configdrive":{"meta_data":{}},"deploy_steps":[{"args":{},"interface":"deploy","priority":0,"step":"boot_instance"}],"target":"active"}`
	if s := strings.Join(got, "\n"); s != want {
		t.Fatalf("requests:\n%s", s)
	}
	status = 204
	got = nil
	for _, call := range []func() error{
		func() error { return c.EjectMedia(ctx, nodeID) }, func() error { return c.AttachISO(ctx, nodeID, "https://iso.example/t.iso") },
		func() error { return c.SetBootDevice(ctx, nodeID, "cdrom", false) }, func() error { return c.SetBootDevice(ctx, nodeID, "disk", true) },
	} {
		if err := call(); err != nil {
			t.Fatal(err)
		}
	}
	want = "DELETE /vmedia \n" + `POST /vmedia {"device_type":"cdrom","image_download_source":"http","image_url":"https://iso.example/t.iso"}` + "\n" +
		`PUT /management/boot_device {"boot_device":"cdrom","persistent":false}` + "\n" + `PUT /management/boot_device {"boot_device":"disk","persistent":true}`
	if s := strings.Join(got, "\n"); s != want {
		t.Fatalf("requests:\n%s", s)
	}
	got, status = nil, 200
	for _, call := range []func() error{
		func() error {
			return c.Assign(ctx, nodeID, portID, Image{Source: "file:///i", SHA256: "aa", Format: "raw", RootDisk: "d1"})
		},
		func() error { return c.Assign(ctx, nodeID, portID, Image{}) }, func() error { return c.Unassign(ctx, nodeID) },
		func() error { return c.PatchLogin(ctx, nodeID, "https://bmc.example", "u", "p") },
	} {
		if err := call(); err != nil {
			t.Fatal(err)
		}
	}
	want = `PATCH  [{"op":"add","path":"/instance_uuid","value":"` + portID + `"},{"op":"add","path":"/instance_info","value":{"image_checksum":"aa","image_disk_format":"raw","image_source":"file:///i","root_device":{"serial":"d1"}}}]` + "\n" +
		`PATCH  [{"op":"add","path":"/instance_uuid","value":"` + portID + `"},{"op":"add","path":"/instance_info","value":{}}]` + "\n" +
		`PATCH  [{"op":"remove","path":"/instance_uuid"},{"op":"add","path":"/instance_info","value":{}}]` + "\n" +
		`PATCH  [{"op":"add","path":"/driver_info/redfish_address","value":"https://bmc.example"},{"op":"add","path":"/driver_info/redfish_username","value":"u"},{"op":"add","path":"/driver_info/redfish_password","value":"p"}]`
	if s := strings.Join(got, "\n"); s != want {
		t.Fatalf("requests:\n%s", s)
	}
	for s, sentinel := range map[int]error{409: ErrRefused, 400: ErrRefused, 503: ErrUncertain, 200: ErrUncertain} {
		status = s
		if err := c.EraseDisks(ctx, nodeID); !errors.Is(err, sentinel) || strings.Contains(err.Error(), bmcLogin) {
			t.Errorf("status %d: %v", s, err)
		}
	}
	status = 200
	if err := c.PatchNode(ctx, spec()); err != nil {
		t.Fatal(err)
	}
	if s := got[len(got)-1]; !strings.HasPrefix(s, "PATCH ") || !strings.Contains(s, `{"op":"add","path":"/driver_info/redfish_password","value":"`+bmcLogin+`"}`) || !strings.Contains(s, `"path":"/properties"`) {
		t.Fatal(s)
	}
}

func TestMachineReads(t *testing.T) {
	answers := map[string]string{}
	c, _, _ := direct(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		key := strings.TrimPrefix(r.URL.Path, "/v1/nodes")
		if m := r.URL.Query().Get("marker"); m != "" {
			key += "?" + m
		}
		io.WriteString(w, answers[key])
	})
	ctx := t.Context()
	at := "/" + nodeID
	for body, want := range map[string]string{`[]`: "false", `[{"inserted":false}]`: "false", `[{"inserted":false},{"inserted":true}]`: "true", `[{}]`: "error", `null`: "error", `{}`: "error"} {
		answers[at+"/vmedia"] = body
		got, err := c.MediaInserted(ctx, nodeID)
		if (err != nil) != (want == "error") || err == nil && got != (want == "true") {
			t.Errorf("media %s: %t %v", body, got, err)
		}
	}
	for body, want := range map[string]string{`{"boot_device":"disk","persistent":true}`: "disk", `{"boot_device":null}`: "", `{}`: "error"} {
		answers[at+"/management/boot_device"] = body
		got, err := c.BootDevice(ctx, nodeID)
		if (err != nil) != (want == "error") || err == nil && got != want {
			t.Errorf("boot device %s: %q %v", body, got, err)
		}
	}
	answers[at], answers[at+"/firmware"] = `{"boot_mode":"uefi","secure_boot":false}`, `{"firmware":[{"component":"bios","current_version":"1.2"},{"component":"bmc","current_version":null}]}`
	if got, err := c.Baseline(ctx, nodeID); err != nil || fmt.Sprint(got) != "map[boot mode:uefi firmware bios:1.2 firmware bmc: secure boot:false]" {
		t.Errorf("baseline %v %v", got, err)
	}
	answers[""] = `{"nodes":[{"uuid":"` + nodeID + `","name":null,"provision_state":"active","instance_uuid":"` + portID + `"}],"next":"https://elsewhere.example/v1/nodes"}`
	answers["?"+nodeID] = `{"nodes":[{"uuid":"` + portID + `","name":"metal-m","provision_state":"enroll","instance_uuid":null}]}`
	if got, err := c.Assignments(ctx); err != nil || len(got) != 2 || got[nodeID].Instance != portID || got[portID].Name != "metal-m" || got[portID].Instance != "" {
		t.Errorf("assignments %+v %v", got, err)
	}
	answers["?"+nodeID] = answers[""] // a list that turns in a circle, or leaves a field out, is no answer
	if _, err := c.Assignments(ctx); !errors.Is(err, ErrRead) {
		t.Error(err)
	}
	answers[""] = `{"nodes":[{"uuid":"` + nodeID + `","provision_state":"active"}]}`
	if _, err := c.Assignments(ctx); !errors.Is(err, ErrRead) {
		t.Error(err)
	}
}

// The mark is in a record of its own that the first SetMark makes. No answer is not "no mark".
func TestMark(t *testing.T) {
	mark, status := "", 0
	c, _, _ := direct(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		const id = "5d3c0f6e-7f0b-4c43-9a35-6f1f6a0f2f61"
		if want := "/v1/chassis"; r.URL.Path != want+"/"+id && (r.Method != "POST" || r.URL.Path != want) {
			t.Errorf("%s %s", r.Method, r.URL)
		}
		switch {
		case status != 0:
			w.WriteHeader(status)
			return
		case mark == "" && r.Method != "POST":
			w.WriteHeader(404)
			return
		case r.Method == "POST":
			var in struct{ Extra map[string]string }
			if json.Unmarshal(b, &in) != nil {
				t.Error(string(b))
			}
			mark = in.Extra["proxcloud_mark"]
			w.WriteHeader(201)
		case r.Method == "PATCH":
			var in []struct{ Op, Path, Value string }
			if json.Unmarshal(b, &in) != nil || len(in) != 1 || in[0].Op != "add" || in[0].Path != "/extra/proxcloud_mark" {
				t.Error(string(b))
			}
			mark = in[0].Value
		}
		fmt.Fprintf(w, `{"uuid":%q,"extra":{"proxcloud_mark":%q}}`, id, mark)
	})
	for _, want := range []string{"", "one", "two"} {
		if want != "" {
			if err := c.SetMark(t.Context(), want); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := c.Mark(t.Context()); err != nil || got != want {
			t.Fatalf("mark %q %v, want %q", got, err, want)
		}
	}
	for _, status = range []int{401, 500, 503} {
		if _, err := c.Mark(t.Context()); !errors.Is(err, ErrRead) {
			t.Errorf("status %d: %v", status, err)
		}
		if c.SetMark(t.Context(), "three") == nil {
			t.Errorf("status %d: saved", status)
		}
	}
}

func TestDeleteNode(t *testing.T) {
	for _, tc := range []struct {
		put, del int
		want     error
	}{
		{202, 204, nil}, {404, 0, nil}, {202, 404, nil},
		{409, 0, ErrRefused}, {202, 409, ErrRefused}, {202, 500, ErrUncertain},
	} {
		t.Run(fmt.Sprintf("%d/%d", tc.put, tc.del), func(t *testing.T) {
			var calls []string
			c, _, _ := direct(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
				calls = append(calls, r.Method+" "+r.URL.Path)
				status := tc.put
				if r.Method == http.MethodDelete {
					status = tc.del
				}
				if status == 0 {
					t.Error("unexpected deletion")
					status = 500
				}
				w.WriteHeader(status)
				if status >= 400 {
					fmt.Fprint(w, bmcLogin)
				}
			})
			if err := c.DeleteNode(t.Context(), nodeID); !errors.Is(err, tc.want) || err != nil && strings.Contains(err.Error(), bmcLogin) {
				t.Fatalf("delete: %v, want %v", err, tc.want)
			}
			path := "/v1/nodes/" + nodeID
			want := "PUT " + path + "/maintenance"
			if tc.del != 0 {
				want += "\nDELETE " + path
			}
			if got := strings.Join(calls, "\n"); got != want {
				t.Fatalf("calls %q, want %q", got, want)
			}
		})
	}
}
