//go:build integration

package integration

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A stored credential of a provider goes only to the server it was entered for: a save with another address needs it again,
// on every route that takes the address. The answer of the metrics test does not repeat what the server replied.
func TestStoredCredentialStaysWithItsAddress(t *testing.T) {
	rig := newAttachRig(t)
	const original = `{"source":"prometheus","prometheus":{"url":"https://old.example/prometheus"}}`
	code, out := rig.do(t, http.MethodPost, "/admin/service", `{"name":"dns",
		"config":{"provider":"powerdns","apiUrl":"https://dns.example","region":"r1","metrics":`+original+`},
		"secret":{"apiKey":"stored-key"},"prometheusAuth":{"bearerToken":"stored-token"}}`)
	data, _ := out["data"].(map[string]any)
	id, _ := data["id"].(string)
	if code != http.StatusOK || id == "" || data["prometheusAuth"] != nil || data["secret"] != nil {
		t.Fatalf("create provider: status %d, expected an id and no credentials", code)
	}
	checkStored := func(key, want, cleared string) {
		t.Helper()
		row := rig.stored(t, id)
		secret, _ := row["secret"].(map[string]any)
		ciphertext, _ := secret[key].(string)
		if row["prometheusAuth"] != nil || secret[cleared] != nil || ciphertext == want || rig.enc.Decrypt(ciphertext) != want {
			t.Fatalf("expected only encrypted %s, not %s or prometheusAuth", key, cleared)
		}
	}
	checkStored("prometheusBearerToken", "stored-token", "prometheusBasicPassword")
	put := func(path, body string, want int) {
		t.Helper()
		code, out := rig.do(t, http.MethodPut, "/admin/service/"+id+path, body)
		if code != want || want == http.StatusBadRequest && !strings.Contains(fmt.Sprint(out), "Enter the credential again") {
			t.Fatalf("PUT /service/{id}%s: status %d, want %d with credential check", path, code, want)
		}
	}
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, got)
	}))
	defer srv.Close()

	moved := `{"source":"prometheus","prometheus":{"url":"` + srv.URL + `"}`
	put("/metrics-config", moved+`,"prometheusAuth":{"bearerToken":""}}`, http.StatusBadRequest)
	for _, path := range []string{"", "/update"} {
		put(path, `{"config":{"metrics":`+moved+`}}}`, http.StatusBadRequest)
		put(path, `{"config":{"apiUrl":"`+srv.URL+`"},"secret":{"apiKey":""}}`, http.StatusBadRequest)
		// Both connection saves take the same top-level credentials as the Metrics tab.
		put(path, `{"config":{"metrics":`+moved+`}},"prometheusAuth":{"bearerToken":"","basicPassword":"new-password"}}`, http.StatusBadRequest)
		put(path, `{"config":{"metrics":`+moved+`}},"prometheusAuth":{"bearerToken":"-","basicPassword":"new-password"}}`, http.StatusOK)
		checkStored("prometheusBasicPassword", "new-password", "prometheusBearerToken")
		put(path, `{"config":{"metrics":`+original+`},"prometheusAuth":{"basicPassword":"-","bearerToken":"stored-token"}}`, http.StatusOK)
		checkStored("prometheusBearerToken", "stored-token", "prometheusBasicPassword")
	}
	// Taking the address away first is no way round it.
	put("/metrics-config", `{"source":"none","prometheus":{"url":""}}`, http.StatusOK)
	put("/metrics-config", moved+`}`, http.StatusBadRequest)

	// Entered again, even the same one, it goes to the new address.
	put("", `{"config":{"apiUrl":"`+srv.URL+`"},"secret":{"apiKey":"stored-key"}}`, http.StatusOK)
	put("/metrics-config", moved+`,"prometheusAuth":{"bearerToken":"stored-token"}}`, http.StatusOK)
	put("/metrics-config", `{"source":"prometheus","prometheus":{"url":"`+srv.URL+`/prometheus"}}`, http.StatusOK)

	code, out = rig.do(t, http.MethodPost, "/admin/service/"+id+"/metrics-test", "")
	if text := fmt.Sprint(out); code != http.StatusOK || got != "Bearer stored-token" || !strings.Contains(text, "HTTP 401") || strings.Contains(text, "stored-token") {
		t.Fatalf("metrics test: status %d, expected authenticated request and redacted 401", code)
	}
}

