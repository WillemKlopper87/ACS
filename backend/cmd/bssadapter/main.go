// Command bssadapter is the BSS-facing gateway (build plan §5, Phase 8):
// account-device mapping, order dispatch, and job-status passthrough for
// BSS/CRM systems (Salesforce Comm Cloud, Amdocs, Netcracker, custom
// operator CRM). It never talks CWMP and never touches the jobs table —
// every write goes through the same internal ACS REST API an operator
// uses (internal/bss/acsclient.go), and it owns two tables of its own
// (account_device_mappings, bss_orders) in the same Postgres instance.
//
// This is a from-scratch implementation grounded in three reference
// documents (Design.txt, BSS integration guide.md,
// internal_bss_adapter.go) but not a copy of the draft — see build plan
// §5 for the specific gaps that draft had (in-memory mapping storage, no
// order idempotency, an unsafe SUSPEND template) and how this fixes them.
package main

import (
	"acs/internal/accounts"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"acs/internal/alerting"
	"acs/internal/auth"
	"acs/internal/bss"
	"acs/internal/clientip"
	"acs/internal/config"
	"acs/internal/netguard"
	"acs/internal/observability"
	"acs/internal/onboarding"
	"acs/internal/ratelimit"
	"acs/internal/secretstore"
	"acs/internal/store"
	"acs/internal/subscribers"
)

// bssClientRole is the synthetic role stamped on an OAuth2 client's
// issued JWT — bss_admin_handlers.go and this package don't have a real
// operator-role concept, this just labels the claims for logging/audit
// purposes.
const bssClientRole = "bss_client"

// maxBodyBytes caps every /bss/v1 request body — mappings/orders are small
// JSON payloads, well under cmd/acs's 4 MiB CWMP allowance (build plan §4
// Phase 8 open items: this surface wasn't capped when cmd/acs already was).
const maxBodyBytes = 1 << 20 // 1 MiB

