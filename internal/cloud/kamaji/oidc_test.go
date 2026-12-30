package kamaji

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func oidcWith(kv ...string) map[string]string {
	out := map[string]string{"issuerUrl": "https://id.example.com/realms/a", "clientId": "kube"}
	for i := 0; i < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	return out
}

// Every value the rule refuses, by the create and by SET_OIDC alike.
var refusedOIDC = map[string]map[string]string{
	"issuer over http":          oidcWith("issuerUrl", "http://id.example.com"),
	"issuer without a host":     oidcWith("issuerUrl", "https:///realms/a"),
	"issuer that is no url":     oidcWith("issuerUrl", "id.example.com"),
	"issuer with a query":       oidcWith("issuerUrl", "https://id.example.com/?a=b"),
	"issuer with a fragment":    oidcWith("issuerUrl", "https://id.example.com/#a"),
	"issuer with a user":        oidcWith("issuerUrl", "https://a:b@id.example.com"),
	"issuer with a line break":  oidcWith("issuerUrl", "https://id.example.com\n"),
	"issuer, bracket in path":   oidcWith("issuerUrl", "https://[2001:db8::1]/[a]"),
	"issuer, address with zone": oidcWith("issuerUrl", "https://[fe80::1%25eth0]/"),
	"issuer too long":           oidcWith("issuerUrl", "https://id.example.com/"+strings.Repeat("a", 2048)),
	"no client id":              oidcWith("clientId", ""),
	"client id with a space":    oidcWith("clientId", "kube --a"),
	"client id, line break":     oidcWith("clientId", "kube\nkey: value"),
	"client id too long":        oidcWith("clientId", strings.Repeat("a", 257)),
	"username claim, key":       oidcWith("usernameClaim", "a: b"),
	"username claim, colon":     oidcWith("usernameClaim", "email:"),
	"username prefix, comment":  oidcWith("usernamePrefix", "oidc: #"),
	"username prefix, quote":    oidcWith("usernamePrefix", `"oidc`),
	"username prefix, colon":    oidcWith("usernamePrefix", ":"),
	"username prefix too long":  oidcWith("usernamePrefix", strings.Repeat("a", 256)+":"),
	"groups claim, tab":         oidcWith("groupsClaim", "a\tb"),
	"groups prefix, carriage":   oidcWith("groupsPrefix", "a\rb"),
	"groups prefix, line sep":   oidcWith("groupsPrefix", "a\u2028b"),
	"algorithm that is unknown": oidcWith("signingAlgs", "HS256"),
	"algorithm none":            oidcWith("signingAlgs", "none"),
	"algorithms with a space":   oidcWith("signingAlgs", "RS256, ES256"),
	"algorithms, line break":    oidcWith("signingAlgs", "RS256\n---\nkey: value"),
	"algorithms without end":    oidcWith("signingAlgs", strings.Repeat("RS256,", 9)+"RS256"),
	"algorithms with a gap":     oidcWith("signingAlgs", "RS256,,ES256"),
}

func TestOIDCRule(t *testing.T) {
	d := testCfg().Defaults
	for name, oidc := range refusedOIDC {
		spec := testSpec()
		spec.OIDC = oidc
		if err := spec.ValidateCreate(d); err == nil || !strings.Contains(err.Error(), "oidc.") {
			t.Errorf("create, %s: %v", name, err)
		}
		before := map[string]any{"oidc": map[string]any{"issuerUrl": "https://old.example.com", "clientId": "old"}}
		values := jsonCopy(before)
		if err := SetOIDC(values, oidc); err == nil || !reflect.DeepEqual(values, before) {
			t.Errorf("change, %s: %v, values %v", name, err, values)
		}
	}
}

