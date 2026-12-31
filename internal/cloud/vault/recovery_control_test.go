package vault

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestVaultRecoveryControlUsesThePreSnapshotVersionAndCiphertext(t *testing.T) {
	const original = "vault:v1:original"
	version, marker, plain := 1, controlValue, controlValue
	minted := 0
	c := &Client{origin: "https://fixture.invalid/v1/", http: &http.Client{Transport: evidenceTransport(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("X-Vault-Token") != "fixture-evidence" || req.Header.Get("X-Vault-Namespace") != "" {
			t.Fatal("control used wrong credential or namespace")
		}
		var data string
		switch req.Method + " " + req.URL.RequestURI() {
		case "GET /v1/" + controlData + "?version=1":
			data = fmt.Sprintf(`{"data":{"marker":%q},"metadata":{"version":%d,"destroyed":false,"deletion_time":""}}`, marker, version)
		case "POST /v1/" + controlEncrypt:
			minted++
			data = `{"ciphertext":"` + original + `"}`
		case "POST /v1/" + controlDecrypt:
			var body map[string]string
			if json.NewDecoder(req.Body).Decode(&body) != nil || body["ciphertext"] != original {
				t.Fatal("did not verify original ciphertext")
			}
			decoded, _ := json.Marshal([]byte(plain))
			data = `{"plaintext":` + string(decoded) + `}`
		default:
			t.Fatal("unexpected control endpoint")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":` + data + `}`))}, nil
	})}}
	control, err := c.CaptureRecoveryControl(t.Context(), "fixture-evidence", RecoveryControl{})
	if err != nil || control.Version != 1 || control.Ciphertext != original {
		t.Fatal("no verified pre-snapshot evidence", err)
	}
	for _, change := range []func(){func() { version = 2 }, func() { marker = "wrong" }, func() { plain = "wrong" }} {
		version, marker, plain = 1, controlValue, controlValue
		change()
		if err := c.VerifyRecoveryControl(t.Context(), "fixture-evidence", control); err != ErrIdentity {
			t.Fatal("accepted mismatched recovery evidence", err)
		}
		if _, err := c.CaptureRecoveryControl(t.Context(), "fixture-evidence", control); err != ErrIdentity {
			t.Fatal("next snapshot did not check the control of the last one", err)
		}
	}
	if minted != 1 {
		t.Fatal("minted new ciphertext during verification")
	}
}

func TestVaultServiceLoginRotationReplacesOnlyTheThree(t *testing.T) {
	old, next := bootstrapRoles(), bootstrapRoles()
	for i, r := range []*AppRole{&next.Provisioner, &next.Evidence, &next.Snapshot} {
		r.SecretID = fmt.Sprintf("40000000-0000-4000-a000-%012d", i)
	}
	accessor := func(secret string) string { return "a" + secret[1:] }
	held, roleID, ttl := map[string][]string{}, map[string]string{}, map[string]int{}
	for name, l := range map[string]struct {
		AppRole
		ttl int
	}{provisionerPolicy: {old.Provisioner, 300}, evidencePolicy: {old.Evidence, 300}, snapshotPolicy: {old.Snapshot, 2700}, recoveryPolicy: {old.Recovery, 300}} {
		held[name], roleID[name], ttl[name] = []string{l.SecretID}, l.RoleID, l.ttl
	}
	held[evidencePolicy] = append(held[evidencePolicy], "50000000-0000-4000-a000-000000000000")
	wrongPolicy := ""
	c := &Client{origin: "https://fixture.invalid/v1/", http: &http.Client{Transport: evidenceTransport(func(req *http.Request) (*http.Response, error) {
		reply := func(status int, data string) (*http.Response, error) {
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(data))}, nil
		}
		body := map[string]string{}
		if req.Body != nil {
			_ = json.NewDecoder(req.Body).Decode(&body)
		}
		path := strings.TrimPrefix(req.URL.Path, "/v1/")
		switch path {
		case "auth/approle/login":
			for name, id := range roleID {
				if id == body["role_id"] && slices.Contains(held[name], body["secret_id"]) {
					policy := name
					if name == wrongPolicy {
						policy = "root"
					}
					return reply(200, fmt.Sprintf(`{"auth":{"client_token":"t-%s","accessor":"a","policies":[%q],"token_policies":[%q],"token_type":"service","lease_duration":%d,"renewable":true}}`, name, policy, policy, ttl[name]))
				}
			}
			return reply(400, `{"errors":["invalid role or secret ID"]}`)
		case "auth/token/revoke-self":
			return reply(204, "")
		}
		name, op, _ := strings.Cut(strings.TrimPrefix(path, "auth/approle/role/"), "/")
		if held[name] == nil || name == recoveryPolicy || req.Header.Get("X-Vault-Token") != "t-"+recoveryPolicy {
			t.Fatal("unexpected request", path)
		}
		switch op {
		case "custom-secret-id":
			if slices.Contains(held[name], body["secret_id"]) {
				return reply(500, `{"errors":["registered"]}`)
			}
			held[name] = append(held[name], body["secret_id"])
			return reply(200, `{}`)
		case "secret-id/lookup":
			if !slices.Contains(held[name], body["secret_id"]) {
				return reply(204, "")
			}
			return reply(200, fmt.Sprintf(`{"data":{"secret_id_accessor":%q}}`, accessor(body["secret_id"])))
		case "secret-id":
			var keys []string
			for _, s := range held[name] {
				keys = append(keys, accessor(s))
			}
			raw, _ := json.Marshal(map[string]any{"data": map[string]any{"keys": keys}})
			return reply(200, string(raw))
		case "secret-id-accessor/destroy":
			held[name] = slices.DeleteFunc(held[name], func(s string) bool { return accessor(s) == body["secret_id_accessor"] })
			return reply(204, "")
		}
		t.Fatal("unexpected operation", op)
		return nil, nil
	})}}
	wrongPolicy = provisionerPolicy
	if err := c.RotateServiceLogins(t.Context(), old.Recovery, next); err != ErrIdentity || !slices.Contains(held[provisionerPolicy], old.Provisioner.SecretID) {
		t.Fatal("removed a login before the new one was proven", err)
	}
	wrongPolicy = ""
	for range 2 { // the second pass finds the SecretIDs registered
		if err := c.RotateServiceLogins(t.Context(), old.Recovery, next); err != nil {
			t.Fatal(err)
		}
		for name, l := range map[string]AppRole{provisionerPolicy: next.Provisioner, evidencePolicy: next.Evidence, snapshotPolicy: next.Snapshot, recoveryPolicy: old.Recovery} {
			if !slices.Equal(held[name], []string{l.SecretID}) {
				t.Error("wrong logins left", name)
			}
		}
	}
	if err := c.RotateServiceLogins(t.Context(), old.BreakGlass, next); err == nil {
		t.Error("another login could rotate")
	}
}