// Rate limit defaults (build plan §7.4 sub-phase 7b: "Per-token rate
// limiting on cmd/bssadapter, highest exposure, auth already exists").
// Generous enough for a legitimate BSS integration submitting orders in
// normal operation, tight enough to catch one misbehaving/retry-looping
// caller — tune via env, not meant as a load-tested production number.
const (
	defaultRateLimitPerSecond = 5
	defaultRateLimitBurst     = 10
	rateLimitIdleTTL          = 10 * time.Minute
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	if err := clientip.Configure(os.Getenv("ACS_TRUSTED_PROXY_CIDRS")); err != nil {
		logger.Error("ACS_TRUSTED_PROXY_CIDRS is invalid", "err", err)
		os.Exit(1)
	}
	if v := os.Getenv("ACS_TRUSTED_PROXY_CIDRS"); v != "" {
		logger.Info("forwarding headers are trusted from these proxies only", "ACS_TRUSTED_PROXY_CIDRS", v)
	}

	// The production profile makes the strict settings a property of the
	// deployment rather than something to remember per host
	// (docs/SECURITY-ASSESSMENT-2026-11-14.md, O1).
	profile, err := config.DeploymentProfile(os.Getenv)
	if err != nil {
		logger.Error("refusing to start", "err", err)
		os.Exit(1)
	}
	// The switch between running on its own and through the NaaS platform.
	// Standalone needs none of this adapter's settings, so it is decided
	// before any of them is checked.
	mode, err := config.IntegrationMode(os.Getenv)
	if err != nil {
		logger.Error("refusing to start", "err", err)
		os.Exit(1)
	}
	if mode == config.ModeStandalone {
		runStandalone(logger)
		return
	}
	if profile == config.ProfileProduction {
		if problems := config.BSSProductionProblems(os.Getenv); len(problems) > 0 {
			logger.Error(config.FormatProblems("cmd/bssadapter", problems) + "\n" + config.StandaloneHint)
			os.Exit(1)
		}
	}
	// Source networks the integration surface accepts calls from. Unset
	// (lab) accepts any; production requires it.
	allowedSources, err := netguard.ParseCIDRList(strings.ReplaceAll(os.Getenv("ACS_BSS_ALLOWED_CIDRS"), " ", ""))
	if err != nil {
		logger.Error("ACS_BSS_ALLOWED_CIDRS is invalid", "err", err)
		os.Exit(1)
	}
	if len(allowedSources) > 0 {
		logger.Info("BSS and TMF routes accept calls from these networks only", "ACS_BSS_ALLOWED_CIDRS", os.Getenv("ACS_BSS_ALLOWED_CIDRS"))
	}

	dsn, _ := store.ServiceDSN(os.Getenv, "ACS_BSS_POSTGRES_DSN")
	if dsn == "" {
		logger.Error("ACS_POSTGRES_DSN is required")
		os.Exit(1)
	}
	// Fail-closed auth enforcement (audit P0.1): inbound /bss/v1 calls
	// need OAuth or the legacy shared token, and outbound calls to
	// cmd/api need the internal service token. The historical
	// unauthenticated mode now requires ACS_INSECURE_DEV_MODE=true.
	if err := config.RequireOneOf(logger, "the /bss/v1 endpoints would otherwise accept unauthenticated callers",
		config.Secret{Env: "ACS_BSS_OAUTH_SIGNING_SECRET", MinBytes: 32, Purpose: "signs OAuth2 client-credentials tokens for BSS integrations"},
		config.Secret{Env: "ACS_BSS_API_TOKEN", MinBytes: 16, Purpose: "legacy shared bearer token for BSS callers"},
	); err != nil {
		logger.Error("refusing to start", "err", err)
		os.Exit(1)
	}
	adapterSecrets := []config.Secret{
		{Env: "ACS_INTERNAL_SERVICE_TOKEN", MinBytes: 32, Purpose: "authenticates this adapter's calls into cmd/api (order dispatch, job status)"},
	}
	if err := config.Validate(logger, adapterSecrets...); err != nil {
		logger.Error("refusing to start", "err", err)
		os.Exit(1)
	}
	config.LogSummary(logger,
		config.Secret{Env: "ACS_BSS_OAUTH_SIGNING_SECRET"},
		config.Secret{Env: "ACS_BSS_API_TOKEN"},
		config.Secret{Env: "ACS_INTERNAL_SERVICE_TOKEN"},
	)

	acsBaseURL := envOr("ACS_INTERNAL_API_URL", "http://localhost:8080")
	token := os.Getenv("ACS_BSS_API_TOKEN")
	oauthSigningSecret := []byte(os.Getenv("ACS_BSS_OAUTH_SIGNING_SECRET"))
	if token == "" && len(oauthSigningSecret) == 0 {
		logger.Warn("Neither ACS_BSS_API_TOKEN nor ACS_BSS_OAUTH_SIGNING_SECRET is set — /bss/v1 endpoints are running WITHOUT authentication. Lab use only.")
	}
	if len(oauthSigningSecret) == 0 {
		logger.Warn("ACS_BSS_OAUTH_SIGNING_SECRET not set — the OAuth2 client-credentials token endpoint (POST /bss/v1/oauth/token) is disabled; only the legacy shared ACS_BSS_API_TOKEN works. Set this to move BSS integrations onto real per-integration credentials.")
	}
	if token != "" {
		logger.Warn("ACS_BSS_API_TOKEN is set — the legacy shared-token auth path is still accepted alongside OAuth2. This is deprecated: register real OAuth2 clients (BSS admin panel) and unset this once every integration has migrated.")
	}
	// The credential this process presents *to* cmd/api (distinct from
	// ACS_BSS_API_TOKEN above, which is what BSS callers present *to this
	// process*) — see cmd/api's withJWTAuth doc comment for why bssadapter
	// needs its own machine credential rather than an operator login.
	internalServiceToken := os.Getenv("ACS_INTERNAL_SERVICE_TOKEN")
	if internalServiceToken == "" {
		logger.Warn("ACS_INTERNAL_SERVICE_TOKEN not set — order dispatch and job status lookups will get 401'd by cmd/api once its own operator JWT auth is enabled. Set the same value here and on cmd/api's ACS_INTERNAL_SERVICE_TOKEN.")
	}

	// Process lifecycle (audit P1.2): SIGINT/SIGTERM cancels ctx, which
	// stops the webhook workers, then the HTTP server drains.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := store.OpenUTC(ctx, dsn)
	if err != nil {
		logger.Error("failed to connect to postgres", "err", err)
		os.Exit(1)
	}
	defer db.Close()

	metrics := observability.NewMetrics("bssadapter")
	metrics.ObserveDB(db)

	walledGarden := bss.WalledGardenConfig{
		Parameter:    os.Getenv("ACS_WALLED_GARDEN_PARAMETER"),
		SuspendValue: os.Getenv("ACS_WALLED_GARDEN_SUSPEND_VALUE"),
		ActiveValue:  os.Getenv("ACS_WALLED_GARDEN_ACTIVE_VALUE"),
	}
	if walledGarden.Parameter == "" {
		logger.Warn("ACS_WALLED_GARDEN_PARAMETER not set — SUSPEND/ACTIVATE orders will be rejected (build plan §5.3: no universal safe parameter across CPE vendors, so this isn't guessed at).")
	}

	// Webhook target_url is BSS-operator-controlled (audit H-7): without a
	// policy, a subscription could aim signed POSTs at the cloud metadata
	// service or any internal host this process can reach. Empty means no
	// allowlist beyond the always-forbidden classes (loopback/link-local/
	// multicast) netguard refuses unconditionally — same safe-by-default
	// shape as ACS_DEVICE_NET_ALLOWED_CIDRS in cmd/api.
	// In production a receiver on a private address must be listed: an
	// integration could otherwise have this host open connections into its
	// own network and read from the delivery errors what answers there.
	webhookNetPolicy := netguard.Policy{ForbidPrivate: profile == config.ProfileProduction}
	if v := os.Getenv("ACS_BSS_WEBHOOK_ALLOWED_CIDRS"); v != "" {
		cidrs, err := netguard.ParseCIDRList(v)
		if err != nil {
			logger.Error("invalid ACS_BSS_WEBHOOK_ALLOWED_CIDRS", "err", err)
			os.Exit(1)
		}
		webhookNetPolicy.AllowedCIDRs = cidrs
	}

	// Webhook signing secrets are sealed at rest under the same key as the
	// sealed Wi-Fi handles, when it is set.
	webhooks, err := bss.NewWebhookRepository(db).WithSecretKey(os.Getenv(secretstore.KeyEnv))
	if err != nil {
		logger.Error("failed to set up webhook secret sealing", "err", err)
		os.Exit(1)
	}
	if n, sealErr := webhooks.SealStoredSecrets(context.Background()); sealErr != nil {
		logger.Error("failed to seal stored webhook secrets", "err", sealErr)
	} else if n > 0 {
		logger.Info("sealed webhook signing secrets that were stored in the clear", "subscriptions", n)
	}
	secretStore, err := secretstore.New(db, os.Getenv(secretstore.KeyEnv))
	if err != nil {
		logger.Error("failed to initialize the secret store", "err", err)
		os.Exit(1)
	}
	if !secretStore.Enabled() {
		logger.Warn(secretstore.KeyEnv + " not set — POST /bss/v1/secrets is disabled and orders cannot name a wifi_password_handle")
	}

	// Order request digests are keyed with a server secret (a request can
	// carry a Wi-Fi passphrase): the secret-sealing key when there is one,
	// else the OAuth signing secret, which production requires.
	orderDigestKey := []byte(os.Getenv(secretstore.KeyEnv))
	if len(orderDigestKey) == 0 {
		orderDigestKey = oauthSigningSecret
	}
	if len(orderDigestKey) == 0 {
		logger.Warn("neither " + secretstore.KeyEnv + " nor ACS_BSS_OAUTH_SIGNING_SECRET is set: order request digests are unkeyed SHA-256. Lab use only.")
	}

	h := &handler{
		logger:                logger,
		mappings:              bss.NewRepository(db).RequireAllocatedDevices(os.Getenv("ACS_BSS_REQUIRE_ALLOCATED_DEVICES") == "true").WithRequestDigestKey(orderDigestKey),
		onboarding:            onboarding.NewRepository(db),
		subscribers:           subscribers.NewRepository(db),
		acs:                   bss.NewACSClient(acsBaseURL, 10*time.Second, internalServiceToken),
		auditor:               observability.NewAuditor(db),
		token:                 token,
		oauthClients:          bss.NewOAuthRepository(db),
		oauthSigningSecret:    oauthSigningSecret,
		requireCustomerBound:  os.Getenv("ACS_BSS_REQUIRE_CUSTOMER_BOUND_CLIENTS") == "true",
		saleTTL:               saleTTLFromEnv(logger),
		secrets:               secretStore,
		secretTTL:             secretTTLFromEnv(logger),
		secretsBehindTLSProxy: os.Getenv("ACS_BSS_SECRETS_BEHIND_TLS_PROXY") == "true",
		requireSecretHandles:  os.Getenv("ACS_BSS_REQUIRE_SECRET_HANDLES") == "true",
		allowFactoryReset:     os.Getenv("ACS_BSS_ALLOW_FACTORY_RESET") == "true",
		orderCeilings:         orderCeilingsFromEnv(logger),
		metrics:               metrics,
		walledGarden:          walledGarden,
		webhooks:              webhooks,
		requireHTTPSWebhooks:  profile == config.ProfileProduction,
		alertPolicies:         alerting.NewRepository(db),
		alertIncidents:        alerting.NewIncidentRepository(db),
		netPolicy:             webhookNetPolicy,
	}

	mux := http.NewServeMux()
	mux.Handle("GET /metrics", observability.ProtectMetrics(observability.MetricsToken(), metrics.Handler()))
	mux.Handle("GET /healthz", observability.LivenessHandler())
	mux.Handle("GET /readyz", observability.ReadinessHandler(db))
	mux.HandleFunc("POST /bss/v1/oauth/token", metrics.InstrumentHTTP("POST /bss/v1/oauth/token", h.issueOAuthToken))
	mux.HandleFunc("POST /bss/v1/mappings", metrics.InstrumentHTTP("POST /bss/v1/mappings", h.createMapping))
	mux.HandleFunc("GET /bss/v1/mappings/{account_id}", metrics.InstrumentHTTP("GET /bss/v1/mappings/{account_id}", h.listMappings))
	mux.HandleFunc("GET /bss/v1/mappings/{account_id}/capabilities", metrics.InstrumentHTTP("GET /bss/v1/mappings/{account_id}/capabilities", h.getMappedDeviceCapabilities))
	mux.HandleFunc("GET /bss/v1/mappings/{account_id}/status", metrics.InstrumentHTTP("GET /bss/v1/mappings/{account_id}/status", h.getMappedDeviceStatus))
	mux.HandleFunc("POST /bss/v1/actions/preflight", metrics.InstrumentHTTP("POST /bss/v1/actions/preflight", h.preflightAction))
	mux.HandleFunc("POST /bss/v1/orders", metrics.InstrumentHTTP("POST /bss/v1/orders", h.createOrder))
	mux.HandleFunc("GET /bss/v1/jobs/{command_key}", metrics.InstrumentHTTP("GET /bss/v1/jobs/{command_key}", h.getJob))
	mux.HandleFunc("GET /bss/v1/devices/{device_id}/reconciliation", metrics.InstrumentHTTP("GET /bss/v1/devices/{device_id}/reconciliation", h.getReconciliation))
	mux.HandleFunc("POST /bss/v1/webhooks", metrics.InstrumentHTTP("POST /bss/v1/webhooks", h.createWebhookSubscription))
	mux.HandleFunc("GET /bss/v1/webhooks", metrics.InstrumentHTTP("GET /bss/v1/webhooks", h.listWebhookSubscriptions))
	mux.HandleFunc("DELETE /bss/v1/webhooks/{id}", metrics.InstrumentHTTP("DELETE /bss/v1/webhooks/{id}", h.deleteWebhookSubscription))
	mux.HandleFunc("GET /bss/v1/onboardings/{id}", metrics.InstrumentHTTP("GET /bss/v1/onboardings/{id}", h.getSale))
	mux.HandleFunc("POST /bss/v1/onboardings/{id}/retry", metrics.InstrumentHTTP("POST /bss/v1/onboardings/{id}/retry", h.retrySale))
	mux.HandleFunc("POST /bss/v1/onboardings/{id}/cancel", metrics.InstrumentHTTP("POST /bss/v1/onboardings/{id}/cancel", h.cancelSale))
	mux.HandleFunc("GET /bss/v1/devices", metrics.InstrumentHTTP("GET /bss/v1/devices", h.listCustomerDevices))
	mux.HandleFunc("PUT /bss/v1/accounts/{account_id}/subscriber", metrics.InstrumentHTTP("PUT /bss/v1/accounts/{account_id}/subscriber", h.putAccountSubscriber))
	mux.HandleFunc("GET /bss/v1/events", metrics.InstrumentHTTP("GET /bss/v1/events", h.listEvents))
	mux.HandleFunc("POST /bss/v1/secrets", metrics.InstrumentHTTP("POST /bss/v1/secrets", h.createSecret))
	mux.HandleFunc("DELETE /bss/v1/secrets/{handle}", metrics.InstrumentHTTP("DELETE /bss/v1/secrets/{handle}", h.deleteSecret))
	mux.HandleFunc("GET /bss/v1/webhooks/{id}/deliveries", metrics.InstrumentHTTP("GET /bss/v1/webhooks/{id}/deliveries", h.listWebhookDeliveries))
	mux.HandleFunc("POST /bss/v1/webhooks/{id}/deliveries/{delivery_id}/redeliver", metrics.InstrumentHTTP("POST /bss/v1/webhooks/{id}/deliveries/{delivery_id}/redeliver", h.redeliverWebhook))
	mux.HandleFunc("POST /bss/v1/webhooks/{id}/rotate-secret", metrics.InstrumentHTTP("POST /bss/v1/webhooks/{id}/rotate-secret", h.rotateWebhookSecret))
	mux.HandleFunc("GET /tmf-api/serviceInventoryManagement/v4/service", metrics.InstrumentHTTP("GET /tmf-api/serviceInventoryManagement/v4/service", h.listTMF638Services))
	mux.HandleFunc("GET /tmf-api/serviceInventoryManagement/v4/service/{id}", metrics.InstrumentHTTP("GET /tmf-api/serviceInventoryManagement/v4/service/{id}", h.getTMF638Service))
	// TMF640 uses the same service projection and order engine as the legacy
	// BSS routes. Keep these registrations adjacent to TMF638 so the two
	// northbound service views cannot silently drift into different exposure
	// states (the handlers are intentionally implemented in tmf640.go).
	mux.HandleFunc("GET /tmf-api/serviceActivationAndConfiguration/v4/service", metrics.InstrumentHTTP("GET /tmf-api/serviceActivationAndConfiguration/v4/service", h.listServices))
	mux.HandleFunc("GET /tmf-api/serviceActivationAndConfiguration/v4/service/{id}", metrics.InstrumentHTTP("GET /tmf-api/serviceActivationAndConfiguration/v4/service/{id}", h.getService))
	mux.HandleFunc("PATCH /tmf-api/serviceActivationAndConfiguration/v4/service/{id}", metrics.InstrumentHTTP("PATCH /tmf-api/serviceActivationAndConfiguration/v4/service/{id}", h.patchService))
	mux.HandleFunc("GET /tmf-api/serviceActivationAndConfiguration/v4/monitor/{id}", metrics.InstrumentHTTP("GET /tmf-api/serviceActivationAndConfiguration/v4/monitor/{id}", h.getMonitor))
	mux.HandleFunc("POST /tmf-api/serviceProblemManagement/v4/serviceProblem", metrics.InstrumentHTTP("POST /tmf-api/serviceProblemManagement/v4/serviceProblem", h.createTMF656Problem))
	mux.HandleFunc("GET /tmf-api/serviceProblemManagement/v4/serviceProblem/{id}", metrics.InstrumentHTTP("GET /tmf-api/serviceProblemManagement/v4/serviceProblem/{id}", h.getTMF656Problem))
	mux.HandleFunc("GET /tmf-api/serviceProblemManagement/v4/serviceProblem", metrics.InstrumentHTTP("GET /tmf-api/serviceProblemManagement/v4/serviceProblem", h.listTMF656Problems))
	mux.HandleFunc("PATCH /tmf-api/serviceProblemManagement/v4/serviceProblem/{id}", metrics.InstrumentHTTP("PATCH /tmf-api/serviceProblemManagement/v4/serviceProblem/{id}", h.patchTMF656Problem))
	mux.HandleFunc("POST /tmf-api/eventManagement/v4/event", metrics.InstrumentHTTP("POST /tmf-api/eventManagement/v4/event", h.createTMF688Event))
	mux.HandleFunc("POST /tmf-api/alarmManagement/v4/alarm", metrics.InstrumentHTTP("POST /tmf-api/alarmManagement/v4/alarm", h.createTMF642Alarm))
	mux.HandleFunc("GET /tmf-api/eventManagement/v4/event/{id}", metrics.InstrumentHTTP("GET /tmf-api/eventManagement/v4/event/{id}", h.getTMF688Event))
	mux.HandleFunc("GET /tmf-api/alarmManagement/v4/alarm/{id}", metrics.InstrumentHTTP("GET /tmf-api/alarmManagement/v4/alarm/{id}", h.getTMF642Alarm))
	mux.HandleFunc("GET /tmf-api/eventManagement/v4/event", metrics.InstrumentHTTP("GET /tmf-api/eventManagement/v4/event", h.listTMF688Events))
	mux.HandleFunc("GET /tmf-api/alarmManagement/v4/alarm", metrics.InstrumentHTTP("GET /tmf-api/alarmManagement/v4/alarm", h.listTMF642Alarms))
	mux.HandleFunc("POST /tmf-api/eventManagement/v4/hub", metrics.InstrumentHTTP("POST /tmf-api/eventManagement/v4/hub", h.createTMF688Hub))
	mux.HandleFunc("GET /tmf-api/eventManagement/v4/hub", metrics.InstrumentHTTP("GET /tmf-api/eventManagement/v4/hub", h.listTMF688Hubs))
	mux.HandleFunc("PATCH /tmf-api/alarmManagement/v4/alarm/{id}", metrics.InstrumentHTTP("PATCH /tmf-api/alarmManagement/v4/alarm/{id}", h.patchTMF642Alarm))
	mux.HandleFunc("POST /tmf-api/serviceOrdering/v4/serviceOrder", metrics.InstrumentHTTP("POST /tmf-api/serviceOrdering/v4/serviceOrder", h.createTMF641Order))
	mux.HandleFunc("GET /tmf-api/serviceOrdering/v4/serviceOrder/{id}", metrics.InstrumentHTTP("GET /tmf-api/serviceOrdering/v4/serviceOrder/{id}", h.getTMF641Order))
	mux.HandleFunc("PATCH /tmf-api/serviceOrdering/v4/serviceOrder/{id}", metrics.InstrumentHTTP("PATCH /tmf-api/serviceOrdering/v4/serviceOrder/{id}", h.cancelTMF641Order))
	mux.HandleFunc("GET /tmf-api/serviceOrdering/v4/serviceOrder", metrics.InstrumentHTTP("GET /tmf-api/serviceOrdering/v4/serviceOrder", h.listTMF641Orders))

	go h.runWebhookNotifyLoop(ctx)
	go h.runWebhookDeliverLoop(ctx)
	go h.runTMFEventDispatchLoop(ctx)
	go h.runIncidentIngestLoop(ctx)
	go h.runOfflineIncidentLoop(ctx)
	go h.runEscalationLoop(ctx)
	go h.runOrderReconcileLoop(ctx)
	go h.runTMF641ReconcileLoop(ctx)
	go h.runPreProvisionSyncLoop(ctx)
	go h.runReadAuditLoop(ctx)

	rateLimitPerSecond := envOrFloat("ACS_BSS_RATE_LIMIT_PER_SECOND", defaultRateLimitPerSecond)
	rateLimitBurst := envOrInt("ACS_BSS_RATE_LIMIT_BURST", defaultRateLimitBurst)
	limiter := ratelimit.New(rateLimitPerSecond, rateLimitBurst, rateLimitIdleTTL)
	if os.Getenv(ratelimit.SharedEnv) == "true" {
		sharedRateLimit = ratelimit.NewSynced(db, "bss", rateLimitPerSecond, rateLimitBurst, 10*time.Second)
		go sharedRateLimit.Run(ctx, func(err error) {
			logger.Error("shared rate limit unavailable; the per-process limit still applies", "err", err)
		})
		logger.Info("request rate limit is shared across replicas", ratelimit.SharedEnv, "true")
	}

	addr := envOr("ACS_BSS_ADDR", ":8090")
	server := &http.Server{
		Addr: addr,
		// Order matters: auth first, so a request with an invalid or
		// missing token is rejected (401) without ever touching the rate
		// limiter — otherwise an attacker could spray distinct bogus
		// tokens to dodge a per-token bucket entirely.
		Handler:           withResponseHeaders(withProblemMediaType(withSourceAllowlist(allowedSources, logger, withAuth(token, oauthSigningSecret, h.clientRevoked, withRateLimit(limiter, metrics, withMaxBody(withCleanPath(mux))))))),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second, // every BSS route is a small JSON exchange
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// mTLS (secondary hardening layer alongside OAuth2 — mirrors cmd/acs's
	// CWMP mTLS setup exactly: optional, and additive rather than a
	// replacement for the app-layer bearer check above. A client cert
	// verified here proves the *transport* is talking to a holder of a
	// CA-issued cert; withAuth still separately checks the OAuth2/legacy
	// bearer token, so the two layers compose instead of one replacing
	// the other.
	certFile := os.Getenv("ACS_BSS_TLS_CERT")
	keyFile := os.Getenv("ACS_BSS_TLS_KEY")
	if caCertFile := os.Getenv("ACS_BSS_MTLS_CA_CERT"); caCertFile != "" {
		caCert, err := os.ReadFile(caCertFile)
		if err != nil {
			logger.Error("failed to read ACS_BSS_MTLS_CA_CERT", "err", err, "path", caCertFile)
			os.Exit(1)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caCert) {
			logger.Error("ACS_BSS_MTLS_CA_CERT did not contain a valid PEM certificate", "path", caCertFile)
			os.Exit(1)
		}
		server.TLSConfig = &tls.Config{
			ClientAuth: tls.VerifyClientCertIfGiven,
			ClientCAs:  pool,
		}
		logger.Info("mTLS enabled for bssadapter — client certs verified against ACS_BSS_MTLS_CA_CERT when presented, OAuth2/legacy bearer auth still required", "ca_cert", caCertFile)
	}

	logger.Info("BSS adapter listening", "addr", addr, "acs_internal_api", acsBaseURL,
		"rate_limit_per_second", rateLimitPerSecond, "rate_limit_burst", rateLimitBurst,
		"tls", certFile != "" && keyFile != "")
	if certFile == "" && server.TLSConfig != nil {
		logger.Error("ACS_BSS_MTLS_CA_CERT is set but ACS_BSS_TLS_CERT/ACS_BSS_TLS_KEY are not — mTLS needs the server to actually be running TLS")
		os.Exit(1)
	}
	errCh := make(chan error, 1)
	go func() {
		if certFile != "" && keyFile != "" {
			errCh <- server.ListenAndServeTLS(certFile, keyFile)
		} else {
			errCh <- server.ListenAndServe()
		}
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server error", "err", err)
			os.Exit(1)
		}
	case <-ctx.Done():
		logger.Info("shutting down: draining in-flight requests")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			logger.Warn("shutdown did not complete cleanly", "err", err)
		}
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envOrFloat(key string, fallback float64) float64 {
	v, err := strconv.ParseFloat(os.Getenv(key), 64)
	if err != nil {
		return fallback
	}
	return v
}

func envOrInt(key string, fallback int) int {
	v, err := strconv.Atoi(os.Getenv(key))
	if err != nil {
		return fallback
	}
	return v
}

// withAuth enforces authentication on every /bss/v1 request except the
// token endpoint itself (which has its own client-credentials check) and
// /metrics. Two credential types are accepted, checked in this order:
//  1. An OAuth2 bearer JWT issued by POST /bss/v1/oauth/token — the
//     production-grade path (RFC 6749 §4.4), verified against
//     oauthSigningSecret. This is what a real per-integration BSS client
//     should use.
//  2. The legacy shared token — kept working for backward compatibility
//     during migration, but deprecated (see main()'s startup warning).
//
// Both are "off unless configured": if neither oauthSigningSecret nor
// token is set, every request passes — same lab-mode default as before.
//
// revoked (audit P2.3) is checked on every OAuth-client-issued token,
// not just at issuance: JWT verification alone only proves the token
// was validly signed and hasn't expired (up to oauthTokenTTL, one
// hour), which would otherwise let a token issued just before an
// operator revokes a compromised client keep working for the rest of
// that hour. Chose active revocation checking over the document's other
// options (shortening the TTL further, or accepting the residual
// window) because it closes the gap outright rather than just bounding
// it, and the check is cheap — see clientRevoked's short cache.
func withAuth(token string, oauthSigningSecret []byte, revoked func(context.Context, string) bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (token == "" && len(oauthSigningSecret) == 0) ||
			(r.Method == http.MethodGet && r.URL.Path == "/metrics") ||
			(r.Method == http.MethodGet && (r.URL.Path == "/healthz" || r.URL.Path == "/readyz")) ||
			(r.Method == http.MethodPost && r.URL.Path == "/bss/v1/oauth/token") {
			next.ServeHTTP(w, withNamedCustomer(r))
			return
		}
		got := r.Header.Get("Authorization")

		if len(oauthSigningSecret) > 0 {
			if bearer, ok := strings.CutPrefix(got, "Bearer "); ok {
				if claims, err := auth.VerifyJWT(oauthSigningSecret, bearer); err == nil && claims.Role == bssClientRole {
					clientID := strings.TrimPrefix(claims.Subject, "bss-client:")
					if !revoked(r.Context(), clientID) {
						auditedRead(next, w, withRateKey(withAccountScope(r, claims), "client:"+clientID), claims.Subject, claims.CustomerID)
						return
					}
					writeError(w, http.StatusUnauthorized, "ErrUnauthorized", "oauth client has been revoked")
					return
				}
			}
		}

		if token != "" && subtle.ConstantTimeCompare([]byte(got), []byte("Bearer "+token)) == 1 {
			auditedRead(next, w, withRateKey(withNamedCustomer(r), "shared-token"), "bss:shared-token", "")
			return
		}

		writeError(w, http.StatusUnauthorized, "ErrUnauthorized", "missing or invalid Authorization header")
	})
}