// A Proxmox provider has a list of addresses, and its token goes to each of them: one that is added needs the token again,
// in a save and in a connection test. An address that is left out or changes its place does not.
func TestProxmoxTokenStaysWithItsAddresses(t *testing.T) {
	rig := newAttachRig(t)
	a, b, c := newMemberPVE(t, 0, "n1=192.0.2.1"), newMemberPVE(t, 0, "n1=192.0.2.1"), newMemberPVE(t, 0, "n1=192.0.2.1")
	id := rig.mustAddPVE(t, pveBody("A", "sg1", a.url, nil, nil))
	const refusal = "Enter the credential again"
	send := func(method, path, body string, refused bool) {
		t.Helper()
		code, out := rig.do(t, method, path, body)
		if got := code == http.StatusBadRequest && strings.Contains(fmt.Sprint(out), refusal); got != refused || !refused && code != http.StatusOK {
			t.Errorf("%s %s %s: %d %v, refused want %v", method, path, body, code, out, refused)
		}
	}
	test := "/admin/service/proxmox/auth?checks=all&externalServiceId=" + id
	for _, cfg := range []string{`"apiUrl":"` + b.url + `"`, `"apiUrls":["` + b.url + `"]`, `"apiUrls":["` + a.url + `","` + b.url + `"]`} {
		for _, path := range []string{"", "/update"} {
			send(http.MethodPut, "/admin/service/"+id+path, `{"config":{`+cfg+`}}`, true)
			send(http.MethodPut, "/admin/service/"+id+path, `{"config":{`+cfg+`},"secret":{"tokenSecret":""}}`, true)
		}
		send(http.MethodPost, test, `{`+cfg+`}`, true)
	}
	if n := b.calls.Load(); n != 0 {
		t.Fatalf("the new address was asked %d times", n)
	}
	send(http.MethodPost, test, `{"apiUrl":"`+b.url+`","tokenId":"t@pve!t","tokenSecret":"s"}`, false)
	send(http.MethodPost, test, `{"apiUrl":"`+a.url+`/"}`, false)

	// Entered again, even the same one, it goes to the new address. What is stored can then be put in another order.
	send(http.MethodPut, "/admin/service/"+id, `{"config":{"apiUrls":["`+b.url+`"]},"secret":{"tokenSecret":"s"}}`, false)
	send(http.MethodPut, "/admin/service/"+id, `{"config":{"apiUrl":"`+b.url+`","apiUrls":["`+a.url+`/api2/json"]}}`, false)
	send(http.MethodPut, "/admin/service/"+id, `{"config":{"apiUrls":[]}}`, false)
	send(http.MethodPut, "/admin/service/"+id, `{"config":{"apiUrls":["`+a.url+`"]}}`, true)

	// The read-only tokens an operator entered go to the same addresses.
	send(http.MethodPut, "/admin/service/"+id, `{"secret":{"seedInventoryTokenSecret":"r"}}`, false)
	send(http.MethodPut, "/admin/service/"+id, `{"config":{"apiUrl":"`+c.url+`"},"secret":{"tokenSecret":"s"}}`, true)
	send(http.MethodPut, "/admin/service/"+id, `{"config":{"apiUrl":"`+c.url+`"},"secret":{"tokenSecret":"s","seedInventoryTokenSecret":"r"}}`, false)

	// Nobody knows the secret of a block volumes token that the portal made: it is replaced, or cleared and made anew.
	const gateway = `"config":{"csiGatewayTokenId":"csi@pve!gateway"%s},"secret":{"tokenSecret":"s","seedInventoryTokenSecret":"r"%s}`
	send(http.MethodPut, "/admin/service/"+id, `{`+fmt.Sprintf(gateway, "", `,"csiGatewaySecret":"g"`)+`}`, false)
	send(http.MethodPut, "/admin/service/"+id, `{`+fmt.Sprintf(gateway, `,"apiUrl":"`+a.url+`"`, "")+`}`, true)
	send(http.MethodPut, "/admin/service/"+id, `{`+fmt.Sprintf(gateway, `,"apiUrl":"`+a.url+`"`, `,"csiGatewaySecret":"g"`)+`}`, false)
	send(http.MethodPut, "/admin/service/"+id, `{"config":{"apiUrl":"`+c.url+`","csiGatewayTokenId":""},"secret":{"tokenSecret":"s","seedInventoryTokenSecret":"r"}}`, false)
	if secret, _ := rig.stored(t, id)["secret"].(map[string]any); secret["csiGatewaySecret"] != nil {
		t.Error("the gateway token is still there")
	}
}