// What the rule accepts reaches the API server's arguments as it is, one argument each, and adds no object. The one
// exception is a prefix with a colon at its end.
func TestOIDCReachesTheAPIServerAsItIs(t *testing.T) {
	d := testCfg().Defaults
	objects := len(mustRenderCluster(t, "{}"))
	for _, oidc := range []map[string]string{
		oidcWith("usernameClaim", "email", "usernamePrefix", "-", "groupsClaim", "cognito:groups", "groupsPrefix", "corp/staff-", "signingAlgs", "RS256,ES256"),
		oidcWith("issuerUrl", "https://id.example.com:8443/a%20b/v2.0/", "clientId", "123-abc.apps.example.com", "usernameClaim", "https://example.com/claims#name",
			"usernamePrefix", "oidc:x", "groupsClaim", "groups", "groupsPrefix", "oidc::y", "signingAlgs", "PS512"),
		oidcWith("issuerUrl", "https://[2001:db8::1]:8443/realms/main", "usernameClaim", "sub", "usernamePrefix", "oidc-", "groupsClaim", "groups", "groupsPrefix", "oidc-",
			"signingAlgs", strings.Join(oidcSigningAlgs, ",")),
		oidcWith("issuerUrl", "https://[2001:db8::1]", "usernameClaim", "sub", "usernamePrefix", "oidc:", "groupsClaim", "groups", "groupsPrefix", "oidc:", "signingAlgs", "RS256"),
		oidcWith(), // the chart's defaults, the same as the last one
	} {
		spec := testSpec()
		spec.OIDC = oidc
		if err := spec.ValidateCreate(d); err != nil {
			t.Fatal(err)
		}
		values := map[string]any{}
		if err := SetOIDC(values, oidc); err != nil || !reflect.DeepEqual(values["oidc"], BuildValues(testCfg(), spec)["oidc"]) {
			t.Fatalf("create and change differ: %v, %v", values, err)
		}
		raw, err := json.Marshal(values)
		if err != nil {
			t.Fatal(err)
		}
		objs := mustRenderCluster(t, string(raw))
		if len(objs) != objects {
			t.Errorf("%d objects, %d without sign-in", len(objs), objects)
		}
		or := func(key, usual string) string {
			if oidc[key] == "" {
				return usual
			}
			return oidc[key]
		}
		// Up to chart 0.3.4 a prefix that ends with a colon, as its default does, is a key and no argument (docs/managed-k8s.md).
		prefix := func(arg string) any {
			if head, colon := strings.CutSuffix(arg, ":"); colon {
				return map[string]any{head: nil}
			}
			return arg
		}
		want := []any{"--shutdown-delay-duration=10s", "--oidc-issuer-url=" + oidc["issuerUrl"], "--oidc-client-id=" + oidc["clientId"],
			"--oidc-username-claim=" + or("usernameClaim", "sub"), prefix("--oidc-username-prefix=" + or("usernamePrefix", "oidc:")), "--oidc-groups-claim=" + or("groupsClaim", "groups"),
			prefix("--oidc-groups-prefix=" + or("groupsPrefix", "oidc:")), "--oidc-signing-algs=" + or("signingAlgs", "RS256")}
		if got := dig(find(objs, "KamajiControlPlane", "pc-c-1-kamaji-cp"), "spec", "apiServer", "extraArgs"); !reflect.DeepEqual(got, want) {
			t.Errorf("arguments %v, want %v", got, want)
		}
	}
}

// A cluster made before the rule can always be corrected: a block without the algorithms keeps the stored ones only when the
// API server knows them, and an empty issuer turns sign-in off whatever is stored or sent.
func TestSetOIDCOnStoredValues(t *testing.T) {
	stored := func(algs string) map[string]any {
		return map[string]any{"oidc": map[string]any{"issuerUrl": "http://old.example.com", "clientId": "a b", "signingAlgs": algs}}
	}
	for algs, want := range map[string]string{"ES256,RS256": "ES256,RS256", "RS256\nkey: value": "", "rs256": "", strings.Repeat("RS256,", 9) + "RS256": ""} {
		values := stored(algs)
		if err := SetOIDC(values, oidcWith()); err != nil {
			t.Fatalf("stored %q: %v", algs, err)
		}
		if got := digStr(values, "oidc", "signingAlgs"); got != want || digStr(values, "oidc", "clientId") != "kube" {
			t.Errorf("stored %q: %v", algs, values)
		}
		values = stored(algs)
		if err := SetOIDC(values, map[string]string{"clientId": "a b"}); err != nil || values["oidc"] != nil {
			t.Errorf("off, stored %q: %v, %v", algs, values, err)
		}
	}
}