// withAccountScope says whose accounts the IDs in a request name
// (internal/accounts). Account and order IDs are unique per customer, so:
//
//   - a client bound to a customer always means that customer's, whatever
//     the request says;
//   - a global client may name the customer (withNamedCustomer), and
//     otherwise an ID has to be unambiguous;
//   - a client limited to a list of account IDs may not name a customer:
//     its list is of IDs, and letting it pick the customer would let it
//     reach every customer's account of a listed ID.
func withAccountScope(r *http.Request, claims *auth.Claims) *http.Request {
	switch {
	case claims.CustomerID != "":
		return r.WithContext(accounts.WithCustomer(r.Context(), claims.CustomerID))
	case claims.GlobalAccess:
		return withNamedCustomer(r)
	}
	return r
}

// withNamedCustomer applies the customer a fleet-wide caller names with
// the customer_id (customerId) query parameter; "none" means the accounts
// no customer owns.
func withNamedCustomer(r *http.Request) *http.Request {
	q := r.URL.Query()
	named := strings.TrimSpace(q.Get("customer_id"))
	if named == "" {
		named = strings.TrimSpace(q.Get("customerId"))
	}
	switch named {
	case "":
		return r
	case "none":
		return r.WithContext(accounts.WithCustomer(r.Context(), ""))
	}
	return r.WithContext(accounts.WithCustomer(r.Context(), named))
}

