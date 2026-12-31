package ironic

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

const nodeJSON = `{"uuid":"` + nodeID + `","name":"metal-m1","driver":"redfish","driver_info":{"redfish_system_id":"/redfish/v1/Systems/1","redfish_password":"******"},
"provision_state":"clean failed","target_provision_state":"manageable","power_state":null,"target_power_state":null,"maintenance":true,"fault":"clean failure",
"instance_uuid":null,"inspection_finished_at":"2026-12-01T00:00:00+00:00","properties":{"skip_block_devices":[]}}`

func TestRecord(t *testing.T) {
	status, body := 200, nodeJSON
	c, _, _ := direct(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) { w.WriteHeader(status); io.WriteString(w, body) })
	n, err := c.Record(t.Context(), nodeID)
	if err != nil || n.Provision != "clean failed" || n.Pending || n.Switching || !n.Maintenance || n.Fault != "clean failure" || n.Assigned || !n.SkipsDisks || n.Power != "" || n.SystemID != "/redfish/v1/Systems/1" || n.Inspected == "" {
		t.Fatalf("%+v %v", n, err)
	}
	for old, now := range map[string]string{`"clean failed"`: `"cleaning"`, `"target_power_state":null`: `"target_power_state":"power off"`} {
		body = strings.Replace(nodeJSON, old, now, 1)
		if n, err := c.Record(t.Context(), nodeID); err != nil || !n.Pending || n.Switching != strings.Contains(now, "power") {
			t.Errorf("%s: %+v %v", now, n, err)
		}
	}
	// Only the engine's own "not found" says that there is no record. A field it leaves out is not an answer.
	for _, field := range []string{`"maintenance"`, `"instance_uuid"`, `"target_power_state"`, `"properties"`} {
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
