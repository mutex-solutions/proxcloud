package project

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
)

// The native create (the console, the MCP tool) and the SDK create give a sandbox the same policy for the same
// rules: one engine, two request shapes.
func TestNativeAndSDKCreateRenderTheSamePolicy(t *testing.T) {
	for name, tc := range map[string]struct{ native, sdk string }{
		"no rules":             {`{"template":"base"}`, `{"templateID":"base"}`},
		"no internet":          {`{"template":"base","network":{"allowInternet":false}}`, `{"templateID":"base","allow_internet_access":false}`},
		"allow list, address":  {`{"template":"base","network":{"allowInternet":false,"allowOut":["1.2.3.4","8.8.4.0/24"]}}`, `{"templateID":"base","allow_internet_access":false,"network":{"allowOut":["1.2.3.4","8.8.4.0/24"]}}`},
		"allow list, domain":   {`{"template":"base","network":{"allowInternet":false,"allowOut":["example.com","*.example.org"]}}`, `{"templateID":"base","network":{"allowOut":["example.com","*.example.org"],"denyOut":["0.0.0.0/0"]}}`},
		"deny list":            {`{"template":"base","network":{"denyOut":["1.0.0.0/8"],"allowOut":["1.2.3.4"]}}`, `{"templateID":"base","network":{"denyOut":["1.0.0.0/8"],"allowOut":["1.2.3.4"]}}`},
		"allow list, resolver": {`{"template":"base","network":{"allowInternet":false,"allowOut":["a.io"],"dnsServers":["1.1.1.1"]}}`, `{"templateID":"base","allow_internet_access":false,"network":{"allowOut":["a.io"],"dnsServers":["1.1.1.1"]}}`},
	} {
		var data map[string]any
		if err := json.Unmarshal([]byte(tc.native), &data); err != nil {
			t.Fatal(err)
		}
		spec, err := sandbox.SpecFromData("p1", data)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var body e2bCreateBody
		if err := json.Unmarshal([]byte(tc.sdk), &body); err != nil {
			t.Fatal(err)
		}
		sdk := body.Network.policy(body.AllowInternetAccess)
		if err := spec.Network.Validate(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		a, errA := sandbox.BuildEgressPolicy("sb-p1", "sbx-00000001", sandbox.LabelSandboxID, sandbox.SandboxOwner("uid-1"), spec.Network)
		b, errB := sandbox.BuildEgressPolicy("sb-p1", "sbx-00000001", sandbox.LabelSandboxID, sandbox.SandboxOwner("uid-1"), sdk)
		if errA != nil || errB != nil || !reflect.DeepEqual(a, b) {
			ja, _ := json.Marshal(a)
			jb, _ := json.Marshal(b)
			t.Errorf("%s: native and SDK policies differ (%v, %v):\n%s\n%s", name, errA, errB, ja, jb)
		}
		if spec.Network.AllowsInternet() != sdk.AllowsInternet() {
			t.Errorf("%s: allowInternetAccess differs", name)
		}
	}
}