// withSourceAllowlist refuses calls to the integration surface (/bss/v1
// and /tmf-api) from outside the allowed networks, before authentication,
// so a stolen client secret is of no use from anywhere else and a caller
// outside learns nothing about which credentials exist. An empty list
// allows every source. Health and metrics are not part of the integration
// surface and are left to the listener's own binding.
//
// The caller's address is clientip.Of: the connecting address, or the one
// a proxy listed in ACS_TRUSTED_PROXY_CIDRS reports.
func withSourceAllowlist(allowed []*net.IPNet, logger *slog.Logger, next http.Handler) http.Handler {
	if len(allowed) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/bss/v1/") && !strings.HasPrefix(r.URL.Path, "/tmf-api/") {
			next.ServeHTTP(w, r)
			return
		}
		source := clientip.Of(r)
		ip := net.ParseIP(source)
		for _, n := range allowed {
			if ip != nil && n.Contains(ip) {
				next.ServeHTTP(w, r)
				return
			}
		}
		logger.Warn("BSS call refused: source is outside ACS_BSS_ALLOWED_CIDRS", "source", source, "path", r.URL.Path)
		writeError(w, http.StatusForbidden, "ErrSourceNotAllowed", "calls are not accepted from this network")
	})
}

type rateKeyCtx struct{}

// withRateKey records who the caller was authenticated as, for the rate
// limiter that runs after withAuth.
func withRateKey(r *http.Request, key string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), rateKeyCtx{}, key))
}

// rateLimitKey is the bucket a request is counted in: the authenticated
// client, or the caller's address where there is none (the token endpoint,
// and lab mode with auth off).
//
// It is never the Authorization header itself. A client can mint a new
// access token whenever it likes, and every token is a different header,
// so a per-header bucket gave each token its own allowance; and on the
// token endpoint every guessed client secret was a different header, so
// guesses were not limited at all, each costing a bcrypt comparison.
func rateLimitKey(r *http.Request) string {
	if key, ok := r.Context().Value(rateKeyCtx{}).(string); ok && key != "" {
		return key
	}
	return "addr:" + clientip.Of(r)
}

// sharedRateLimit makes the request limit hold across replicas
// (ratelimit.Synced). Nil unless ACS_SHARED_RATE_LIMIT=true.
var sharedRateLimit *ratelimit.Synced

// withRateLimit enforces a token bucket per caller (build plan §7.3/§7b),
// keyed by rateLimitKey. It runs after withAuth so that a request with a
// bad token is refused before it can spend anyone's allowance.
func withRateLimit(limiter *ratelimit.Limiter, metrics *observability.Metrics, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if key := rateLimitKey(r); !limiter.Allow(key) || !sharedRateLimit.Allow(key) {
			metrics.RateLimitRejectedTotal.Inc()
			// A token frees within 1/rate seconds; at the default 5/s and any
			// rate of at least 1/s, a client retrying after a second gets in.
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusTooManyRequests, "ErrRateLimited", "rate limit exceeded, slow down")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// withMaxBody rejects any /bss/v1 request body over maxBodyBytes before it
// reaches a handler's json.Decoder, the same guard cmd/acs's CWMP endpoint
// already has against oversized payloads.
// maxIdentifierBytes bounds an identifier an integration chooses
// (account_id, external_order_id). They are stored, indexed and logged.
const maxIdentifierBytes = 255

// validIdentifier reports whether an integration's identifier is usable:
// not over the bound and free of control bytes. Postgres refuses a NUL in
// text, which would otherwise surface as a 500.
func validIdentifier(s string) bool {
	if len(s) > maxIdentifierBytes {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return false
		}
	}
	return true
}

// withResponseHeaders marks every answer as data that is not to be sniffed
// or kept: the adapter serves subscriber and device records to integrations.
func withResponseHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// withCleanPath refuses a request whose path carries a control byte
// (e.g. %00) before it reaches a handler or the database.
func withCleanPath(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i < len(r.URL.Path); i++ {
			if c := r.URL.Path[i]; c < 0x20 || c == 0x7f {
				writeError(w, http.StatusBadRequest, "ErrInvalidRequest", "the request path has control characters")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func withMaxBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		next.ServeHTTP(w, r)
	})
}

type handler struct {
	// faultCursor is where fault ingestion stopped: the received_at and id
	// of the last DeviceFault event it read. Only the incident loop uses it.
	faultCursor struct {
		at time.Time
		id string
		// failedID and failures count consecutive failed attempts at the
		// event after the cursor (see maxFaultIngestAttempts).
		failedID string
		failures int
	}
	logger   *slog.Logger
	mappings *bss.Repository
	// requireCustomerBound accepts only OAuth clients bound to a customer
	// (ACS_BSS_REQUIRE_CUSTOMER_BOUND_CLIENTS): no shared token, no global
	// client, no unauthenticated lab mode.
	requireCustomerBound bool
	// onboarding records pre-provisioned sales; nil keeps an unknown
	// device an error, as before.
	onboarding *onboarding.Repository
	// subscribers holds account profiles (name, VIP) the BSS sends.
	subscribers *subscribers.Repository
	// saleTTL cancels a pre-provisioned sale no CPE contacted in time
	// (ACS_BSS_SALE_TTL); zero keeps sales open indefinitely.
	saleTTL time.Duration
	// secrets holds sealed secret handles (I4, POST /bss/v1/secrets);
	// keyless, it refuses them. secretTTL is a handle's longest life
	// (ACS_BSS_SECRET_TTL). secretsBehindTLSProxy accepts secrets on a
	// plaintext listener that only a TLS-terminating proxy reaches
	// (ACS_BSS_SECRETS_BEHIND_TLS_PROXY); requireSecretHandles refuses a
	// plain wifi_password (ACS_BSS_REQUIRE_SECRET_HANDLES).
	secrets               *secretstore.Store
	secretTTL             time.Duration
	secretsBehindTLSProxy bool
	requireSecretHandles  bool
	// allowFactoryReset lets an integration order FACTORY_RESET
	// (ACS_BSS_ALLOW_FACTORY_RESET). Off by default: it wipes a customer's
	// router, so the operator decides whether an integration may ask.
	allowFactoryReset bool
	// orderCeilings is how many orders of a destructive action one
	// customer may place in an hour (checkOrderCeiling). 0 or absent: none.
	orderCeilings      map[string]int
	acs                *bss.ACSClient
	auditor            *observability.Auditor
	token              string
	oauthClients       *bss.OAuthRepository
	oauthSigningSecret []byte
	metrics            *observability.Metrics
	walledGarden       bss.WalledGardenConfig
	webhooks           *bss.WebhookRepository
	alertPolicies      *alerting.Repository
	alertIncidents     *alerting.IncidentRepository
	// netPolicy bounds where a webhook target_url (BSS-operator-
	// controlled) may point (audit H-7) -- checked at subscription
	// creation and again at delivery time.
	netPolicy netguard.Policy
	// requireHTTPSWebhooks refuses a new subscription with a plain-http
	// target (production profile).
	requireHTTPSWebhooks bool

	// revocationMu/revocationCache back clientRevoked (audit P2.3): a
	// short-TTL cache of oauth_clients.revoked_at, keyed by client_id, so
	// checking it on every request costs one Postgres lookup per client
	// per TTL rather than per request.
	revocationMu    sync.Mutex
	revocationCache map[string]revocationEntry
}

