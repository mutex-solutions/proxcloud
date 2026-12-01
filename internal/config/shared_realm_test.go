package config

import (
	"strings"
	"testing"
)

// With the customer realm as an operator realm every customer account is an operator: the API must not start
// like that unless the development switch says so.
func TestSharedCustomerAndOperatorRealmRefusesToStart(t *testing.T) {
	const customers, operators = "https://id.example.test/realms/customers", "https://id.example.test/realms/operators"
	for _, c := range []struct {
		name                  string
		main, admin, adminAPI string
		allow                 string
		refused               bool
	}{
		{"separate realms", customers, operators, operators, "", false},
		{"no realm configured", "", "", "", "", false},
		{"only operators configured", "", operators, operators, "", false},
		{"operator console in the customer realm", customers, customers, operators, "", true},
		{"admin API in the customer realm", customers, operators, customers, "", true},
		{"one realm for all three", customers, customers, customers, "", true},
		{"a trailing slash is the same realm", customers, customers + "/", operators, "", true},
		{"one realm, development switch on", customers, customers, customers, "true", false},
		{"one realm, switch set to something else", customers, customers, customers, "1", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("PROXCLOUD_CONFIG_FILE", t.TempDir()+"/absent")
			t.Setenv("PROXCLOUD_DB_URL", "postgres://primary/db")
			t.Setenv("AUTH_MAIN_OAUTH2_ISSUER_URI", c.main)
			t.Setenv("AUTH_ADMIN_OAUTH2_ISSUER_URI", c.admin)
			t.Setenv("AUTH_ADMIN_API_OAUTH2_ISSUER_URI", c.adminAPI)
			t.Setenv("PROXCLOUD_AUTH_ALLOW_SHARED_REALM", c.allow)
			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			err = cfg.Validate()
			if c.refused {
				if err == nil || !strings.Contains(err.Error(), "PROXCLOUD_AUTH_ALLOW_SHARED_REALM") {
					t.Fatalf("started with a shared realm: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("refused: %v", err)
			}
		})
	}
}
