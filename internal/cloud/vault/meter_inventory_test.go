package vault

import "testing"

func TestVaultMeterExactInventory(t *testing.T) {
	for _, tt := range []struct {
		name         string
		root, nested []string
		keys         []string
		want         bool
	}{
		{"exact", []string{"shop/", "versioned"}, []string{"leaf"}, []string{"key"}, true},
		{"foreign leaf", []string{"shop/", "other"}, []string{"leaf"}, []string{"key"}, false},
		{"missing nested", []string{"shop/", "versioned"}, nil, []string{"key"}, false},
		{"duplicate", []string{"shop/", "shop/"}, []string{"leaf"}, []string{"key"}, false},
		{"foreign key equal count", []string{"shop/", "versioned"}, []string{"leaf"}, []string{"replacement"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := matchInventory([]string{"shop/leaf", "versioned"}, []string{"key"}, func(route string) ([]string, error) {
				switch route {
				case "secret/metadata":
					return tt.root, nil
				case "secret/metadata/shop":
					return tt.nested, nil
				case "transit/keys":
					return tt.keys, nil
				default:
					t.Fatal("non-metadata route")
					return nil, ErrInvalid
				}
			})
			if (got == nil) != tt.want {
				t.Fatalf("qualification = %v; want %v", got == nil, tt.want)
			}
		})
	}
}