type revocationEntry struct {
	revoked bool
	expires time.Time
}

// revocationCacheTTL bounds how long a just-revoked OAuth client's
// already-issued tokens keep working after the revocation call — the
// same shape and TTL as cmd/api's operator token_version cache.
const revocationCacheTTL = 15 * time.Second

// clientRevoked reports whether clientID's OAuth client has been
// revoked (audit P2.3). Fails closed: a lookup error is treated as
// revoked, so a Postgres blip can't resurrect a revoked client's access.
func (h *handler) clientRevoked(ctx context.Context, clientID string) bool {
	h.revocationMu.Lock()
	entry, ok := h.revocationCache[clientID]
	h.revocationMu.Unlock()
	if ok && time.Now().Before(entry.expires) {
		return entry.revoked
	}

	revoked, err := h.oauthClients.IsRevoked(ctx, clientID)
	if err != nil {
		h.logger.Error("oauth client revocation check failed", "err", err, "client_id", clientID)
		return true
	}
	entry = revocationEntry{revoked: revoked, expires: time.Now().Add(revocationCacheTTL)}
	h.revocationMu.Lock()
	if h.revocationCache == nil {
		h.revocationCache = map[string]revocationEntry{}
	}
	h.revocationCache[clientID] = entry
	h.revocationMu.Unlock()
	return revoked
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(newProblem(status, code, message))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// --- Workflow A: mappings -------------------------------------------------

type createMappingRequest struct {
	AccountID   string `json:"account_id"`
	OUISerial   string `json:"oui_serial"`
	DeviceUUID  string `json:"device_uuid"`
	ServicePlan string `json:"service_plan"`
	Role        string `json:"role"` // optional; defaults to gateway
	// PreProvision: for a device the ACS has not seen, record a sale and
	// answer 202 instead of 404 (preprovision.go). Opt-in, so integrations
	// that rely on the 404 keep it.
	PreProvision bool   `json:"pre_provision"`
	CustomerID   string `json:"customer_id"`
	// SubscriberName and VIP set the account's subscriber profile for
	// operator lookup (internal/subscribers); optional, contract 1.2.
	SubscriberName *string      `json:"subscriber_name,omitempty"`
	VIP            *bool        `json:"vip,omitempty"`
	ICCID          string       `json:"iccid"`
	IMSI           string       `json:"imsi"`
	Place          *tmf641Place `json:"place"`
}

type mappingResponse struct {
	AccountID   string `json:"account_id"`
	DeviceUUID  string `json:"device_uuid"`
	OUISerial   string `json:"oui_serial"`
	ServicePlan string `json:"service_plan,omitempty"`
	Status      string `json:"status"`
	Role        string `json:"role"`
	// PlanMatched says whether service_plan names an ACS service plan;
	// absent when no plan was given.
	PlanMatched *bool         `json:"plan_matched,omitempty"`
	Warnings    []saleWarning `json:"warnings,omitempty"`
}

// roleOrDefault applies the contract rule for callers that name no role:
// they target the gateway. An account with no gateway assigned gets a
// clean ErrNoDeviceForRole rather than an arbitrary device.
func roleOrDefault(role string) string {
	if role == "" {
		return bss.RoleGateway
	}
	return role
}

// createMapping implements Workflow A. Unlike the reference draft, it
// resolves oui_serial against the real devices table rather than trusting
// the caller's device_uuid outright — if the caller supplied one, it must
// match what oui_serial actually resolves to.
func (h *handler) createMapping(w http.ResponseWriter, r *http.Request) {
	var req createMappingRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "ErrInvalidRequest", "invalid JSON body")
		return
	}
	if req.AccountID == "" || req.OUISerial == "" {
		writeError(w, http.StatusBadRequest, "ErrInvalidRequest", "account_id and oui_serial are required")
		return
	}
	if !h.authorizeBSSAccount(w, r, bss.ScopeTMFWrite, req.AccountID) {
		return
	}
	h.idempotent(w, r, req.AccountID, "mapping.create", req, func(w http.ResponseWriter) { h.createMappingAuthorized(w, r, req) })
}

