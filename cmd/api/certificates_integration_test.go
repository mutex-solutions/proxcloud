//go:build integration

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/config"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// Which authorities a site offers: none after an install, none while the maintenance jobs that would renew are off, and none at
// all without an encryption key. A CA file that cannot be read stops the start.
func TestCertificateAuthoritiesOfASite(t *testing.T) {
	db := timerDB(t)
	keys, err := textcrypt.NewBlobKeys("v1", map[string]string{"v1": strings.Repeat("k", 32)})
	if err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(empty, []byte("nothing"), 0o600); err != nil {
		t.Fatal(err)
	}
	const directory = "https://ca.example/dir"
	for name, c := range map[string]struct {
		set    func(*config.Config)
		keys   *textcrypt.BlobKeys
		want   string
		failed bool
	}{
		"as installed":        {func(*config.Config) {}, keys, "", false},
		"both":                {func(c *config.Config) { c.Certificates.LetsEncrypt, c.Certificates.TestDirectory = true, directory }, keys, "letsencrypt test", false},
		"maintenance off":     {func(c *config.Config) { c.Certificates.LetsEncrypt, c.Jobs.MaintenanceOff = true, true }, keys, "", false},
		"no encryption key":   {func(c *config.Config) { c.Certificates.LetsEncrypt = true }, nil, "no engine", false},
		"a file without a CA": {func(c *config.Config) { c.Certificates.TestDirectory, c.Certificates.TestCAFile = directory, empty }, keys, "", true},
		"a file that is gone": {func(c *config.Config) {
			c.Certificates.TestDirectory, c.Certificates.TestCAFile = directory, empty+".no"
		}, keys, "", true},
	} {
		var cfg config.Config
		c.set(&cfg)
		jobs := durablejobs.New(db)
		e, err := certificateEngine(t.Context(), &cfg, db, jobs, c.keys, &project.Handler{}, &dnsnames.Credentials{})
		if (err != nil) != c.failed {
			t.Errorf("%s: %v", name, err)
		}
		if err != nil {
			continue
		}
		got := "no engine"
		if e != nil {
			var ids []string
			for _, a := range e.Authorities {
				ids = append(ids, a.ID)
			}
			got = strings.Join(ids, " ")
		}
		if got == "" && !cfg.Jobs.MaintenanceOff && (e.Workers != 1 || e.Poll < time.Minute) {
			t.Errorf("%s: %d workers ask the database every %v for orders that nobody can make", name, e.Workers, e.Poll)
		}
		if got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}
