package metal

import (
	"encoding/json"
	"flag"
	"os"
	"testing"
)

var update = flag.Bool("update", false, "write the golden files")

func TestConfigDrive(t *testing.T) {
	o := RentalSelection{Name: "db-1", SSHKey: "ssh-ed25519 AAAA user@example\n"}
	b := NetworkBinding{NetworkRequest: NetworkRequest{CIDR: "10.1.2.0/23", IP: "10.1.3.9"}, Gateway: "10.1.2.1"}
	got, err := json.MarshalIndent(configDrive("00000000-0000-4000-8000-000000000001", o, b, "02:00:00:00:00:01", []string{"192.0.2.53", "192.0.2.54"}, 1450), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	const file = "testdata/configdrive.json"
	if *update {
		if err := os.WriteFile(file, append(got, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil || string(want) != string(got)+"\n" {
		t.Fatalf("config drive:\n%s\n%v", got, err)
	}
}