// createMappingAuthorized is createMapping once the request is valid and
// the caller may write the account.
func (h *handler) createMappingAuthorized(w http.ResponseWriter, r *http.Request, req createMappingRequest) {
	// Resolve and validate device_uuid *before* writing anything. Doing
	// this after AssignDevice used to commit the row, then reject the
	// caller with a 400 that left the role slot wedged — their corrected
	// retry got 409 ErrRoleAlreadyAssigned for a mapping this handler
	// itself created. See internal/bss.Repository.DeviceIDForSerial.
	if req.DeviceUUID != "" {
		resolvedID, err := h.mappings.DeviceIDForSerial(r.Context(), req.OUISerial)
		if errors.Is(err, bss.ErrDeviceNotFound) {
			writeError(w, http.StatusNotFound, "ErrDeviceNotMapped", err.Error())
			return
		}
		if err != nil {
			h.logger.Error("failed to resolve device for mapping", "err", err, "account_id", req.AccountID)
			writeError(w, http.StatusInternalServerError, "ErrInternal", "internal error")
			return
		}
		if req.DeviceUUID != resolvedID {
			writeError(w, http.StatusBadRequest, "ErrInvalidRequest", "device_uuid does not match the device resolved from oui_serial")
			return
		}
	}

	if !h.applySubscriber(w, r, req.AccountID, req.SubscriberName, req.VIP) {
		return
	}

	mapping, err := h.mappings.AssignDevice(r.Context(), req.AccountID, req.OUISerial, roleOrDefault(req.Role), req.ServicePlan)
	if errors.Is(err, bss.ErrDeviceNotFound) && req.PreProvision {
		o, ppErr := h.preProvision(r.Context(), preProvisionRequest{CustomerID: req.CustomerID, AccountID: req.AccountID, OUISerial: req.OUISerial, Role: req.Role,
			ServicePlan: req.ServicePlan, ICCID: req.ICCID, IMSI: req.IMSI, Place: req.Place})
		switch {
		case ppErr == nil:
			body := map[string]any{"account_id": req.AccountID, "oui_serial": req.OUISerial,
				"service_plan": req.ServicePlan, "role": roleOrDefault(req.Role), "status": "AWAITING_DEVICE",
				"onboarding_id": o.ID, "onboarding_state": o.State, "href": saleHref(o.ID), "plan_matched": o.ServicePlanID != nil}
			if warnings := planWarnings(req.ServicePlan, o.ServicePlanID != nil); len(warnings) > 0 {
				body["warnings"] = warnings
			}
			w.Header().Set("Location", saleHref(o.ID))
			writeJSON(w, http.StatusAccepted, body)
			return
		case errors.Is(ppErr, bss.ErrInvalidRole), errors.Is(ppErr, onboarding.ErrInvalid):
			writeError(w, http.StatusBadRequest, "ErrInvalidRequest", ppErr.Error())
			return
		case !errors.Is(ppErr, errPreProvisionUnavailable):
			writeError(w, http.StatusConflict, "ErrPreProvisionRefused", ppErr.Error())
			return
		}
	}
	if errors.Is(err, bss.ErrDeviceNotFound) {
		writeError(w, http.StatusNotFound, "ErrDeviceNotMapped", err.Error())
		return
	}
	if errors.Is(err, bss.ErrInvalidRole) || errors.Is(err, bss.ErrInvalidUnassignReason) {
		writeError(w, http.StatusBadRequest, "ErrInvalidRequest", err.Error())
		return
	}
	if errors.Is(err, bss.ErrDeviceAlreadyAssigned) {
		writeError(w, http.StatusConflict, "ErrDeviceAlreadyAssigned", "this device is already actively assigned to the account, under some role")
		return
	}
	if errors.Is(err, bss.ErrRoleAlreadyAssigned) {
		writeError(w, http.StatusConflict, "ErrRoleAlreadyAssigned", "the account already has an active device in that role; unassign or swap it first")
		return
	}
	if err != nil {
		h.logger.Error("failed to create mapping", "err", err, "account_id", req.AccountID)
		writeError(w, http.StatusInternalServerError, "ErrInternal", "internal error")
		return
	}

	if err := h.auditor.Record(r.Context(), "bss:"+req.AccountID, mapping.DeviceID, "BSSMappingCreated", map[string]any{
		"account_id": req.AccountID, "oui_serial": req.OUISerial, "service_plan": req.ServicePlan, "role": mapping.Role,
	}); err != nil {
		h.logger.Error("failed to write audit record", "err", err)
	}
	h.logger.Info("mapping created", "account_id", req.AccountID, "device_id", mapping.DeviceID)

	resp := mappingResponse{
		AccountID: mapping.AccountID, DeviceUUID: mapping.DeviceID, OUISerial: mapping.OUISerial,
		ServicePlan: mapping.ServicePlan, Status: mapping.Status, Role: mapping.Role,
	}
	if strings.TrimSpace(mapping.ServicePlan) != "" && h.onboarding != nil {
		owner, ownerErr := h.mappings.AccountOwner(r.Context(), req.AccountID)
		plan, planErr := h.resolvePlan(r.Context(), mapping.ServicePlan, owner)
		if ownerErr == nil && planErr == nil {
			matched := plan != nil
			resp.PlanMatched, resp.Warnings = &matched, planWarnings(mapping.ServicePlan, matched)
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *handler) listMappings(w http.ResponseWriter, r *http.Request) {
	accountID := r.PathValue("account_id")
	if !h.authorizeBSSAccount(w, r, bss.ScopeTMFRead, accountID) {
		return
	}
	list, err := h.mappings.ListByAccount(r.Context(), accountID)
	if err != nil {
		h.logger.Error("failed to list mappings", "err", err, "account_id", accountID)
		writeError(w, http.StatusInternalServerError, "ErrInternal", "internal error")
		return
	}

	items := make([]mappingResponse, 0, len(list))
	for _, m := range list {
		items = append(items, mappingResponse{
			AccountID: m.AccountID, DeviceUUID: m.DeviceID, OUISerial: m.OUISerial,
			ServicePlan: m.ServicePlan, Status: m.Status, Role: m.Role,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// getMappedDeviceCapabilities exposes only the protocol-neutral evidence an
// account's BSS/OSS integration needs for action planning: the mapped device,
// its discovered data-model root, and the writable parameter paths reported
// by CWMP discovery. It does not expose cached values or credentials.
func (h *handler) getMappedDeviceCapabilities(w http.ResponseWriter, r *http.Request) {
	accountID := r.PathValue("account_id")
	if !h.authorizeBSSAccount(w, r, bss.ScopeTMFRead, accountID) {
		return
	}
	mapping, err := h.mappings.ActiveDeviceForAccount(r.Context(), accountID, roleOrDefault(r.URL.Query().Get("role")))
	if errors.Is(err, bss.ErrNoDeviceForRole) {
		writeError(w, http.StatusNotFound, "ErrDeviceNotMapped", "no active device is assigned to this account in the requested role")
		return
	}
	if err != nil {
		h.logger.Error("failed to resolve device capabilities", "err", err, "account_id", accountID)
		writeError(w, http.StatusInternalServerError, "ErrInternal", "internal error")
		return
	}
	device, err := h.acs.GetDevice(r.Context(), mapping.DeviceID)
	if errors.Is(err, bss.ErrACSUnreachable) {
		writeError(w, http.StatusBadGateway, "ErrACSUnreachable", "the underlying ACS engine is unreachable")
		return
	}
	if errors.Is(err, bss.ErrDeviceLookupNotFound) {
		writeError(w, http.StatusNotFound, "ErrDeviceNotFound", "the mapped device no longer exists")
		return
	}
	if err != nil {
		h.logger.Error("failed to load device capabilities", "err", err, "device_id", mapping.DeviceID)
		writeError(w, http.StatusInternalServerError, "ErrInternal", "internal error")
		return
	}
	names, err := h.acs.GetParameterNames(r.Context(), mapping.DeviceID)
	if errors.Is(err, bss.ErrACSUnreachable) {
		writeError(w, http.StatusBadGateway, "ErrACSUnreachable", "the underlying ACS engine is unreachable")
		return
	}
	if err != nil {
		h.logger.Error("failed to load discovered parameter names", "err", err, "device_id", mapping.DeviceID)
		writeError(w, http.StatusInternalServerError, "ErrInternal", "internal error")
		return
	}
	writable := make([]string, 0, len(names))
	for name, canWrite := range names {
		if canWrite {
			writable = append(writable, name)
		}
	}
	sort.Strings(writable)
	writeJSON(w, http.StatusOK, map[string]any{
		"account_id": accountID, "device_id": mapping.DeviceID, "role": mapping.Role,
		"data_model_root": device.DataModelRoot, "discovery_complete": names != nil,
		"writable_parameters": writable,
	})
}

// --- Workflow B: orders ----------------------------------------------------

type createOrderRequest struct {
	ExternalOrderID string            `json:"external_order_id"`
	AccountID       string            `json:"account_id"`
	ServiceType     string            `json:"service_type"`
	Action          string            `json:"action"`
	Role            string            `json:"role"` // optional; defaults to gateway
	Parameters      map[string]string `json:"parameters"`
}

// actionPreflightRequest intentionally has no external_order_id: this is a
// validation-only operation and must never reserve idempotency state or queue
// a device job.
type actionPreflightRequest struct {
	AccountID  string            `json:"account_id"`
	Action     string            `json:"action"`
	Role       string            `json:"role"`
	Parameters map[string]string `json:"parameters"`
}

type actionPreflightResponse struct {
	AccountID  string               `json:"account_id"`
	DeviceID   string               `json:"device_id"`
	Action     string               `json:"action"`
	Parameters []bss.ParameterWrite `json:"parameters"`
}

type orderResponse struct {
	OrderTrackingID string    `json:"order_tracking_id"`
	CommandKey      string    `json:"command_key"`
	Status          string    `json:"status"`
	Timestamp       time.Time `json:"timestamp"`
}

// respondWithExistingOrder answers with an already-recorded order's
// current status -- the idempotent response createOrder owes a caller
// that's asking about an order it (or a concurrent request racing it)
// has already recorded, whether that's an ordinary retried
// external_order_id (the ordinary FindOrder-at-top-of-function path
// below) or a genuine InsertPending race the loser learns about via
// bss.ErrOrderAlreadyExists (final review finding 6) -- both cases boil
// down to "an order with this external_order_id already exists; report
// it instead of dispatching a second one," so both share this one
// response path rather than duplicating it. Returns false only if it
// could not produce the response (a further failure resolving the
// order's job status), in which case it has already written the error
// response itself.
// respondWithExistingOrderFor answers a repeated external_order_id for the
// account the caller was authorized for. Two things make a repeat not a
// retry, and both are refused with 409 rather than answered with the
// original order:
//
//   - the ID belongs to another of the caller's accounts: the caller would
//     be told its order was accepted when none was placed, and handed
//     another account's command_key and job status;
//   - the request differs from the one the order was accepted with
//     (requestDigest): an integration that amends an order and resends it
//     under the same ID would be told the amendment was accepted, when
//     the device was sent the original. An amendment is a new order.
//
// Same rules as the TMF640 PATCH key.
func (h *handler) respondWithExistingOrderFor(w http.ResponseWriter, r *http.Request, accountID, externalOrderID, requestDigest string, existing *bss.OrderRecord) bool {
	if existing.AccountID != accountID {
		writeError(w, http.StatusConflict, "ErrIdempotencyKeyReused", "this external_order_id was already used for another order")
		return false
	}
	if !h.sameOrderRequest(w, r, existing, requestDigest, "external_order_id") {
		return false
	}
	return h.respondWithExistingOrder(w, r, externalOrderID, existing)
}

// sameOrderRequest writes the 409 for a repeated order ID whose request
// changed, and reports whether the repeat is a true retry.
func (h *handler) sameOrderRequest(w http.ResponseWriter, r *http.Request, existing *bss.OrderRecord, requestDigest, idName string) bool {
	err := h.mappings.SameRequest(r.Context(), existing.ID, requestDigest)
	if errors.Is(err, bss.ErrOrderRequestChanged) {
		h.logger.Warn("order ID resent with a different request", "external_order_id", existing.ExternalOrderID, "account_id", existing.AccountID)
		writeError(w, http.StatusConflict, "ErrIdempotencyKeyReused",
			"this "+idName+" was already used for a different request; the original order stands. Send a changed order under a new "+idName)
		return false
	}
	if err != nil {
		h.logger.Error("failed to compare a repeated order with the original", "err", err, "external_order_id", existing.ExternalOrderID)
		writeError(w, http.StatusInternalServerError, "ErrInternal", "internal error")
		return false
	}
	return true
}

func (h *handler) respondWithExistingOrder(w http.ResponseWriter, r *http.Request, externalOrderID string, existing *bss.OrderRecord) bool {
	if existing.Status != bss.OrderStatusDispatched {
		// Still PENDING_DISPATCH or DEAD_LETTERED -- there is no
		// command_key to poll cmd/api for yet. Report the order's own
		// internal status directly instead of trying (and failing) to
		// look up a job that was never created.
		writeJSON(w, http.StatusAccepted, orderResponse{
			OrderTrackingID: externalOrderID, CommandKey: "",
			Status: existing.Status, Timestamp: time.Now().UTC(),
		})
		return true
	}
	status, err := h.acs.GetJobStatus(r.Context(), existing.CommandKey)
	if err != nil {
		h.logger.Error("failed to fetch status for existing order", "err", err, "command_key", existing.CommandKey)
		writeError(w, http.StatusBadGateway, "ErrACSUnreachable", "the underlying ACS engine is unreachable")
		return false
	}
	writeJSON(w, http.StatusAccepted, orderResponse{
		OrderTrackingID: externalOrderID, CommandKey: existing.CommandKey,
		Status: status.Status, Timestamp: time.Now().UTC(),
	})
	return true
}

// preflightAction resolves a BSS action against the account's active device
// without mutating the BSS outbox or CPE. It is the northbound capability
// check integrations can use to fail fast on an unsupported vendor path rather
// than discovering that fact after an asynchronous order has been submitted.
func (h *handler) preflightAction(w http.ResponseWriter, r *http.Request) {
	var req actionPreflightRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.AccountID == "" || req.Action == "" {
		writeError(w, http.StatusBadRequest, "ErrInvalidRequest", "account_id and action are required")
		return
	}
	if !h.authorizeBSSAccount(w, r, bss.ScopeTMFRead, req.AccountID) {
		return
	}
	mapping, err := h.mappings.ActiveDeviceForAccount(r.Context(), req.AccountID, roleOrDefault(req.Role))
	if errors.Is(err, bss.ErrNoDeviceForRole) {
		writeError(w, http.StatusNotFound, "ErrDeviceNotMapped", "no active device is assigned to this account in the requested role")
		return
	}
	if err != nil {
		h.logger.Error("failed to resolve account device for preflight", "err", err, "account_id", req.AccountID)
		writeError(w, http.StatusInternalServerError, "ErrInternal", "internal error")
		return
	}
	if bss.IsDeviceOperation(req.Action) {
		// Nothing to resolve: the answer says whether the order would be
		// accepted (FACTORY_RESET enabled and confirmed) and writes nothing.
		if err := bss.ValidateDeviceOperation(req.Action, req.Parameters, h.allowFactoryReset); err != nil {
			writeError(w, http.StatusBadRequest, deviceOperationErrorCode(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, actionPreflightResponse{AccountID: req.AccountID, DeviceID: mapping.DeviceID, Action: req.Action, Parameters: []bss.ParameterWrite{}})
		return
	}
	params, err := h.translateActionForDevice(r.Context(), req.Action, req.Parameters, mapping.DeviceID)
	if errors.Is(err, bss.ErrACSUnreachable) {
		writeError(w, http.StatusBadGateway, "ErrACSUnreachable", "the underlying ACS engine is unreachable")
		return
	}
	if errors.Is(err, bss.ErrDeviceLookupNotFound) {
		writeError(w, http.StatusNotFound, "ErrDeviceNotFound", "the mapped device no longer exists")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "ErrUnsupportedAction", err.Error())
		return
	}
	if err := h.claimSecrets(r.Context(), r, req.Parameters, params, mapping.DeviceID, false); err != nil {
		if !writeSecretError(w, err) {
			h.logger.Error("failed to check secret handles", "err", err)
			writeError(w, http.StatusInternalServerError, "ErrInternal", "internal error")
		}
		return
	}
	writeJSON(w, http.StatusOK, actionPreflightResponse{AccountID: req.AccountID, DeviceID: mapping.DeviceID, Action: req.Action, Parameters: bss.RedactSecretWrites(params)})
}

// dispatchOrder runs the outbox's write-ahead-then-dispatch sequence
// (design docs/superpowers/specs/2026-09-13-bss-improvements-design.md
// S3): InsertPending, SetParameters, then Mark(Dispatched|Failed) plus
// the audit record and log line -- extracted here as the ONE place this
// sequence exists (design docs/superpowers/specs/
// 2026-09-13-bss-tmf640-design.md §4.2), shared by createOrder
// (/bss/v1/orders) and patchService (TMF640's PATCH /service/{id},
// tmf640_patch.go) so neither path can drift from the other's outbox
// semantics.
//
// On a genuine InsertPending race (bss.ErrOrderAlreadyExists returned
// unwrapped, per errors.Is), the caller is responsible for routing to
// its own idempotent-response path -- this function only dispatches, it
// does not know how to shape either caller's response.
func (h *handler) dispatchOrder(ctx context.Context, externalOrderID, accountID, action, deviceID string, params []bss.ParameterWrite, requestDigest string) (commandKey string, err error) {
	if err := h.checkOrderCeiling(ctx, accountID, action); err != nil {
		return "", err
	}
	// Write-ahead: the order's intent, including exactly what dispatch
	// would send, is durable before dispatch is attempted (design S3).
	orderID, err := h.mappings.InsertPending(ctx, externalOrderID, accountID, action, deviceID, params, requestDigest)
	if err != nil {
		// ErrOrderAlreadyExists is the expected idempotent-retry race --
		// the caller routes it to its own existing-order response, not
		// an error worth logging here. Any other InsertPending failure
		// (e.g. a DB connectivity error) never reached ACS at all, so it
		// gets its own log line distinct from a dispatch failure below.
		if !errors.Is(err, bss.ErrOrderAlreadyExists) {
			h.logger.Error("failed to record pending order", "err", err, "external_order_id", externalOrderID)
		}
		return "", err
	}

	commandKey, err = h.sendOrder(ctx, action, deviceID, params, externalOrderID)
	if err != nil {
		if markErr := h.recordDispatchFailure(ctx, orderID, err); markErr != nil {
			h.logger.Error("failed to record dispatch failure", "err", markErr, "external_order_id", externalOrderID)
		}
		// ErrACSUnreachable maps to its own 502 at the caller with no
		// extra logging there; any other SetParameters failure is logged
		// here (with the context a caller-side generic branch wouldn't
		// have without re-deriving it) before the caller turns it into a
		// generic 500.
		if !errors.Is(err, bss.ErrACSUnreachable) {
			h.logger.Error("failed to dispatch order to ACS", "err", err, "account_id", accountID, "action", action)
		}
		return "", err
	}

	// Dispatch succeeded. If this update itself fails, the job IS already
	// queued on the ACS side but the row stays PENDING_DISPATCH with no
	// command_key recorded -- order_reconciler.go will retry SetParameters
	// for it, which can double-dispatch in this narrow window (design S3's
	// disclosed residual: one UPDATE statement wide, not the open-ended
	// "any future BSS retry" window this design replaces).
	if err := h.mappings.MarkDispatched(ctx, orderID, commandKey); err != nil {
		h.logger.Error("failed to record order dispatched -- reconciler retry may double-dispatch",
			"err", err, "external_order_id", externalOrderID, "command_key", commandKey)
	}

	if err := h.auditor.Record(ctx, "bss:"+accountID, deviceID, "BSSOrderDispatched", map[string]any{
		"external_order_id": externalOrderID, "action": action, "command_key": commandKey,
	}); err != nil {
		h.logger.Error("failed to write audit record", "err", err)
	}
	h.logger.Info("order dispatched", "external_order_id", externalOrderID, "account_id", accountID,
		"action", action, "command_key", commandKey)

	return commandKey, nil
}

// orderCeilingError is ErrOrderCeilingReached with when to try again.
type orderCeilingError struct{ retryAfter time.Duration }

func (e *orderCeilingError) Error() string { return bss.ErrOrderCeilingReached.Error() }
func (e *orderCeilingError) Unwrap() error { return bss.ErrOrderCeilingReached }

// checkOrderCeiling refuses a new destructive order once the caller's
// customer has placed its hourly allowance of that action
// (ACS_BSS_MAX_REBOOTS_PER_HOUR, ..._FACTORY_RESETS_..., ..._SUSPENDS_...).
// It bounds what a compromised or faulty integration can do to its own
// customer base in one run; the per-token rate limit alone allows
// thousands an hour. Counted in the database, so it holds across replicas.
// A retry by the outbox is not a new order and is not counted again.
func (h *handler) checkOrderCeiling(ctx context.Context, accountID, action string) error {
	limit := h.orderCeilings[action]
	if limit <= 0 {
		return nil
	}
	count, retryAfter, err := h.mappings.CountRecentOrders(ctx, action, bss.OrderCeilingWindow)
	if err != nil {
		return err
	}
	if count < limit {
		return nil
	}
	h.logger.Warn("order ceiling reached", "action", action, "account_id", accountID, "limit_per_hour", limit)
	if err := h.auditor.Record(ctx, "bss:"+accountID, "", "BSSOrderCeilingReached", map[string]any{
		"action": action, "limit_per_hour": limit,
	}); err != nil {
		h.logger.Error("failed to write audit record", "err", err)
	}
	return &orderCeilingError{retryAfter: retryAfter}
}

// writeOrderCeiling answers a refused order: 429 with Retry-After.
func writeOrderCeiling(w http.ResponseWriter, err error) bool {
	var ceiling *orderCeilingError
	if !errors.As(err, &ceiling) {
		return false
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(ceiling.retryAfter.Seconds())+1))
	// ErrRateLimited, the code an integration already backs off on: a new
	// code would be a contract change. The detail says which limit it was.
	writeError(w, http.StatusTooManyRequests, "ErrRateLimited",
		"hourly ceiling for this action reached for this customer; nothing was ordered")
	return true
}

// orderCeilingsFromEnv reads the hourly ceilings. Restart and factory
// reset are bounded by default; suspend is not, because a billing run can
// legitimately suspend many accounts in an hour, so the operator sets it.
func orderCeilingsFromEnv(logger *slog.Logger) map[string]int {
	ceilings := map[string]int{}
	for action, v := range map[string]struct {
		env string
		def int
	}{
		bss.ActionReboot:       {"ACS_BSS_MAX_REBOOTS_PER_HOUR", 120},
		bss.ActionFactoryReset: {"ACS_BSS_MAX_FACTORY_RESETS_PER_HOUR", 10},
		"SUSPEND":              {"ACS_BSS_MAX_SUSPENDS_PER_HOUR", 0},
	} {
		limit := v.def
		if raw := strings.TrimSpace(os.Getenv(v.env)); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 0 {
				logger.Warn("ignoring an invalid order ceiling", "var", v.env, "default", v.def)
			} else {
				limit = n
			}
		}
		ceilings[action] = limit
	}
	logger.Info("order ceilings per customer per hour (0 = none)", "reboot", ceilings[bss.ActionReboot],
		"factory_reset", ceilings[bss.ActionFactoryReset], "suspend", ceilings["SUSPEND"])
	return ceilings
}

// recordDispatchFailure records a failed send. A refusal (the action is
// not enabled, or the device cannot answer it) will not change by itself,
// so the order is dead-lettered at once instead of being retried.
func (h *handler) recordDispatchFailure(ctx context.Context, orderID string, err error) error {
	if errors.Is(err, bss.ErrUnsupportedAction) {
		return h.mappings.MarkDeadLettered(ctx, orderID, err.Error())
	}
	return h.mappings.MarkDispatchFailed(ctx, orderID, err.Error())
}

// sendOrder is the one place an order reaches the ACS, for the first
// dispatch (dispatchOrder) and for the outbox's retry (order_reconciler.go)
// alike: a device operation (REBOOT, FACTORY_RESET, REFRESH_STATUS) queues
// its job, anything else is a parameter write. The idempotency key is
// derived from the order, so a retry whose first answer was lost gets the
// job already queued and the CPE is not restarted twice.
func (h *handler) sendOrder(ctx context.Context, action, deviceID string, params []bss.ParameterWrite, externalOrderID string) (string, error) {
	if bss.IsDeviceOperation(action) {
		// Checked again here, not only when the order was taken: the
		// outbox may send an order long after it was accepted, and an
		// operator who has since switched factory reset off must not
		// have a router wiped by a retry.
		if action == bss.ActionFactoryReset && !h.allowFactoryReset {
			return "", bss.ErrFactoryResetNotEnabled
		}
		return h.acs.DeviceOperation(ctx, deviceID, action, "bss:"+externalOrderID+":operation")
	}
	return h.acs.SetParametersWithIdempotency(ctx, deviceID, params, "bss:"+externalOrderID+":set-parameters")
}

// translateActionForDevice turns a northbound business action into a device
// write using both the device's discovered data-model root and, when present,
// its persisted writable-parameter evidence. This keeps all BSS/TMF callers
// from reintroducing a static vendor path after discovery has told us better.
func (h *handler) translateActionForDevice(ctx context.Context, action string, input map[string]string, deviceID string) ([]bss.ParameterWrite, error) {
	if action != "MODIFY_WIFI" {
		return bss.Translate(action, input, h.walledGarden, "")
	}
	dev, err := h.acs.GetDevice(ctx, deviceID)
	if err != nil {
		return nil, err
	}
	if dev.DataModelRoot == "DEVICE2" {
		// TR-181: write every primary SSID the ACS resolved from discovery
		// and cached values, never a fixed Device.WiFi.SSID.1.
		view, err := h.acs.GetWiFiNetworks(ctx, deviceID)
		if err != nil {
			return nil, err
		}
		return bss.TranslateModifyWifiNetworks(input, view)
	}
	discovered, err := h.acs.GetParameterNames(ctx, deviceID)
	if err != nil {
		return nil, err
	}
	return bss.TranslateWithCapabilities(action, input, h.walledGarden, dev.DataModelRoot, discovered)
}

// deviceOperationErrorCode names a refused device operation as the rest of
// this adapter does: an action this ACS will not take (unknown, or
// FACTORY_RESET not enabled) is ErrUnsupportedAction, a wrong body is
// ErrInvalidRequest.
func deviceOperationErrorCode(err error) string {
	if errors.Is(err, bss.ErrUnsupportedAction) {
		return "ErrUnsupportedAction"
	}
	return "ErrInvalidRequest"
}

// createOrder implements Workflow B, idempotently: a retried
// external_order_id is answered from bss_orders (with the order's
// *current* status, not a stale "QUEUED") instead of dispatching a
// second job. The order's intent -- including exactly what dispatch
// would send -- is written to bss_orders BEFORE SetParameters is called
// (design S3's write-ahead outbox), so a crash or failure after that
// point leaves a durable row order_reconciler.go can retry, rather than
// nothing being written at all (the gap build plan §5.3 flagged in the
// reference draft, closed by this outbox and described in
// bss-integration-guide.md §6). The one residual outbox gap that
// remains -- a crash between SetParameters succeeding and that success
// being recorded -- is disclosed there and in design docs/superpowers/
// specs/2026-09-13-bss-improvements-design.md §3; it is not the same
// thing this comment used to call a "known limitation," which was the
// double-dispatch race closed by ClaimDuePendingOrders (internal/bss/
// order.go) and InsertPending's own last_attempt_at stamp. The write-ahead-then-dispatch sequence itself now lives in dispatchOrder, shared with TMF640's PATCH /service/{id} handler.
func (h *handler) createOrder(w http.ResponseWriter, r *http.Request) {
	var req createOrderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "ErrInvalidRequest", "invalid JSON body")
		return
	}
	if req.ExternalOrderID == "" || req.AccountID == "" || req.Action == "" {
		writeError(w, http.StatusBadRequest, "ErrInvalidRequest", "external_order_id, account_id, and action are required")
		return
	}
	if !validIdentifier(req.ExternalOrderID) {
		writeError(w, http.StatusBadRequest, "ErrInvalidRequest", "external_order_id is too long or has control characters")
		return
	}
	if !h.authorizeBSSAccount(w, r, bss.ScopeTMFExecute, req.AccountID) {
		return
	}
	// What this request asks for, in the caller's terms. A repeat of the
	// order ID is a retry only if it asks for the same.
	digest := h.mappings.RequestDigest("order", req.Action, roleOrDefault(req.Role), req.ServiceType, req.Parameters)

	if existing, err := h.mappings.FindOrder(r.Context(), req.ExternalOrderID); err != nil {
		h.logger.Error("failed to check order idempotency", "err", err, "external_order_id", req.ExternalOrderID)
		writeError(w, http.StatusInternalServerError, "ErrInternal", "internal error")
		return
	} else if existing != nil {
		h.respondWithExistingOrderFor(w, r, req.AccountID, req.ExternalOrderID, digest, existing)
		return
	}

	mapping, err := h.mappings.ActiveDeviceForAccount(r.Context(), req.AccountID, roleOrDefault(req.Role))
	if errors.Is(err, bss.ErrNoDeviceForRole) {
		writeError(w, http.StatusNotFound, "ErrDeviceNotMapped", "no active device is assigned to this account in the requested role")
		return
	}
	if err != nil {
		h.logger.Error("failed to resolve account device", "err", err, "account_id", req.AccountID, "role", roleOrDefault(req.Role))
		writeError(w, http.StatusInternalServerError, "ErrInternal", "internal error")
		return
	}

	var params []bss.ParameterWrite
	if bss.IsDeviceOperation(req.Action) {
		// A device operation writes no parameter: nothing to translate, no
		// secret to claim. It is checked, then travels the same outbox.
		if err := bss.ValidateDeviceOperation(req.Action, req.Parameters, h.allowFactoryReset); err != nil {
			writeError(w, http.StatusBadRequest, deviceOperationErrorCode(err), err.Error())
			return
		}
	} else {
		params, err = h.translateActionForDevice(r.Context(), req.Action, req.Parameters, mapping.DeviceID)
	}
	if err != nil {
		if errors.Is(err, bss.ErrACSUnreachable) {
			writeError(w, http.StatusBadGateway, "ErrACSUnreachable", "the underlying ACS engine is unreachable")
			return
		}
		if errors.Is(err, bss.ErrDeviceLookupNotFound) {
			writeError(w, http.StatusNotFound, "ErrDeviceNotFound", "the mapped device no longer exists")
			return
		}
		writeError(w, http.StatusBadRequest, "ErrInvalidRequest", err.Error())
		return
	}
	if err := h.claimSecrets(r.Context(), r, req.Parameters, params, mapping.DeviceID, true); err != nil {
		if !writeSecretError(w, err) {
			h.logger.Error("failed to claim secret handles", "err", err, "external_order_id", req.ExternalOrderID)
			writeError(w, http.StatusInternalServerError, "ErrInternal", "internal error")
		}
		return
	}

	commandKey, err := h.dispatchOrder(r.Context(), req.ExternalOrderID, req.AccountID, req.Action, mapping.DeviceID, params, digest)
	if err != nil {
		if errors.Is(err, bss.ErrOrderAlreadyExists) {
			// A genuine race: another request for the same
			// external_order_id won InsertPending between our own
			// FindOrder check above and dispatchOrder's own call (final
			// review finding 6). The loser should get the same idempotent
			// answer a retried external_order_id gets, not a 500.
			existing, findErr := h.mappings.FindOrder(r.Context(), req.ExternalOrderID)
			if findErr != nil || existing == nil {
				h.logger.Error("failed to resolve order after InsertPending race", "err", findErr, "external_order_id", req.ExternalOrderID)
				writeError(w, http.StatusInternalServerError, "ErrInternal", "internal error")
				return
			}
			h.respondWithExistingOrderFor(w, r, req.AccountID, req.ExternalOrderID, digest, existing)
			return
		}
		if errors.Is(err, bss.ErrACSUnreachable) {
			writeError(w, http.StatusBadGateway, "ErrACSUnreachable", "the underlying ACS engine is unreachable")
			return
		}
		if writeOrderCeiling(w, err) {
			return
		}
		if errors.Is(err, bss.ErrUnsupportedAction) {
			// Refused at dispatch (e.g. a status refresh for a device
			// with no status parameter discovered yet). The order is
			// recorded as dead-lettered; it will not be retried.
			writeError(w, http.StatusConflict, "ErrUnsupportedAction", err.Error())
			return
		}
		// Any other failure was already logged inside dispatchOrder,
		// which knows which step (InsertPending vs SetParameters) it
		// came from -- this branch only shapes the HTTP response.
		writeError(w, http.StatusInternalServerError, "ErrInternal", "internal error")
		return
	}

	writeJSON(w, http.StatusAccepted, orderResponse{
		OrderTrackingID: req.ExternalOrderID, CommandKey: commandKey, Status: "QUEUED", Timestamp: time.Now().UTC(),
	})
}

// --- Workflow C: job status -------------------------------------------------

func (h *handler) getJob(w http.ResponseWriter, r *http.Request) {
	commandKey := r.PathValue("command_key")
	order, err := h.mappings.FindOrderByCommandKey(r.Context(), commandKey)
	if err != nil {
		h.logger.Error("failed to resolve BSS order for job", "err", err, "command_key", commandKey)
		writeError(w, http.StatusInternalServerError, "ErrInternal", "internal error")
		return
	}
	if order == nil || !h.authorizeBSSRow(w, r, bss.ScopeTMFRead, order.AccountID, order.AccountKey) {
		// Report a job outside the BSS outbox exactly like an unknown job.
		// This prevents account-scoped OAuth clients from probing ACS job IDs.
		if order == nil {
			writeError(w, http.StatusNotFound, "ErrJobNotFound", "no BSS order with that command_key")
		}
		return
	}
	status, err := h.acs.GetJobStatus(r.Context(), commandKey)
	if errors.Is(err, bss.ErrJobNotFound) {
		writeError(w, http.StatusNotFound, "ErrJobNotFound", "no job with that command_key")
		return
	}
	if errors.Is(err, bss.ErrACSUnreachable) {
		writeError(w, http.StatusBadGateway, "ErrACSUnreachable", "the underlying ACS engine is unreachable")
		return
	}
	if err != nil {
		h.logger.Error("failed to fetch job status", "err", err, "command_key", commandKey)
		writeError(w, http.StatusInternalServerError, "ErrInternal", "internal error")
		return
	}
	writeJSON(w, http.StatusOK, status)
}
