// Command proxcloud-api is the Go web server entrypoint: boot, read the config
// contract, connect PostgreSQL primary + durable jobs, attempt OIDC discovery, and serve
// health endpoints — so the Helm chart can deploy this image unchanged.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/mutex-solutions/proxcloud/apps"
	"github.com/mutex-solutions/proxcloud/internal/acme"
	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/cloud/cephcred"
	"github.com/mutex-solutions/proxcloud/internal/cloud/csigw"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaascred"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/lbgw"
	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/cloud/metrics"
	"github.com/mutex-solutions/proxcloud/internal/cloud/metricsjob"
	"github.com/mutex-solutions/proxcloud/internal/cloud/peering"
	"github.com/mutex-solutions/proxcloud/internal/cloud/peertunnel"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/reversedns"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/config"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/health"
	"github.com/mutex-solutions/proxcloud/internal/mailoutbox"
	"github.com/mutex-solutions/proxcloud/internal/observability"
	"github.com/mutex-solutions/proxcloud/internal/observability/pgmetrics"
	"github.com/mutex-solutions/proxcloud/internal/oidc"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/account"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/adminapi"
	"github.com/mutex-solutions/proxcloud/internal/platform/affiliate"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/billingcallback"
	"github.com/mutex-solutions/proxcloud/internal/platform/billingclient"
	"github.com/mutex-solutions/proxcloud/internal/platform/billingjob"
	"github.com/mutex-solutions/proxcloud/internal/platform/billingprovider"
	"github.com/mutex-solutions/proxcloud/internal/platform/catalog"
	"github.com/mutex-solutions/proxcloud/internal/platform/chargefanout"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/feature"
	"github.com/mutex-solutions/proxcloud/internal/platform/job"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/mail"
	mcpsrv "github.com/mutex-solutions/proxcloud/internal/platform/mcp"
	"github.com/mutex-solutions/proxcloud/internal/platform/message"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/internal/platform/order"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/payment"
	"github.com/mutex-solutions/proxcloud/internal/platform/platformconfig"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/projectinvite"
	"github.com/mutex-solutions/proxcloud/internal/platform/promotion"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveincident"
	"github.com/mutex-solutions/proxcloud/internal/platform/scheduler"
	"github.com/mutex-solutions/proxcloud/internal/platform/sse"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/internal/providerattach"
	"github.com/mutex-solutions/proxcloud/internal/registrypins"
	"github.com/mutex-solutions/proxcloud/internal/server"
	"github.com/mutex-solutions/proxcloud/internal/templateupdates"
	"github.com/mutex-solutions/proxcloud/internal/updatecheck"
	"github.com/mutex-solutions/proxcloud/internal/version"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/certfile"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "admin-key" {
		if err := adminKeyCmd(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "admin-key:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "version" {
		fmt.Println(version.String())
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "update-check" {
		updatecheck.Describe(os.Stdout)
		return
	}
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("config load: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return err // fail-closed: refuse to start half-configured
	}

	log := newLogger(cfg.LogLevel)
	if cfg.SharedRealm() {
		log.Warn("operators sign in to the customer realm (PROXCLOUD_AUTH_ALLOW_SHARED_REALM): development only, " +
			"every account of that realm can reach the operator console")
	}
	log.Info("starting proxcloud-api (go)", "version", version.String(),
		"appPort", cfg.Server.Port, "mgmtPort", cfg.Management.Port,
		"durableJobs", "postgres-primary")

	metricsSrv, operatorMetrics, err := metricsServer(cfg, log)
	if err != nil {
		return err
	}
	if operatorMetrics != nil {
		observability.Use(operatorMetrics)
		defer observability.Use(nil)
	}

	ctx := context.Background()
	if err := observability.InitTracing(ctx, version.String(), log); err != nil {
		return err
	}
	shutdownTracing := func() {
		traceCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		observability.Shutdown(traceCtx)
	}
	defer shutdownTracing() // Also close the provider if startup fails.
	// stopPlatformRuns cancels the platform runner at the stop signal, before the servers drain: its run gives its job
	// back while the container's stop grace period still lasts.
	stopPlatformRuns := func() {}
	stopRunnerController := func() {}

	// PostgreSQL: the primary datastore.
	pg, err := pgdoc.ConnectWith(ctx, cfg.DB.URL, pgdoc.PoolOptions{MaxConns: cfg.DB.MaxConns, MaxConnIdleTime: cfg.DB.MaxConnIdleTime, MaxConnLifetime: cfg.DB.MaxConnLifetime, PeerTimeout: cfg.DB.PeerTimeout})
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	defer func() { _ = pg.Close(context.Background()) }()

	// The queue and business writes share this exact PRIMARY pool. Nothing in
	// the application connects to RabbitMQ. Removal of deployment resources is
	// a separate migration after old producers/queues have been reconciled.
	if cfg.Rabbit.Host != "" || cfg.Rabbit.Username != "" || cfg.Rabbit.Password != "" {
		log.Warn("legacy RabbitMQ configuration ignored; preserve/drain old queues before removing broker resources")
	}
	jobStore := durablejobs.New(pg)
	if err := jobStore.Ensure(ctx); err != nil {
		return fmt.Errorf("durable jobs: %w", err)
	}
	jobHistory := durablejobs.NewHistory(pg.Pool)
	if cfg.DB.ReadURL != "" {
		jobHistory, err = durablejobs.OpenHistory(ctx, cfg.DB.ReadURL)
		if err != nil {
			return fmt.Errorf("job history read pool: %w", err)
		}
		defer jobHistory.Close()
	}

	// Platform: User repo + the principal resolver (get-or-create by sub).
	users := user.NewRepo(pg)
	users.SetIssuers(cfg.Auth.Main.IssuerURI, cfg.Auth.Admin.IssuerURI)
	go func() {
		if err := users.EnsureIndexes(ctx); err != nil {
			log.Warn("ensure user indexes", "err", err)
		}
	}()
	// Audit pipeline (async writer; client read endpoints). Handlers emit events
	// after a successful mutation; the org/account audit handlers serve the log.
	auditSvc := audit.NewService(audit.NewRepo(pg), log)
	acct := account.NewHandler(users, auditSvc, pg.C("client_api_keys"))

	// Organization slice (+ minimal billing-profile stub for org create).
	orgRepo := org.NewRepo(pg)
	go func() {
		if err := orgRepo.EnsureIndexes(ctx); err != nil {
			log.Warn("ensure org indexes", "err", err)
		}
	}()
	billingRepo := billing.NewRepo(pg)
	orgSvc := org.NewService(orgRepo, billingRepo, platformconfig.NewRepo(pg))
	orgPolicy := org.NewPolicy(orgRepo)
	orgH := org.NewHandler(orgSvc, orgPolicy, orgRepo, users, auditSvc)
	// Custom org roles (roleDefinition) — completes RBAC (policy now resolves
	// custom-role permissions; project policy inherits it via org delegation).
	roleH := org.NewRoleHandler(org.NewRoleService(orgRepo), orgSvc, orgPolicy, users, auditSvc)
	orgAuditH := org.NewAuditHandler(orgSvc, orgPolicy, users, auditSvc)
	// Billing-profile read endpoints (BillingSummary) + the billing-domain list endpoints
	// (bill/promo/savings/collect → typed DTOs; pricingRepo supplies tax rates for BillDto gross).
	pricingRepo := pricing.NewRepo(pg)
	// Before anything can edit a tax rate: bills issued before 0.17 hold none and would follow the edit.
	if n, err := billingRepo.KeepIssuedTaxRates(ctx, pricingRepo); err != nil {
		log.Error("tax rates of bills issued before 0.17 not stored: until the next start, do not edit a tax rate or a customer's country", "stored", n, "err", err)
	} else if n > 0 {
		log.Info("stored the tax rates of bills issued before 0.17", "bills", n)
	}
	// mail + message templates: seed the system templates (idempotent) + build the mail.Service.
	// The gateway is resolved per-send: the admin-configured SMTP integration (DB) wins, else the
	// PROXCLOUD_MAIL_* env gateway; NoopMailer when neither is configured → email side-effects no-op.
	// This lets an operator configure mail from Admin → Integrations without a restart.
	msgRepo := message.NewRepo(pg)
	message.SeedSystemTemplates(ctx, msgRepo, log)
	mailBusiness := os.Getenv("PROXCLOUD_MAIL_BUSINESS_NAME")
	if mailBusiness == "" {
		mailBusiness = "ProxCloud"
	}
	// Data-at-rest encryptor (shared): esSvc encrypts secrets on write; the mail SMTP gateway and
	// the billing payment-gateway reads decrypt with the SAME key. Declared here (ahead of esSvc at
	// its original site) so the mail resolver closure below can capture it.
	enc := textcrypt.New(cfg.Encryption.DefaultKey)
	// Provision the dedicated outbox and opaque read-only metadata. PR B's
	// default-false producer opts only savings reminders into atomic enqueue;
	// only Vault login reminders are delivered (vaultReminders job). Missing/short keys
	// keep default-OFF deployments compatible; opt-in validation fails closed.
	blobKeys, blobErr := textcrypt.NewBlobKeys("default-v1", map[string]string{"default-v1": cfg.Encryption.DefaultKey})
	if blobErr != nil {
		log.Warn("mail outbox payload key unavailable: nothing is queued, and no Vault login reminder is sent")
	}
	mailOutbox := mailoutbox.New(pg, blobKeys)
	billingRepo.SetReminderCanceler(mailOutbox) // cancellation never needs keys/producer opt-in
	billingRepo.SetSavingsExpiredCanceler(mailOutbox)
	if err := billingRepo.EnsureSavingsExpired(ctx); err != nil {
		return fmt.Errorf("savings expired schema unavailable")
	}
	if cfg.Mail.SavingsExpiredOutboxEnabled {
		if err := prepareSavingsExpiredDependencies(ctx, pg); err != nil {
			return err
		}
	}
	if err := mailOutbox.Ensure(ctx); err != nil {
		return fmt.Errorf("mail outbox schema unavailable")
	}
	billingRepo.SetEncryptor(enc) // decrypt payment-gateway (Stripe) secrets on GetGateway
	integrationStore := pg.C("thirdPartyIntegration")
	if cfg.Mail.ReminderOutboxEnabled {
		// The strict DB-over-env resolver runs INSIDE the decision transaction.
		// A missing optional table would abort that transaction before it could
		// record blocked_config, so ensure it once before serving producers.
		if err := prepareReminderDependencies(ctx, pg); err != nil {
			return err
		}
	}
	envMailer := mail.FromEnv()
	envFrom := os.Getenv("PROXCLOUD_MAIL_FROM")
	mailSvc := mail.NewService(
		func(ctx context.Context, key string, vars map[string]any) (string, string, bool, error) {
			r, ok, err := msgRepo.Render(ctx, key, vars)
			return r.Title, r.Body, ok, err
		},
		// ponytail: DB read per send — emails are infrequent; add a short TTL cache if it ever matters.
		func(ctx context.Context) (mail.Mailer, string) {
			if m, from, ok := mail.SMTPFromStore(ctx, integrationStore, enc); ok {
				return m, from
			}
			return envMailer, envFrom
		},
		mailBusiness, log,
	)
	// {{businessName}} in every mail = the operator's legal name from the billing configuration
	// (admin UI -> Billing configuration -> Business name); the env var stays the fallback.
	mailSvc.SetBusinessName(func(ctx context.Context) string {
		iss, err := billingRepo.IssuerInfo(ctx)
		if err != nil {
			log.Error("mail: sent without the business name of the billing configuration", "err", err)
		}
		return iss.BusinessName
	})
	payService := billing.NewPayService(billingRepo, pricingRepo)
	// Card gateways (Stripe / Airwallex) are built per integration from its decrypted secret
	// (payment.NewGateway; a fake in tests).
	addFundsSvc := payment.NewAddFundsService(billingRepo, pricingRepo, payment.NewGateway)
	addFundsSvc.SetNotifier(mailSvc)
	addFundsSvc.SetAdminURL(cfg.Self.AdminBaseURL) // {{adminUrl}} in bank_transfer_submitted
	registerCardSvc := payment.NewRegisterCardService(billingRepo, payment.NewGateway)
	collectSvc := payment.NewCollectService(billingRepo, pricingRepo, payment.NewGateway)
	// attachingNotifier: bill_is_paid carries the invoice PDF on every settle path.
	collectSvc.SetNotifier(attachingNotifier{mailSvc})
	// Transaction scanner (transaction-sync cron): reconciles stuck PENDING deposits/collects.
	txnScanner := payment.NewTransactionScanner(billingRepo, addFundsSvc, collectSvc, log)
	payService.SetNotifier(attachingNotifier{mailSvc})
	orderRepo := order.NewRepo(pg)
	billingH := org.NewBillingHandler(orgSvc, orgPolicy, billingRepo, pricingRepo, payService, addFundsSvc, registerCardSvc, collectSvc, cfg.Self.UIBaseURL, users, orderRepo)
	billingH.SetAudit(auditSvc)
	// Public billing-configuration read.
	billingCfgH := billing.NewConfigHandler(billingRepo)

	// Platform configuration (client-facing read; UI bootstrap + project quota).
	authStrategy := "LOCAL_IDP"
	if cfg.Auth.Main.IssuerURI != "" {
		authStrategy = "REMOTE_OIDC"
	}
	pcfgH := platformconfig.NewHandler(platformconfig.NewRepo(pg), authStrategy, "")
	pcfgH.SetProjectMetrics(cfg.Server.ProjectMetricsEnabled)

	// Feature flags — reports the available feature set.
	featureH := feature.NewHandler()

	// Project slice (memberships embedded; reuses the org service/policy for
	// org-level gates + the billing stub for the new-project status decision).
	projectRepo := project.NewRepo(pg)
	metalStore := metal.New(pg)
	if err := metalStore.Ensure(ctx); err != nil {
		return fmt.Errorf("ensure Metal lease deletion fence: %w", err)
	}
	esSvc := externalservice.NewService(externalservice.NewRepo(pg), enc)
	esSvc.ClosedNodes = metalStore.ClosedNodes
	esSvc.SignInIssuer = cfg.Auth.Main.IssuerURI
	projectRepo.SetMetalBlockingLease(metalStore.BlockingLease)
	go func() {
		if err := projectRepo.EnsureIndexes(ctx); err != nil {
			log.Warn("ensure project indexes", "err", err)
		}
	}()
	projectSvc := project.NewService(projectRepo, orgRepo, billingRepo, users, platformconfig.NewRepo(pg))
	orgRepo.SetAccessSwitches(projectSvc.AccessSwitches)
	// A delete-now only flags the project; the deletion job tears it down, and it runs only on the scheduler's timer or
	// from its debug trigger. With both off a delete-now is refused (409) instead of leaving the project stuck.
	projectSvc.SetNoDeletionJob(!cfg.Jobs.SchedulerEnabled && !cfg.Jobs.DebugTriggers)
	// Wire the org member→project propagation now that the project service exists (org can't import
	// project — set via a setter).
	orgH.SetProjectMemberAdder(projectSvc)
	cloudRepo := cloud.NewRepo(pg)
	go func() {
		if err := cloudRepo.EnsureIndexes(ctx); err != nil {
			log.Warn("ensure cloud resource indexes", "err", err)
		}
	}()
	incidentRepo := pveincident.New(pg, auditSvc) // operator DB records only; no notification dispatcher
	if err := incidentRepo.Ensure(ctx); err != nil {
		return fmt.Errorf("ensure PVE incident records: %w", err)
	}
	projectH := project.NewHandler(
		projectSvc,
		project.NewPolicy(orgPolicy),
		orgSvc,
		users,
		auditSvc,
		billingRepo,
		cloudRepo,
		esSvc,
		pricingRepo,
		project.NewInstanceMetadataReader(pg),
		cfg.DefaultRegion,
	)
	// Cloud-object download tokens (object-store DOWNLOAD action → GET /download/{token}).
	projectH.SetDownloads(cloud.NewDownloadRepo(pg), cfg.Self.APIBaseURL)
	if err := projectH.ConfigureGitHubLinks(ctx, pg, enc, blobKeys, cfg.Self.UIBaseURL, cfg.Server.GitHubBuildsLinkProjects); err != nil {
		return fmt.Errorf("GitHub builds link store: %w", err)
	}
	if err := projectH.ConfigureFunctionBuilds(cfg.Server.GitHubBuildProjects); err != nil {
		return err
	}
	if err := projectH.ConfigureRunnerLinks(ctx, pg, enc, blobKeys, cfg.Self.UIBaseURL, cfg.Server.GitHubRunnersLinkProjects); err != nil {
		return fmt.Errorf("GitHub runners link store: %w", err)
	}
	if err := projectH.ConfigureCoding(ctx, pg, blobKeys, jobStore, cfg.Server.CodingProjects); err != nil {
		return fmt.Errorf("coding tasks: %w", err)
	}
	if err := projectH.ConfigureCodingLinks(ctx, pg, enc, blobKeys, cfg.Self.UIBaseURL, cfg.Server.CodingProjects); err != nil {
		return fmt.Errorf("coding tasks link store: %w", err)
	}
	projectH.ConfigureManagedFunctionBuildExecutor(cfg.Server.GitHubBuildExecutor)
	// New-zone ownership is mandatory; fail startup rather than serving creates
	// without the durable one-use proof store after an incomplete upgrade.
	dnsOwnership := pg.C("dns_ownership")
	if err := dnsOwnership.Ensure(context.Background()); err != nil {
		return fmt.Errorf("DNS ownership store: %w", err)
	}
	if err := dnsOwnership.EnsureIndex(context.Background(), "project_created", false,
		pgdoc.F("projectId"), pgdoc.IndexField{Field: "createdAt", Kind: pgdoc.KTime}); err != nil {
		return fmt.Errorf("DNS ownership index: %w", err)
	}
	projectH.SetDNSOwnership(dnsOwnership)
	// DNS tokens of the projects and of the site, sealed with the portal's encryption key (blobKeys nil: 503).
	dnsCreds := dnsnames.NewCredentials(pg.C("dnsCredential"), blobKeys)
	if err := dnsCreds.Store.Ensure(ctx); err != nil {
		return fmt.Errorf("DNS token store: %w", err)
	}
	projectH.SetDNSCredentials(dnsCreds)
	if err := projectH.DNSNames().EnsureTable(ctx); err != nil {
		return fmt.Errorf("DNS names store: %w", err)
	}
	projectH.SetCustomMenu(project.NewCustomMenuReader(pg))
	// Ceph RGW (S3) per-project credentials — enables ceph-s3 provisioning + bucket writes.
	cephCredRepo := cephcred.New(pg, enc)
	projectH.SetCephCreds(cephCredRepo, cephcred.NewKeyRepo(pg, enc))
	dbaasCredRepo := dbaascred.New(pg, enc)
	projectH.SetDbaasCreds(dbaasCredRepo)
	// Dbaas Managed Databases — enables dbaas provisioning + the DATABASE_CLUSTER write surface
	// (Application CRs on the provider's DB cluster).
	imageRebuilds, err := dbaas.NewImageRebuilds(ctx, pg, jobStore)
	if err != nil {
		return fmt.Errorf("database index rebuilds: %w", err)
	}
	dbaasServiceFor := func(es *externalservice.ExternalService) (*dbaas.Service, error) {
		ds, err := es.DbaasService(dbaasCredRepo)
		if err == nil {
			ds.SetImageRebuilds(imageRebuilds)
			ds.SetCleanupStore(cloudRepo)
			ds.SetBlockedRanges(esSvc.BlockedRanges)
		}
		return ds, err
	}
	imageRebuilds.Provider = func(ctx context.Context, id string) (*dbaas.Service, error) {
		es, err := esSvc.Get(ctx, id)
		if err != nil || es == nil || !es.IsDbaas() {
			return nil, err
		}
		return dbaasServiceFor(es)
	}
	projectH.SetDbaas(dbaasServiceFor)
	// Sandboxes — enables sandbox provisioning and the SANDBOX surface (Sandbox CRs on the provider's sandbox cluster).
	// The release gates are wired once the sync job exists, below.
	projectH.SetSandbox(sandboxServiceFor)
	projectH.SetE2BConsoleURL(cfg.Self.UIBaseURL)
	// Sandbox API keys (SHA-256 only) for the E2B-compatible API at /e2b.
	projectH.SetSandboxKeys(pg.C("sandbox_api_keys"))
	projectH.SetProjectTokens(pg.C("access_tokens"), cfg.Server.ProjectTokenMaxDays)
	projectH.SetProjectMetrics(cfg.Server.ProjectMetricsEnabled)
	// Tokens of the container registry (SHA-256 only). Without a registry provider none can be made.
	projectH.SetRegistryTokens(pg.C("registry_tokens"))
	// TLS certificates of load balancers, sealed with the portal's encryption key. blobKeys is nil when the key is
	// missing or shorter than 32 characters: uploads then answer 503 and nothing is stored in clear.
	projectH.SetLBCertificates(pg.C("lb_certificates"), blobKeys)
	appCatalog, err := apps.Load(appfiles.FS)
	if err != nil {
		return fmt.Errorf("app catalog: %w", err)
	}
	if err := projectH.SetApps(ctx, appCatalog, pg, blobKeys); err != nil {
		return fmt.Errorf("app tables: %w", err)
	}
	projectH.SetCertificateMail(mailSvc)
	projectH.SetVaultReminders(mailOutbox, mailSvc, mail.DurableConfigFromStore(integrationStore, enc))
	certEngine, err := certificateEngine(ctx, cfg, pg, jobStore, blobKeys, projectH, dnsCreds)
	if err != nil {
		return fmt.Errorf("certificates: %w", err)
	}
	projectH.SetCertificateOrders(certEngine)
	projectH.RegisterFunctionDomainCertificates()
	// Serverless functions, on a sandbox provider whose config.sandbox.functions block is on: their records, and the
	// same key for their secrets and registry passwords (blobKeys nil: a write of one answers 503 and nothing is
	// stored). No provider can have the block on in this release (the provider save refuses it), so the routes answer
	// 403 to everything but a read and a DELETE.
	projectH.SetFunctions(func(es *externalservice.ExternalService) (*function.Service, error) {
		return function.New(es.SandboxConfig(), es.ID)
	}, pg.C("functions"), pg.C("function_deployments"), pg.C("function_hosts"), blobKeys)
	if err := projectH.EnsureFunctionIndexes(context.Background()); err != nil {
		return fmt.Errorf("function stores: %w", err)
	}
	// Without the scheduler nothing stops an idle function and nothing charges a running one: no function usage starts.
	projectH.SetFunctionScheduler(cfg.Jobs.SchedulerEnabled)
	// An external billing service is not sent a function's running intervals: functions are offered nowhere under it,
	// and what runs is stopped by the reaper (the provider save refuses the block too, but only at the next save).
	projectH.SetFunctionBillingExternal(cfg.Billing.Provider == billingprovider.External)
	// Custom templates and their builds (the E2B v3 template API).
	projectH.SetSandboxTemplates(pg.C("sandbox_templates"))
	if err := registrypins.EnsureSchema(context.Background(), pg); err != nil {
		return fmt.Errorf("sandbox build registry pin schema: %w", err)
	}
	projectH.SetSandboxBuildPins(pg)
	if err := project.EnsureSandboxRuntimePins(context.Background(), pg); err != nil {
		return fmt.Errorf("sandbox runtime CREATE owner schema: %w", err)
	}
	projectH.SetSandboxRuntimePins(pg)
	// Paused sandboxes (E2B pause, autoPause, autoResume): the saved CR and the snapshot each one resumes from.
	projectH.SetSandboxPaused(pg.C("sandbox_paused"))
	for _, table := range []string{"sandbox_safety", "auditEvent"} {
		if err := pg.C(table).Ensure(context.Background()); err != nil {
			return fmt.Errorf("sandbox safety store %s: %w", table, err)
		}
	}
	projectH.SetSandboxSafety(pg.C("sandbox_safety"), mailSvc)
	// Proxmox VE — enables proxmox provisioning (project pool) + the VM write surface.
	if err := cloudRepo.EnsureVolumeIdentities(context.Background()); err != nil {
		return fmt.Errorf("volume identity store: %w", err)
	}
	holderOps := pve.NewHolderOperationRepo(pg)
	if err := holderOps.Ensure(context.Background()); err != nil {
		return fmt.Errorf("holder operation store: %w", err)
	}
	isoMedia := media.NewRepo(pg)
	if err := isoMedia.Ensure(context.Background()); err != nil {
		return fmt.Errorf("ISO media store: %w", err)
	}
	projectH.SetPVEMedia(isoMedia, os.Getenv("PROXCLOUD_UPLOAD_DIR"))
	mediaCtx, stopMedia := context.WithCancel(ctx)
	defer stopMedia()
	projectH.EnableMediaUploads(mediaCtx, cfg.Server.UploadResumable)
	// Public-NIC IP allocations (pgdoc `pvePublicIp`).
	publicIPRepo := project.NewPublicIPRepo(pg)
	if err := publicIPRepo.EnsureIndexes(ctx); err != nil {
		return fmt.Errorf("public addresses store: %w", err)
	}
	// After each network apply the state sync looks whether tenants still reach the platform (syncjob/tenantpath.go).
	noteApply := func(ctx context.Context, serviceID string) {
		if err := esSvc.NotePVENetworkApply(ctx, serviceID, time.Now().UTC()); err != nil {
			log.Error("note a network apply: nothing will look whether tenants still reach the platform after it", "serviceId", serviceID, "err", err)
		}
	}
	peerings := peering.NewRepo(pg)
	if err := peerings.Ensure(context.Background()); err != nil {
		return fmt.Errorf("network peering store: %w", err)
	}
	projectH.SetPeerings(peerings)
	pveFlavorRepo := pveflavor.New(pg)
	pveWithHolderLock := func(es *externalservice.ExternalService) (*pve.Service, error) {
		s, err := pve.NewService(es.PVEConfig(), es.ID, es.PVEPoolPrefix())
		if err != nil {
			return nil, err
		}
		s.WorkLocks = pg
		s.UploadHold = func(ctx context.Context) error { return isoMedia.UploadHold(ctx, es.ID) }
		s.Media = isoMedia
		s.MediaProfiles = es.PVEMediaSettings().Profiles
		s.MediaStore, _ = es.PVEMediaStore()
		s.MediaOpen = func(ctx context.Context) bool {
			live, err := esSvc.Get(ctx, es.ID)
			if err != nil || live.IsDisabled() || !live.Offered(externalservice.OfferServerMedia) || live.ObservationGeneration == "" || live.ObservationGeneration != es.ObservationGeneration {
				return false
			}
			store, err := live.PVEMediaStore()
			return err == nil && store == s.MediaStore && live.PVEMediaSettings().Profiles == s.MediaProfiles
		}
		s.HolderOperations = holderOps
		s.VolumeIdentity, _ = es.Config["volumeIdentity"].(bool)
		s.VolumeProfile = es.PVEVolumeProfileFunc()
		s.VolumeRows = cloudRepo
		s.SeedArtifacts = pve.NewSeedArtifactRepo(pg)
		s.CutClones = projectH.CutClones(es.ID)
		// Security group writes: one writer per provider, and the addresses a group's members are known by.
		s.FirewallLock = lock.New(pg).HoldWork
		s.MemberAddrs = project.MemberAddrs(publicIPRepo, es.ID)
		s.NetworkSpeeds = project.NetworkSpeeds(pg, pveFlavorRepo, es.ID)
		// A pool VM without the portal's tag gets a row only if it has one already (pve/building.go).
		s.KnownServers = func(ctx context.Context, projectID string) (map[string]bool, error) {
			rows, err := cloudRepo.FindByServiceProjectAndType(ctx, es.ID, projectID, cloud.TypeServer)
			if err != nil {
				return nil, err
			}
			known := make(map[string]bool, len(rows))
			for i := range rows {
				known[rows[i].ExternalID] = true
			}
			return known, nil
		}
		// What an SDN apply is held back for (pve/applyguard.go). Read also with the platform switched off: what it
		// installed still runs.
		s.ApplyGuardOff = es.PVENetworkConfig().ApplyGuardOff
		s.Peers = peerGrants(peerings.Grants, es)
		s.MarkEndingPeerings = func(ctx context.Context, projectID string) error {
			rows, err := peerings.Ending(ctx, es.ID, projectID)
			if err != nil {
				return errors.New("could not read ending network peerings")
			}
			for _, p := range rows {
				if err := s.MarkEnded(ctx, p.ID, p.Requester.CIDRs, p.Accepter.CIDRs); err != nil {
					return errors.New("could not write a network peering cleanup marker")
				}
			}
			return nil
		}
		s.LegBridges = platformlife.NewStore(pg, enc).LegBridges
		s.Applying = func(ctx context.Context) { noteApply(ctx, es.ID) }
		s.PendingVMs = func(ctx context.Context) (func([]pve.ClusterResource) []pve.ClusterResource, error) {
			return projectH.PendingVMs(ctx, es)
		}
		return s, nil
	}
	projectH.SetProxmox(pveWithHolderLock)
	warnInsecureProxmoxTLS(esSvc, log)
	fillProviders(esSvc, auditSvc, cfg.DefaultRegion, log)
	stampSandboxRecords(projectH.StampSandboxRecords, log)
	// Proxmox flavor catalog (pgdoc `flavor`) — the admin-curated flavors PVE servers
	// are created from (Proxmox itself has no flavor concept).
	projectH.SetPVEFlavors(pveFlavorRepo)
	// SDN applies are cluster-global on PVE and must be serialized platform-wide.
	projectH.SetSDNLock(lock.New(pg))
	projectH.SetPublicIPs(publicIPRepo)
	// Reverse names of public addresses. A network takes none until an operator switches it on.
	reverseNames := reversedns.New(pg)
	if err := reverseNames.EnsureTables(ctx); err != nil {
		return fmt.Errorf("reverse names store: %w", err)
	}
	reverseNames.Addresses, reverseNames.Held = publicIPRepo.HeldAddresses, publicIPRepo.HoldsAddress
	reverseNames.Holds = publicIPRepo
	reverseNames.Resolvers = func(ctx context.Context, id string) ([]string, error) {
		if id == "" {
			return powerdns.OwnershipResolvers(nil)
		}
		es, err := esSvc.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		return powerdns.OwnershipResolvers(es.Config["ownershipResolvers"])
	}
	reverseNames.Writer = &reversedns.Zones{Service: reverseNames, Engine: projectH.DNSNames(), Load: esSvc.Get, Place: projectH.ReverseZonePlace}
	projectH.SetReverseDNS(reverseNames)
	projectH.SetMetalNetwork(metalStore)
	// What a server that is still being built holds of its project's quota (pgdoc `pveQuotaReservation`).
	projectH.SetPVEReservations(project.NewPVEReservationRepo(pg))
	// Creates that carried an Idempotency-Key (pgdoc `cloudIdempotency`); their bodies' HMAC is keyed from the
	// encryption key.
	projectH.SetIdempotency(pg.C("cloudIdempotency"), cfg.Encryption.DefaultKey)
	// Kamaji Managed Kubernetes — enables kamaji provisioning + the KUBERNETES_CLUSTER write
	// surface (Application CRs on the provider's management cluster). The sync job's orphan sweep
	// uses the same factory: it releases a deleted cluster's PVE tokens and addresses.
	// Block volumes of new clusters through the CSI gateway: its registry always (a release deletes what clusters made
	// while it was on), the endpoint the services cluster's controllers reach only when configured.
	csiStore := csigw.NewStore(pg)
	gwPVE, gwPortal := csigw.ProviderClients(esSvc.Get)
	csiGateway := &project.CSIGateway{Reg: csiStore, GW: gwPVE, Portal: gwPortal}
	if cfg.CSIGateway.SelfSigned {
		if err := csigw.EnsureSelfSigned(cfg.CSIGateway.TLSCert, cfg.CSIGateway.TLSKey, cfg.CSIGateway.URL); err != nil {
			return fmt.Errorf("csi gateway self-signed certificate: %w", err)
		}
	}
	if cfg.CSIGateway.URL != "" {
		ca, err := os.ReadFile(cfg.CSIGateway.CAFile)
		if err != nil {
			return fmt.Errorf("csi gateway ca: %w", err)
		}
		csiGateway.Endpoint = csigw.Endpoint{URL: cfg.CSIGateway.URL, CA: string(ca), CertFile: cfg.CSIGateway.TLSCert}
	}
	csiGateway.Tokens = &csigw.Tokens{Reg: csiStore, Endpoint: csiGateway.Endpoint, Provider: esSvc.Get, Save: esSvc.SetPVECSIGatewayToken, Started: time.Now()}
	projectH.SetCSIGateway(csiGateway)
	// Load balancers of clusters' Services: the credentials and states always (a release revokes and deletes what a
	// cluster has), the call itself on the gateway listener below.
	lbStore := lbgw.NewStore(pg)
	projectH.SetLBGateway(lbStore)
	newKamaji := project.KamajiFactory(esSvc, cloudRepo, func(es *externalservice.ExternalService) (*pve.Service, error) {
		s, err := pve.NewService(es.PVEConfig(), es.ID, es.PVEPoolPrefix())
		if err != nil {
			return nil, err
		}
		s.FirewallLock = lock.New(pg).HoldWork // a cluster's release deletes its security group
		return s, nil
	}, publicIPRepo, csiGateway, projectH.LBReleaseCluster, cfg.CSIGateway.LBControllerImage, lock.New(pg).HoldWork)
	kamajiFactory := func(es *externalservice.ExternalService) (*kamaji.Service, error) {
		ks, err := newKamaji(es)
		if err == nil {
			ks.WorkerChangeGuard = metalStore.GuardWorkerRelease
			ks.WorkerReleaseGuard = metalStore.GuardWorkerRelease
			ks.WorkerBindingGuard = metalStore.GuardWorkerBinding
			ks.WorkerDetachGuard = metalStore.GuardWorkerDetach
			ks.WorkerChartUpgradeGuard = metalStore.GuardWorkerChartUpgrade
			ks.WorkerPauseGuard = metalStore.GuardWorkerPause
			// An autoscaler a suspension paused runs again only for a project that is enabled by then.
			ks.ProjectEnabled = func(ctx context.Context, projectID string) (bool, error) {
				p, err := projectRepo.FindByID(ctx, projectID)
				return p != nil && p.IsEnabled(), err
			}
		}
		return ks, err
	}
	projectH.SetKamaji(kamajiFactory)
	projectH.SetNodesGetGPUs(platformlife.NewStore(pg, enc).NodesGetGPUs)
	projectH.SetSeeds(project.NewSeedRepo(pg, enc))

	// Promotion (deposit config) + Affiliate (cfy check + project config/log) — client reads.
	// The promo-redeem authz gate resolves the bp's org WITH a membership check on the caller
	// (a non-member must not mint a credit on another org's profile); the resolver returns the
	// membership-404 from GetOrganizationForBillingProfile.
	promotionH := promotion.NewHandler(billingRepo, org.PromotionRedeemTarget(orgSvc, orgPolicy, users))
	affiliateH := affiliate.NewHandler(affiliate.NewRepo(pg), projectSvc, orgSvc, billingRepo, users)
	catalogH := catalog.NewHandler(catalog.NewRepo(pg))
	orderH := order.NewHandler(orderRepo, users, billingH.CanReadBillingProfile)
	inviteRepo := projectinvite.NewRepo(pg)
	if err := inviteRepo.EnsureIndexes(ctx); err != nil {
		log.Error("projectInvite TTL index", "err", err)
	}
	inviteRepo.SetInviteCanceler(mailOutbox) // keyless and producer-independent
	projectH.SetInviteCleanup(inviteRepo.DeleteForProject)
	orgRepo.SetProjectInviteCleanup(inviteRepo.DeleteOfPerson)
	inviteH := projectinvite.NewHandler(inviteRepo, users, projectSvc, orgRepo, auditSvc, mailSvc, cfg.Self.UIBaseURL)
	orgH.SetInviteMail(mailSvc, cfg.Self.UIBaseURL)
	if cfg.Mail.ProjectInviteOutboxEnabled {
		if blobErr != nil {
			return fmt.Errorf("project invite payload key unavailable")
		}
		if err := prepareProjectInviteDependencies(ctx, pg); err != nil {
			return err
		}
		inviteH.SetInviteOutbox(projectInviteOutboxAdapter{store: mailOutbox, service: mailSvc, message: msgRepo,
			config: mail.DurableConfigFromStore(integrationStore, enc)})
		log.Info("durable project invite enqueue enabled; SMTP dispatch remains disabled")
	}
	// adminH is created below, after esSvc (it needs the externalService loader for cloud-admin reads).
	// SSE real-time stream (StreamingController + SseService). The in-memory pool + handler;
	// This pool is process-local SSE delivery, not durable queue fan-out.
	ssePool := sse.NewPool()
	sseH := sse.NewHandler(ssePool)
	// Gate stream subscription on real project membership: a user may only subscribe to a project's
	// stream if they are a member of that project (memberships.sub == user) who still belongs to
	// the project's organization (org members are propagated as project memberships on create).
	sseH.SetMembership(func(ctx context.Context, userID, projectID string) (bool, error) {
		return projectSvc.IsProjectMember(ctx, projectID, userID)
	})

	// bearer tokens fail closed (401) and unauthenticated protected paths 401.
	// Retries until every configured realm has a verifier: on a fresh install
	// the realms are often created (realm import / config-cli) after this binary
	// boots, and a realm that failed discovery once would otherwise reject its
	// tokens until a restart.
	authn := auth.New(log)
	sseH.SetAccepted(authn.Accepts)
	go oidc.DiscoverUntilFound(ctx, cfg, log, func(realms []oidc.Realm) {
		ar := make([]auth.Realm, 0, len(realms))
		for _, r := range realms {
			ar = append(ar, auth.Realm{Name: r.Name, ClientID: r.ClientID, IssuerURI: r.IssuerURI, Verifier: r.Verifier})
		}
		authn.SetRealms(ar)
	})
	// Admin-API SigV4 verification: resolve access keys from hmac_keys. The hmac_keys
	// collection also holds provider keys (erpCreate) that must NOT grant Admin-API / MCP access, so
	// the lookup is a POSITIVE allowlist: purpose:"admin-api" only. Every admin-api key writer stamps
	// this purpose (the admin hmac-keys endpoint + the mgmt gen-hmac-key trigger); provider keys carry
	// purpose:"provider". A positive match (vs the old $ne:"provider") means any key lacking an explicit
	// admin-api purpose is rejected rather than defaulted-in — defence in depth against a no-purpose row.
	hmacLookup := func(ctx context.Context, keyID string) (string, bool) {
		var doc struct {
			SecretKey string `json:"secretKey"`
		}
		filter := pgdoc.M{"_id": keyID, "purpose": "admin-api"}
		found, err := pg.C("hmac_keys").FindOne(ctx, filter, &doc)
		if err != nil || !found {
			return "", false
		}
		return admin.OpenHmacSecret(enc, doc.SecretKey)
	}
	authn.SetHmacLookup(hmacLookup)
	if !enc.HasKey() {
		log.Warn("no encryption key configured: hmac key secrets stay in plain text")
	} else if n, err := admin.SealStoredHmacKeys(ctx, pg.C("hmac_keys"), enc); err != nil {
		log.Error("encrypt stored hmac key secrets", "converted", n, "err", err)
	} else if n > 0 {
		log.Info("encrypted stored hmac key secrets", "count", n)
	}

	// Client PAT verification: resolve `Bearer pk.sk` tokens from the client_api_keys collection
	// (SEPARATE from admin hmac_keys — a client PAT can never resolve on the Admin-API SigV4 path).
	// Returns the hash of the secret half + the owning user's sub, which becomes the request principal.
	if n, err := account.HashStoredPATs(ctx, pg.C("client_api_keys")); err != nil {
		log.Error("hash stored API tokens", "converted", n, "err", err)
	} else if n > 0 {
		log.Info("hashed stored API tokens", "count", n)
	}
	// A user delete before v0.20.0 left the person's keys. They are refused at each use; this removes them.
	if n, err := project.EndOrphanedCredentials(ctx, pg); err != nil {
		log.Error("end the credentials of deleted users", "err", err)
	} else if n > 0 {
		log.Info("ended the credentials of deleted users", "count", n)
	}
	if held, err := billingRepo.HoldUnpaidUpfrontContracts(ctx, time.Now().UTC()); err != nil {
		log.Error("hold unpaid upfront savings contracts", "held", held, "err", err)
	} else if len(held) > 0 {
		log.Warn("upfront savings contracts with no payment on record are now PENDING_PAYMENT", "contracts", held)
	}
	authn.SetClientKeyLookup(account.ClientKeyLookup(pg.C("client_api_keys"), users))
	authn.SetProjectTokenLookup(projectH.LookupProjectToken)

	// Scheduled jobs: the charge cron + the usage metrics
	// ingestion, each guarded by a distributed lock so it runs once across the fleet. The charge
	// step reads the PostgreSQL cache (cloudResource/usageMetrics/pricePlan); the metrics job
	// hits the live cloud per ExternalService. Wired always, STARTED only when
	// PROXCLOUD_JOBS_SCHEDULER_ENABLED=true — so a plain deploy never charges bills until the
	// gated live rating run turns it on.
	// Admin handler (needs esSvc + region + the cloud-client factory for cloud-admin live reads).
	adminH := admin.NewHandler(admin.NewRepo(pg), catalog.NewRepo(pg), users, addFundsSvc, pricingRepo, billingRepo, cloudRepo, platformconfig.NewRepo(pg), auditSvc, esSvc, cfg.DefaultRegion, cfg.Auth.Admin.IssuerURI, cfg.Auth.Admin.ClientID)
	adminH.SetGitHubAppOrigins(cfg.Self.AdminBaseURL, cfg.Self.UIBaseURL)
	adminH.SetMetalProviderHold(metalStore.BlockingProvider)
	adminH.SetHmacEncryptor(enc)
	adminH.SetMailOutbox(mailOutbox)
	adminH.SetProjectInviteCleanup(inviteRepo.DeleteOfPerson)
	adminH.SetValidationCanceler(mailOutbox) // keyless, even producer OFF
	if cfg.Mail.ValidationApprovedOutboxEnabled {
		if blobErr != nil {
			return fmt.Errorf("validation approval payload key unavailable")
		}
		if err := prepareValidationDependencies(ctx, pg); err != nil {
			return err
		}
		adminH.SetValidationOutbox(validationOutboxAdapter{store: mailOutbox, service: mailSvc, message: msgRepo,
			config: mail.DurableConfigFromStore(integrationStore, enc), loginURL: cfg.Self.UIBaseURL})
		log.Info("durable validation approval enqueue enabled; SMTP dispatch remains disabled")
	}
	adminH.SetPVEIncidents(incidentRepo)
	adminH.SetCollectChecker(txnScanner)
	adminH.SetKamaji(kamajiFactory)
	adminH.SetCSIMigrator(func(ctx context.Context, es *externalservice.ExternalService, ks *kamaji.Service, clusterID string, dryRun, force bool, adoptDetached []string) (any, error) {
		rep, err := projectH.MigrateClusterCSI(ctx, es, ks, clusterID, dryRun, force, adoptDetached)
		if rep == nil {
			return nil, err
		}
		return rep, err
	})
	adminH.SetBlockVolumes(csiGateway.Tokens)
	adminH.SetBlockVolumesEnabler(func(ctx context.Context, es *externalservice.ExternalService, ks *kamaji.Service, clusterID string, dryRun, makeDefault, skipClusterCheck bool) (any, error) {
		return projectH.EnableClusterBlockVolumes(ctx, es, ks, clusterID, project.BlockVolumesOptions{DryRun: dryRun, MakeDefault: makeDefault, SkipClusterCheck: skipClusterCheck})
	})
	adminH.SetLBEnabler(projectH.EnableClusterLB)
	adminH.SetLBViewer(projectH.ClusterLBView)
	adminH.SetSpreadFinder(projectH.SpreadClusters)
	adminH.SetWorkerFirewall(func(ctx context.Context, ks *kamaji.Service, clusterID, method string) (any, error) {
		switch method {
		case http.MethodPost:
			return projectH.ProtectClusterWorkers(ctx, ks, clusterID)
		case http.MethodDelete:
			return projectH.UnprotectClusterWorkers(ctx, ks, clusterID)
		}
		return projectH.ClusterWorkerFirewall(ctx, ks, clusterID)
	})
	adminH.SetDbaas(dbaasServiceFor)
	adminH.SetPVEFlavors(pveFlavorRepo)
	adminH.SetSeedArtifacts(pve.NewSeedArtifactRepo(pg))
	// Without this the cloud-admin live reads (gpu-info, provider probes) silently
	// answer empty — live-caught: /admin/service/{id}/gpu-info returned [] with four
	// mapped cards present.
	adminH.SetProxmox(pveWithHolderLock)
	peerTunnels := peertunnel.New(esSvc, peerings, pveWithHolderLock, func(ctx, asker context.Context) (context.Context, func(), bool, error) {
		return project.HoldSDN(ctx, asker, lock.New(pg), project.SDNRequestWait)
	})
	adminH.SetPeerTunnels(peerTunnels)
	projectH.SetPeerTunnel(peerTunnels.Check, peerTunnels.Repair)
	// Runner site preparation also needs the SDN lock without managed services.
	platformSDNLock := func(ctx, client context.Context, wait time.Duration) (context.Context, func(), bool, error) {
		return project.HoldSDN(ctx, client, lock.New(pg), wait)
	}
	adminH.SetPlatformSDNLock(platformSDNLock)
	adminH.SetMediaCatalog(isoMedia, projectH)
	adminH.SetGPUHolds(projectH.GPUHolds)
	adminH.SetServerRebuilding(projectH.ServerRebuilding)
	adminH.SetKubernetesGPUHolds(projectH.KubernetesGPUHolds)
	adminH.SetProjectGPUsHeld(projectH.ProjectGPUsHeld)
	// Public Admin API (/admin-api/v1 — SigV4 hmac_keys or the admin-api OIDC realm).
	// Per-organization SSO: on when a Keycloak service account for the customer realm is configured.
	var ssoH *sso.Handler
	var ssoSvc *sso.Service
	var kcAccounts *sso.KCAdmin
	if cfg.SSO.ClientSecret != "" && cfg.Auth.Main.IssuerURI != "" {
		kc, err := sso.NewKCAdmin(cfg.Auth.Main.IssuerURI, cfg.Auth.Main.DiscoveryURI, cfg.SSO.ClientID, cfg.SSO.ClientSecret)
		if err != nil {
			return err
		}
		adminH.SetKeycloak(kc)
		kcAccounts = kc
		seenMethods := pg.C("accountSignInMethods")
		if err := seenMethods.Ensure(ctx); err != nil {
			return fmt.Errorf("sign-in methods table: %w", err)
		}
		acct.SetKeycloak(kc, seenMethods)
		if cfg.Auth.Main.IssuerURI == cfg.Auth.Admin.IssuerURI {
			log.Warn("per-organization SSO with operators in the customer realm: development only")
		}
		ssoRepo := sso.NewRepo(pg)
		if err := ssoRepo.EnsureIndexes(ctx); err != nil {
			return fmt.Errorf("sso indexes: %w", err)
		}
		ssoOpt := sso.Options{
			MainIssuer:      cfg.Auth.Main.IssuerURI,
			OperatorClients: []string{cfg.Auth.Admin.ClientID, cfg.Auth.AdminAPI.ClientID},
			ReservedDomains: append(sso.ReservedFromURLs(cfg.Self.UIBaseURL, cfg.Self.AdminBaseURL, cfg.Self.APIBaseURL), cfg.SSO.ReservedDomains...),
			AllowInternal:   cfg.SSO.AllowInternal,
		}
		if cfg.SSO.ManageMail { // the Keycloak ProxCloud installs: its customer realm gets the portal's mail server
			ssoOpt.Mail = func(ctx context.Context) (mail.Config, string, bool, error) {
				return mail.Gateway(ctx, integrationStore, enc)
			}
		}
		ssoSvc = sso.NewService(ssoRepo, kc, textcrypt.New(cfg.Encryption.DefaultKey), orgRepo, orgPolicy, users, auditSvc,
			pg.C("client_api_keys"), projectSvc, log, ssoOpt)
		ssoSvc.SetMappedGroupCheck(projectH.MayGiveMapped)
		adminH.SetIntegrationsChanged(func() {
			go func() {
				if err := ssoSvc.SyncMail(ctx); err != nil {
					log.Warn("sso: the mail server of the customer realm; tried again within 5 minutes", "err", err)
				}
			}()
		})
		ssoH = sso.NewHandler(ssoSvc, orgPolicy, users, cfg.Auth.Main.IssuerURI, adminH.Require)
		authn.SetGuard(ssoSvc.Guard)
		users.SetFirstSight(ssoSvc.FirstSight)
		projectH.SetTokenGuard(ssoSvc.GuardToken)
		projectH.SetVaultGuard(ssoSvc, cfg.Auth.Main.ClientID)
		inviteH.SetSSORule(ssoSvc.OutsideRequiredSSO)
		acct.SetProvisioner(ssoSvc)
		orgH.SetMemberRemovedHook(ssoSvc.OnMemberRemoved)
		adminH.SetMemberRemovedHook(ssoSvc.OnMemberRemoved)
		go ssoSvc.Run(ctx)
	}
	adminAPIH := adminapi.NewHandler(pg, orgRepo, users, esSvc, auditSvc, cfg.Auth.AdminAPI.IssuerURI, cfg.Auth.AdminAPI.ClientID)
	if ssoSvc != nil {
		adminAPIH.SetMemberRemovedHook(ssoSvc.OnMemberRemoved)
	}
	if cfg.MetalAEnabled {
		adminAPIH.SetMetal(metalStore)
		adminH.SetMetalRoutes(adminAPIH.MetalRoutes)
		if cfg.MetalProfilesEnabled {
			adminAPIH.SetMetalProfiles(metalStore)
		}
		adminAPIH.SetMetalBind(projectH.BindMetalNetwork)
		adminAPIH.SetMetalPort(projectH.ChangeMetalPort, projectH.MetalStep)
		adminAPIH.SetMetalFence(projectH.MetalFence, projectH.OpenMetalFence)
		if site := cfg.MetalSite; site != nil {
			adminAPIH.SetMetalStock(site)
			if site.Wire.Bridge != "" {
				projectH.SetMetalSite(metalWiring(site))
				adminAPIH.SetMetalQualify(projectH.QualifyMetalNode)
				adminAPIH.SetMetalWireScript(func(node, port string) (string, error) {
					return pve.WireScript(node, site.Wire.Bridge, port, site.Wire.MTU)
				})
			}
			if site.Rental != nil {
				metalStore.SetClasses(metalClasses(site.Rental.Classes))
			}
		}
		if cfg.MetalSite != nil && cfg.MetalSite.Hosts != nil && cfg.MetalIronicSite == "" {
			return errors.New("PROXCLOUD_METAL_SITE_FILE: hosts needs an install engine")
		}
		if cfg.MetalIronicSite != "" {
			var reader *ironic.Client
			var err error
			if cfg.MetalSite != nil {
				e := cfg.MetalSite.Engine
				if reader, err = ironic.NewDirect(e.URL, e.CAFile, e.Username, e.PasswordFile); err != nil {
					err = fmt.Errorf("PROXCLOUD_METAL_SITE_FILE: engine.%w", err)
				}
			} else {
				reader, err = ironic.NewGateway(cfg.MetalIronicGateway)
			}
			if err != nil {
				return err
			}
			controller, err := metal.NewIronicController(metalStore, cfg.MetalIronicSite, reader)
			if err != nil {
				return fmt.Errorf("invalid Metal Ironic controller configuration: %w", err)
			}
			adminAPIH.SetMetalIronic(controller.Reconcile)
			if site := cfg.MetalSite; site != nil && site.Rental != nil {
				adminH.SetMetalClasses(site.ServiceID, site.Site, metalClasses(site.Rental.Classes))
			}
			if site := cfg.MetalSite; site != nil && (site.Rental != nil || site.Hosts != nil) {
				maintainer := &metal.Maintainer{
					Store: metalStore, Jobs: jobStore, Engine: reader, Wiring: metalWiring(site), Decrypt: enc.Decrypt,
					Check: time.Minute, Lease: cfg.Jobs.LeaseDuration, Poll: 5 * time.Second, Wait: 10 * time.Second, Workers: 4, Log: log,
				}
				hold := func(ctx context.Context) (context.Context, func(), bool, error) {
					return platformSDNLock(ctx, ctx, 30*time.Second)
				}
				if err := wireMetalMachines(cfg, maintainer, adminAPIH, projectH, cloudRepo, esSvc, pveWithHolderLock, hold); err != nil {
					return err
				}
				if !cfg.Jobs.MaintenanceOff {
					metalStore.SetMaintainer(maintainer)
					mmCtx, stopMM := context.WithCancel(ctx)
					mmDone := make(chan struct{})
					go func() { defer close(mmDone); maintainer.Run(mmCtx) }()
					defer func() { stopMM(); <-mmDone }()
				}
			}
			if cfg.MetalDeliveryEnabled {
				delivery, err := metal.NewDeliveryController(metalStore, cfg.MetalIronicSite, reader)
				if err != nil {
					return err
				}
				adminAPIH.SetMetalDelivery(delivery.Advance)
				if cfg.MetalWorkerCheckEnabled {
					adminAPIH.SetMetalWorkerCheck(func(ctx context.Context, id string, in metal.WorkerCheck) (metal.WorkerReport, error) {
						return projectH.MetalWorkerCheck(ctx, cfg.MetalIronicSite, id, in)
					})
					if cfg.MetalWorkerIntentEnabled {
						adminAPIH.SetMetalWorkerBind(func(ctx context.Context, id, request, actor string) (metal.WorkerIntent, bool, error) {
							return projectH.BindMetalWorker(ctx, cfg.MetalIronicSite, id, request, actor)
						})
						adminAPIH.SetMetalWorkerDetach(projectH.DetachMetalWorker)
						if !cfg.Jobs.MaintenanceOff { // without the loop below nobody approves the request or deletes the token
							adminAPIH.SetMetalWorkerJoin(func(ctx context.Context, id, request, actor string) (metal.WorkerJoin, error) {
								return projectH.JoinMetalWorker(ctx, cfg.MetalIronicSite, id, request, actor)
							})
						}
						adminAPIH.SetMetalWorkerIntent(func(ctx context.Context, id string, in metal.WorkerIntentRequest, actor string) (metal.WorkerIntent, bool, error) {
							return projectH.RecordWorkerIntent(ctx, cfg.MetalIronicSite, id, in, actor, cloudRepo.LookupClusterLifecycle)
						})
					}
				}
			}
		}
	}
	if kcAccounts != nil {
		adminAPIH.SetKeycloak(kcAccounts)
	}
	// MCP endpoint (/mcp): client toolset for clients-realm JWTs, admin toolset for
	// admin-realm JWTs or `Bearer pk.sk` hmac api keys. Tools dispatch in-process
	// through the app router (root wired in server.AppRouter).
	mcpH := mcpsrv.New(log, hmacLookup, cfg.Auth.Main.IssuerURI, cfg.Auth.Admin.IssuerURI, cfg.Self.APIBaseURL)
	mcpH.SetRequireAudience(cfg.Auth.MCPRequireAudience)
	metricsRepo := metrics.NewRepo(pg)
	vaultNeeds := vaultMeteringNeeds(cfg)
	vaultMetering := cfg.Billing.VaultMetering && len(vaultNeeds) == 0
	if cfg.Billing.VaultMetering && !vaultMetering {
		log.Warn("Vault metering requested but it cannot run: no Vault usage is recorded or charged", "needs", vaultNeeds)
	} else if vaultMetering && !cfg.Jobs.SchedulerEnabled {
		log.Warn("Vault usage is recorded but not charged while the job scheduler is off", "needs", []string{schedulerOn})
	}
	adminH.SetVaultMetering(vaultMetering)
	chargeJob := billingjob.New(billingjob.Deps{
		DB:               pg,
		Billing:          billingRepo,
		ExternalServices: esSvc,
		Projects:         projectRepo,
		Orgs:             orgRepo,
		Pricing:          pricingRepo,
		Engine:           pricing.NewEngine(nil),
		Cloud:            cloudRepo,
		Registry:         billingRegistry(metricsRepo, rentalsHeld(metalStore.Held)),
		VaultMetering:    vaultMetering,
	})
	// A project moving to another paying profile is settled on both by the charge job, in the move's own
	// transaction (billingjob.Service.MoveProject). Native only: under the external provider the bills
	// are that service's, and the move stays the plain write it was.
	// The same for an organization re-pointed at another profile: its projects with no profile of their own move with it.
	var billingMove project.BillingMover
	var orgMove project.OrganizationMover
	if cfg.Billing.Provider != billingprovider.External {
		billingMove = chargeJob.MoveProject
		orgMove = chargeJob.MoveOrganization
	}
	projectH.SetBillingMover(billingMove)
	projectH.SetOrganizationMover(orgMove)
	adminAPIH.SetOrganizationMove(projectH.MoveOrganizationBilling)
	// Month-end cost forecast on the cost-info reads: the charge job's own resolution and rating,
	// read-only (billing/forecast.go), cached 60 s per profile with one resolution in flight and a
	// 3 s bound, so a cost-info request is not a charge pass. Resolution is local under both
	// billing providers; under the external one the rating may differ, so it is flagged approximate.
	forecaster := billing.NewCachedForecaster(chargeJob, cfg.Billing.Provider == billingprovider.External)
	projectH.SetForecaster(forecaster)
	billingH.SetForecaster(forecaster)
	adminH.SetForecaster(forecaster)
	// Client for the standalone billing service. nil when PROXCLOUD_BILLING_URL is unset, which is
	// fine: every call on it reports ErrNotConfigured, and Validate() already refuses to boot with
	// remote charging enabled but no URL.
	billingCli := billingclient.New(cfg.Billing.URL, cfg.Billing.Token, cfg.Billing.Timeout)
	metricsJob := metricsjob.New(projectRepo, cloudRepo, esSvc, metrics.NewService(metricsRepo), log).WithDB(pg)
	syncJob := syncjob.New(projectRepo, esSvc, cloudRepo, log).
		WithPublicIPs(publicIPRepo.ForProject, publicIPRepo.ReleaseNIC).
		WithPublicIPInventory(publicIPRepo).
		WithProjectTimeout(cfg.Jobs.SyncProjectTimeout).
		WithKamajiFactory(kamajiFactory).
		WithDbaasFactory(dbaasServiceFor).
		WithAudit(auditSvc).
		WithPVEIncidents(incidentRepo).
		WithProxmoxFactory(pveWithHolderLock).
		WithSDNLock(lock.New(pg)).
		WithSDNWait(project.SDNJobWait).
		WithShareAccess(projectH.ReconcileShareAccess).
		WithHostedZones(projectH.RefreshHostedZones).
		WithStaleSeeds(projectH.DropStaleSeeds).
		WithStoppedServers(projectH.StartStoppedServers).
		WithRestoredAddresses(projectH.RestoreServerAddress).
		WithLoadBalancers(projectH.ReconcileLoadBalancers).
		WithWorkerFirewalls(projectH.ReconcileWorkerFirewalls).
		WithCSIVolumes(func(region, projectID string, es *externalservice.ExternalService) providers.Provider {
			return &csigw.VolumeRows{Reg: csiStore, ServiceID: es.ID, Project: projectID, Region: region, GW: gwPVE, Portal: gwPortal,
				ProfileOf: es.PVEVolumeProfileFunc()}
		}).
		WithSandboxFactory(sandboxServiceFor).
		// Also with the platform switched off: what it installed still runs.
		WithPlatformVolumes(platformlife.NewStore(pg, enc).DatabaseVolumes)
	wireServerUse(ctx, cfg.Server.ProjectMetricsEnabled, cloudRepo, syncJob, log)
	// Sandbox release gates (docs/managed-sandbox.md §3): read through the Proxmox provider that fences the workers.
	projectH.SetSandboxGates(syncJob.SandboxReleaseGates)
	adminH.SetSandboxGates(syncJob.SandboxReleaseGates)
	// What lets an operator switch a sandbox provider's functions block on, beside the scheduler: a sealing key, a
	// sandbox-proxy that reports to this portal with the provider's token, and billing that is not external.
	adminH.SetFunctionGate(admin.FunctionGate{SealingKey: projectH.FunctionSealingKey(), ExternalBilling: cfg.Billing.Provider == billingprovider.External,
		Proxies: projectH.FunctionProxiesReporting, ProxyWindow: project.FunctionProxyWindow,
		PublicProxies: projectH.FunctionPublicProxiesReporting, Domains: projectH.FunctionDomainsExist})
	// A save of the provider that lowers a function's floor dates the idle stop that follows from the save.
	adminH.SetFunctionFloors(projectH.LowerFunctionFloors)
	// A save of the provider that takes a public endpoint away strips its mark at once.
	adminH.SetFunctionMarks(projectH.SyncFunctionMarks)
	savingsSvc := billing.NewSavingsService(billingRepo)
	savingsSvc.SetNotifier(mailSvc)
	if cfg.Mail.SavingsExpiredOutboxEnabled {
		billingRepo.SetSavingsExpiredOutbox(savingsExpiredOutboxAdapter{store: mailOutbox, snapshot: mailSvc, message: msgRepo, config: mail.DurableConfigFromStore(integrationStore, enc)})
		log.Info("durable savings expired decisions enabled; SMTP dispatch remains disabled")
	}
	if cfg.Mail.ReminderOutboxEnabled {
		billingRepo.SetReminderOutbox(reminderOutboxAdapter{store: mailOutbox, service: mailSvc, message: msgRepo,
			config: mail.DurableConfigFromStore(integrationStore, enc)})
		log.Info("durable savings reminder enqueue enabled; SMTP dispatch remains disabled")
	}
	suspensionJob := billing.NewSuspensionJob(billingRepo, log)
	suspensionJob.SetNotifier(mailSvc)
	suspensionJob.SetAudit(auditSvc) // writes a system audit trail for CREATE/NOTIFY/SUSPEND/UNSUSPEND
	cloudSuspender := billingCloudSuspender{orgs: orgRepo, projects: projectRepo, cloud: cloudRepo, services: esSvc, log: log, allowsEnabled: projectSvc.BillingAllowsEnabled,
		deleteSandboxes: projectH.DeleteProjectSandboxes, waitForLoadBalancers: projectH.WaitForLoadBalancers, waitForApps: projectH.WaitForApps, kamajiFor: kamajiFactory}
	suspensionJob.SetCloudSuspender(cloudSuspender)
	// ActivationService (billing/activation): the DIRECT activate/suspend/resume driven by
	// the admin status transitions + the public Admin API. Activating a profile provisions
	// each eligible project's memberships then bootstraps it onto the cloud.
	activationSvc := billing.NewActivationService(billingRepo, auditSvc, log)
	activationSvc.SetClouds(cloudSuspender)
	activationSvc.SetNotifier(mailSvc)
	activationSvc.SetLoginURL(cfg.Self.UIBaseURL) // {{loginUrl}} in billing_profile_validated
	// Direct activation and the billing callback run the same project activation.
	activationSvc.SetActivateProjects(projectH.ActivateBillingProjects)
	// Callbacks the billing service invokes once the engine runs out-of-process. Served on the mgmt
	// port behind a shared token; nil (no token configured) mounts nothing.
	billingCB := billingcallback.New(cloudSuspender, projectH.ActivateBillingProjects, mailSvc, cfg.Billing.CallbackToken, log)
	if billingCB != nil {
		log.Info("billing service callbacks enabled on the mgmt port")
	}
	adminH.SetActivation(activationSvc)
	// On admin user-create, loop the given project IDs and send a project invite for each (best-effort).
	adminH.SetInviteToProject(inviteH.InviteToProject)
	// Live per-project cloud legs for the admin project + cloud-resource mutations:
	// PVE suspend/resume, scoped sync, project bootstrap.
	adminH.SetProjectCloudOps(&admin.ProjectCloudOps{
		HoldForMove:      projectH.HoldForOperatorMove,
		BillingMove:      billingMove,
		MoveOrganization: projectH.MoveOrganizationBilling,
		PauseServers:     cloudSuspender.pauseForOperator,
		Sync:             syncJob.SyncOne,
		Bootstrap: func(ctx context.Context, projectID, esID string) error {
			err := func() error {
				p, err := projectSvc.GetProjectByID(ctx, projectID)
				if err != nil {
					return err
				}
				es, err := esSvc.Get(ctx, esID)
				if err != nil {
					return err
				}
				if es == nil {
					return fmt.Errorf("external service %s not found", esID)
				}
				return projectH.BootstrapOnto(ctx, p, es)
			}()
			if err != nil {
				// The admin handler wraps this into a generic 500 — log the real cause here.
				log.Error("admin project bootstrap", "project", projectID, "es", esID, "err", err)
			}
			return err
		},
		// The per-project attach POST: the same operator attach the bulk attach runs per project, bounded like one bulk
		// attempt and past the request's own life (it may create things on the provider).
		Attach: func(ctx context.Context, projectID, esID string) (string, error) {
			es, err := esSvc.Get(ctx, esID)
			if err != nil {
				return "", err
			}
			if es == nil {
				return "", fmt.Errorf("external service %s not found", esID)
			}
			attempt, cancel := context.WithTimeout(context.WithoutCancel(ctx), project.AttachTimeout)
			defer cancel()
			outcome, err := projectH.AttachByOperator(attempt, projectID, es)
			if err != nil {
				log.Error("admin project attach", "project", projectID, "es", esID, "err", err)
			}
			return outcome, err
		},
		// Before a project is scheduled for deletion: the deletion job runs in this installation and the project
		// resolves (a deeper "no locked resources" gate could go here later).
		CanDelete:      projectSvc.CanScheduleDeletion,
		ScheduleDelete: projectSvc.ScheduleDeletionByOperator,
		// Delete the project now: the deletion job's next sweep tears it down, and retries until it is clean.
		DeleteNow: func(ctx context.Context, projectID string) error {
			_, err := projectSvc.DeleteNow(ctx, projectID)
			return err
		},
	})
	adminAPIH.SetActivation(activationSvc)
	adminAPIH.SetDeleteProject(projectSvc.DeleteNowIdempotent)
	adminAPIH.SetBootstrapProject(func(ctx context.Context, projectID string) error {
		p, err := projectSvc.GetProjectByID(ctx, projectID)
		if err != nil {
			return err
		}
		return projectH.ProvisionByOperator(ctx, p)
	})
	payService.SetReviewer(suspensionJob) // auto-resume a suspended profile when a bill is paid
	adminH.SetPayService(payService)      // admin record-payment shares the same mail + review hooks
	// bindOrderPaid flips an order PAID only when it belongs to the PAYING profile, the settled gross
	// covers net+tax and nothing paid it before. It answers whether the order took the payment: a
	// foreign txn.OrderID, a short settlement or an order already paid is false (never an error), and
	// the payment flow then keeps the money as account credit. Shared by add-funds + collect.
	bindOrderPaid := orderRepo.BindPaid
	// Side-effects when a deposit or collect transaction succeeds: suspension re-review, the
	// order PAID flip, and the deposit-targets-a-bill settle leg.
	addFundsSvc.SetReviewer(suspensionJob)
	addFundsSvc.SetOrderStatusUpdater(bindOrderPaid)
	addFundsSvc.SetOrderTotal(orderRepo.Owed)
	addFundsSvc.SetBillPayer(func(ctx context.Context, profile *billing.BillingProfile, billID string) error {
		_, err := payService.PayBillWithCredits(ctx, profile, billID, time.Now().UTC())
		return err
	})
	collectSvc.SetReviewer(suspensionJob)
	collectSvc.SetOrderStatusUpdater(bindOrderPaid)
	collectSvc.SetOrderTotal(orderRepo.Owed)
	// Monthly bill finalization: finalize each profile's previous-month OPEN bill (OPEN→SENT/PAID) so
	// the collect + dunning crons have SENT bills to act on.
	billSendSvc := billing.NewBillSendService(billingRepo, pricingRepo)
	billSendSvc.SetChargeBacklog(billingjob.WithS3Hold(pg, jobStore.BillingBacklogTx))
	billSendSvc.SetNotifier(attachingNotifier{mailSvc})
	// {{billUrl}} in the bill mails: the bill page of the profile's first ENABLED project; the
	// console root when nothing resolves so the link still opens.
	billLink := func(ctx context.Context, profile *billing.BillingProfile, bill *pricing.Bill) string {
		base := strings.TrimRight(cfg.Self.UIBaseURL, "/")
		orgIDs := []string{}
		if orgs, err := orgRepo.FindAllByBillingProfileID(ctx, profile.ID); err == nil {
			for i := range orgs {
				orgIDs = append(orgIDs, orgs[i].ID)
			}
		}
		if projects, err := projectRepo.AllByBillingProfile(ctx, profile.ID, orgIDs); err == nil {
			for i := range projects {
				if projects[i].IsEnabled() {
					return base + "/p/" + projects[i].ID + "/billing/history/bills/" + bill.ID
				}
			}
		}
		return base + "/"
	}
	billSendSvc.SetBillLink(billLink)
	payService.SetBillLink(billLink)
	collectSvc.SetBillLink(billLink)
	// Pay as you go: a POSTPAID profile's freshly issued bill is charged to its card right away
	// (same path as the monthlyCollect cron; a decline is e-mailed and retried by the cron).
	billSendSvc.SetAutoCollector(func(ctx context.Context, profile *billing.BillingProfile) error {
		_, err := collectSvc.CollectBillingProfile(ctx, profile)
		return err
	})
	// Project-deletion job: cascade-delete a scheduled project's cloud resources (live
	// WriteService.Delete per resource) then remove the doc. ⚠ performs LIVE cloud DELETEs.
	deletionJob := project.NewDeletionJob(projectRepo, projectTeardownDeleter(projectH.TeardownProject), log)
	// What the project ran up to its deletion is charged before its rows go (native billing only).
	if cfg.Billing.Provider != billingprovider.External {
		deletionJob.SetFinalCharger(chargeJob.ChargeStoppedProject)
	}
	sched := scheduler.New(lock.New(pg))
	// Which engine charges bills. NATIVE (the default) rates in-process with the billing engine in
	// this repository and needs nothing but PostgreSQL — that is what a plain checkout of proxcloud
	// runs. EXTERNAL delegates rating to a separate billing service; this pod still resolves each
	// profile's cloud resources, because it owns the cloud resource cache and nothing else can.
	//
	// Only this step differs between the two. See internal/platform/billingprovider.
	var billingProv billingprovider.Provider
	switch cfg.Billing.Provider {
	case billingprovider.External:
		billingProv = billingprovider.NewExternal(chargeJob, billingCli, log)
		log.Warn("billing provider EXTERNAL: bills are rated by the billing service, not in-process",
			"url", cfg.Billing.URL)
	default:
		billingProv = billingprovider.NewNative(func(ctx context.Context, unit string, original time.Time) error {
			n, err := chargefanout.Publish(ctx, jobStore, chargeJob, unit, original)
			if err == nil {
				log.Info("billing cycles durably enqueued", "timeUnit", unit, "count", n)
			}
			return err
		})
		log.Info("billing provider NATIVE: original cycles queued on PostgreSQL primary")
	}
	chargeDispatch := func(ctx context.Context, timeUnit string) error {
		return billingProv.Charge(ctx, timeUnit, time.Now().UTC())
	}
	registerJobs(sched, billingProv.Name(), chargeDispatch, metricsJob, syncJob, savingsSvc, suspensionJob, collectSvc, txnScanner, deletionJob, billSendSvc, projectH, log)
	if needs := s3PostingNeeds(cfg); cfg.Billing.S3PeriodPosting && len(needs) > 0 {
		log.Warn("S3 period posting requested but it cannot run: approved periods are not posted", "needs", needs)
	}
	if cfg.Billing.S3PeriodPosting && billingProv.Name() == billingprovider.Native {
		if err := sched.Register(scheduler.Job{Name: "s3PeriodPosting", Spec: scheduler.S3PeriodPostingSpec, AtMostFor: 50 * time.Minute, AtLeastFor: 30 * time.Second, Fn: func(ctx context.Context) {
			n, err := billingjob.PostApprovedS3Periods(ctx, pg)
			if err != nil {
				log.Error("approved S3 periods not posted", "err", err)
			}
			if n > 0 {
				log.Info("approved S3 periods posted", "count", n)
			}
		}}); err != nil {
			return fmt.Errorf("s3 period posting: %w", err)
		}
	}
	// Workers process only accepted durable jobs, never create timed billing work.
	// Keep the scheduler OFF by default. The external provider is not registered as
	// an automatically retried handler: its HTTP side effects are not our transaction.
	if err := chargeJob.Prepare(ctx); err != nil {
		return fmt.Errorf("billing prepare: %w", err)
	}
	handlers := map[string]durablejobs.Handler{durablejobs.Selftest: chargefanout.SelftestHandler}
	if billingProv.Name() == billingprovider.Native {
		handlers[durablejobs.Billing] = chargefanout.Handler(chargeJob)
	}
	worker := &durablejobs.Worker{Store: jobStore, Handlers: handlers, Concurrency: cfg.Jobs.WorkerConcurrency, Poll: cfg.Jobs.PollInterval, Lease: cfg.Jobs.LeaseDuration, Log: log}
	workerCtx, stopWorker := context.WithCancel(ctx)
	workerDone := make(chan struct{})
	go func() { defer close(workerDone); _ = worker.Run(workerCtx) }()
	defer func() { stopWorker(); <-workerDone }()
	adminH.SetDurableJobs(jobStore, jobHistory, func(j *durablejobs.Job) error {
		switch j.Kind {
		case durablejobs.TemplateUpdateVM:
			_, err := templateupdates.DecodeVMPayload(j.Payload)
			return err
		case durablejobs.ProviderAttach:
			_, err := providerattach.DecodePayload(j.Payload)
			return err
		case durablejobs.TemplateUpdateSmoke:
			_, err := templateupdates.DecodeSmokePayload(j.Payload)
			return err
		case durablejobs.TemplateUpdateNvidia:
			_, err := templateupdates.DecodeNvidiaPayload(j.Payload)
			return err
		case durablejobs.TemplateUpdateSandbox:
			_, err := templateupdates.DecodeSandboxPayload(j.Payload)
			return err
		}
		return chargefanout.Validate(j)
	})
	// Bulk attach of a provider to existing projects (docs/cloud-integration.md): the admin surface enqueues, this runner
	// attaches each project through the per-project attach path, fenced and resumable.
	paSvc := providerattach.New(pg, jobStore)
	if err := paSvc.Repo.Ensure(ctx); err != nil {
		return fmt.Errorf("provider attach store: %w", err)
	}
	adminH.SetProviderAttach(paSvc, projectH.CanAttach)
	paRunner := &providerattach.Runner{
		Store: jobStore, Repo: paSvc.Repo, Lease: cfg.Jobs.LeaseDuration, Log: log,
		Provider: func(ctx context.Context, id string) (*externalservice.ExternalService, error) {
			es, err := esSvc.Get(ctx, id)
			if errors.Is(err, externalservice.ErrNotFound) {
				return nil, nil // gone: the run ends provider_missing
			}
			return es, err
		},
		Attach:    projectH.AttachByOperator,
		CanAttach: projectH.CanAttach,
	}
	paCtx, stopPA := context.WithCancel(ctx)
	paDone := make(chan struct{})
	go func() { defer close(paDone); paRunner.Run(paCtx) }()
	defer func() { stopPA(); <-paDone }()
	// A deleted tenant Kubernetes cluster is released (Proxmox token, addresses, dataset) by a job its delete queues,
	// once the delete cascade is over. Always on, like the job worker: the provider sync's sweep, which needs the
	// scheduler or an operator, is only the backstop (docs/managed-k8s.md, "Deletion and orphan finalization").
	projectH.SetKamajiReleaseJobs(jobStore)
	krRunner := &project.KamajiReleaseRunner{Jobs: jobStore, Finalize: projectH.KamajiFinalizeCluster, Log: log}
	krCtx, stopKR := context.WithCancel(ctx)
	krDone := make(chan struct{})
	go func() { defer close(krDone); krRunner.Run(krCtx) }()
	defer func() { stopKR(); <-krDone }()
	// A system image rebuild must finish even when the maintenance scheduler is off.
	imageCtx, stopImages := context.WithCancel(ctx)
	imageDone := make(chan struct{})
	go func() { defer close(imageDone); imageRebuilds.Run(imageCtx) }()
	defer func() { stopImages(); <-imageDone }()
	// A server create on Proxmox answers 202 and builds in a durable job (cloud_server_job_pve.go), always on. At a stop
	// the runner cancels its builds and returns once they did (within the shutdown grace, below); the next process
	// resumes their jobs.
	projectH.SetServerFileKeys(blobKeys)
	if err := projectH.SetServerJobs(ctx, jobStore, pg); err != nil {
		return fmt.Errorf("server create jobs: %w", err)
	}
	adminH.SetMigrations(projectH)
	adminH.SetApps(projectH)
	migrationCtx, stopMigrations := context.WithCancel(ctx)
	migrationDone := make(chan struct{})
	go func() { defer close(migrationDone); projectH.RunMigrations(migrationCtx) }()
	defer func() { stopMigrations(); <-migrationDone }()
	// ponytail: 8 builds at a time per process, fixed; make it a setting if one process ever has to build more.
	scRunner := &project.ServerJobRunner{Jobs: jobStore, Handler: projectH, Workers: 8, Poll: cfg.Jobs.PollInterval, Lease: cfg.Jobs.LeaseDuration, Log: log}
	scCtx, stopSC := context.WithCancel(ctx)
	scDone := make(chan struct{})
	go func() { defer close(scDone); scRunner.Run(scCtx) }()
	defer stopSC() // the shutdown below waits for it; an error return does not
	appRunner := &project.AppRunner{Jobs: jobStore, Handler: projectH, Workers: 4, Poll: cfg.Jobs.PollInterval, Lease: cfg.Jobs.LeaseDuration, Log: log}
	appCtx, stopApps := context.WithCancel(ctx)
	appDone := make(chan struct{})
	go func() { defer close(appDone); appRunner.Run(appCtx) }()
	defer stopApps()
	projectH.SetAppRuns(true)
	// The orders of certificates, part of the maintenance jobs: while those are off nothing is ordered, and an order that is
	// open waits. At a stop a try that costs nothing yet is cancelled, and one that has asked for its certificate is finished.
	ceCtx, stopCE := context.WithCancel(ctx)
	ceDone := make(chan struct{})
	go func() {
		defer close(ceDone)
		if certEngine != nil && !cfg.Jobs.MaintenanceOff {
			certEngine.Run(ceCtx)
		}
	}()
	defer stopCE() // the shutdown below waits for it; an error return does not
	// A Proxmox power action answers when Proxmox accepts the task (cloud_server_power_job.go); this runner follows the
	// task to its end and writes a failure on the server's row. Always on; at a stop a look is cut at its lease and the
	// next process takes the job.
	projectH.SetServerPowerJobs(jobStore)
	pwRunner := &project.ServerPowerRunner{Jobs: jobStore, Handler: projectH, Workers: 4, Poll: cfg.Jobs.PollInterval, Log: log}
	pwCtx, stopPW := context.WithCancel(ctx)
	pwDone := make(chan struct{})
	go func() { defer close(pwDone); pwRunner.Run(pwCtx) }()
	defer func() {
		stopPW()
		select {
		case <-pwDone:
		case <-time.After(cfg.Server.ShutdownGrace):
			log.Warn("shutdown: power task runner did not return; its jobs resume elsewhere")
		}
	}()
	codingRunner := &project.CodingRunner{Jobs: jobStore, Handler: projectH, Workers: 4, Poll: cfg.Jobs.PollInterval, Log: log}
	if codingRunner.Enabled() {
		codingCtx, stopCoding := context.WithCancel(ctx)
		codingDone := make(chan struct{})
		go func() { defer close(codingDone); codingRunner.Run(codingCtx) }()
		defer func() {
			stopCoding()
			select {
			case <-codingDone:
			case <-time.After(cfg.Server.ShutdownGrace):
				log.Warn("shutdown: coding runner did not return; its jobs resume elsewhere")
			}
		}()
	}
	// The ports of physical machines (docs/metal-a.md) and their joins (docs/metal-worker.md), also with the Metal routes off. A portal that looks at a restored
	// database must not touch them: their real portal does.
	if !cfg.Jobs.MaintenanceOff {
		mpCtx, stopMP := context.WithCancel(ctx)
		mpDone := make(chan struct{})
		go func() {
			defer close(mpDone)
			var loops sync.WaitGroup
			loops.Go(func() { projectH.RunMetalPorts(mpCtx) })
			loops.Go(func() { projectH.RunMetalJoins(mpCtx) })
			loops.Wait()
		}()
		defer func() {
			stopMP()
			select {
			case <-mpDone:
			case <-time.After(cfg.Server.ShutdownGrace):
				log.Warn("shutdown: a Metal port pass did not return; the next one goes on from its saved stage")
			}
		}()
	}
	runnerApprovals, err := project.LoadRunnerApprovals(cfg.Server.GitHubRunnerApprovalsFile)
	if err != nil {
		log.Error("GitHub runner approvals file refused; nothing in it is approved", "err", err)
	}
	// GHCR template updates (docs/template-updates.md): discovery always; the VM import runner only
	// when PROXCLOUD_TEMPLATE_UPDATES_VM_ENABLED=true. Every GitHub call uses the GitHub
	// integration's token (decrypted per call, never logged).
	tuRepo := admin.NewRepo(pg)
	tuSvc := &templateupdates.Service{
		Token: func(ctx context.Context) (string, string, error) {
			return tuRepo.GitHubToken(ctx, func(v any) any { return enc.DecryptObject(v) })
		},
		Jobs: jobStore, DB: pg, Receipts: templateupdates.PGReceipts{DB: pg}, Smokes: templateupdates.PGSmokes{DB: pg}, VMEnabled: cfg.Jobs.TemplateUpdatesVM, RunnerImageDigest: runnerApprovals.ImageDigest,
		Nvidia:         templateupdates.PGNvidia{DB: pg},
		SandboxEnabled: cfg.Jobs.TemplateUpdatesSandbox, Sandbox: templateupdates.PGSandbox{DB: pg},
		PlaceLock: projectH.PlaceLockWork,
	}
	// The signed VM catalog reader (docs/template-updates.md): read-only in v0.15.2. The mode is
	// read once at start; "off" builds no reader and issues no catalog request at all. A bad mirror
	// host (PROXCLOUD_TEMPLATE_UPDATES_CATALOG_REGISTRY) is a start error, like the mode or the pin.
	if reader, err := templateupdates.NewCatalogReader(templateCatalogConfig(cfg, pg, auditSvc.LogAsync)); err != nil {
		return fmt.Errorf("template update catalog: %w", err)
	} else if reader != nil {
		tuSvc.Catalog = reader
		if err = reader.Ensure(ctx); err != nil {
			return fmt.Errorf("template update catalog store: %w", err)
		}
		// Run gives its worker (a startup trusted-root refresh can take 90 s) its own goroutine, so
		// boot goes on in follow/pinned mode; the context ties the worker to the API's lifetime.
		readerCtx, stopCatalog := context.WithCancel(ctx)
		reader.Run(readerCtx)
		defer func() { stopCatalog(); <-reader.Done() }() // cancel, then join the worker
	}
	defer startUpdateCheck(ctx, pg, updatecheck.New(pg, cfg.UpdateCheck.Mode, cfg.UpdateCheck.Method, log), sched, adminH, log)()
	// Create the receipt, smoke, blocklist and sandbox receipt tables up front: the enqueues read them
	// inside their transaction (no auto-create there).
	if err := tuSvc.Receipts.Ensure(ctx); err != nil {
		return fmt.Errorf("template update store: %w", err)
	}
	if err := tuSvc.Smokes.Ensure(ctx); err != nil {
		return fmt.Errorf("template update store: %w", err)
	}
	if err := tuSvc.Nvidia.Ensure(ctx); err != nil {
		return fmt.Errorf("driver image store: %w", err)
	}
	if err := tuSvc.Sandbox.Ensure(ctx); err != nil {
		return fmt.Errorf("template update sandbox store: %w", err)
	}
	adminH.SetTemplateUpdates(tuSvc)
	adminH.SetRunnerSiteDraft(func(ctx context.Context, es *externalservice.ExternalService, req project.RunnerSiteRequest) project.RunnerSiteDraft {
		return projectH.DraftRunnerSite(ctx, tuSvc, runnerApprovals, es, req)
	})
	runnersServed := false
	if cfg.Server.GitHubRunnerController {
		// Site and image approvals are independent of this switch. Do not
		// partially start or make startup depend on a live API.
		ready, err := projectH.ConfigureProductionRunnerSite(tuSvc, runnerApprovals, cfg.Server.GitHubRunnerSiteFile)
		if err == nil && !ready {
			err = runners.Refused("no site record is approved, or PROXCLOUD_GITHUB_RUNNER_SITE_FILE is not set", nil)
		}
		if err != nil {
			log.Warn("GitHub runner controller requested but the site is not admitted", "err", runners.Reason(err))
		}
		if !ready {
			if ready, err = projectH.ConfigureRunnerCleanup(ctx); err != nil {
				return fmt.Errorf("GitHub runner cleanup: %w", err)
			} else if ready {
				log.Warn("GitHub runner controller starts no runner VMs; it only drains and removes what exists")
			}
		}
		if ready {
			if stop, wait, err := startManagedRunnerController(ctx, projectH, projectH.RunnerRuntimeConfigured, log); err != nil {
				log.Warn("GitHub runner controller requested but no qualified runtime is configured", "err", runners.Reason(err))
			} else {
				stopRunnerController, runnersServed = stop, true
				defer func() { stop(); wait() }()
			}
		}
	}
	if !runnersServed {
		// No pass will see that the pools are not served, so their standby ends here. The next reservation of a pool opens it again.
		if _, err := cloudRepo.EndRows(ctx, pgdoc.M{"type": cloud.TypeRunnerStandby}, time.Now().UTC()); err != nil {
			log.Warn("GitHub runner standby could not be ended", "err", err)
		}
	}
	runnerSites := projectH.RunnerSites()
	adminH.SetRunnerSites(runnerSites)
	if a := runnerApprovals; a.ImageDigest != "" || len(a.Commitments) > 0 {
		log.Info("GitHub runner approvals of the operator", "imageDigest", a.ImageDigest, "commitments", a.Commitments, "sites", runnerSites)
		ev := audit.SystemEvent()
		ev.Action, ev.ResourceType, ev.ResourceID, ev.Outcome = audit.ActionUpdate, "GITHUB_RUNNER_APPROVALS", "startup", audit.OutcomeSuccess
		ev.Changes = []audit.PropertyChange{{Field: "imageDigest", NewValue: a.ImageDigest}, {Field: "commitments", NewValue: a.Commitments}, {Field: "sites", NewValue: slices.Sorted(maps.Keys(runnerSites))}}
		auditSvc.LogAsync(ev)
	}
	// ponytail: reads the newest 500 receipts at each sync; a query by provider and variant when a site has more.
	syncJob.WithNodeTemplates(func(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService) error {
		recs, err := tuSvc.Receipts.Recent(ctx, 500)
		if err != nil {
			return err
		}
		return templateupdates.SyncImportedTemplates(ctx, ps.C, recs, es.ID)
	})
	adminH.SetJobsScheduler(cfg.Jobs.SchedulerEnabled) // before the platform runner starts: its preflight reads it
	// The managed-services platform (docs/adr/0009): its installation routes only with PROXCLOUD_PLATFORM_ENABLED=true;
	// its runner (applies and removes) only with PROXCLOUD_TEMPLATE_UPDATES_VM_ENABLED
	// too, since stage 2 imports the platform images through Template updates. Without the runner POST …/runs answers
	// 409 platform_disabled.
	var lostMachines *platformlife.LostMachines
	var vaultJobs *platformlife.VaultJobs
	if cfg.Jobs.PlatformEnabled {
		platformStore := platformlife.NewStore(pg, enc)
		// The operator's certificates (sandbox-proxy's with tls.mode secret), sealed with the portal's blob key; nil
		// when the key is missing or short: an upload answers 409 no_encryption_key.
		platformStore.Keys = blobKeys
		signIn, origin, err := vaultSignIn(cfg)
		if err != nil {
			return err
		}
		platformStore.VaultSignIn = origin
		projectH.SetVaultSignIn(signIn)
		if err := platformStore.Ensure(ctx); err != nil {
			return fmt.Errorf("platform store: %w", err)
		}
		adminH.SetPlatform(platformStore)
		// An absent or unverifiable independent mount keeps Vault closed;
		// it does not prevent the portal from serving unrelated products.
		vaultJobs = platformlife.NewVaultJobs(platformStore, !cfg.Jobs.MaintenanceOff, log, nil)
		if dir, domain := os.Getenv("PROXCLOUD_VAULT_CONTINUITY_DIR"), os.Getenv("PROXCLOUD_VAULT_CONTINUITY_DOMAIN"); dir != "" || domain != "" {
			stopContinuity := vaultJobs.StartFileContinuity(dir, domain)
			defer stopContinuity()
		}
		adminH.SetVaultRegistration(vaultJobs)
		// Project operations enter the same installation fence as recovery.
		projectH.SetVaultRuntime(vaultJobs)
		// What an off of v0.12.0-rc.2 left on the sandbox provider (its dead identity), before any job reads it.
		if _, err := adminH.PlatformSandboxOffRepair(ctx); err != nil {
			log.Error("platform: the sandbox providers of switched-off sandboxes could not be checked; the next start tries again", "err", err)
		}
		// The sync writes a provider's isolation rules without a project only where an installation is saved.
		syncJob.WithPlatformInstallations(platformStore.HasInstallation)
		// A sync that meets a provider whose sandboxes a run is still building says so quietly.
		syncJob.WithPlatformRunActive(func(ctx context.Context, installationID string) (bool, error) {
			run, err := platformStore.ActiveRun(ctx, installationID)
			return run != nil, err
		})
		lostMachines = &platformlife.LostMachines{Store: platformStore, Provider: esSvc.Get, Log: log,
			OnChange: func(in *platformlife.Installation, node string, off bool) {
				ev := audit.SystemEvent()
				ev.Action, ev.ResourceType, ev.ResourceID, ev.ResourceDisplayName = audit.ActionUpdate, "PLATFORM_INSTALLATION", in.ID, in.Name
				ev.Outcome = audit.OutcomeSuccess
				state := "in service"
				if off {
					state = "out of service: Proxmox says that the machine is off"
				}
				ev.Changes = []audit.PropertyChange{{Field: "node", NewValue: node}, {Field: "state", NewValue: state}}
				auditSvc.LogAsync(ev)
			}}
		if cfg.Jobs.TemplateUpdatesVM {
			adminH.SetPlatformRuns(jobStore)
			buildCanaries, err := platformlife.ParseFunctionBuildCanaries(os.Getenv("PROXCLOUD_FUNCTION_BUILD_CANARIES"))
			if err != nil {
				return err
			}
			prRunner := &platformlife.Runner{
				FunctionBuildCanaries: buildCanaries, VaultSignIn: origin,
				Jobs: jobStore, State: platformStore, CertificateKeys: blobKeys, Log: log, Preflight: adminH.PlatformPreflight, SkipRolloutGate: cfg.Jobs.PlatformSkipRolloutGate,
				Imports:  platformlife.TemplateUpdates{Service: tuSvc},
				Register: adminH.PlatformRegister, Disable: adminH.PlatformDisable, DataGone: adminH.PlatformDataGone, VaultGone: adminH.PlatformVaultGone, Attach: adminH.PlatformAttach,
				SandboxSite: adminH.PlatformSandboxSite, BlockVolumes: adminH.PlatformBlockVolumes,
				// The wake token of a platform's functions on its sandbox provider (FunctionsExist and EndFunctions:
				// wireFunctionRecords below).
				FunctionWakeToken:       adminH.PlatformFunctionWakeToken,
				FunctionPublicWakeToken: adminH.PlatformFunctionPublicWakeToken,
				SandboxOff:              adminH.PlatformSandboxOffRun,
				// Not for minutes: the step says that it waits, and asks again until it has the lock.
				SDNLock: func(ctx context.Context) (context.Context, func(), bool, error) {
					return project.HoldSDN(ctx, ctx, lock.New(pg), 30*time.Second)
				},
				SDNApplying: noteApply,
				PlaceLock:   projectH.PlaceLock,
				Capacity:    adminH.PlatformCapacity,
				ProjectName: adminH.PlatformProjectName,
				// Under the name of the timed sync, whose pass would rebuild what this one has half made.
				FenceSandbox: func(ctx context.Context, serviceID string) error {
					work, release, acquired, err := lock.New(pg).HoldWork(ctx, servicesSyncLock, 30*time.Second, 20*time.Second)
					if err != nil {
						return err
					}
					if !acquired {
						return errors.New("a provider sync is running, and the machines are changed after it")
					}
					defer release()
					return syncJob.FenceSandbox(work, serviceID)
				},
				Provider: func(ctx context.Context, id string) (*externalservice.ExternalService, error) {
					es, err := esSvc.Get(ctx, id)
					if errors.Is(err, externalservice.ErrNotFound) {
						return nil, nil
					}
					return es, err
				},
				// The admin handler's audit entry of an import, with the run as its actor.
				OnImport: func(rec *templateupdates.Receipt, actor string) {
					ev := audit.SystemEvent()
					ev.Actor.ID, ev.Actor.DisplayName = actor, actor
					ev.Action, ev.ResourceType, ev.ResourceID = audit.ActionCreate, "EXTERNAL_SERVICE", rec.Payload.ServiceID
					ev.ResourceDisplayName = "template-update " + rec.Payload.Package
					ev.Outcome = audit.OutcomeSuccess
					for _, c := range [][2]string{{"package", rec.Payload.Package}, {"tag", rec.Payload.Tag}, {"digest", rec.Payload.Digest},
						{"serviceId", rec.Payload.ServiceID}, {"node", rec.Payload.Node}, {"importStorage", rec.Payload.ImportStorage},
						{"diskStorage", rec.Payload.DiskStorage}, {"lifecycle", "staged"}} {
						ev.Changes = append(ev.Changes, audit.PropertyChange{Field: c[0], NewValue: c[1]})
					}
					auditSvc.LogAsync(ev)
				},
				// A Node object of the platform cluster the run deleted: the only delete a run makes there by itself.
				OnNodeDeleted: func(in *platformlife.Installation, node, why, actor string) {
					ev := audit.SystemEvent()
					ev.Actor.ID, ev.Actor.DisplayName = actor, actor
					ev.Action, ev.ResourceType, ev.ResourceID, ev.ResourceDisplayName = audit.ActionDelete, "PLATFORM_INSTALLATION", in.ID, in.Name
					ev.Outcome = audit.OutcomeSuccess
					ev.Changes = []audit.PropertyChange{{Field: "node", OldValue: node}, {Field: "reason", NewValue: why}}
					auditSvc.LogAsync(ev)
				},
			}
			wireFunctionRecords(prRunner, adminH.SetPlatformFunctions, projectH)
			adminH.SetRegistryFunctions(projectH.FunctionsOfRegistry)
			prCtx, stopPR := context.WithCancel(ctx)
			prDone := make(chan struct{})
			go func() { defer close(prDone); prRunner.Run(prCtx) }()
			defer func() { stopPR(); <-prDone }()
			stopPlatformRuns = stopPR
			log.Warn("managed services: platform runner ENABLED")
		}
	}
	adminH.SetAPIBaseURL(cfg.Self.APIBaseURL)
	adminH.SetSandboxCluster(func(es *externalservice.ExternalService) (admin.SandboxCluster, error) { return sandboxServiceFor(es) })
	// The sandbox mirror runner always runs: with PROXCLOUD_TEMPLATE_UPDATES_SANDBOX_ENABLED off (CleanupOnly) it runs
	// no job — a queued one, or one whose lease expired, ends as feature_disabled with its cleanup; a live-leased one is
	// never touched — and still cleans up dead jobs and deletes orphan worker pods (and their pod-owned credential
	// Secrets), so turning the flag off never strands a pod holding a registry token or the mirror password.
	{
		sbxStore := templateupdates.PGSandbox{DB: pg}
		sbxRunner := &templateupdates.SandboxRunner{
			Store: jobStore, Receipts: sbxStore, Lease: cfg.Jobs.LeaseDuration, Log: log,
			Dead: sbxStore.DeadUncleaned, ClaimDead: jobStore.ClaimDead,
			CleanupOnly: !cfg.Jobs.TemplateUpdatesSandbox,
			Orphans: func(ctx context.Context) (int, error) {
				services, err := esSvc.ListByType(ctx, externalservice.TypeCloud)
				if err != nil {
					return 0, err
				}
				total := 0
				for i := range services {
					es := &services[i]
					// Not an installation's own provider without a mirror account: no worker pod can exist on its cluster.
					if !es.IsSandbox() || platformlife.SandboxWithoutMirror(es) {
						continue
					}
					ss, err := sandboxServiceFor(es)
					if err != nil {
						continue
					}
					n, err := templateupdates.SweepMirrorOrphans(ctx, ss, sbxStore.JobLiveByShort)
					total += n
					if err != nil {
						log.Warn("sandbox template update: orphan sweep", "service", es.ID, "err", err)
					}
				}
				return total, nil
			},
			// Cleanup (a terminal failure, the dead-job pass) needs the provider's cluster only: the job's worker pods and
			// their Secrets are deleted, a partial prepull switch undone and the pin restored even when the mirror
			// account, the template registry or the GitHub integration went away since the job started.
			BuildCleanup: sandboxCleanupBuilder(esSvc.Get, sbxStore),
			Build: func(ctx context.Context, p templateupdates.SandboxPayload) (*templateupdates.SandboxExecutor, error) {
				es, err := esSvc.Get(ctx, p.ServiceID)
				if err != nil || es == nil || !es.IsSandbox() {
					return nil, &templateupdates.Permanent{Code: "provider_missing", Message: "the target sandbox provider no longer exists"}
				}
				sc := es.SandboxConfig()
				if sc.RegistryHost() != p.Registry {
					return nil, &templateupdates.Permanent{Code: "registry_changed", Message: "the sandbox provider's template registry is no longer the job's"}
				}
				if sc.RegistryMirror.Password == "" {
					return nil, &templateupdates.Permanent{Code: "mirror_unavailable", Message: "the sandbox provider has no registry mirror account (secret.registryMirror)"}
				}
				ss, err := sandboxServiceFor(es)
				if err != nil {
					return nil, err
				}
				return &templateupdates.SandboxExecutor{Cluster: ss, Receipts: sbxStore, Pins: sbxStore,
					Registry: templateupdates.NewRegistryReader(p.Registry, sc.RegistryCA, sc.RegistryMirror.User, sc.RegistryMirror.Password, ""),
					// An ANONYMOUS GHCR token pull-scoped to this one public package (minted without the PAT, which is
					// used for discovery only and never leaves the portal), checked by CheckPullToken; only that token
					// reaches the worker's pod-owned Secret.
					SourceToken: func(ctx context.Context, pkg string) (string, error) {
						gh, err := tuSvc.Client(ctx)
						if err != nil {
							return "", err
						}
						return gh.PullToken(ctx, pkg)
					}}, nil
			},
			// One SYSTEM audit row per finished job (who asked is on the receipt and the enqueue's admin audit row).
			OnFinish: func(rec templateupdates.SandboxReceipt) {
				ev := audit.SystemEvent()
				ev.Action = audit.ActionUpdate
				ev.ResourceType = "EXTERNAL_SERVICE"
				ev.ResourceID = rec.Payload.ServiceID
				ev.ResourceDisplayName = "template-update " + rec.Payload.Action + " sandbox-" + rec.Payload.Name
				ev.Outcome = audit.OutcomeSuccess
				if rec.Step != templateupdates.SbxSucceeded {
					ev.Outcome = audit.OutcomeFailure
				}
				ev.Changes = []audit.PropertyChange{{Field: "prepull.sandbox-" + rec.Payload.Name, NewValue: rec.Payload.Ref()},
					{Field: "templateUpdate.job", NewValue: rec.ID}, {Field: "templateUpdate.code", NewValue: rec.Code}}
				auditSvc.LogAsync(ev)
			},
		}
		sbxCtx, stopSbx := context.WithCancel(ctx)
		sbxDone := make(chan struct{})
		go func() { defer close(sbxDone); sbxRunner.Run(sbxCtx) }()
		defer func() { stopSbx(); <-sbxDone }()
		if cfg.Jobs.TemplateUpdatesSandbox {
			log.Warn("template updates: sandbox mirror runner ENABLED")
		}
	}
	if cfg.Jobs.TemplateUpdatesVM {
		tuReceipts := templateupdates.PGReceipts{DB: pg}
		tuRunner := &templateupdates.Runner{
			Store: jobStore, Receipts: tuReceipts, Lease: cfg.Jobs.LeaseDuration, Log: log,
			Dead: tuReceipts.DeadUncleaned, ClaimDead: jobStore.ClaimDead,
			// Cleanup needs PVE only: it must work even when the GitHub integration is gone.
			BuildCleanup: func(ctx context.Context, p templateupdates.VMPayload) (*templateupdates.Executor, error) {
				es, err := esSvc.Get(ctx, p.ServiceID)
				if err != nil || es == nil || !es.IsProxmox() {
					return nil, &templateupdates.Permanent{Code: "provider_missing", Message: "the target Proxmox provider no longer exists"}
				}
				ps, err := pveWithHolderLock(es)
				if err != nil {
					return nil, err
				}
				return &templateupdates.Executor{PVE: ps.C, Receipts: tuReceipts, HeadroomPct: es.PVEStorageHeadroomPct()}, nil
			},
			Build: func(ctx context.Context, p templateupdates.VMPayload) (*templateupdates.Executor, error) {
				es, err := esSvc.Get(ctx, p.ServiceID)
				if err != nil || es == nil || !es.IsProxmox() {
					return nil, &templateupdates.Permanent{Code: "provider_missing", Message: "the target Proxmox provider no longer exists"}
				}
				ps, err := pveWithHolderLock(es)
				if err != nil {
					return nil, err
				}
				gh, err := tuSvc.VMClient(ctx)
				if err != nil {
					return nil, err
				}
				return &templateupdates.Executor{PVE: ps.C, Blobs: gh, Receipts: templateupdates.PGReceipts{DB: pg}, HeadroomPct: es.PVEStorageHeadroomPct(), UploadLock: ps.LockImportUpload, RunnerImageDigest: tuSvc.RunnerImageDigest,
					Refused: func(ctx context.Context, d string) (string, error) {
						if b, err := tuSvc.Receipts.Blocked(ctx, d); err != nil || b != nil {
							return "digest_withdrawn", err
						}
						if up, err := tuSvc.UpstreamWithdrawn(ctx, d); err != nil || up {
							return templateupdates.SmokeDigestUpstream, err
						}
						return "", nil
					}}, nil
			},
			// Smoke tests (docs/template-updates.md, Lifecycle): PVE only, one per provider at a time.
			Smokes: tuSvc.Smokes, DeadSmoke: tuSvc.Smokes.DeadUncleaned,
			SmokeLock: func(ctx context.Context, key string) (func(), bool, error) {
				return pg.TryAdvisoryLock(ctx, key)
			},
			BuildSmoke: func(ctx context.Context, p templateupdates.SmokePayload) (*templateupdates.SmokeExecutor, error) {
				es, err := esSvc.Get(ctx, p.ServiceID)
				if err != nil || es == nil || !es.IsProxmox() {
					return nil, &templateupdates.Permanent{Code: templateupdates.SmokeProviderMissing, Message: "the target Proxmox provider no longer exists"}
				}
				ps, err := pveWithHolderLock(es)
				if err != nil {
					return nil, err
				}
				return &templateupdates.SmokeExecutor{PVE: ps.C, Receipts: tuSvc.Smokes, Others: tuSvc.SmokeVMs, RunnerImageDigest: tuSvc.RunnerImageDigest, Blocked: func(ctx context.Context, d string) (bool, error) {
					b, err := tuSvc.Receipts.Blocked(ctx, d)
					return b != nil, err
				}, Upstream: tuSvc.UpstreamWithdrawn}, nil
			},
			// Every finished import gets its automatic smoke test, except a platform run's (AutoSmoke).
			OnImported: func(ctx context.Context, id string) {
				err := tuSvc.AutoSmoke(ctx, id, func(ctx context.Context, serviceID, node string) (templateupdates.SmokeNetwork, error) {
					es, err := esSvc.Get(ctx, serviceID)
					if err != nil || es == nil || !es.IsProxmox() {
						return templateupdates.SmokeNetwork{}, &templateupdates.LifecycleError{Status: 409, Code: "provider_missing", Message: "The import's Proxmox provider no longer exists"}
					}
					ps, err := pveWithHolderLock(es)
					if err != nil {
						return templateupdates.SmokeNetwork{}, err
					}
					net := admin.SmokeNetworkOf(es)
					return net, templateupdates.CheckSmokeNetwork(ctx, ps.C, node, net)
				})
				if err != nil {
					log.Warn("template update: automatic smoke test not queued", "job", id, "err", err)
				}
			},
		}
		tuCtx, stopTU := context.WithCancel(ctx)
		tuDone := make(chan struct{})
		go func() { defer close(tuDone); tuRunner.Run(tuCtx) }()
		defer func() { stopTU(); <-tuDone }()
		log.Warn("template updates: VM import + smoke test runner ENABLED")
		// Images with the NVIDIA driver (docs/template-updates.md): nothing runs until an operator asks for the first one.
		nvRunner := admin.NvidiaRunner(tuSvc, jobStore, esSvc, pveWithHolderLock, pg, auditSvc.LogAsync, cfg.Jobs.LeaseDuration, log)
		nvCtx, stopNV := context.WithCancel(ctx)
		nvDone := make(chan struct{})
		go func() { defer close(nvDone); nvRunner.Run(nvCtx) }()
		defer func() { stopNV(); <-nvDone }()
	}
	// The maintenance jobs have a scheduler of their own, because turning the other one on also starts billing.
	maintenance := scheduler.New(lock.New(pg))
	registerMaintenance(maintenance, maintenanceJobs(dnsCreds, projectH.DNSNames(), reverseNames, projectH, syncJob, lostMachines, vaultJobs, jobStore), log)
	registerMaintenance(maintenance, []scheduler.Job{{Name: "pausedServers", Spec: scheduler.PausedServersSpec, AtMostFor: 5 * time.Minute,
		AtLeastFor: 10 * time.Second, Fn: cloudSuspender.ResumeEnabled}}, log)
	if vaultMetering && vaultJobs != nil {
		// Two short sampling windows bracket each completed UTC hour. Never
		// qualify an interval across a missing sample or a changed payer.
		registerMaintenance(maintenance, []scheduler.Job{{Name: "vaultUsage", Spec: "5 5,50 * * * *", AtMostFor: 5 * time.Minute,
			AtLeastFor: time.Minute, Fn: projectH.ReconcileVaultUsage}}, log)
	}
	vaultJobs.ReportDisabled(ctx)
	adminH.SetDNSCredentials(dnsCreds)
	adminH.SetReverseDNS(reverseNames)
	adminH.SetMaintenanceOff(cfg.Jobs.MaintenanceOff)
	// Recovery checks Metal leases on its first pass, as soon as it starts.
	go projectH.RunMediaRecovery(mediaCtx, log)
	startTimers(cfg, sched, maintenance, log)
	defer sched.Stop() // an error return; a signal goes through drainTimers below
	defer maintenance.Stop()
	// On-demand triggers (mgmt port) for development and lab drills — deterministic instead of
	// cron-timed: run-sync (populate the cache) → run-metrics (ingest usage metrics) → run-charge.
	// Debug triggers only, never the scheduler: see debugTriggers.
	jobsDebug := debugTriggers(cfg, log, func() map[string]http.HandlerFunc {
		return map[string]http.HandlerFunc{
			"run-sso-reconcile": func(w http.ResponseWriter, r *http.Request) {
				if ssoSvc == nil {
					httpx.Err(w, http.StatusNotFound, http.StatusNotFound, "SSO is off")
					return
				}
				if err := ssoSvc.Reconcile(r.Context()); err != nil {
					httpx.Err(w, http.StatusInternalServerError, http.StatusInternalServerError, err.Error())
					return
				}
				httpx.Empty(w)
			},
			"run-sync": func(w http.ResponseWriter, r *http.Request) {
				n, err := syncJob.Run(r.Context())
				jobResult(w, map[string]any{"synced": n}, err)
			},
			"run-pve-state": func(w http.ResponseWriter, r *http.Request) {
				n, err := syncJob.RunPVEState(r.Context())
				jobResult(w, map[string]any{"changed": n}, err)
			},
			"run-network-peerings": func(w http.ResponseWriter, r *http.Request) {
				projectH.SweepPeerings(r.Context())
				jobResult(w, map[string]any{"ran": "network-peerings"}, nil)
			},
			"run-sandbox-state": func(w http.ResponseWriter, r *http.Request) {
				n, err := syncJob.RunSandboxState(r.Context())
				jobResult(w, map[string]any{"changed": n}, err)
			},
			"run-sandbox-builds": func(w http.ResponseWriter, r *http.Request) {
				projectH.SyncSandboxBuilds(r.Context())
				jobResult(w, map[string]any{"ran": "sandbox-builds"}, nil)
			},
			"run-sandbox-abuse": func(w http.ResponseWriter, r *http.Request) {
				projectH.RunSandboxAbuse(r.Context())
				jobResult(w, map[string]any{"ran": "sandbox-abuse"}, nil)
			},
			"run-sandbox-rotation": func(w http.ResponseWriter, r *http.Request) {
				// No force/short-interval override: a drill must respect the production safety checks.
				projectH.RunSandboxRotation(r.Context())
				jobResult(w, map[string]any{"ran": "sandbox-rotation"}, nil)
			},
			"run-sandbox-autopause": func(w http.ResponseWriter, r *http.Request) {
				projectH.AutoPauseSandboxes(r.Context())
				jobResult(w, map[string]any{"ran": "sandbox-autopause"}, nil)
			},
			"run-function-reaper": func(w http.ResponseWriter, r *http.Request) {
				projectH.ReapFunctions(r.Context())
				jobResult(w, map[string]any{"ran": "function-reaper"}, nil)
			},
			"run-function-deploy-sync": func(w http.ResponseWriter, r *http.Request) {
				projectH.SyncFunctionDeployments(r.Context())
				jobResult(w, map[string]any{"ran": "function-deploy-sync"}, nil)
			},
			"run-registry-prune": func(w http.ResponseWriter, r *http.Request) {
				// ?grace=10m lowers the age floor (default 24h) for a drill; the scheduled run always keeps 24h.
				grace := project.RegistryPruneGrace
				if g, err := time.ParseDuration(r.URL.Query().Get("grace")); err == nil && g >= 0 {
					grace = g
				}
				err := projectH.PruneSandboxRegistryOlderThan(r.Context(), grace)
				jobResult(w, map[string]any{"ran": "registry-prune", "grace": grace.String()}, err)
			},
			"run-pve-tasks": func(w http.ResponseWriter, r *http.Request) {
				n, err := syncJob.RunPVETasks(r.Context())
				jobResult(w, map[string]any{"recorded": n}, err)
			},
			"run-pve-traffic": func(w http.ResponseWriter, r *http.Request) {
				jobResult(w, map[string]any{"ran": "pve-traffic"}, metricsJob.RunPVE(r.Context()))
			},
			"run-metrics": func(w http.ResponseWriter, r *http.Request) {
				jobResult(w, map[string]any{"ran": "metrics"}, metricsJob.Run(r.Context()))
			},
			"run-charge": func(w http.ResponseWriter, r *http.Request) {
				// ?timeUnit=minute|hour|month — defaults to minute. The charge job filters price-plan
				// rules by the EXACT time unit (an HOUR rule only accrues on an hourly charge), so the
				// golden run can drive whichever cadence a plan's rules use.
				tu := r.URL.Query().Get("timeUnit")
				switch tu {
				case pricing.TimeUnitHour, pricing.TimeUnitMonth, pricing.TimeUnitMinute:
				default:
					tu = pricing.TimeUnitMinute
				}
				// Goes through chargeDispatch, not chargeJob.Charge, so the trigger exercises whatever
				// path this deploy is actually configured for. Calling the in-process charge directly
				// would mean an operator validating a remote-charge deploy silently tested the local
				// engine instead — and got a passing result for a path that is not running.
				jobResult(w, map[string]any{"ran": "charge", "timeUnit": tu, "provider": billingProv.Name()}, chargeDispatch(r.Context(), tu))
			},
			"run-savings-expire": func(w http.ResponseWriter, r *http.Request) {
				n, err := savingsSvc.ExpireContracts(r.Context())
				jobResult(w, map[string]any{"ran": "savings-expire", "expired": n}, err)
			},
			"run-expiry-reminders": func(w http.ResponseWriter, r *http.Request) {
				n, err := savingsSvc.SendExpiryReminders(r.Context())
				jobResult(w, map[string]any{"ran": "expiry-reminders", "scheduled": n}, err)
			},
			"run-reminders": func(w http.ResponseWriter, r *http.Request) {
				n, err := savingsSvc.ProcessReminderNotifications(r.Context())
				jobResult(w, reminderResult(savingsSvc.DurableRemindersEnabled(), n), err)
			},
			"run-txn-scan": func(w http.ResponseWriter, r *http.Request) {
				n, err := txnScanner.Scan(r.Context())
				jobResult(w, map[string]any{"ran": "txn-scan", "scanned": n}, err)
			},
			"run-review": func(w http.ResponseWriter, r *http.Request) {
				// re-evaluate every profile's suspension (the ReviewBillingProfile resume path) —
				// deterministic driver for the live suspend/resume drill.
				profiles, err := billingRepo.AllBillingProfiles(r.Context())
				if err != nil {
					jobResult(w, nil, err)
					return
				}
				n := 0
				for i := range profiles {
					if err := suspensionJob.ReviewBillingProfile(billing.WithoutNewPayment(r.Context()), &profiles[i]); err == nil {
						n++
					}
				}
				jobResult(w, map[string]any{"ran": "review", "reviewed": n}, nil)
			},
			"run-dunning": func(w http.ResponseWriter, r *http.Request) {
				n, err := suspensionJob.ExecuteDunning(r.Context())
				jobResult(w, map[string]any{"ran": "dunning", "suspended": n}, err)
			},
			"run-send-bills": func(w http.ResponseWriter, r *http.Request) {
				n, err := billSendSvc.SendAllBills(r.Context(), time.Now().UTC())
				jobResult(w, map[string]any{"ran": "send-bills", "finalized": n}, err)
			},
			"run-collect": func(w http.ResponseWriter, r *http.Request) {
				n, err := collectSvc.CollectAll(r.Context())
				jobResult(w, map[string]any{"ran": "collect", "paid": n}, err)
			},
			"run-project-deletion": func(w http.ResponseWriter, r *http.Request) {
				ctx, cancel := context.WithTimeout(r.Context(), projectDeletionBudget)
				defer cancel()
				n, err := deletionJob.ExecuteAll(ctx)
				if errors.Is(err, project.ErrDeletionSweepRunning) {
					httpx.Err(w, http.StatusConflict, http.StatusConflict, err.Error())
					return
				}
				if !httpx.WriteError(w, err) {
					httpx.OK(w, map[string]any{"ran": "project-deletion", "deleted": n})
				}
			},
			// sse-emit pushes a synthetic event to the SSE pool (the os-notification source will
			// do this). ?projectId=&type= → any open /api/v1/events/{projectId} stream receives it.
			"sse-emit": func(w http.ResponseWriter, r *http.Request) {
				evType := r.URL.Query().Get("type")
				if evType == "" {
					evType = "cloud_resource"
				}
				ssePool.Notify(sse.SseData{
					Type:      evType,
					ProjectID: r.URL.Query().Get("projectId"),
					UserID:    r.URL.Query().Get("userId"),
					Data:      map[string]any{"synthetic": true},
				})
				jobResult(w, map[string]any{"ran": "sse-emit", "subscribers": ssePool.Count()}, nil)
			},
			// send-test-mail renders a system message template + sends it via the configured SMTP
			// gateway (proves the message→render→shell→send chain live). ?to=&key= override.
			"send-test-mail": func(w http.ResponseWriter, r *http.Request) {
				to := r.URL.Query().Get("to")
				if to == "" {
					to = os.Getenv("PROXCLOUD_MAIL_FROM")
				}
				key := r.URL.Query().Get("key")
				if key == "" {
					key = "notify_customer_is_resumed"
				}
				err := mailSvc.SendTemplate(r.Context(), key, []string{to}, map[string]any{
					"fullName": "ProxCloud Test User", "balance": "0.00", "currency": "USD",
				})
				jobResult(w, map[string]any{"ran": "send-test-mail", "to": to, "template": key}, err)
			},
			"jobs-selftest": func(w http.ResponseWriter, r *http.Request) {
				ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
				defer cancel()
				id, err := chargefanout.Selftest(ctx, jobStore)
				jobResult(w, map[string]any{"id": id, "roundtrip": "postgres-primary"}, err)
			},
			"jobs-status": func(w http.ResponseWriter, r *http.Request) {
				ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
				defer cancel()
				stats, err := jobHistory.Stats(ctx)
				jobResult(w, map[string]any{"history": stats}, err)
			},
			// gen-hmac-key mints an Admin-API SigV4 key pair. The secret is returned ONCE and
			// stored encrypted.
			"gen-hmac-key": func(w http.ResponseWriter, r *http.Request) {
				doc := admin.NewAdminAPIKey(r.URL.Query().Get("description"))
				_, err := pg.C("hmac_keys").InsertOne(r.Context(), admin.SealHmacKey(enc, doc))
				jobResult(w, map[string]any{"id": doc["_id"], "secretKey": doc["secretKey"]}, err)
			},
		}
	})

	h := health.New(health.Checker{Name: "postgres", Check: pg.Ping},
		health.Checker{Name: "durableJobsPrimary", Check: func(ctx context.Context) error { return pgdoc.RequirePrimary(ctx, pg.Pool) }})
	// The probes reach the management port; liveness asks the API port too, so an API that stopped answering is
	// restarted. A static route: no database, no authentication.
	h.Live(health.Checker{Name: "api", Check: health.Answers(fmt.Sprintf("http://127.0.0.1:%d/livez", cfg.Server.Port))})

	// CORS allowed origins for the browser FE → api cross-origin calls (the UI + admin SPAs run
	// on different subdomains). Derived from the self UI/admin URLs (origin only — strip path) +
	// an optional PROXCLOUD_CORS_ALLOWED_ORIGINS comma list.
	corsOrigins := originsOf(cfg.Self.UIBaseURL, cfg.Self.AdminBaseURL)
	for _, o := range strings.Split(os.Getenv("PROXCLOUD_CORS_ALLOWED_ORIGINS"), ",") {
		if o = strings.TrimSpace(o); o != "" {
			corsOrigins = append(corsOrigins, o)
		}
	}
	log.Info("cors allowed origins", "origins", corsOrigins)

	// Operator job triggers (/api/v1/admin/job/*) — reuse the same in-process job objects the mgmt
	// /debug/run-* triggers use; the gated/per-id ones degrade to 202 inside the handler.
	//
	// Charge goes through chargeDispatch, not chargeJob.Charge: an operator triggering a charge on
	// an external-provider deployment must drive the engine that deployment actually uses. Calling
	// the in-tree rater directly would write a bill from the wrong engine, into the wrong database.
	jobH := job.NewHandler(job.Runners{
		Charge:           chargeDispatch,
		Metrics:          metricsJob.Run,
		ServicesSync:     syncJob.RunWithResult,
		Collect:          func(ctx context.Context) error { _, err := collectSvc.CollectAll(ctx); return err },
		SavingsExpire:    func(ctx context.Context) error { _, err := savingsSvc.ExpireContracts(ctx); return err },
		ReminderSchedule: func(ctx context.Context) error { _, err := savingsSvc.SendExpiryReminders(ctx); return err },
		ReminderDispatch: func(ctx context.Context) error { _, err := savingsSvc.ProcessReminderNotifications(ctx); return err },
		TransactionScan:  func(ctx context.Context) error { _, err := txnScanner.Scan(ctx); return err },
		CloudResourceExists: func(ctx context.Context, svcID, extID string) (bool, error) {
			c, err := cloudRepo.FindByServiceIDAndExternalID(ctx, svcID, extID)
			return c != nil, err
		},
	}, func(w http.ResponseWriter, r *http.Request, key string) bool {
		return adminAPIH.Machine(httpx.RC(r.Context())) || adminH.Require(w, r, key)
	})

	appSrv := &http.Server{
		Addr: fmt.Sprintf(":%d", cfg.Server.Port),
		Handler: server.AppRouter(log, corsOrigins, authn, acct, orgH, roleH, orgAuditH, billingH, billingCfgH, projectH, pcfgH, featureH, promotionH, affiliateH, catalogH, orderH, inviteH, adminH, adminAPIH, sseH, jobH, mcpH, ssoH,
			server.Limits{MaxBodyBytes: cfg.Server.MaxBodyBytes, WriteRatePerMinute: cfg.Server.WriteRatePerMinute, WriteBurst: cfg.Server.WriteBurst}),
		ReadHeaderTimeout: 10 * time.Second,
		// No ReadTimeout and no WriteTimeout: they are per connection, not per request, and would cut every event
		// stream, console session, object transfer and server create that outlives them. A slow client is held to
		// the header timeout, the idle timeout and the body cap instead.
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: 64 << 10,
	}
	mgmtSrv := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Management.Port),
		Handler:           server.MgmtRouter(h, jobsDebug, billingCB, authn, adminH),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	// No native path is registered on the general API (or its MCP dispatcher).
	// Without the project authorization implementation, do not start a listener.
	var nativeSrv *http.Server
	if n := cfg.VaultNative; n.Addr != "" {
		ops, ok := any(projectH).(server.VaultNativeService)
		if !ok || vaultJobs == nil || vaultJobs.Store == nil {
			return errors.New("vault: native project operations unavailable")
		}
		identity, err := tls.LoadX509KeyPair(n.TLSCert, n.TLSKey)
		if err != nil {
			return errors.New("vault: native TLS identity unavailable")
		}
		pem, err := os.ReadFile(n.ClientCAFile)
		roots := x509.NewCertPool()
		if err != nil || !roots.AppendCertsFromPEM(pem) {
			return errors.New("vault: native client CA unavailable")
		}
		nativeSrv, err = server.NewVaultNativeServer(n.Addr, identity, roots, vaultJobs.Store, ops)
		if err != nil {
			return err
		}
	}
	errCh := make(chan error, 5)
	if metricsSrv != nil {
		readings := pgmetrics.New(pg.Pool, append(
			durablejobs.Readings(pg.Pool, billingProv.Name() == billingprovider.Native),
			syncJob.Readings(cfg.Jobs.SchedulerEnabled)...)...)
		operatorMetrics.Registry().MustRegister(readings)
		metricsCtx, stopMetrics := context.WithCancel(ctx)
		defer stopMetrics()
		go readings.Run(metricsCtx)
		go serve(metricsSrv, "metrics", log, errCh)
	}
	if nativeSrv != nil {
		go func() {
			log.Info("listening", "server", "vault-native", "addr", nativeSrv.Addr)
			if err := nativeSrv.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- errors.New("vault: native listener failed")
			}
		}()
	}
	go serve(appSrv, "app", log, errCh)
	go serve(mgmtSrv, "mgmt", log, errCh)
	// After the tables are prepared and the servers run: on a large site the first start of a new version builds for minutes.
	indexCtx, stopIndexes := context.WithCancel(ctx)
	indexesDone := make(chan struct{})
	go func() {
		defer close(indexesDone)
		pg.BuildIndexes(indexCtx, log, slices.Concat(audit.Indexes, pricing.Indexes, cloud.Indexes, durablejobs.Indexes))
	}()
	defer func() { stopIndexes(); <-indexesDone }()
	// CSI gateway for tenant clusters' proxmox-csi controllers: its own TLS listener, never the public port or the mgmt
	// one (/debug/* there has no auth). Off unless an address is configured.
	var csiSrv *http.Server
	if cfg.CSIGateway.Addr != "" {
		// /lb/v1/ is the load balancer controllers' one call (internal/cloud/lbgw); every other path is the CSI gateway's.
		csiSrv = csigw.NewServer(cfg.CSIGateway.Addr, lbgw.Split(
			&lbgw.Handler{Reg: lbStore, Portal: projectH, Audit: auditSvc.LogAsync, Log: log},
			&csigw.Handler{Reg: csiStore, PVE: gwPVE, Portal: gwPortal, Quota: projectH.CSIDiskQuota, Audit: auditSvc.LogAsync, Log: log}))
		getCert, err := certfile.Files(cfg.CSIGateway.TLSCert, cfg.CSIGateway.TLSKey)
		if err != nil {
			return fmt.Errorf("csi gateway certificate: %w", err)
		}
		csiSrv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: getCert}
		go serve(csiSrv, "csi-gateway", log, errCh)
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	select {
	case err := <-errCh:
		return err
	case sig := <-stop:
		log.Info("shutting down", "signal", sig.String())
	}
	// Shutdown, in the order that loses nothing (docs/architecture.md, "Shutdown"):
	//  1. readiness goes DOWN, and the pod waits for the endpoint removal to reach every proxy, still serving;
	//  2. the platform runner hands its job back, the server create runner cancels its builds, and the certificate
	//     orders end their tries;
	//  3. within ONE budget, side by side: the HTTP servers stop taking connections and let the requests that run
	//     finish (a server create is not one: it builds in a durable job that the next process resumes), the
	//     server create runner waits for its cancelled builds to undo what they made, and the two schedulers stop firing,
	//     let their runs finish for a while, then cancel them;
	//  4. the deferred stops (job worker, runners) and the database close follow as run returns.
	// A second signal ends the wait at once.
	h.Drain()
	log.Info("shutdown: not ready; waiting for the endpoints to update", "delay", cfg.Server.ShutdownDelay.String())
	select {
	case <-time.After(cfg.Server.ShutdownDelay):
	case sig := <-stop:
		log.Warn("shutdown: second signal, not waiting", "signal", sig.String())
	}
	stopPlatformRuns()
	stopRunnerController()
	stopSC()
	stopApps()
	stopCE()
	stopMedia()

	sctx, cancel := context.WithTimeout(context.Background(), max(cfg.Server.ShutdownGrace, time.Second))
	defer cancel()
	go func() {
		select {
		case sig := <-stop:
			log.Warn("shutdown: second signal, ending the drain", "signal", sig.String())
			cancel()
		case <-sctx.Done():
		}
	}()
	var drain sync.WaitGroup
	drain.Go(func() {
		select {
		case <-scDone:
		case <-sctx.Done():
			log.Warn("shutdown: server creates were still undoing their builds when the grace ended; their jobs resume elsewhere")
		}
	})
	drain.Go(func() {
		select {
		case <-appDone:
		case <-sctx.Done():
			log.Warn("shutdown: app steps did not return; their jobs resume elsewhere")
		}
	})
	drain.Go(func() {
		select {
		case <-ceDone:
		case <-sctx.Done():
			log.Warn("shutdown: a certificate order was still under way when the grace ended; it begins again elsewhere")
		}
	})
	shut := func(name string, srv *http.Server) {
		drain.Add(1)
		go func() {
			defer drain.Done()
			if err := srv.Shutdown(sctx); err != nil {
				// Requests still ran when the budget ended: close them rather than hang the exit.
				log.Warn("shutdown: requests were still running when the grace ended; closing them", "server", name, "err", err)
				_ = srv.Close()
			}
		}()
	}
	shut("app", appSrv)
	if nativeSrv != nil {
		shut("vault-native", nativeSrv)
	}
	if csiSrv != nil {
		shut("csi-gateway", csiSrv)
	}
	drain.Go(func() {
		// Scheduled jobs are sweeps that pick up where they left off: they get a short time to finish, not the
		// whole grace, then their contexts are cancelled.
		jctx, jcancel := context.WithTimeout(sctx, min(cfg.Server.ShutdownGrace, schedulerDrain))
		defer jcancel()
		drainTimers(jctx, log, sched, maintenance)
	})
	drain.Wait()
	shutdownTracing()
	// Last: the probes answer until the work is drained, so the kubelet sees a live pod throughout.
	mctx, mcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer mcancel()
	if metricsSrv != nil {
		if err := metricsSrv.Shutdown(mctx); err != nil {
			_ = metricsSrv.Close()
		}
	}
	_ = mgmtSrv.Shutdown(mctx)
	log.Info("shutdown: drained")
	return nil
}

