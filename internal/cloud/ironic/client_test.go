package ironic

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	nodeID   = "00000000-0000-4000-8000-000000000001"
	portID   = "00000000-0000-4000-8000-000000000002"
	bmcLogin = "bmc-secret-value"
	apiLogin = "api-secret-value"
)

func write(t *testing.T, name string, b []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func direct(t *testing.T, answer func(w http.ResponseWriter, r *http.Request, body []byte)) (*Client, *httptest.Server, string) {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(versionHeader) != Version {
			t.Errorf("%s %s without the API version", r.Method, r.URL.Path)
		}
		if user, pw, _ := r.BasicAuth(); user != "portal" || pw != apiLogin {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set(versionHeader, Version)
		b, _ := io.ReadAll(r.Body)
		answer(w, r, b)
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // refused handshakes
	srv.StartTLS()
	t.Cleanup(srv.Close)
	ca := write(t, "ca.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	c, err := NewDirect(srv.URL, ca, "portal", write(t, "password", []byte(apiLogin+"\n")))
	if err != nil {
		t.Fatal(err)
	}
	return c, srv, ca
}

func spec() NodeSpec {
	return NodeSpec{UUID: nodeID, MachineID: "m1", BMC: "https://bmc.example", SystemID: "/redfish/v1/Systems/1", Username: "admin", Password: bmcLogin,
		RootDisk: "disk-a", MAC: "02:00:00:00:00:01", Address: netip.MustParsePrefix("192.0.2.20/24"), Gateway: netip.MustParseAddr("192.0.2.1")}
}

func TestDirectReadsAndEnrols(t *testing.T) {
	var made map[string]any
	c, _, _ := direct(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/nodes/" + nodeID:
			io.WriteString(w, `{"uuid":"`+nodeID+`","name":"metal-m1","provision_state":"enroll","power_state":"power off","target_provision_state":null,"target_power_state":null,"maintenance":false,"instance_uuid":null}`)
		case "POST /v1/nodes":
			if json.Unmarshal(b, &made) != nil {
				t.Error("node is not JSON")
			}
			w.WriteHeader(201)
			w.Write(append(b, bytes.Repeat([]byte(" "), 10<<10)...))
		case "POST /v1/ports":
			if !strings.Contains(string(b), `"node_uuid":"`+nodeID+`"`) || !strings.Contains(string(b), `"address":"02:00:00:00:00:01"`) {
				t.Errorf("port: %s", b)
			}
			w.WriteHeader(201)
			w.Write(b)
		default:
			t.Error("unexpected", r.Method, r.URL)
		}
	})
	if err := c.CreateNode(t.Context(), spec()); err != nil {
		t.Fatal(err)
	}
	info := made["driver_info"].(map[string]any)
	root := made["properties"].(map[string]any)["root_device"].(map[string]any)
	if made["uuid"] != nodeID || made["name"] != "metal-m1" || made["driver"] != "redfish" || info["deploy_forces_oob_reboot"] != true || info["redfish_password"] != bmcLogin ||
		info["redfish_verify_ca"] != nil || root["serial"] != "disk-a" || !strings.Contains(string(mustJSON(made["network_data"])), `"netmask":"255.255.255.0"`) {
		t.Fatalf("node: %s", mustJSON(made))
	}
	if made["inspect_interface"] != "agent" {
		t.Fatalf("inspect interface: %v", made["inspect_interface"])
	}
	careful := spec()
	careful.OffOnly = true
	if err := c.CreateNode(t.Context(), careful); err != nil || made["inspect_interface"] != OffOnly {
		t.Fatalf("inspect interface: %v, %v", made["inspect_interface"], err)
	}
	if err := c.CreatePort(t.Context(), portID, nodeID, "02-00-00-00-00-01"); err != nil {
		t.Fatal(err)
	}
	if n, err := c.Node(t.Context(), nodeID); err != nil || n.Provision != "enroll" {
		t.Fatal(n, err)
	}
	if _, owner, err := c.AssignedNode(t.Context(), nodeID); err != nil || owner != "" {
		t.Fatal(owner, err)
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

func TestDirectVerifiesBothSides(t *testing.T) {
	c, srv, ca := direct(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) { w.WriteHeader(500) })
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	other := write(t, "other.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	stranger, err := NewDirect(srv.URL, other, "portal", write(t, "password", []byte(apiLogin)))
	if err != nil {
		t.Fatal(err)
	}
	if err := stranger.CreateNode(t.Context(), spec()); !errors.Is(err, ErrUncertain) {
		t.Fatalf("wrong CA: %v", err)
	}
	wrong, err := NewDirect(srv.URL, ca, "portal", write(t, "password", []byte("other")))
	if err != nil {
		t.Fatal(err)
	}
	if err := wrong.CreateNode(t.Context(), spec()); !errors.Is(err, ErrRefused) {
		t.Fatalf("wrong password: %v", err)
	}
	if _, err := wrong.Node(t.Context(), nodeID); !errors.Is(err, ErrRead) {
		t.Fatalf("wrong password on a read: %v", err)
	}
	if err := c.CreateNode(t.Context(), spec()); !errors.Is(err, ErrUncertain) {
		t.Fatalf("server fault: %v", err)
	}
	empty := write(t, "empty", []byte("\n"))
	for _, a := range [][4]string{{"http://engine.example", ca, "portal", other}, {"https://engine.example/v1", ca, "portal", other}, {srv.URL, empty, "portal", other},
		{srv.URL, ca, "por:tal", other}, {srv.URL, ca, "portal", empty}, {srv.URL, ca, "portal", empty + "-absent"}} {
		if _, err := NewDirect(a[0], a[1], a[2], a[3]); err == nil {
			t.Errorf("accepted %v", a)
		}
	}
	gateway, err := NewGateway("/run/gateway.sock")
	if err != nil {
		t.Fatal(err)
	}
	if err := gateway.CreatePort(t.Context(), portID, nodeID, "02:00:00:00:00:01"); !errors.Is(err, ErrRefused) {
		t.Fatalf("write through the read-only gateway: %v", err)
	}
}

// The engine may quote what it was sent. Neither the error nor the log may.
func TestWriteAnswersKeepSecretsOut(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	for _, tc := range []struct {
		status int
		want   error
	}{{400, ErrRefused}, {409, ErrExists}, {202, ErrUncertain}, {302, ErrUncertain}, {500, ErrUncertain}, {201, ErrUncertain}} {
		calls := 0
		c, _, _ := direct(t, func(w http.ResponseWriter, r *http.Request, b []byte) {
			calls++
			w.Header().Set("Location", "/v1/elsewhere")
			w.WriteHeader(tc.status)
			io.WriteString(w, `{"error_message":`)
			w.Write(b)
		})
		err := c.CreateNode(t.Context(), spec())
		if !errors.Is(err, tc.want) || calls != 1 {
			t.Errorf("status %d: %v, %d calls", tc.status, err, calls)
		}
		if s := err.Error() + logged.String(); strings.Contains(s, bmcLogin) || strings.Contains(s, apiLogin) {
			t.Errorf("status %d leaks a password: %s", tc.status, s)
		}
	}
}
