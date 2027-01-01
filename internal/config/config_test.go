package config

import (
	"os"
	"strings"
	"testing"
)

func TestOperatorMetrics(t *testing.T) {
	path := t.TempDir() + "/application.yml"
	t.Setenv("PROXCLOUD_CONFIG_FILE", path)
	t.Setenv("PROXCLOUD_DB_URL", "postgres://primary/db")
	for _, key := range []string{"ADDR", "TOKEN", "TLS_CERT", "TLS_KEY"} {
		t.Setenv("PROXCLOUD_METRICS_"+key, "")
	}
	load := func() *Config {
		t.Helper()
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := load()
	if c.Metrics.Addr != "" || c.Validate() != nil {
		t.Fatal("metrics not off by default")
	}
	c.Metrics.Addr = ":9464"
	for _, token := range []string{"", strings.Repeat("a", 31), strings.Repeat(" ", 32)} {
		c.Metrics.Token = token
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "PROXCLOUD_METRICS_TOKEN") || token != "" && strings.Contains(err.Error(), token) {
			t.Fatal("invalid bearer accepted or echoed")
		}
	}
	token := strings.Repeat("b", 32)
	yaml := "proxcloud:\n  metrics:\n    addr: ':9464'\n    token: " + token + "\n    tls-cert: cert.pem\n    tls-key: key.pem\n"
	if err := os.WriteFile(path, []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}
	c = load()
	if c.Validate() != nil || c.Metrics.Addr != ":9464" || c.Metrics.Token != token || c.Metrics.TLSCert != "cert.pem" || c.Metrics.TLSKey != "key.pem" {
		t.Fatal("invalid metrics settings from YAML")
	}
	for _, path := range []*string{&c.Metrics.TLSCert, &c.Metrics.TLSKey} {
		old := *path
		*path = ""
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "PROXCLOUD_METRICS_TLS_") || strings.Contains(err.Error(), token) {
			t.Fatal("incomplete TLS pair accepted or bearer echoed")
		}
		*path = old
	}
	t.Setenv("PROXCLOUD_METRICS_ADDR", ":9465")
	t.Setenv("PROXCLOUD_METRICS_TOKEN", token+"c")
	t.Setenv("PROXCLOUD_METRICS_TLS_CERT", "other.crt")
	t.Setenv("PROXCLOUD_METRICS_TLS_KEY", "other.key")
	c = load()
	if c.Validate() != nil || c.Metrics.Addr != ":9465" || c.Metrics.Token != token+"c" || c.Metrics.TLSCert != "other.crt" || c.Metrics.TLSKey != "other.key" {
		t.Fatal("environment did not override YAML")
	}
	c.Metrics.TLSCert, c.Metrics.TLSKey = "", ""
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}

// Helm and Compose use these settings together. The OTLP variables are read
// independently by observability.InitTracing, not by Load.
func TestMonitoringDeploymentEnv(t *testing.T) {
	t.Setenv("PROXCLOUD_CONFIG_FILE", t.TempDir()+"/absent")
	t.Setenv("PROXCLOUD_DB_URL", "postgres://primary/db")
	t.Setenv("PROXCLOUD_METRICS_ADDR", ":9464")
	t.Setenv("PROXCLOUD_METRICS_TOKEN", strings.Repeat("x", 64))
	t.Setenv("PROXCLOUD_METRICS_TLS_CERT", "/etc/proxcloud/metrics/tls.crt")
	t.Setenv("PROXCLOUD_METRICS_TLS_KEY", "/etc/proxcloud/metrics/tls.key")
	t.Setenv("PROXCLOUD_PROJECT_METRICS_ENABLED", "true")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if !c.Server.ProjectMetricsEnabled || c.Metrics.Addr != ":9464" || c.Metrics.Token != os.Getenv("PROXCLOUD_METRICS_TOKEN") ||
		c.Metrics.TLSCert != "/etc/proxcloud/metrics/tls.crt" || c.Metrics.TLSKey != "/etc/proxcloud/metrics/tls.key" {
		t.Fatal("monitoring settings did not reach the API")
	}
}