func metalClasses(list []config.MetalClass) []metal.Class {
	out := make([]metal.Class, len(list))
	for i, c := range list {
		out[i] = metal.Class(c)
	}
	return out
}

func metalWiring(s *config.MetalSite) metal.Wiring {
	return metal.Wiring{Site: s.Site, ServiceID: s.ServiceID, Bridge: s.Wire.Bridge, MTU: s.Wire.MTU, PortTemplate: s.Wire.PortTemplate, PortStorage: s.Wire.PortStorage}
}

// metalServiceNetwork parses what the site file's loader has checked.
func metalServiceNetwork(n config.MetalServiceNetwork) metal.ServiceNetwork {
	out := metal.ServiceNetwork{Bridge: n.Bridge, CIDR: netip.MustParsePrefix(n.CIDR), Gateway: netip.MustParseAddr(n.Gateway),
		First: netip.MustParseAddr(n.AgentFirst), Last: netip.MustParseAddr(n.AgentLast)}
	out.Conductor = netip.MustParsePrefix(n.ConductorCIDR).Masked()
	for _, a := range n.Allow {
		out.Allow = append(out.Allow, netip.MustParseAddrPort(a))
	}
	return out
}

func metalImages(list []config.MetalImage) map[string]ironic.Image {
	out := map[string]ironic.Image{}
	for _, i := range list {
		out[i.Slug] = ironic.Image{Source: i.Source, SHA256: i.SHA256, Format: i.Format, GPU: i.GPU}
	}
	return out
}

