package externalservice

import "testing"

func TestProviderRegion(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  map[string]any
		want string
	}{
		{"none", nil, ""},
		{"one", map[string]any{"regions": map[string]any{"west": nil}}, "west"},
		{"explicit", map[string]any{
			"region": "west", "regions": map[string]any{"east": nil, "west": nil},
			"services": map[string]any{"compute": map[string]any{"east": true}},
		}, "west"},
		{"first enabled by name", map[string]any{
			"regions": map[string]any{"west": nil, "east": nil, "north": nil},
			"services": map[string]any{
				"compute":     map[string]any{"east": false, "west": true},
				"key-manager": map[string]any{"north": true},
			},
		}, "north"},
		{"no services on", map[string]any{
			"regions":  map[string]any{"west": nil, "east": nil},
			"services": map[string]any{"compute": map[string]any{"west": false, "east": false}},
		}, "east"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			es := &ExternalService{Config: tc.cfg}
			for name, read := range map[string]func() string{
				"Ceph": es.CephRegion, "PVE": es.PVERegion, "Kamaji": es.KamajiRegion,
				"Dbaas": es.DbaasRegion, "Sandbox": es.SandboxRegion,
			} {
				for i := range 100 {
					if got := read(); got != tc.want {
						t.Errorf("%s read %d: got %q, want %q", name, i, got, tc.want)
						break
					}
				}
			}
		})
	}
}

func TestServiceEnabledInRegion(t *testing.T) {
	svc := func(cfg map[string]any) *ExternalService { return &ExternalService{Config: cfg} }
	cases := []struct {
		name string
		es   *ExternalService
		slug string
		want bool
	}{
		{"no services map = everything on", svc(map[string]any{}), "key-manager", true},
		{"nil config = everything on", &ExternalService{}, "key-manager", true},
		{"enabled region", svc(map[string]any{"services": map[string]any{"key-manager": map[string]any{"RegionOne": true}}}), "key-manager", true},
		{"disabled region", svc(map[string]any{"services": map[string]any{"key-manager": map[string]any{"RegionOne": false}}}), "key-manager", false},
		{"slug absent from a non-empty map", svc(map[string]any{"services": map[string]any{"compute": map[string]any{"RegionOne": true}}}), "key-manager", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.es.ServiceEnabledInRegion(c.slug, "RegionOne"); got != c.want {
				t.Fatalf("got %v want %v", got, c.want)
			}
		})
	}
}