func TestMetalAOptIn(t *testing.T) {
	t.Setenv("PROXCLOUD_CONFIG_FILE", t.TempDir()+"/absent")
	for _, v := range []string{"", "false", "true", "mistyped"} {
		t.Setenv("PROXCLOUD_METAL_A_ENABLED", v)
		c, err := Load()
		if v == "mistyped" {
			if err == nil || !strings.Contains(err.Error(), "PROXCLOUD_METAL_A_ENABLED") {
				t.Fatalf("invalid flag did not fail closed: %v", err)
			}
		} else if err != nil || c.MetalAEnabled != (v == "true") {
			t.Fatalf("configuration for %q: %v, %v", v, c, err)
		}
	}
}

func TestMetalIronicSiteOptIn(t *testing.T) {
	t.Setenv("PROXCLOUD_CONFIG_FILE", t.TempDir()+"/absent")
	for _, tc := range []struct {
		flag, site, socket string
		ok                 bool
	}{{"false", "", "", true}, {"true", "", "", true}, {"false", "site", "/gateway", false}, {"true", "", "/gateway", false}, {"true", "site", "", false}, {"true", "site", "/gateway", true}} {
		t.Setenv("PROXCLOUD_METAL_A_ENABLED", tc.flag)
		t.Setenv("PROXCLOUD_METAL_IRONIC_SITE", tc.site)
		t.Setenv("PROXCLOUD_METAL_IRONIC_GATEWAY_SOCKET", tc.socket)
		c, err := Load()
		if (err == nil) != tc.ok || err == nil && (c.MetalIronicSite != tc.site || c.MetalIronicGateway != tc.socket) {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
}

func TestMetalDeliveryOptIn(t *testing.T) {
	t.Setenv("PROXCLOUD_CONFIG_FILE", t.TempDir()+"/absent")
	t.Setenv("PROXCLOUD_METAL_A_ENABLED", "true")
	t.Setenv("PROXCLOUD_METAL_IRONIC_SITE", "site")
	t.Setenv("PROXCLOUD_METAL_IRONIC_GATEWAY_SOCKET", "/gateway")
	for _, v := range []string{"", "false", "true", "yes"} {
		t.Setenv("PROXCLOUD_METAL_DELIVERY_ENABLED", v)
		c, err := Load()
		if (err != nil) != (v == "yes") || err == nil && c.MetalDeliveryEnabled != (v == "true") {
			t.Fatal(v, err)
		}
	}
	t.Setenv("PROXCLOUD_METAL_DELIVERY_ENABLED", "true")
	t.Setenv("PROXCLOUD_METAL_IRONIC_SITE", "")
	t.Setenv("PROXCLOUD_METAL_IRONIC_GATEWAY_SOCKET", "")
	if _, err := Load(); err == nil {
		t.Fatal("delivery without site")
	}
}

func TestDurableJobsNoRabbitDefaultAndMigrationGuard(t *testing.T) {
	t.Setenv("PROXCLOUD_CONFIG_FILE", t.TempDir()+"/absent")
	t.Setenv("PROXCLOUD_DB_URL", "postgres://primary/db")
	t.Setenv("PROXCLOUD_DB_READ_URL", "postgres://history/db")
	t.Setenv("PROXCLOUD_RABBITMQ_HOST", "")
	t.Setenv("PROXCLOUD_JOBS_RABBIT_FANOUT", "")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if err = c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.DB.URL == c.DB.ReadURL || c.Jobs.WorkerConcurrency != 2 {
		t.Fatalf("wrong primary/stats defaults: %+v", c)
	}
	c.Jobs.RabbitFanout = true
	if err = c.Validate(); err == nil || !strings.Contains(err.Error(), "drain/reconcile") {
		t.Fatalf("legacy lost-jobs migration not guarded: %v", err)
	}
}

func TestReminderOutboxOptInRequiresStrictKeyButNeverDispatch(t *testing.T) {
	t.Setenv("PROXCLOUD_CONFIG_FILE", t.TempDir()+"/absent")
	t.Setenv("PROXCLOUD_DB_URL", "postgres://primary/db")
	t.Setenv("PROXCLOUD_JOBS_RABBIT_FANOUT", "")
	t.Setenv("PROXCLOUD_ENCRYPTION_DEFAULT_KEY", "legacy-short")
	t.Setenv("PROXCLOUD_MAIL_REMINDER_OUTBOX_ENABLED", "")
	c, err := Load()
	if err != nil || c.Mail.ReminderOutboxEnabled || c.Validate() != nil {
		t.Fatal("legacy default changed")
	}
	t.Setenv("PROXCLOUD_MAIL_REMINDER_OUTBOX_ENABLED", "true")
	c, err = Load()
	if err != nil || c.Validate() == nil {
		t.Fatal("short key accepted for durable reminders")
	}
	t.Setenv("PROXCLOUD_ENCRYPTION_DEFAULT_KEY", strings.Repeat("fixture-only-", 3))
	c, err = Load()
	if err != nil || !c.Mail.ReminderOutboxEnabled || c.Validate() != nil {
		t.Fatalf("durable enqueue configuration rejected: %v", err)
	}
	t.Setenv("PROXCLOUD_MAIL_REMINDER_OUTBOX_ENABLED", "private-invalid-canary")
	if _, err := Load(); err == nil || strings.Contains(err.Error(), "canary") {
		t.Fatal("malformed opt-in accepted or echoed")
	}
}

func TestDurableJobBounds(t *testing.T) {
	t.Setenv("PROXCLOUD_CONFIG_FILE", t.TempDir()+"/absent")
	t.Setenv("PROXCLOUD_DB_URL", "postgres://primary/db")
	t.Setenv("PROXCLOUD_JOBS_RABBIT_FANOUT", "")
	for _, value := range []string{"0", "-1", "17"} {
		t.Setenv("PROXCLOUD_JOBS_WORKER_CONCURRENCY", value)
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if c.Validate() == nil {
			t.Fatalf("unbounded worker concurrency %s", value)
		}
	}
	t.Setenv("PROXCLOUD_JOBS_WORKER_CONCURRENCY", "garbage-canary-do-not-echo")
	if _, err := Load(); err == nil || strings.Contains(err.Error(), "garbage-canary") {
		t.Fatalf("malformed concurrency not safely rejected: %v", err)
	}
	t.Setenv("PROXCLOUD_JOBS_WORKER_CONCURRENCY", "2")
	t.Setenv("PROXCLOUD_JOBS_POLL_INTERVAL", "nonsense")
	if _, err := Load(); err == nil {
		t.Fatal("invalid duration ignored")
	}
}

// A self-signed gateway certificate: its CA is the certificate unless one is named, and it needs the URL (its host is
// the certificate's) and the two file paths.
func TestCSIGatewaySelfSigned(t *testing.T) {
	t.Setenv("PROXCLOUD_CONFIG_FILE", t.TempDir()+"/absent")
	t.Setenv("PROXCLOUD_DB_URL", "postgres://primary/db")
	t.Setenv("PROXCLOUD_JOBS_RABBIT_FANOUT", "")
	t.Setenv("PROXCLOUD_CSI_GATEWAY_ADDR", ":8444")
	t.Setenv("PROXCLOUD_CSI_GATEWAY_TLS_CERT", "/var/lib/proxcloud/gateway/tls.crt")
	t.Setenv("PROXCLOUD_CSI_GATEWAY_TLS_KEY", "/var/lib/proxcloud/gateway/tls.key")
	t.Setenv("PROXCLOUD_CSI_GATEWAY_URL", "https://192.0.2.7:8444")
	t.Setenv("PROXCLOUD_CSI_GATEWAY_CA_FILE", "")
	t.Setenv("PROXCLOUD_CSI_GATEWAY_SELF_SIGNED", "true")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(); err != nil || !c.CSIGateway.SelfSigned || c.CSIGateway.CAFile != "/var/lib/proxcloud/gateway/tls.crt" {
		t.Fatalf("%v %+v", err, c.CSIGateway)
	}
	c.CSIGateway.URL = ""
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "PROXCLOUD_CSI_GATEWAY_SELF_SIGNED") {
		t.Fatalf("self-signed without a URL: %v", err)
	}
	t.Setenv("PROXCLOUD_CSI_GATEWAY_SELF_SIGNED", "")
	if c, _ := Load(); c.CSIGateway.SelfSigned || c.CSIGateway.CAFile != "" {
		t.Fatalf("off by default: %+v", c.CSIGateway)
	}
}

func TestTemplateUpdatesCatalogModes(t *testing.T) {
	t.Setenv("PROXCLOUD_CONFIG_FILE", t.TempDir()+"/absent")
	t.Setenv("PROXCLOUD_TEMPLATE_UPDATES_CATALOG", "")
	t.Setenv("PROXCLOUD_TEMPLATE_UPDATES_CATALOG_DIGEST", "")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Jobs.TemplateUpdatesCatalogMode != "follow" || c.Jobs.TemplateUpdatesCatalogDigest != "" {
		t.Fatalf("default: %q %q", c.Jobs.TemplateUpdatesCatalogMode, c.Jobs.TemplateUpdatesCatalogDigest)
	}
	t.Setenv("PROXCLOUD_TEMPLATE_UPDATES_CATALOG", "pinned")
	t.Setenv("PROXCLOUD_TEMPLATE_UPDATES_CATALOG_DIGEST", "sha256:"+strings.Repeat("a", 64))
	c, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Jobs.TemplateUpdatesCatalogMode != "pinned" || !strings.HasPrefix(c.Jobs.TemplateUpdatesCatalogDigest, "sha256:") {
		t.Fatalf("pinned: %q %q", c.Jobs.TemplateUpdatesCatalogMode, c.Jobs.TemplateUpdatesCatalogDigest)
	}
}

func TestTemplateUpdatesCatalogRegistry(t *testing.T) {
	t.Setenv("PROXCLOUD_CONFIG_FILE", t.TempDir()+"/absent")
	t.Setenv("PROXCLOUD_TEMPLATE_UPDATES_CATALOG_REGISTRY", "")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Jobs.TemplateUpdatesCatalogRegistry != "" {
		t.Fatalf("default: %q", c.Jobs.TemplateUpdatesCatalogRegistry)
	}
	t.Setenv("PROXCLOUD_TEMPLATE_UPDATES_CATALOG_REGISTRY", "mirror.internal:5000")
	c, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Jobs.TemplateUpdatesCatalogRegistry != "mirror.internal:5000" {
		t.Fatalf("registry: %q", c.Jobs.TemplateUpdatesCatalogRegistry)
	}
	// The value cmd/api hands to templateupdates.NewCatalogReader is exactly
	// this one field (main.go: CatalogConfig{Registry: cfg.Jobs...}). The
	// wiring itself — the constructor validating and carrying it — cannot be
	// exercised from here: templateupdates imports this package, so the
	// dependency runs the other way (it is covered by
	// TestNewCatalogReaderMirror in internal/templateupdates).
}

func TestUpdateCheckFromTheEnvironment(t *testing.T) {
	t.Setenv("PROXCLOUD_CONFIG_FILE", t.TempDir()+"/absent")
	for _, c := range []struct{ value, doNotTrack, method, mode, wantMethod string }{
		{"", "", "", "on", "unknown"},
		{"on", "", "helm", "on", "helm"},
		{"TRUE", "0", "compose", "on", "compose"},
		{"1", "false", "Helm", "on", "unknown"},
		{"yes", "", "site-7", "on", "unknown"},
		{"Log", "", "", "log", "unknown"},
		{"off", "", "", "off", "unknown"},
		{"false", "", "", "off", "unknown"},
		{"0", "", "", "off", "unknown"},
		{"disabled", "", "", "off", "unknown"}, // not known: off
		{"on", "1", "helm", "off", "helm"},     // DO_NOT_TRACK wins
		{"log", "true", "", "off", "unknown"},
		{"", "yes", "", "off", "unknown"},
	} {
		t.Setenv("PROXCLOUD_UPDATE_CHECK", c.value)
		t.Setenv("DO_NOT_TRACK", c.doNotTrack)
		t.Setenv("PROXCLOUD_INSTALL_METHOD", c.method)
		got, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if got.UpdateCheck.Mode != c.mode || got.UpdateCheck.Method != c.wantMethod {
			t.Errorf("%+v: got %+v", c, got.UpdateCheck)
		}
	}
}

// The portal orders certificates only where the operator said so, and does not start on a setting it cannot read.
func TestCertificateAuthorities(t *testing.T) {
	t.Setenv("PROXCLOUD_JOBS_RABBIT_FANOUT", "")
	for _, c := range []struct {
		on, directory, ca string
		want, refused     bool
	}{
		{},
		{on: "false"},
		{on: "TRUE", want: true},
		{on: "yes", refused: true},
		{directory: "https://ca.example/dir", ca: "/ca.pem"},
		{directory: "http://ca.example/dir", refused: true},
		{ca: "/ca.pem", refused: true},
	} {
		t.Setenv("PROXCLOUD_CERTIFICATES_LETSENCRYPT", c.on)
		t.Setenv("PROXCLOUD_CERTIFICATES_TEST_DIRECTORY", c.directory)
		t.Setenv("PROXCLOUD_CERTIFICATES_TEST_CA_FILE", c.ca)
		got, err := Load()
		if (err != nil) != c.refused || err == nil && (got.Certificates.LetsEncrypt != c.want || got.Certificates.TestDirectory != c.directory) {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

// The maintenance jobs run unless somebody says no in so many words; a word the switch does not know stops the start.
func TestMaintenanceSwitch(t *testing.T) {
	t.Setenv("PROXCLOUD_JOBS_RABBIT_FANOUT", "")
	for v, off := range map[string]bool{"": false, "true": false, "false": true, "False": true} {
		t.Setenv("PROXCLOUD_JOBS_MAINTENANCE_ENABLED", v)
		if c, err := Load(); err != nil || c.Jobs.MaintenanceOff != off || c.Jobs.SchedulerEnabled {
			t.Errorf("%q: %v", v, err)
		}
	}
	t.Setenv("PROXCLOUD_JOBS_MAINTENANCE_ENABLED", "no")
	if _, err := Load(); err == nil {
		t.Error("a word that is neither true nor false was taken")
	}
}

func TestVaultOIDCNeedsItsListenerAndIssuer(t *testing.T) {
	t.Setenv("PROXCLOUD_CONFIG_FILE", t.TempDir()+"/absent")
	t.Setenv("PROXCLOUD_DB_URL", "postgres://primary/db")
	t.Setenv("PROXCLOUD_JOBS_RABBIT_FANOUT", "")
	t.Setenv("PROXCLOUD_VAULT_OIDC_CLIENT_SECRET", "synthetic-secret")
	t.Setenv("PROXCLOUD_VAULT_OIDC_CA_FILE", "/ca.crt")
	c, err := Load()
	if err != nil || c.VaultOIDC.CAFile != "/ca.crt" {
		t.Fatal(err)
	}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "PROXCLOUD_VAULT_OIDC_CLIENT_SECRET") || strings.Contains(err.Error(), "synthetic-secret") {
		t.Fatalf("sign-in without a listener: %v", err)
	}
	c.Jobs.PlatformEnabled, c.VaultNative.Addr, c.VaultNative.TLSCert, c.VaultNative.TLSKey, c.VaultNative.ClientCAFile = true, ":9446", "c", "k", "a"
	c.SSO.ClientSecret, c.Auth.Main.IssuerURI = "s", "https://id.example.org/realms/customers"
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}