// certificateEngine is what orders certificates, nil on a portal without an encryption key. Without an authority, or with the
// maintenance jobs off, it offers none: nothing would renew what it orders. The log says which it offers.
func certificateEngine(ctx context.Context, cfg *config.Config, pg *pgdoc.DB, jobs *durablejobs.Store, keys *textcrypt.BlobKeys, projectH *project.Handler, tokens *dnsnames.Credentials) (*acme.Engine, error) {
	if keys == nil {
		return nil, nil
	}
	resolvers, err := powerdns.OwnershipResolvers(nil)
	if err != nil {
		return nil, err
	}
	e := &acme.Engine{DB: pg, Jobs: jobs, Keys: keys, Resolvers: resolvers, TXT: project.CertificateDNS{Tokens: tokens, Names: projectH.DNSNames()}, Publish: projectH.PublishCertificate,
		Door: projectH.CertificateDoor, Site: projectH.CertificateSite,
		// ponytail: 4 orders at a time per process; one takes up to two minutes. More when a restore of a big site has to renew hundreds.
		Workers: 4, Poll: cfg.Jobs.PollInterval, Lease: cfg.Jobs.LeaseDuration}
	if err := e.Ensure(ctx); err != nil || cfg.Jobs.MaintenanceOff {
		return e, err
	}
	if cfg.Certificates.LetsEncrypt {
		e.Authorities = append(e.Authorities, acme.LetsEncrypt)
	}
	if cfg.Certificates.TestDirectory != "" {
		test := acme.Authority{ID: "test", Name: "Test authority", Directory: cfg.Certificates.TestDirectory}
		if f := cfg.Certificates.TestCAFile; f != "" {
			pem, err := os.ReadFile(f)
			if test.Roots = x509.NewCertPool(); err != nil || !test.Roots.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("PROXCLOUD_CERTIFICATES_TEST_CA_FILE %s holds no certificate that can be read", f)
			}
		}
		e.Authorities = append(e.Authorities, test)
	}
	if len(e.Authorities) == 0 { // all there can be to do is to remove what ended orders left in the DNS
		e.Workers, e.Poll = 1, time.Minute
	}
	for _, a := range e.Authorities {
		slog.Info("certificates: customers can have the portal get them", "authority", a.Name, "directory", a.Directory)
	}
	return e, nil
}

