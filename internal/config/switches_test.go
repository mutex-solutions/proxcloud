package config

import (
	"strings"
	"testing"
)

func TestCodingProjects(t *testing.T) {
	t.Setenv("PROXCLOUD_CONFIG_FILE", t.TempDir()+"/absent")
	for _, value := range []string{"", "prj-one,prj-two", "*"} {
		t.Setenv("PROXCLOUD_CODING_PROJECTS", value)
		if c, err := Load(); err != nil || c.Server.CodingProjects != value {
			t.Fatalf("%q: %v", value, err)
		}
	}
}

// A switch that is neither true nor false stops the start and is named, instead of being off without a word.
func TestSwitchesAreTrueOrFalse(t *testing.T) {
	t.Setenv("PROXCLOUD_CONFIG_FILE", t.TempDir()+"/absent")
	for key, read := range map[string]func(*Config) bool{
		"PROXCLOUD_GITHUB_RUNNER_CONTROLLER":  func(c *Config) bool { return c.Server.GitHubRunnerController },
		"PROXCLOUD_GITHUB_BUILD_EXECUTOR":     func(c *Config) bool { return c.Server.GitHubBuildExecutor },
		"PROXCLOUD_UPLOAD_RESUMABLE":          func(c *Config) bool { return c.Server.UploadResumable },
		"PROXCLOUD_VAULT_METERING_ENABLED":    func(c *Config) bool { return c.Billing.VaultMetering },
		"PROXCLOUD_S3_PERIOD_POSTING_ENABLED": func(c *Config) bool { return c.Billing.S3PeriodPosting },
	} {
		t.Run(key, func(t *testing.T) {
			for value, on := range map[string]bool{"": false, "false": false, "true": true} {
				t.Setenv(key, value)
				if c, err := Load(); err != nil || read(c) != on {
					t.Fatalf("%q: %v", value, err)
				}
			}
			for _, value := range []string{"TRUE", "1", "yes"} {
				t.Setenv(key, value)
				if _, err := Load(); err == nil || !strings.Contains(err.Error(), key) {
					t.Fatalf("%q: %v", value, err)
				}
			}
		})
	}
}