// startUpdateCheck runs the daily update check (docs/update-check.md) and returns its stop. All of it, its table included,
// is in a goroutine of its own: neither the database nor the first request, which a new installation sends now, holds the
// start up or stops it. Without its table there is no request, and the console has no switch to show.
func startUpdateCheck(ctx context.Context, pg *pgdoc.DB, uc *updatecheck.Checker, sched *scheduler.Scheduler, adminH *admin.Handler, log *slog.Logger) func() {
	ctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		err := uc.Ensure(ctx)
		var st updatecheck.Status
		if err == nil {
			st, err = uc.Status(ctx)
		}
		if ctx.Err() != nil {
			return // the process is stopping
		}
		if err != nil {
			log.Warn("update check: off, its state could not be read", "err", err)
			return
		}
		if st.State == updatecheck.StateOn {
			log.Info("update check: on, once a day; turn it off in the admin console (System, Platform) or with PROXCLOUD_UPDATE_CHECK=off",
				"nextRequest", st.NextAt, "docs", "docs/update-check.md")
		} else {
			log.Info("update check: nothing is sent", "state", st.State)
		}
		adminH.SetUpdateCheck(uc)
		uc.Run(ctx, sched, lock.New(pg).Now)
	}()
	return func() { stop(); <-done }
}

// schedulerDrain is how long running scheduled jobs get to finish at shutdown before they are cancelled.
const schedulerDrain = 30 * time.Second

// wireServerUse lets the state sync keep the CPU and memory figures for the project scrapes. Switched off, it empties the
// table a site had before and makes none. A table that cannot be made costs these figures, never the start of the API.
func wireServerUse(ctx context.Context, on bool, repo *cloud.Repo, sync *syncjob.Job, log *slog.Logger) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if !on {
		if err := repo.ClearServerUse(ctx); err != nil {
			log.Warn("project metrics are off, and the old CPU and memory figures of the servers could not be removed", "err", err)
		}
		return
	}
	save := repo.SaveServerUse
	if err := repo.EnsureServerUse(ctx); err != nil {
		log.Warn("the table for server metrics could not be prepared; the state sampler will retry", "err", err)
		var ready atomic.Bool
		save = func(ctx context.Context, rows []cloud.ServerUse) error {
			if !ready.Load() {
				if err := repo.EnsureServerUse(ctx); err != nil {
					return err
				}
				ready.Store(true)
			}
			return repo.SaveServerUse(ctx, rows)
		}
	}
	sync.WithServerUse(save)
}

// startTimers starts the two schedulers, each behind its own switch: the scheduled jobs, which charge, are off unless
// the operator turned them on; the maintenance jobs are on unless he turned them off.
func startTimers(cfg *config.Config, sched, maintenance *scheduler.Scheduler, log *slog.Logger) {
	if cfg.Jobs.SchedulerEnabled {
		log.Warn("scheduled jobs ENABLED (charge cron + cloud metrics) — bills will be charged on a timer")
		observability.Current().ExpectTask("minutelyCharge")
		sched.Start()
	} else {
		log.Info("scheduled jobs are wired but NOT started (set PROXCLOUD_JOBS_SCHEDULER_ENABLED=true to enable)")
	}
	if cfg.Jobs.MaintenanceOff {
		log.Warn("maintenance jobs are OFF (PROXCLOUD_JOBS_MAINTENANCE_ENABLED=false): the portal does no upkeep of its own until they are on again")
	} else {
		maintenance.Start()
	}
}

// drainTimers stops the schedulers side by side: no new run, and those in progress may finish until ctx ends. One that
// was never started has nothing to wait for.
func drainTimers(ctx context.Context, log *slog.Logger, timers ...*scheduler.Scheduler) {
	var wg sync.WaitGroup
	for _, s := range timers {
		wg.Go(func() {
			if !s.Shutdown(ctx) {
				log.Warn("shutdown: a scheduled job did not return after it was cancelled")
			}
		})
	}
	wg.Wait()
}

// vaultSignIn is the operator's OIDC client for project Vaults and the address that the voters may reach for it. Both
// are empty when it is off. A file or issuer that cannot work stops the start instead of failing each sign-in.
func vaultSignIn(cfg *config.Config) (vault.SignIn, string, error) {
	c := cfg.VaultOIDC
	if c.ClientSecret == "" {
		return vault.SignIn{}, "", nil
	}
	var ca []byte
	if c.CAFile != "" {
		var err error
		if ca, err = os.ReadFile(c.CAFile); err != nil || len(ca) == 0 {
			return vault.SignIn{}, "", errors.New("vault: PROXCLOUD_VAULT_OIDC_CA_FILE cannot be read or is empty")
		}
	}
	return platformlife.VaultSignIn(cfg.Auth.Main.IssuerURI, c.ClientSecret, string(ca))
}

// registerMaintenance puts the maintenance jobs on their scheduler.
func registerMaintenance(s *scheduler.Scheduler, jobs []scheduler.Job, log *slog.Logger) {
	for _, j := range jobs {
		if err := s.Register(j); err != nil {
			log.Error("register maintenance job", "name", j.Name, "err", err)
		}
	}
}

// maintenanceJobs are the portal's own upkeep, which every site needs. A job belongs here only when it charges nothing and
// starts no charge. lostMachines and vaultJobs are nil on a portal without managed services.
func maintenanceJobs(dnsCreds *dnsnames.Credentials, dnsNames *dnsnames.Engine, reverseNames *reversedns.Service, projectH *project.Handler, upkeep *syncjob.Job, lostMachines *platformlife.LostMachines, vaultJobs *platformlife.VaultJobs, queue *durablejobs.Store) []scheduler.Job {
	// A job for each group of zones: one that hangs on a DNS server skips no run of the other.
	sweep := func(group string) func(context.Context) {
		return func(ctx context.Context) { dnsNames.Sweep(ctx, group) }
	}
	jobs := []scheduler.Job{
		{Name: "dnsTokenCleanup", Spec: scheduler.DNSTokenCleanupSpec, AtMostFor: 5 * time.Minute, AtLeastFor: 10 * time.Second, Fn: dnsCreds.Sweep},
		{Name: "dnsNames", Spec: scheduler.DNSNamesSpec, AtMostFor: 5 * time.Minute, AtLeastFor: 10 * time.Second, Fn: sweep(dnsnames.InInternet)},
		{Name: "dnsNamesPowerDNS", Spec: scheduler.DNSNamesSpec, AtMostFor: 5 * time.Minute, AtLeastFor: 10 * time.Second, Fn: sweep(dnsnames.InPowerDNS)},
		{Name: "reverseNames", Spec: scheduler.ReverseNamesSpec, AtMostFor: 5 * time.Minute, AtLeastFor: 10 * time.Second, Fn: reverseNames.Pass},
		{Name: "certificates", Spec: scheduler.CertificatesSpec, AtMostFor: 5 * time.Minute, AtLeastFor: 10 * time.Second, Fn: projectH.RenewCertificates},
		{Name: "certificatePlaces", Spec: scheduler.CertificatePlacesSpec, AtMostFor: 5 * time.Minute, AtLeastFor: 10 * time.Second, Fn: projectH.DeliverCertificates},
		// It only starts what goes on by itself: one minute, so that a portal that dies in it holds up the next one no longer.
		{Name: "loadBalancerResume", Spec: scheduler.LoadBalancerResumeSpec, AtMostFor: time.Minute, AtLeastFor: 10 * time.Second, Fn: projectH.ResumeLoadBalancers},
		{Name: "functionDomains", Spec: scheduler.FunctionDomainsSpec, AtMostFor: 5 * time.Minute, AtLeastFor: 10 * time.Second, Fn: projectH.ReconcileFunctionDomains},
		{Name: "databaseSweep", Spec: scheduler.DatabaseSweepSpec, AtMostFor: 14 * time.Minute, AtLeastFor: 30 * time.Second, Fn: upkeep.SweepDatabases},
		{Name: "databaseUsers", Spec: scheduler.DatabaseUsersSpec, AtMostFor: 5 * time.Minute, AtLeastFor: 10 * time.Second, Fn: upkeep.FinishUserRemovals},
		{Name: "backupExpiry", Spec: scheduler.BackupExpirySpec, AtMostFor: 14 * time.Minute, AtLeastFor: 30 * time.Second, Fn: upkeep.ExpireBackups},
		{Name: "gpuQuotaHolds", Spec: scheduler.GPUQuotaHoldsSpec, AtMostFor: 5 * time.Minute, AtLeastFor: 10 * time.Second, Fn: projectH.SweepGPUClaims},
		{Name: "clusterAPIAccess", Spec: scheduler.ClusterAPIAccessSpec, AtMostFor: 2 * time.Minute, AtLeastFor: 10 * time.Second, Fn: upkeep.LetClusterAPIIn},
		{Name: "networkPeerings", Spec: scheduler.NetworkPeeringsSpec, AtMostFor: 5 * time.Minute, AtLeastFor: 10 * time.Second, Fn: projectH.SweepPeerings},
	}
	if lostMachines != nil {
		jobs = append(jobs, scheduler.Job{Name: "platformLostMachines", Spec: scheduler.LostMachinesSpec, AtMostFor: time.Minute, AtLeastFor: 10 * time.Second, Fn: lostMachines.Pass})
	}
	if vaultJobs != nil {
		jobs = append(jobs,
			scheduler.Job{Name: "vaultSnapshots", Spec: scheduler.VaultSnapshotsSpec, AtMostFor: 50 * time.Minute, AtLeastFor: 30 * time.Second, Fn: vaultJobs.Pass},
			scheduler.Job{Name: "vaultPending", Spec: scheduler.VaultPendingSpec, AtMostFor: 4 * time.Minute, AtLeastFor: 10 * time.Second, Fn: projectH.ReconcilePendingVault},
			scheduler.Job{Name: "vaultRevocations", Spec: scheduler.VaultRevocationsSpec, AtMostFor: time.Minute, AtLeastFor: 10 * time.Second, Fn: projectH.RetryVaultRevocations},
			scheduler.Job{Name: "vaultReminders", Spec: scheduler.VaultRemindersSpec, AtMostFor: 10 * time.Minute, AtLeastFor: 30 * time.Second, Fn: projectH.RemindVaultLogins},
			scheduler.Job{Name: "vaultRemovals", Spec: scheduler.VaultRemovalsSpec, AtMostFor: 50 * time.Minute, AtLeastFor: 10 * time.Second, Fn: projectH.FinishVaultRemovals},
		)
	}
	return append(jobs, scheduler.Job{Name: "jobCleanup", Spec: scheduler.JobCleanupSpec, AtMostFor: 4 * time.Minute, AtLeastFor: 10 * time.Second, Fn: queue.Cleanup})
}

const projectDeletionBudget = 30 * time.Minute

// chargeFn is the scheduled job that dispatches the charges of one time unit.
func chargeFn(dispatch func(context.Context, string) error, timeUnit string, log *slog.Logger) func(context.Context) {
	observability.Current().ChargeDispatchFailed(timeUnit, 0)
	return func(ctx context.Context) {
		if err := dispatch(ctx, timeUnit); err != nil {
			log.Error("charge job", "timeUnit", timeUnit, "err", err)
			observability.Current().ChargeDispatchFailed(timeUnit, 1)
		}
	}
}

// registerJobs wires the charge cron (minutely/hourly/monthly) + the usage metrics job
// with the verified cron specs + lock names/durations. The charge crons
// share AtMostFor 5m / AtLeastFor 30s; the metrics job uses AtMostFor 10m / AtLeastFor 30s.
// registerJobs wires the scheduled jobs.
//
// billingProvider decides which of them run here. The charge jobs always do — they go through
// chargeDispatch, which is provider-aware. The REST of the billing jobs (savings expiry and
// reminders, transaction scanning, dunning, monthly bill send, collection) drive the in-tree engine
// directly and have no provider indirection, so under the external provider they are NOT registered:
// the external billing service runs its own copies, and running both would mean two dunning passes,
// two sets of customer emails and two attempts to charge the same saved card.
//
// Jobs that are not about billing at all (metrics ingestion, cloud sync, project deletion) always
// run — the external provider still depends on this pod keeping the resource cache fresh.
func registerJobs(sched *scheduler.Scheduler, billingProvider string, chargeDispatch func(context.Context, string) error, metrics *metricsjob.Job, sync *syncjob.Job, savings *billing.SavingsService, suspension *billing.SuspensionJob, collect *payment.CollectService, txnScan *payment.TransactionScanner, deletion *project.DeletionJob, billSend *billing.BillSendService, sandboxes *project.Handler, log *slog.Logger) {
	// The native-engine-only billing jobs. Under the external provider these are owned by the
	// billing service instead; registering them here too would double every side effect.
	nativeOnly := map[string]bool{
		"savingsContractExpiration":         true,
		"savingsContractExpiryReminders":    true,
		"reminderNotifications":             true,
		"paymentGatewayTransactionScanning": true,
		"autoSuspensionJob":                 true,
		"monthlyBill":                       true,
		"monthlyCollect":                    true,
	}

	jobs := []scheduler.Job{
		{Name: "minutelyCharge", Spec: scheduler.MinutelyChargeSpec, AtMostFor: 5 * time.Minute, AtLeastFor: 30 * time.Second, Fn: chargeFn(chargeDispatch, pricing.TimeUnitMinute, log)},
		{Name: "hourlyCharge", Spec: scheduler.HourlyChargeSpec, AtMostFor: 5 * time.Minute, AtLeastFor: 30 * time.Second, Fn: chargeFn(chargeDispatch, pricing.TimeUnitHour, log)},
		{Name: "monthlyCharge", Spec: scheduler.MonthlyChargeSpec, AtMostFor: 5 * time.Minute, AtLeastFor: 30 * time.Second, Fn: chargeFn(chargeDispatch, pricing.TimeUnitMonth, log)},
		{Name: "usageMetricsFetch", Spec: scheduler.UsageMetricsSpec, AtMostFor: 10 * time.Minute, AtLeastFor: 30 * time.Second, Fn: func(ctx context.Context) {
			if err := metrics.Run(ctx); err != nil {
				log.Error("usage metrics job", "err", err)
			}
		}},
		{Name: "savingsContractExpiration", Spec: scheduler.SavingsExpirationSpec, AtMostFor: 10 * time.Minute, AtLeastFor: 30 * time.Second, Fn: func(ctx context.Context) {
			if n, err := savings.ExpireContracts(ctx); err != nil {
				log.Error("savings contract expiration job", "err", err)
			} else if n > 0 {
				log.Info("savings contracts expired", "count", n)
			}
		}},
		{Name: "savingsContractExpiryReminders", Spec: scheduler.SavingsExpiryRemindersSpec, AtMostFor: 10 * time.Minute, AtLeastFor: 30 * time.Second, Fn: func(ctx context.Context) {
			if n, err := savings.SendExpiryReminders(ctx); err != nil {
				log.Error("savings expiry reminder scheduling job", "err", err)
			} else if n > 0 {
				log.Info("savings expiry reminders scheduled", "count", n)
			}
		}},
		{Name: "reminderNotifications", Spec: scheduler.ReminderNotificationsSpec, AtMostFor: 10 * time.Minute, AtLeastFor: 30 * time.Second, Fn: func(ctx context.Context) {
			if n, err := savings.ProcessReminderNotifications(ctx); err != nil {
				log.Error("reminder notifications dispatch job", "err", err)
			} else if n > 0 {
				if savings.DurableRemindersEnabled() {
					log.Info("reminder outbox decisions queued; dispatch disabled", "count", n)
				} else {
					log.Info("reminder notifications sent", "count", n)
				}
			}
		}},
		{Name: "paymentGatewayTransactionScanning", Spec: scheduler.TransactionScanSpec, AtMostFor: 10 * time.Minute, AtLeastFor: 30 * time.Second, Fn: func(ctx context.Context) {
			if n, err := txnScan.Scan(ctx); err != nil {
				log.Error("transaction scan job", "err", err)
			} else if n > 0 {
				log.Info("pending transactions scanned", "count", n)
			}
		}},
		{Name: "autoSuspensionJob", Spec: scheduler.AutoSuspensionSpec, AtMostFor: 20 * time.Minute, AtLeastFor: 5 * time.Minute, Fn: func(ctx context.Context) {
			if n, err := suspension.ExecuteDunning(ctx); err != nil {
				log.Error("auto suspension job", "err", err)
			} else if n > 0 {
				log.Info("billing profiles auto-suspended", "count", n)
			}
		}},
		{Name: "monthlyBill", Spec: scheduler.MonthlyBillSpec, AtMostFor: time.Hour, AtLeastFor: 30 * time.Second, Fn: func(ctx context.Context) {
			if n, err := billSend.SendAllBills(ctx, time.Now().UTC()); err != nil {
				log.Error("monthly bill (sendBills) job", "err", err)
			} else if n > 0 {
				log.Info("bills finalized (OPEN→SENT/PAID)", "count", n)
			}
		}},
		{Name: "monthlyCollect", Spec: scheduler.MonthlyCollectSpec, AtMostFor: time.Hour, AtLeastFor: 30 * time.Second, Fn: func(ctx context.Context) {
			if n, err := collect.CollectAll(ctx); err != nil {
				log.Error("monthly collect job", "err", err)
			} else if n > 0 {
				log.Info("bills collected via card", "paid", n)
			}
		}},
		{Name: servicesSyncLock, Spec: scheduler.ServicesSyncSpec, AtMostFor: 14 * time.Minute, AtLeastFor: 30 * time.Second, Fn: func(ctx context.Context) {
			if n, err := sync.Run(ctx); err != nil {
				log.Error("services sync job", "err", err)
			} else if n > 0 {
				log.Info("cloud resources synced", "count", n)
			}
		}},
		// How full the disk of each managed database is (no database: one query per provider).
		{Name: "databaseDisks", Spec: scheduler.DatabaseDiskSpec, AtMostFor: 4 * time.Minute, AtLeastFor: 30 * time.Second, Fn: func(ctx context.Context) {
			if err := sync.RunDatabaseDisks(ctx); err != nil {
				log.Error("database disks job", "err", err)
			}
		}},
		{Name: "pveStateSync", Spec: scheduler.PVEStateSyncSpec, AtMostFor: 2 * time.Minute, AtLeastFor: 30 * time.Second, Fn: func(ctx context.Context) {
			if _, err := sync.RunPVEState(ctx); err != nil {
				log.Error("pve state sync job", "err", err)
			}
		}},
		{Name: "sandboxStateSync", Spec: scheduler.SandboxStateSyncSpec, AtMostFor: 2 * time.Minute, AtLeastFor: 30 * time.Second, Fn: func(ctx context.Context) {
			if _, err := sync.RunSandboxState(ctx); err != nil {
				log.Error("sandbox state sync job", "err", err)
			}
		}},
		// Built-in sandbox templates follow the prepull DaemonSet (off unless a provider sets imageAdoption).
		{Name: "sandboxTemplateAdopt", Spec: scheduler.SandboxTemplateAdoptSpec, AtMostFor: 10 * time.Minute, AtLeastFor: time.Minute, Fn: sandboxes.AdoptSandboxImages},
		// Template builds nobody polls: record their result before the build pod is cleaned up.
		{Name: "sandboxBuildSync", Spec: scheduler.SandboxBuildSyncSpec, AtMostFor: 10 * time.Minute, AtLeastFor: 20 * time.Second, Fn: sandboxes.SyncSandboxBuilds},
		{Name: "sandboxAbuse", Spec: "0 * * * * *", AtMostFor: 10 * time.Minute, AtLeastFor: 20 * time.Second, Fn: sandboxes.RunSandboxAbuse},
		{Name: "sandboxRotation", Spec: "0 */5 * * * *", AtMostFor: 4 * time.Minute, AtLeastFor: time.Minute, Fn: sandboxes.RunSandboxRotation},
		// E2B autoPause: sandboxes past their end are paused (filesystem snapshot), not deleted.
		{Name: "sandboxAutoPause", Spec: scheduler.SandboxAutoPauseSpec, AtMostFor: 30 * time.Minute, AtLeastFor: 20 * time.Second, Fn: sandboxes.AutoPauseSandboxes},
		// Functions: idle ones down to their floor, and every function of a provider that no longer offers them to
		// zero. The lock is held 10 s at least: under the 15 s period, so no fire is skipped behind the last one.
		{Name: "functionReaper", Spec: scheduler.FunctionReaperSpec, AtMostFor: 5 * time.Minute, AtLeastFor: 10 * time.Second, Fn: sandboxes.ReapFunctions},
		// Functions: rollouts whose poller died, records against rows and the cluster, starts that serve nothing.
		{Name: "functionDeploySync", Spec: scheduler.FunctionDeploySyncSpec, AtMostFor: 10 * time.Minute, AtLeastFor: 20 * time.Second, Fn: sandboxes.SyncFunctionDeployments},
		// Functions that follow an image tag (none: a run is one query). A run takes up work for a minute at most; the
		// rest of the lock's time is for the rollout it is in.
		{Name: "functionFollow", Spec: scheduler.FunctionFollowSpec, AtMostFor: 5 * time.Minute, AtLeastFor: 10 * time.Second, Fn: sandboxes.NewFunctionFollowScan(function.NewRegistryResolver()).Run},
		{Name: "functionBuildSync", Spec: "*/15 * * * * *", AtMostFor: 2 * time.Minute, AtLeastFor: 10 * time.Second, Fn: sandboxes.SyncFunctionBuilds},
		// What each project has stored in the container registry, for its page and the bill (no registry: one query).
		{Name: "registryUsage", Spec: scheduler.RegistryUsageSpec, AtMostFor: 4 * time.Minute, AtLeastFor: 30 * time.Second, Fn: sandboxes.SyncRegistryUsage},
		{Name: "registryLifecycle", Spec: scheduler.RegistryLifecycleSpec, AtMostFor: 9 * time.Minute, AtLeastFor: 30 * time.Second, Fn: sandboxes.RunRegistryLifecycle},
		// Unreferenced template images (off unless a sandbox provider sets registryPrune).
		{Name: "sandboxRegistryPrune", Spec: scheduler.SandboxRegistryPruneSpec, AtMostFor: 30 * time.Minute, AtLeastFor: 5 * time.Minute, Fn: sandboxes.PruneSandboxRegistry},
		{Name: "pveTaskPoll", Spec: scheduler.PVETaskPollSpec, AtMostFor: time.Minute, AtLeastFor: 10 * time.Second, Fn: func(ctx context.Context) {
			if _, err := sync.RunPVETasks(ctx); err != nil {
				log.Error("pve task poll job", "err", err)
			}
		}},
		{Name: "pveTrafficSample", Spec: scheduler.PVETrafficSpec, AtMostFor: 2 * time.Minute, AtLeastFor: 30 * time.Second, Fn: func(ctx context.Context) {
			if err := metrics.RunPVE(ctx); err != nil {
				log.Error("pve traffic job", "err", err)
			}
		}},
		// ExecuteAll also guards against a manual run or a teardown still finishing after the cron deadline.
		{Name: "executeProjectDeletion", Spec: scheduler.ProjectDeletionSpec, AtMostFor: projectDeletionBudget, AtLeastFor: 30 * time.Second, Fn: func(ctx context.Context) {
			if n, err := deletion.ExecuteAll(ctx); err != nil && !errors.Is(err, project.ErrDeletionSweepRunning) {
				log.Error("project deletion job", "err", err)
			} else if n > 0 {
				log.Info("projects deleted", "count", n)
			}
		}},
	}
	external := billingProvider == billingprovider.External
	var skipped []string
	for _, j := range jobs {
		if external && nativeOnly[j.Name] {
			skipped = append(skipped, j.Name)
			continue
		}
		if err := sched.Register(j); err != nil {
			log.Error("register scheduled job", "name", j.Name, "err", err)
		}
	}
	if len(skipped) > 0 {
		log.Warn("billing provider is external: these jobs are owned by the billing service and are NOT scheduled here",
			"jobs", strings.Join(skipped, ","))
	}
}

// sandboxServiceFor builds the sandbox service for a sandbox provider (one place, shared by the project handler and
// the sync job).
func sandboxServiceFor(es *externalservice.ExternalService) (*sandbox.Service, error) {
	return sandbox.New(es.SandboxConfig(), es.ID)
}

// sandboxCleanupBuilder is the sandbox mirror runner's BuildCleanup (docs/template-updates.md §5.2): the job's
// provider's cluster (its kubeconfig only, sandbox.NewClusterOnly) and the receipt/pin store; no mirror account,
// registry reader or GitHub token. Build refuses a provider that lost its mirror account or moved its template
// registry as permanent, but the cleanup of such a job must still run. Only a provider that no longer exists (or is
// no longer a sandbox provider) is permanent; a store error or an unusable kubeconfig is retried by the dead-job pass.
func sandboxCleanupBuilder(get func(ctx context.Context, id string) (*externalservice.ExternalService, error), store interface {
	templateupdates.SandboxReceipts
	templateupdates.SandboxPins
}) templateupdates.SandboxExecutorFactory {
	return func(ctx context.Context, p templateupdates.SandboxPayload) (*templateupdates.SandboxExecutor, error) {
		es, err := get(ctx, p.ServiceID)
		switch {
		case errors.Is(err, externalservice.ErrNotFound), err == nil && (es == nil || !es.IsSandbox()):
			return nil, &templateupdates.Permanent{Code: "provider_missing", Message: "the target sandbox provider no longer exists"}
		case err != nil:
			return nil, err
		}
		ss, err := sandbox.NewClusterOnly(es.SandboxConfig(), es.ID)
		if err != nil {
			return nil, err
		}
		return &templateupdates.SandboxExecutor{Cluster: ss, Receipts: store, Pins: store}, nil
	}
}

// projectTeardownDeleter adapts the project teardown (PVE VMs, networks, security groups and
// public IPs, managed clusters, databases, buckets) to the scheduled deletion job, so a
// scheduled delete cleans up exactly what delete-project-now does.
type projectTeardownDeleter func(ctx context.Context, projectID string) error

func (f projectTeardownDeleter) DeleteProjectResources(ctx context.Context, projectID string) error {
	return f(ctx, projectID)
}

// billingCloudSuspender is the live suspend/resume for a billing profile: resolve the
// profile's projects (via its orgs — greenfield projects inherit the org's bp), and per Proxmox
// CLOUD service suspend/resume each cached SERVER (PVE VM) + flip the project ENABLED↔DISABLED.
// Per-project/server errors are logged and skipped (best-effort): the row marks and FinishResumes carry what failed.
type billingCloudSuspender struct {
	orgs     *org.Repo
	projects *project.Repo
	cloud    *cloud.Repo
	services *externalservice.Service
	log      *slog.Logger
	// allowsEnabled checks the current payer before enabling a project or resuming a VM.
	allowsEnabled func(ctx context.Context, p *project.Project) (bool, error)
	// deleteSandboxes ends a project's running sandboxes (D9: a suspension deletes them, keeps snapshots, and a resume
	// brings none back). Nil: sandboxes are left alone.
	deleteSandboxes func(ctx context.Context, p *project.Project) (int, error)
	// waitForLoadBalancers returns when no change of the project's load balancers that began before the suspension is at
	// work any more: one may be starting a stopped VM. Nil: nothing is waited for.
	waitForLoadBalancers func(ctx context.Context, p *project.Project) error
	// waitForApps is the same for the steps of the project's apps.
	waitForApps func(ctx context.Context, p *project.Project) error
	// kamajiFor reaches the project's Kubernetes clusters, whose autoscalers a suspension stops before it pauses the
	// workers. Nil: they are left alone.
	kamajiFor func(*externalservice.ExternalService) (*kamaji.Service, error)
}

func (s billingCloudSuspender) SuspendBillingProfileClouds(ctx context.Context, bpID string) error {
	return s.forEachProjectServer(ctx, bpID, true)
}

func (s billingCloudSuspender) ResumeBillingProfileClouds(ctx context.Context, bpID string) error {
	return s.forEachProjectServer(ctx, bpID, false)
}

func (s billingCloudSuspender) forEachProjectServer(ctx context.Context, bpID string, pause bool) error {
	orgs, err := s.orgs.FindAllByBillingProfileID(ctx, bpID)
	if err != nil {
		return err
	}
	orgIDs := make([]string, 0, len(orgs))
	for i := range orgs {
		orgIDs = append(orgIDs, orgs[i].ID)
	}
	projects, err := s.projects.AllByBillingProfile(ctx, bpID, orgIDs)
	if err != nil {
		return err
	}
	for i := range projects {
		s.walkProject(ctx, projects[i].ID, bpID, pause)
	}
	return nil
}

// FinishResumes picks up what a resume left: every VM still marked as paused by a suspension, in a project nothing holds any
// more, and every project without one that a suspension took down and its payer, ACTIVE again, still pays for. One failed VM, a
// crash mid-walk and a walk that never reached a project all end here. A project still DISABLED comes up
// first if billing allows it and no operator disabled it: only a resume that stopped halfway leaves one. In a
// project an operator disabled, a marked VM can still run: the disable could not tell whether an earlier resume was at work, and
// no suspension walks a profile that pays. Those are paused here.
func (s billingCloudSuspender) FinishResumes(ctx context.Context) error {
	rows, err := s.cloud.FindPausedBySuspension(ctx)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for i := range rows {
		id := rows[i].ProjectID
		if seen[id] {
			continue
		}
		seen[id] = true
		s.walkProject(ctx, id, "", false)
	}
	disabled, err := s.projects.AllDisabled(ctx)
	if err != nil {
		return err
	}
	for i := range disabled {
		p := &disabled[i]
		// Stopped under the payer it still has: not a project that never was up, nor one that a move to another payer disabled.
		if seen[p.ID] || p.DisabledByOperator || p.BillingStoppedPayer == "" {
			continue
		}
		payer, err := project.PayingProfileID(ctx, s.orgs, p)
		if err != nil {
			s.log.Error("suspender: payer of a disabled project", "project", p.ID, "err", err)
		} else if payer == p.BillingStoppedPayer {
			s.walkProject(ctx, p.ID, payer, false) // as the resume would: it asks again who pays once no move can change it
		}
	}
	return nil
}

// ResumeEnabled brings back the VMs that are still marked as paused in a project that is enabled: the portal stopped while it
// resumed them, after an operator's enable for example. FinishResumes does it too, but only every half hour, and not where the
// billing is external. A project at whose servers a walk is at work is left to that walk, so a pause is not undone behind it.
func (s billingCloudSuspender) ResumeEnabled(ctx context.Context) {
	rows, err := s.cloud.FindPausedBySuspension(ctx)
	if err != nil {
		s.log.Error("suspender: find paused servers", "err", err)
		return
	}
	seen := map[string]bool{}
	for i := range rows {
		id := rows[i].ProjectID
		if seen[id] {
			continue
		}
		seen[id] = true
		if p, err := s.projects.FindByID(ctx, id); err != nil || p == nil || !p.IsEnabled() {
			continue // most of them: suspended, or disabled by an operator
		}
		if err := s.cloud.DB().WithTryAdvisoryLock(ctx, billingCloudKey(id), func(ctx context.Context) error {
			p, err := s.projects.FindByID(ctx, id)
			if err == nil && p != nil && p.IsEnabled() {
				s.pauseProjectServers(ctx, p, false)
			}
			return err
		}); err != nil {
			s.log.Warn("suspender: resume the servers of an enabled project", "project", id, "err", err)
		}
	}
}

// walkProject suspends or resumes one project. Walks of a project take turns across replicas, and its payer stays the same for
// as long as one runs. The list a walk works from can be minutes old, so it asks again who pays and whether that profile is
// still suspended: a suspension deletes sandboxes, which no resume brings back. FinishResumes has no profile ID
// for a project with a marked VM.
func (s billingCloudSuspender) walkProject(ctx context.Context, id, bpID string, pause bool) {
	db := s.cloud.DB()
	walk := func(context.Context) error { // on ctx: the lock's own connection is not for the walk's queries
		p, err := s.projects.FindByID(ctx, id)
		if err != nil || p == nil {
			return err
		}
		if bpID != "" {
			if payer, err := project.PayingProfileID(ctx, s.orgs, p); err != nil || payer != bpID {
				return err
			}
		}
		if pause {
			if active, err := s.allowsEnabled(ctx, p); err != nil || active {
				return err
			}
		} else if bpID == "" && p.IsDisabled() && p.DisabledByOperator {
			s.walkServers(ctx, p, true, true)
			return nil
		} else if !s.canResume(ctx, p) {
			return nil
		}
		if bpID != "" {
			changed, err := s.projects.ApplyBillingSuspension(ctx, id, bpID, pause)
			if err != nil {
				if pause { // a failed status write must not leave running VMs untouched
					s.pauseProjectServers(ctx, p, true)
				}
				return err
			}
			if changed == nil || !pause && changed.DisabledByOperator {
				return nil
			}
			p = changed
		} else if !p.IsEnabled() {
			if !p.IsDisabled() {
				return nil
			}
			if lifted, err := s.projects.EnableIfDisabled(ctx, p, false); err != nil || !lifted {
				return err
			}
		}
		s.pauseProjectServers(ctx, p, pause)
		return nil
	}
	_, err := db.WithAdvisoryLock(ctx, billingCloudKey(id), false, func() error { return project.WithPayerKept(ctx, db, id, walk) })
	if err != nil {
		s.log.Error("suspender: project walk failed", "project", id, "billingProfile", bpID, "suspend", pause, "err", err)
	}
}

func billingCloudKey(id string) string { return "billing-cloud:" + id }

// operatorWalkWait is how long an operator's disable or enable waits for a billing walk at work on the project.
const operatorWalkWait = 10 * time.Minute

// pauseForOperator is the server leg of an operator's disable or enable (admin.ProjectCloudOps.PauseServers). It takes turns
// with the billing walks: a resume that has asked its last question and not yet sent its request would bring a VM back behind
// the disable, and nothing would pause it again. The lock is the bounded one: what a walk itself needs of the other lock pool
// is not taken by operators who wait for it.
func (s billingCloudSuspender) pauseForOperator(ctx context.Context, id string, enabled, pause bool) error {
	err := s.cloud.DB().WithAdvisoryLockWait(ctx, billingCloudKey(id), false, operatorWalkWait, func(context.Context) error { // on ctx, as walkProject
		p, err := s.projects.FindByID(ctx, id)
		if err != nil {
			return err
		}
		if p == nil {
			return fmt.Errorf("project %s not found", id)
		}
		if p.IsEnabled() != enabled { // a pause deletes sandboxes: not those of a project that was enabled meanwhile
			s.log.Warn("suspender: the project's status changed meanwhile, its servers are left alone", "project", id, "status", p.Status, "pause", pause)
			return nil
		}
		s.pauseProjectServers(ctx, p, pause)
		return nil
	})
	if errors.Is(err, context.DeadlineExceeded) {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "A suspension or resume is still at work on this project. Try again later")
	}
	return err
}

func (s billingCloudSuspender) canResume(ctx context.Context, p *project.Project) bool {
	if p.DisabledByOperator || s.allowsEnabled == nil {
		return false
	}
	allowed, err := s.allowsEnabled(ctx, p)
	if err != nil {
		s.log.Error("suspender: billing hold", "project", p.ID, "err", err)
	}
	return err == nil && allowed
}

// pauseProjectServers is the CLOUD-only per-project leg: PVE suspend/resume the project's cached SERVERs through the provider's
// client. A suspend marks each VM on its row before pausing it, and a resume touches marked VMs only: PVE has no record of why a
// VM is paused, and one that the walk did not pause, or a tenant stopped, is not the walk's to bring back. Best-effort: per-server
// and per-service failures are logged and skipped, and the mark stays for the next pass. Status flips stay with the callers (bp
// walk above; admin status-update handler).
func (s billingCloudSuspender) pauseProjectServers(ctx context.Context, p *project.Project, pause bool) {
	if pause && s.deleteSandboxes != nil {
		// Sandboxes are not paused: they are deleted (D9), and billing ends at the delete. The project is DISABLED
		// first, so nothing can start a new one while this runs; a failure is retried by the walk's next pass.
		if n, err := s.deleteSandboxes(ctx, p); err != nil {
			s.log.Error("suspender: delete sandboxes", "project", p.ID, "deleted", n, "err", err)
		} else if n > 0 {
			s.log.Info("suspender: sandboxes deleted", "project", p.ID, "deleted", n)
		}
	}
	if pause {
		s.pauseAutoscalers(ctx, p)
	}
	// Only once the project is stored as not enabled: before that a change may begin at any time (an operator's disable walks
	// again after the status).
	if pause && s.waitForLoadBalancers != nil && !p.IsEnabled() {
		if err := s.waitForLoadBalancers(ctx, p); err != nil {
			s.log.Error("suspender: a load balancer may still be changing, the servers are paused anyway", "project", p.ID, "err", err)
		}
	}
	if pause && s.waitForApps != nil && !p.IsEnabled() {
		if err := s.waitForApps(ctx, p); err != nil {
			s.log.Error("suspender: an app may still be changing, the servers are paused anyway", "project", p.ID, "err", err)
		}
	}
	s.walkServers(ctx, p, pause, !pause)
}

// walkServers is the VM part of pauseProjectServers. markedOnly leaves out the VMs that no suspension has touched.
func (s billingCloudSuspender) walkServers(ctx context.Context, p *project.Project, pause, markedOnly bool) {
	for _, serviceID := range p.ServiceIDs() {
		es, err := s.services.Get(ctx, serviceID)
		if err != nil || es == nil || es.Type != externalservice.TypeCloud || !es.IsProxmox() {
			continue
		}
		ps, err := pve.NewService(es.PVEConfig(), es.ID, es.PVEPoolPrefix())
		if err != nil {
			s.log.Error("suspender: pve client", "project", p.ID, "err", err)
			continue
		}
		ps.WorkLocks = s.cloud.DB()
		servers, err := s.cloud.FindByServiceProjectAndType(ctx, serviceID, p.ID, cloud.TypeServer)
		if err != nil {
			s.log.Error("suspender: list cached servers", "project", p.ID, "err", err)
			continue
		}
		for si := range servers {
			if servers[si].PendingCreate() || (markedOnly && !servers[si].PausedBySuspension) {
				continue // a server still being created has no VM to pause yet
			}
			serverCtx := pve.WithGatewayRow(ctx, &servers[si])
			vm, rerr := s.settledVM(serverCtx, ps, p.ID, &servers[si], pause)
			if rerr != nil {
				s.log.Error("suspender: read server", "server", servers[si].ExternalID, "pause", pause, "err", rerr)
				continue
			}
			if vm == nil {
				continue
			}
			// Without the node's answer a paused VM reads running: marking or clearing on that loses what the mark is for.
			if vm.StatusErr != nil {
				s.log.Error("suspender: server status unknown, left for the next pass", "server", servers[si].ExternalID, "pause", pause, "err", vm.StatusErr)
				continue
			}
			var err error
			if pause {
				err = s.pauseVM(ctx, ps, &servers[si], vm)
			} else {
				// A fresh read: a new suspension or an operator's disable can win while we walk the project.
				fresh, ferr := s.projects.FindByID(ctx, p.ID)
				if ferr != nil || fresh == nil || !s.canResume(ctx, fresh) {
					s.log.Warn("suspender: resume stopped, the project's payer or an operator holds it", "project", p.ID, "err", ferr)
					return
				}
				err = s.resumeVM(serverCtx, ps, &servers[si], vm)
			}
			if err != nil {
				s.log.Error("suspender: server action", "server", servers[si].ExternalID, "pause", pause, "err", err)
			}
		}
	}
}

// settledVM reads a server once no task of an earlier walk the other way is at work on it. A walk can lose sight of its task (a
// failed poll, a process that ended) and PVE still runs it: a VM read as paused would run a moment later, and one read as
// running would be paused with no mark left. The mark says that a walk has touched the VM, and PVE which tasks still run.
func (s billingCloudSuspender) settledVM(ctx context.Context, ps *pve.Service, projectID string, row *cloud.CloudResource, pause bool) (*pve.ClusterResource, error) {
	vm, err := ps.ResolveVM(ctx, projectID, row.ExternalID)
	if err != nil || vm == nil || vm.NodeDown || vm.StatusErr != nil || !row.PausedBySuspension {
		return vm, err
	}
	task := "qmresume"
	if !pause {
		task = "qmpause"
	}
	for end := time.Now().Add(2 * time.Minute); ; time.Sleep(time.Second) {
		busy, err := ps.C.TaskRunning(ctx, vm.Node, vm.VMID, task)
		if err != nil {
			return nil, err
		}
		if !busy {
			return ps.ResolveVM(ctx, projectID, row.ExternalID)
		}
		if time.Now().After(end) {
			return nil, fmt.Errorf("the %s task of an earlier walk is still running, left for the next pass", task)
		}
	}
}

// pauseAutoscalers stops the autoscalers of the project's clusters, which would add billed machines for the pods of the
// machines paused next. One that does not stop in time is logged and the machines are paused anyway: their pods go
// Pending only after about five minutes, and the next walk tries it again (an operator's disable walks twice). The
// resume does not start them: kamaji's sync does, once the project is enabled and its machines are ready.
func (s billingCloudSuspender) pauseAutoscalers(ctx context.Context, p *project.Project) {
	if s.kamajiFor == nil {
		return
	}
	for _, serviceID := range p.ServiceIDs() {
		es, err := s.services.Get(ctx, serviceID)
		if err != nil || es == nil || !es.IsKamaji() {
			continue
		}
		ks, err := s.kamajiFor(es)
		if err == nil {
			err = ks.PauseAutoscalers(ctx, p.ID)
		}
		if err != nil {
			s.log.Error("suspender: autoscalers not stopped, the servers are paused anyway", "project", p.ID, "service", serviceID, "err", err)
		}
	}
}

// pauseVM pauses a running VM, marking it first: a crash between the two leaves a mark on a running VM, which the next resume
// clears, where the other order would leave a paused VM nothing brings back. A walk repeats until the profile is settled, so
// anything not running is skipped.
func (s billingCloudSuspender) pauseVM(ctx context.Context, ps *pve.Service, row *cloud.CloudResource, vm *pve.ClusterResource) error {
	if vm.Status != "running" {
		return nil
	}
	if err := s.cloud.MarkPausedBySuspension(ctx, row, true); err != nil {
		return err
	}
	upid, err := ps.C.SuspendVM(ctx, vm.Node, vm.VMID)
	if err != nil {
		return err
	}
	return ps.C.WaitTask(ctx, upid)
}

// resumeVM brings back a marked VM still paused, then clears the mark. A VM read as running or stopped needs no resume: stopped
// means a member stopped it while it was held, and it stays stopped. Any other status (a dead node reads unknown) says nothing,
// so the mark stays.
func (s billingCloudSuspender) resumeVM(ctx context.Context, ps *pve.Service, row *cloud.CloudResource, vm *pve.ClusterResource) error {
	switch vm.Status {
	case "paused":
		upid, err := ps.ResumeSuspendedVM(ctx, vm)
		if err != nil {
			return err
		}
		if err := ps.C.WaitTask(ctx, upid); err != nil {
			return err
		}
	case "running", "stopped":
	default:
		return nil
	}
	return s.cloud.MarkPausedBySuspension(ctx, row, false)
}

// debugTriggers returns the management port's POST /debug/<name> job triggers, or nil when they are
// off. Only project deletion requires authentication. Anything that reaches the management port
// could still charge bills or mint an Admin API key.
// Only PROXCLOUD_JOBS_DEBUG_TRIGGERS turns them on, never the scheduler: a production install runs
// the scheduler, and runs a job on demand through the authenticated /api/v1/admin/job/* endpoints.
func debugTriggers(cfg *config.Config, log *slog.Logger, build func() map[string]http.HandlerFunc) map[string]http.HandlerFunc {
	if !cfg.Jobs.DebugTriggers {
		return nil
	}
	log.Warn("job debug triggers ENABLED: most POST /debug/* jobs on the management port run without authentication",
		"port", cfg.Management.Port)
	return build()
}

// jobResult writes a debug-trigger response: the result map on success, or a 500 with the error.
func jobResult(w http.ResponseWriter, out map[string]any, err error) {
	if err != nil {
		httpx.Err(w, http.StatusInternalServerError, http.StatusInternalServerError, err.Error())
		return
	}
	httpx.OK(w, out)
}

func metricsServer(cfg *config.Config, log *slog.Logger) (*http.Server, *observability.Metrics, error) {
	c := cfg.Metrics
	if c.Addr == "" {
		return nil, nil, nil
	}
	s := &http.Server{
		Addr: c.Addr, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		WriteTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second,
	}
	if c.TLSCert != "" {
		getCert, err := certfile.Files(c.TLSCert, c.TLSKey)
		if err != nil {
			return nil, nil, errors.New("cannot load PROXCLOUD_METRICS_TLS_CERT and PROXCLOUD_METRICS_TLS_KEY")
		}
		s.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: getCert}
	} else {
		log.Warn("operator metrics have no TLS; the bearer token crosses the network in clear text")
	}
	m := observability.NewMetrics(version.String())
	s.Handler = m.Handler(c.Token)
	return s, m, nil
}

func serve(s *http.Server, name string, log *slog.Logger, errCh chan<- error) {
	log.Info("listening", "server", name, "addr", s.Addr)
	var err error
	if s.TLSConfig != nil {
		err = s.ListenAndServeTLS("", "")
	} else {
		err = s.ListenAndServe()
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		errCh <- fmt.Errorf("%s server: %w", name, err)
	}
}

// newLogger is the process's JSON log, and slog's default too: most packages log through slog.Error and its siblings,
// which without this write plain text lines that a filter on the JSON "level" field never sees.
func newLogger(level string) *slog.Logger {
	lvl := slog.LevelInfo
	switch level {
	case "DEBUG", "TRACE":
		lvl = slog.LevelDebug
	case "WARN", "WARNING":
		lvl = slog.LevelWarn
	case "ERROR":
		lvl = slog.LevelError
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
	slog.SetDefault(log)
	return log
}

// originsOf returns the scheme://host origin of each non-empty base URL (path/query stripped),
// for the CORS allow-list. A base URL like "https://admin.example.com/admin" → the
// origin "https://admin.example.com". Unparseable/empty inputs are skipped.
func originsOf(urls ...string) []string {
	out := []string{}
	for _, raw := range urls {
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme == "" || u.Host == "" {
			continue
		}
		out = append(out, u.Scheme+"://"+u.Host)
	}
	return out
}

// attachingNotifier lets the bill mails carry the invoice PDF: billing.Attachment -> mail.Attachment
// (billing does not import mail, so the mapping lives here).
type attachingNotifier struct{ *mail.Service }

func (a attachingNotifier) SendTemplateWithAttachments(ctx context.Context, key string, to []string, vars map[string]any, atts []billing.Attachment) error {
	out := make([]mail.Attachment, 0, len(atts))
	for _, at := range atts {
		out = append(out, mail.Attachment{Filename: at.Filename, ContentType: at.ContentType, Data: at.Data})
	}
	return a.Service.SendTemplateWithAttachments(ctx, key, to, vars, out)
}

// functionRecords is what a platform run and the admin handler need of the portal's function records: the project
// handler's functions.
type functionRecords interface {
	FunctionsExist(ctx context.Context, providerID string) (bool, error)
	EndFunctions(ctx context.Context, providerID string) error
	ForgetFunctionTokens()
}

// servicesSyncLock is the name of the timed provider sync, and of its lock.
const servicesSyncLock = "servicesSync"

// wireFunctionRecords gives a platform run the read and the end of function records (functions off, sandboxes off,
// Remove: a run that finds them nil refuses), and the admin handler the same read for the save of functions off and
// the drop of the cached wake tokens after a run stored a new one.
func wireFunctionRecords(r *platformlife.Runner, setAdmin func(exist func(context.Context, string) (bool, error), forget func()), fns functionRecords) {
	r.FunctionsExist, r.EndFunctions = fns.FunctionsExist, fns.EndFunctions
	setAdmin(fns.FunctionsExist, fns.ForgetFunctionTokens)
}

// templateCatalogConfig is what the environment gives the signed VM catalog reader, with the audit of a refused refresh.
func templateCatalogConfig(cfg *config.Config, pg *pgdoc.DB, log func(audit.AuditEvent)) templateupdates.CatalogConfig {
	return templateupdates.CatalogConfig{
		Mode: cfg.Jobs.TemplateUpdatesCatalogMode, Digest: cfg.Jobs.TemplateUpdatesCatalogDigest,
		Registry: cfg.Jobs.TemplateUpdatesCatalogRegistry, DB: pg,
		Audit: func(st templateupdates.CatalogStatus) {
			ev := audit.SystemEvent()
			ev.Action, ev.ResourceType, ev.ResourceID = audit.ActionCreate, "TEMPLATE_CATALOG", "v1"
			ev.ResourceDisplayName = "VM catalog refused"
			ev.Outcome = audit.OutcomeFailure
			ev.Changes = []audit.PropertyChange{{Field: "refusal", NewValue: st.Refusal}}
			if st.Alert != "" { // equivocation/downgrade: a tamper/rollback alarm, filterable apart
				ev.Changes = append(ev.Changes, audit.PropertyChange{Field: "alert", NewValue: st.Alert})
			}
			log(ev)
		},
	}
}

// rentalsHeld says whether the charge of rentals waits. An engine that does not answer is asked once a minute, not once for
// each rental of a pass: every question lasts until the client gives up.
func rentalsHeld(ask func(context.Context) (string, error)) func(context.Context) bool {
	var mu sync.Mutex
	var failed time.Time
	return func(ctx context.Context) bool {
		mu.Lock()
		defer mu.Unlock()
		if time.Since(failed) < time.Minute {
			return true
		}
		why, err := ask(ctx)
		if err != nil && ctx.Err() == nil {
			failed = time.Now()
		}
		return err != nil || why != ""
	}
}

// billingRegistry is the charge job's registry: the billing provider of each cloud row type that is billed.
func billingRegistry(metricsRepo *metrics.Repo, rentalsHeld func(context.Context) bool) map[string]billingresource.Provider {
	return map[string]billingresource.Provider{
		cloud.TypeServer:            billingresource.NewServerProvider(metricsRepo),
		cloud.TypeBaremetalServer:   billingresource.BaremetalProvider{Held: rentalsHeld},
		cloud.TypeVolume:            billingresource.NewVolumeProvider(),
		cloud.TypeFloatingIP:        billingresource.NewFloatingIPProvider(),
		cloud.TypeImage:             billingresource.NewImageProvider(),
		cloud.TypeMedia:             billingresource.MediaProvider{},
		cloud.TypeKubernetesCluster: billingresource.NewKubernetesClusterProvider(),
		cloud.TypeDatabaseCluster:   billingresource.NewDatabaseClusterProvider(),
		cloud.TypeBucket:            billingresource.NewBucketProvider(),
		cloud.TypeShare:             billingresource.NewShareProvider(),
		cloud.TypeSandbox:           billingresource.NewSandboxProvider(),
		cloud.TypeSandboxSnapshot:   billingresource.NewSandboxSnapshotProvider(),
		cloud.TypeFunction:          billingresource.NewFunctionProvider(),
		cloud.TypeRegistry:          billingresource.NewRegistryProvider(),
		cloud.TypeRunnerStandby:     billingresource.RunnerStandbyProvider{},
	}
}

// warnInsecureProxmoxTLS says at every start which Proxmox providers are reached without any certificate check
// (config.insecureTls): the API token, every VM's cloud-init password and every console ticket then go to whoever
// answers on that address. A CA certificate or a fingerprint pin closes it (docs/cloud-integration.md).
func warnInsecureProxmoxTLS(services *externalservice.Service, log *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	list, err := services.ListByType(ctx, externalservice.TypeCloud)
	if err != nil {
		log.Warn("startup: could not check the Proxmox providers' TLS settings", "err", err)
		return
	}
	for i := range list {
		es := &list[i]
		if es.IsProxmox() && !es.IsDisabled() && es.PVEConfig().InsecureTLS {
			log.Warn("SECURITY: Proxmox provider is reached WITHOUT TLS certificate verification (insecureTls): its API token and its servers' passwords are exposed to anyone who can intercept the connection. Set the cluster's CA certificate or a fingerprint pin on the provider and turn insecureTls off",
				"serviceId", es.ID, "name", es.Name, "apiUrl", es.PVEConfig().APIURL)
		}
	}
}

// stampSandboxRecords says which sandbox provider the API keys and templates of an older release are on. A failure is logged
// and stops nothing: a record that names none works as before, and the job sandboxBuildSync tries again every minute.
func stampSandboxRecords(stamp func(context.Context) error, log *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := stamp(ctx); err != nil {
		log.Warn("startup: could not write the sandbox provider into the API keys and templates that name none", "err", err)
	}
}

// fillProviders writes, once, what the provider rows of an older release leave open and what is certain: the region of a
// Proxmox provider that names none, and the Proxmox provider each other row belongs to (externalservice/location.go).
// A failure is logged and stops nothing: the rows are as before, and the next start tries again.
func fillProviders(services *externalservice.Service, auditSvc *audit.Service, defaultRegion string, log *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	regions, moved, err := services.FillRegions(ctx, defaultRegion, auditSvc.Log)
	if err != nil {
		log.Warn("startup: could not write the region of the Proxmox providers that name none", "err", err)
	}
	for _, m := range moved {
		log.Warn("startup: a Proxmox provider names no region, and it cannot be told which: set config.region to the one its resources carry", "provider", m)
	}
	locations, open, err := services.FillLocations(ctx, defaultRegion, nil, auditSvc.Log)
	if err != nil {
		log.Warn("startup: could not write which Proxmox provider the other providers belong to", "err", err)
	}
	if len(open) > 0 {
		log.Warn("startup: with several Proxmox providers it cannot be told which one these providers belong to (docs/cloud-integration.md, Several Proxmox clusters)", "providers", open)
	}
	if err := services.FillPlatformAccess(ctx, auditSvc.Log); err != nil {
		log.Warn("startup: could not fill platform addresses", "err", err)
	}
	for _, f := range append(regions, locations...) {
		log.Info("startup: provider field written", "serviceId", f.ServiceID, "name", f.Name, "field", f.Field, "value", f.Value)
	}
}
