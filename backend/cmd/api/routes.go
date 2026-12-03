package main

import (
	"acs/internal/bulkdata"
	"acs/internal/bulkops"
	"acs/internal/mfa"
	"database/sql"
	"net/http"

	"acs/internal/observability"
	"acs/internal/operators"
)

// registerRoutes builds the operator API's route table — every REST
// endpoint, its minimum role or permission, and its metrics wrapper — on
// a fresh mux. Extracted from main() (audit P3.1) so tests can construct
// the real router against a test database (cmd/api/integration_test.go)
// and so the OpenAPI drift test has one file to read.
func (h *handler) registerRoutes(metrics *observability.Metrics, db *sql.DB) *http.ServeMux {
	if h.bulkData == nil {
		h.bulkData = bulkdata.NewRepository(db)
	}
	if h.bulkOps == nil {
		h.bulkOps = bulkops.NewRepository(db, h.jobs)
	}
	if h.mfa == nil {
		// No key: status reads work, enrolment is refused (main.go passes
		// the real key).
		h.mfa, _ = mfa.NewRepository(db, "")
	}
	mux := http.NewServeMux()
	// route(method, pattern, minRole, fn) wraps a handler with both HTTP
	// metrics (build plan §4 Phase 7) and role enforcement, in one place
	// so no registration below can accidentally skip either.
	ro, op, admin := operators.RoleReadOnly, operators.RoleOperator, operators.RoleAdmin
	route := func(method, pattern, minRole string, fn http.HandlerFunc) {
		mux.HandleFunc(method+" "+pattern, metrics.InstrumentHTTP(method+" "+pattern, h.requireRole(minRole, fn)))
	}
	// routePerm is route()'s counterpart for the curated capability list
	// (migration 0032) — a superadmin-configurable permission check instead
	// of a fixed rank minimum. Still requires at least noc rank first (via
	// requireRole) so a bare "readonly" JWT never reaches the permission
	// check at all — readonly has no permissions by definition, but this
	// keeps that invariant enforced in two independent places rather than
	// relying solely on the seeded-false defaults.
	routePerm := func(method, pattern, perm string, fn http.HandlerFunc) {
		gated := h.requirePermission(perm, fn)
		mux.HandleFunc(method+" "+pattern, metrics.InstrumentHTTP(method+" "+pattern, h.requireRole(op, gated)))
	}
	mux.Handle("GET /metrics", observability.ProtectMetrics(observability.MetricsToken(), metrics.Handler()))
	mux.Handle("GET /healthz", observability.LivenessHandler())
	mux.Handle("GET /readyz", observability.ReadinessHandler(db))
	mux.HandleFunc("POST /api/v1/auth/login", metrics.InstrumentHTTP("POST /api/v1/auth/login", h.login))
	// MFA (mfa_handlers.go). The three login steps are public: each takes
	// the short-lived token the password step returned.
	mux.HandleFunc("POST /api/v1/auth/login/mfa", metrics.InstrumentHTTP("POST /api/v1/auth/login/mfa", h.loginMFA))
	mux.HandleFunc("POST /api/v1/auth/login/mfa/enroll", metrics.InstrumentHTTP("POST /api/v1/auth/login/mfa/enroll", h.loginMFAEnroll))
	mux.HandleFunc("POST /api/v1/auth/login/mfa/confirm", metrics.InstrumentHTTP("POST /api/v1/auth/login/mfa/confirm", h.loginMFAConfirm))
	route("GET", "/api/v1/auth/mfa", ro, h.getMFA)
	route("POST", "/api/v1/auth/mfa/enroll", ro, h.enrollMFA)
	route("POST", "/api/v1/auth/mfa/confirm", ro, h.confirmMFA)
	route("POST", "/api/v1/auth/mfa/disable", ro, h.disableMFA)
	route("POST", "/api/v1/auth/mfa/recovery-codes", ro, h.regenerateMFARecoveryCodes)
	route("DELETE", "/api/v1/auth/operators/{id}/mfa", admin, h.resetOperatorMFA)
	route("GET", "/api/v1/system/info", ro, h.systemInfo)
	route("POST", "/api/v1/auth/ticket", ro, h.issueBrowserTicket) // audit P1.4 — see issueBrowserTicket
	route("GET", "/api/v1/auth/session", ro, h.getSession)         // who the caller is; the console cannot read its own cookie
	route("POST", "/api/v1/auth/logout", ro, h.logout)             // revokes every session of the caller
	// The Grafana gate (grafana_gate.go): a ticket for a signed-in
	// operator, then two public routes the proxy at Grafana's origin
	// calls, each checking its own token.
	route("POST", "/api/v1/grafana/ticket", ro, h.issueGrafanaTicket)
	mux.HandleFunc("GET /api/v1/grafana/enter", metrics.InstrumentHTTP("GET /api/v1/grafana/enter", h.grafanaEnter))
	mux.HandleFunc("GET /api/v1/grafana/check", metrics.InstrumentHTTP("GET /api/v1/grafana/check", h.grafanaCheck))
	route("POST", "/api/v1/auth/operators", admin, h.createOperator)
	route("GET", "/api/v1/auth/operators", admin, h.listOperators)
	route("PUT", "/api/v1/auth/operators/{id}/password", admin, h.resetOperatorPassword)
	route("GET", "/api/v1/auth/role-permissions", admin, h.getRolePermissions)
	route("PUT", "/api/v1/auth/role-permissions", admin, h.setRolePermission)
	mux.HandleFunc("POST /api/v1/auth/password-reset/request", metrics.InstrumentHTTP("POST /api/v1/auth/password-reset/request", h.requestPasswordReset))
	mux.HandleFunc("POST /api/v1/auth/password-reset/confirm", metrics.InstrumentHTTP("POST /api/v1/auth/password-reset/confirm", h.confirmPasswordReset))
	route("POST", "/api/v1/auth/operators/{id}/scopes", admin, h.setOperatorScopes)
	route("GET", "/api/v1/auth/operators/{id}/scopes", admin, h.getOperatorScopes)
	route("PUT", "/api/v1/auth/operators/{id}/global-access", admin, h.setOperatorGlobalAccess) // audit P0.1 — explicit OPERATOR_GLOBAL grant, superadmin-only
	route("PUT", "/api/v1/auth/operators/{id}/disabled", admin, h.setOperatorDisabled)          // 2026-09-04 P1.4 — offboarding; disabling also revokes live sessions

	// Multi-tenancy (admin-platform backlog): structural CRUD is
	// superadmin-only (the org chart); assigning a device to a
	// customer/projects is the curated tenancy.manage permission instead.
	route("POST", "/api/v1/regions", admin, h.createRegion)
	route("GET", "/api/v1/regions", ro, h.listRegions)
	route("DELETE", "/api/v1/regions/{id}", admin, h.deleteRegion)
	route("POST", "/api/v1/customers", admin, h.createCustomer)
	route("GET", "/api/v1/customers", ro, h.listCustomers)
	route("DELETE", "/api/v1/customers/{id}", admin, h.deleteCustomer)
	route("POST", "/api/v1/projects", admin, h.createProject)
	route("GET", "/api/v1/projects", ro, h.listProjects)
	route("DELETE", "/api/v1/projects/{id}", admin, h.deleteProject)
	routePerm("PUT", "/api/v1/devices/{id}/customer", operators.PermTenancyManage, h.assignDeviceCustomer)
	routePerm("PUT", "/api/v1/devices/{id}/projects", operators.PermTenancyManage, h.setDeviceProjects)
	route("GET", "/api/v1/devices/{id}/projects", ro, h.getDeviceProjects)
	routePerm("POST", "/api/v1/devices/import", operators.PermTenancyManage, h.importDevices)

	// Onboarding: sale -> site, plan and tenant -> IN_SERVICE, driven by
	// cmd/acs on each Inform. Changing it is tenancy.manage, like assigning
	// a device's customer above.
	route("GET", "/api/v1/sites", ro, h.listSites)
	routePerm("POST", "/api/v1/sites", operators.PermTenancyManage, h.createSite)
	route("GET", "/api/v1/sites/{id}", ro, h.getSite)
	route("GET", "/api/v1/service-plans", ro, h.listServicePlans)
	routePerm("POST", "/api/v1/service-plans", operators.PermTenancyManage, h.createServicePlan)
	route("GET", "/api/v1/service-plans/{id}", ro, h.getServicePlan)
	route("GET", "/api/v1/onboardings", ro, h.listOnboardings)
	routePerm("POST", "/api/v1/onboardings", operators.PermTenancyManage, h.createOnboarding)
	route("GET", "/api/v1/onboardings/unclaimed", ro, h.listUnclaimedDevices)
	route("GET", "/api/v1/onboardings/{id}", ro, h.getOnboarding)
	routePerm("POST", "/api/v1/onboardings/{id}/cancel", operators.PermTenancyManage, h.onboardingAction("cancel"))
	routePerm("POST", "/api/v1/onboardings/{id}/retry", operators.PermTenancyManage, h.onboardingAction("retry"))
	routePerm("POST", "/api/v1/onboardings/{id}/end", operators.PermTenancyManage, h.endService)
	routePerm("POST", "/api/v1/onboardings/{id}/swap", operators.PermTenancyManage, h.swapDevice)
	routePerm("PUT", "/api/v1/onboardings/{id}/site", operators.PermTenancyManage, h.moveSaleSite)
	routePerm("PUT", "/api/v1/onboardings/{id}/plan", operators.PermTenancyManage, h.changeSalePlan)
	route("GET", "/api/v1/devices", ro, h.listDevices)
	route("GET", "/api/v1/devices/summary", ro, h.listDevicesSummary)
	route("GET", "/api/v1/devices/ids", ro, h.listMatchingDeviceIDs)
	route("GET", "/api/v1/fleet-health", ro, h.fleetHealth)
	route("GET", "/api/v1/dashboard", ro, h.getDashboard)
	route("GET", "/api/v1/dashboard/layout", ro, h.getDashboardLayout)
	route("PUT", "/api/v1/dashboard/layout", ro, h.setDashboardLayout)
	routePerm("POST", "/api/v1/devices/bulk-actions", operators.PermBulkActions, h.bulkAction)
	route("GET", "/api/v1/devices/{id}", ro, h.getDevice)
	route("GET", "/api/v1/devices/{id}/satellites", ro, h.listDeviceSatellites)
	route("GET", "/api/v1/devices/{id}/connectivity", ro, h.getDeviceConnectivity)
	route("GET", "/api/v1/devices/{id}/signal-history", ro, h.getDeviceSignalHistory)
	// TMF639 Resource Inventory projects the tenant-scoped device inventory.
	route("GET", "/tmf-api/resourceInventoryManagement/v5/resource", ro, h.listTMF639Resources)
	route("GET", "/tmf-api/resourceInventoryManagement/v5/resource/{id}", ro, h.getTMF639Resource)
	route("GET", "/api/v1/devices/{id}/parameters", ro, h.getParameters)
	route("GET", "/api/v1/devices/{id}/parameters/history", ro, h.getParameterHistory)
	routePerm("PUT", "/api/v1/devices/{id}/parameters", operators.PermDevicesWrite, h.putParameters)
	routePerm("POST", "/api/v1/devices/{id}/parameters/get", operators.PermDevicesWrite, h.createGetParametersLive)
	routePerm("PUT", "/api/v1/devices/{id}/tags", operators.PermDevicesWrite, h.updateDeviceTags)
	routePerm("PUT", "/api/v1/devices/{id}/label", operators.PermDevicesWrite, h.updateDeviceLabel) // operator-facing device name
	routePerm("PUT", "/api/v1/devices/{id}/location", operators.PermDevicesWrite, h.updateDeviceLocation)
	route("GET", "/api/v1/reports/devices/export", ro, h.exportDevicesExcel)

	// BSS integration admin panel (admin-platform backlog item #2):
	// superadmin-only, same posture as the Tenancy structural CRUD above.
	route("GET", "/api/v1/bss/mappings", admin, h.listBSSMappings)
	route("POST", "/api/v1/bss/mappings", admin, h.createBSSMapping)
	route("GET", "/api/v1/bss/mappings/{account_id}/history", admin, h.getBSSMappingHistory)
	route("DELETE", "/api/v1/bss/mappings/{account_id}/{role}", admin, h.deleteBSSMapping)
	route("GET", "/api/v1/bss/oauth-clients", admin, h.listBSSOAuthClients)
	route("POST", "/api/v1/bss/oauth-clients", admin, h.createBSSOAuthClient)
	route("DELETE", "/api/v1/bss/oauth-clients/{id}", admin, h.revokeBSSOAuthClient)
	route("PUT", "/api/v1/bss/accounts/{account_id}/customer", admin, h.setBSSAccountCustomer)
	route("GET", "/api/v1/bss/webhooks", admin, h.listBSSWebhooks)
	route("POST", "/api/v1/bss/webhooks", admin, h.createBSSWebhook)
	route("DELETE", "/api/v1/bss/webhooks/{id}", admin, h.deleteBSSWebhook)
	route("GET", "/api/v1/bss/stats", admin, h.getBSSStats)
	route("GET", "/api/v1/bss/health", admin, h.getBSSHealth)
	route("POST", "/api/v1/bss/troubleshoot/mapping-lookup", admin, h.troubleshootMappingLookup)
	route("POST", "/api/v1/bss/troubleshoot/auth-check", admin, h.troubleshootAuthCheck)
	route("POST", "/api/v1/bss/troubleshoot/job-status", admin, h.troubleshootJobStatus)
	route("POST", "/api/v1/bss/troubleshoot/order-dispatch", admin, h.troubleshootOrderDispatch)
	routePerm("POST", "/api/v1/device-groups", operators.PermGroupManage, h.createDeviceGroup)
	route("GET", "/api/v1/device-groups", ro, h.listDeviceGroups)
	route("GET", "/api/v1/device-groups/{id}", ro, h.getDeviceGroup)
	routePerm("DELETE", "/api/v1/device-groups/{id}", operators.PermGroupManage, h.deleteDeviceGroup)
	routePerm("POST", "/api/v1/device-groups/{id}/members", operators.PermGroupManage, h.addDeviceGroupMembers)
	routePerm("DELETE", "/api/v1/device-groups/{id}/members/{device_id}", operators.PermGroupManage, h.removeDeviceGroupMember)
	routePerm("POST", "/api/v1/devices/{id}/credentials/rotate", operators.PermCredentialManage, h.rotateDeviceCredential)
	routePerm("POST", "/api/v1/devices/{id}/re-enroll", operators.PermCredentialManage, h.openReenrollment)
	route("GET", "/api/v1/devices/{id}/credentials", ro, h.listDeviceCredentials)
	routePerm("POST", "/api/v1/devices/{id}/credentials/{credential_id}/activate", operators.PermCredentialManage, h.activateDeviceCredential)
	routePerm("POST", "/api/v1/devices/{id}/credentials/{credential_id}/revoke", operators.PermCredentialManage, h.revokeDeviceCredential)
	// TR-069 Annex K XMPP Connection Request: zero-touch provisioning
	// creates a per-device XMPP credential, so it is credential.manage.
	routePerm("POST", "/api/v1/devices/{id}/xmpp/provision", operators.PermCredentialManage, h.provisionXMPP)
	route("GET", "/api/v1/devices/{id}/xmpp", ro, h.getDeviceXMPP)
	routePerm("POST", "/api/v1/scheduled-jobs", operators.PermScheduleManage, h.createScheduledJob)
	route("GET", "/api/v1/scheduled-jobs", ro, h.listScheduledJobs)
	routePerm("DELETE", "/api/v1/scheduled-jobs/{id}", operators.PermScheduleManage, h.deleteScheduledJob)
	routePerm("POST", "/api/v1/scheduled-jobs/{id}/enable", operators.PermScheduleManage, h.setScheduledJobEnabled(true))
	routePerm("POST", "/api/v1/scheduled-jobs/{id}/disable", operators.PermScheduleManage, h.setScheduledJobEnabled(false))
	routePerm("POST", "/api/v1/firmware/rollouts", operators.PermFirmwareManage, h.createRollout)
	route("GET", "/api/v1/firmware/rollouts", ro, h.listRollouts)
	route("GET", "/api/v1/firmware/rollouts/{id}", ro, h.getRollout)
	routePerm("POST", "/api/v1/firmware/rollouts/{id}/start", operators.PermFirmwareManage, h.startRollout)
	routePerm("POST", "/api/v1/firmware/rollouts/{id}/advance", operators.PermFirmwareManage, h.advanceRollout)
	routePerm("POST", "/api/v1/config-templates", operators.PermTemplateManage, h.createTemplate)
	route("GET", "/api/v1/config-templates", ro, h.listTemplates)
	routePerm("DELETE", "/api/v1/config-templates/{id}", operators.PermTemplateManage, h.deleteTemplate)
	routePerm("POST", "/api/v1/config-templates/{id}/apply", operators.PermTemplateManage, h.applyTemplate)
	routePerm("POST", "/api/v1/policies", operators.PermPolicyManage, h.createPolicy)
	routePerm("POST", "/api/v1/alert-policies", operators.PermPolicyManage, h.createAlertPolicy)
	route("GET", "/api/v1/alert-policies", ro, h.listAlertPolicies)
	routePerm("DELETE", "/api/v1/alert-policies/{id}", operators.PermPolicyManage, h.deleteAlertPolicy)
	route("GET", "/api/v1/alert-incidents", ro, h.listAlertIncidents)
	routePerm("PATCH", "/api/v1/alert-incidents/{id}", operators.PermPolicyManage, h.updateAlertIncident)
	route("GET", "/api/v1/policies", ro, h.listPolicies)
	routePerm("DELETE", "/api/v1/policies/{id}", operators.PermPolicyManage, h.deletePolicy)
	routePerm("POST", "/api/v1/policies/{id}/enable", operators.PermPolicyManage, h.setPolicyEnabled(true))
	routePerm("POST", "/api/v1/policies/{id}/disable", operators.PermPolicyManage, h.setPolicyEnabled(false))
	route("GET", "/api/v1/audit-log", ro, h.listAuditLog)
	routePerm("POST", "/api/v1/devices/{id}/parameters/refresh-cellular", operators.PermDiagnosticsRun, h.refreshCellularDiagnostics)
	routePerm("POST", "/api/v1/devices/{id}/parameters/refresh-wifi-clients", operators.PermDiagnosticsRun, h.refreshWifiClients)
	routePerm("POST", "/api/v1/devices/{id}/parameters/refresh-status", operators.PermDiagnosticsRun, h.refreshStatus)
	routePerm("POST", "/api/v1/devices/{id}/diagnostics/ping", operators.PermDiagnosticsRun, h.createDiagnosticsPing)
	routePerm("POST", "/api/v1/devices/{id}/diagnostics/traceroute", operators.PermDiagnosticsRun, h.createDiagnosticsTraceroute)
	routePerm("POST", "/api/v1/devices/{id}/diagnostics/tr143/{direction}", operators.PermDiagnosticsRun, h.createTR143)
	routePerm("POST", "/api/v1/devices/{id}/objects", operators.PermDevicesWrite, h.createAddObject)
	routePerm("POST", "/api/v1/devices/{id}/objects/delete", operators.PermDevicesWrite, h.createDeleteObject)
	routePerm("POST", "/api/v1/devices/{id}/reboot", operators.PermDevicesWrite, h.createReboot)
	routePerm("POST", "/api/v1/devices/{id}/factory-reset", operators.PermDevicesWrite, h.createFactoryReset)
	routePerm("POST", "/api/v1/devices/{id}/schedule-inform", operators.PermDevicesWrite, h.createScheduleInform)
	routePerm("POST", "/api/v1/devices/{id}/parameter-attributes", operators.PermDevicesWrite, h.createSetParameterAttributes)
	routePerm("POST", "/api/v1/devices/{id}/parameter-attributes/get", operators.PermDevicesWrite, h.createGetParameterAttributes)
	routePerm("POST", "/api/v1/devices/{id}/connection-request", operators.PermConnectionReq, h.createConnectionRequest)
	routePerm("POST", "/api/v1/devices/{id}/discover-parameters", operators.PermDiagnosticsRun, h.createParameterDiscovery)
	route("GET", "/api/v1/devices/{id}/parameter-names", ro, h.getParameterNames)
	route("GET", "/api/v1/devices/{id}/discovery-export", ro, h.exportDiscovery)
	route("GET", "/api/v1/devices/{id}/standards-assessment", ro, h.getStandardsAssessment)
	route("GET", "/api/v1/devices/{id}/connection-diagnostics", ro, h.getConnectionDiagnostics)
	route("GET", "/api/v1/devices/{id}/wifi-topology", ro, h.getWiFiTopology)
	route("GET", "/api/v1/devices/{id}/wifi/networks", ro, h.getWiFiNetworks)
	// Subscriber lookup and account profiles (subscriber_handlers.go).
	route("POST", "/api/v1/devices/{id}/subscriber/reveal", ro, h.revealDeviceSubscriber)
	route("GET", "/api/v1/lookup", ro, h.lookupSubscribers)
	route("GET", "/api/v1/accounts/{account_id}/profile", ro, h.getAccountProfile)
	routePerm("PUT", "/api/v1/accounts/{account_id}/profile", operators.PermSubscriberManage, h.putAccountProfile)
	routePerm("PUT", "/api/v1/devices/{id}/wifi/networks/{instance}", operators.PermDevicesWrite, h.updateWiFiNetwork) // one network at a time (wifi_edit.go)
	route("GET", "/api/v1/standards/dictionary", ro, h.getStandardDictionary)
	routePerm("POST", "/api/v1/devices/{id}/bulk-data/configure", operators.PermDevicesWrite, h.configureBulkData)
	routePerm("POST", "/api/v1/devices/{id}/discover-instances", operators.PermDiagnosticsRun, h.discoverInstances)
	route("GET", "/api/v1/devices/{id}/instances", ro, h.getInstances)
	route("GET", "/api/v1/devices/{id}/compatibility", ro, h.getCompatibility)
	route("GET", "/api/v1/devices/{id}/5g-telemetry", ro, h.getFiveG)
	route("GET", "/api/v1/devices/{id}/telemetry-health", ro, h.getTelemetryHealth)
	routePerm("POST", "/api/v1/devices/{id}/bulk-data/receivers/{receiver_id}/renew", operators.PermDevicesWrite, h.renewBulkData)
	route("GET", "/api/v1/devices/{id}/bulk-data/reports", ro, h.getBulkDataReports)
	routePerm("DELETE", "/api/v1/devices/{id}/bulk-data/receivers/{receiver_id}", operators.PermDevicesWrite, h.revokeBulkData)
	mux.HandleFunc("POST /api/v1/bulk-data/{id}/receive", metrics.InstrumentHTTP("POST /api/v1/bulk-data/{id}/receive", h.receiveBulkData))
	route("GET", "/api/v1/devices/{id}/cellular-capabilities", ro, h.getCellularCapabilities)
	route("GET", "/api/v1/devices/{id}/wifi/insights", ro, h.getWiFiInsights)
	routePerm("POST", "/api/v1/devices/{id}/sim-watch/approve", operators.PermDevicesWrite, h.approveSIMWatch)
	route("GET", "/api/v1/devices/{id}/sim", ro, h.getSIM)               // identifiers masked for every role
	route("POST", "/api/v1/devices/{id}/sim/reveal", admin, h.revealSIM) // human superadmin only, reason required, audited
	route("GET", "/api/v1/devices/{id}/diagnostics-capabilities", ro, h.getDiagnosticsCapabilities)
	routePerm("POST", "/api/v1/devices/{id}/cli/credentials", operators.PermCLIAccess, h.createCLICredential)
	route("GET", "/api/v1/devices/{id}/cli/credentials", ro, h.listCLICredentials)
	routePerm("DELETE", "/api/v1/devices/{id}/cli/credentials/{credential_id}", operators.PermCLIAccess, h.deleteCLICredential)

	// VPN/tunnel concentrator (admin-platform backlog, deliberately last —
	// see internal/vpn's doc comment for scope). Same permission as CLI
	// access: a VPN peer's private key is the same class of remote-access
	// credential material.
	routePerm("POST", "/api/v1/devices/{id}/vpn/enroll", operators.PermCLIAccess, h.enrollVPNPeer)
	routePerm("GET", "/api/v1/devices/{id}/vpn/config", operators.PermCLIAccess, h.getVPNPeerConfig)
	route("GET", "/api/v1/vpn/peers", ro, h.listVPNPeers)
	routePerm("DELETE", "/api/v1/vpn/peers/{peer_id}", operators.PermCLIAccess, h.revokeVPNPeer)
	route("GET", "/api/v1/vpn/concentrator", ro, h.getVPNConcentrator)
	// Not wrapped by route()/metrics.InstrumentHTTP: this is a long-lived
	// WebSocket, not a request/response call, and InstrumentHTTP's
	// duration histogram would just accumulate one enormous bucket for as
	// long as the terminal session stays open. requireRole still applies —
	// this is real device shell access, gated at least as tightly as
	// everything else an operator role can do.
	mux.HandleFunc("GET /api/v1/devices/{id}/cli/connect", h.requireRole(op, h.requirePermission(operators.PermCLIAccess, h.connectCLI)))
	routePerm("PUT", "/api/v1/devices/{id}/webgui", operators.PermCLIAccess, h.setWebGUIConfig)
	route("GET", "/api/v1/devices/{id}/webgui", ro, h.getWebGUIConfig)
	routePerm("DELETE", "/api/v1/devices/{id}/webgui", operators.PermCLIAccess, h.deleteWebGUIConfig)
	// Not wrapped by route() — see proxyWebGUI's doc comment. No method
	// prefix: a device's own admin UI needs POST (forms/settings changes)
	// as much as GET (page loads/assets), not just the latter. Gated by
	// the same permission as configuring it — this is a write-capable
	// channel to the device (its own UI's forms), not a read-only view.
	mux.HandleFunc("/api/v1/devices/{id}/webgui/proxy/{path...}", h.requireRole(op, h.requirePermission(operators.PermCLIAccess, h.proxyWebGUI)))
	routePerm("POST", "/api/v1/devices/{id}/firmware", operators.PermFirmwareManage, h.createFirmwareDownload)
	route("GET", "/api/v1/devices/{id}/jobs", ro, h.listDeviceJobs)
	route("GET", "/api/v1/jobs", ro, h.listJobs)
	route("GET", "/api/v1/jobs/{command_key}", ro, h.getJob)
	// Cancel and retry check the permission the job's own type needs
	// (jobPermission), so they are gated inside the handler.
	route("POST", "/api/v1/jobs/{command_key}/cancel", op, h.cancelJob)
	route("POST", "/api/v1/jobs/{command_key}/retry", op, h.retryJob)
	// Bulk operations: the record of a bulk action or template apply.
	// Changing one needs the permission that starting its kind needs.
	route("GET", "/api/v1/bulk-operations", ro, h.listBulkOperations)
	route("GET", "/api/v1/bulk-operations/{id}", ro, h.getBulkOperation)
	route("POST", "/api/v1/bulk-operations/{id}/cancel", op, h.cancelBulkOperation)
	route("POST", "/api/v1/bulk-operations/{id}/retry-failed", op, h.retryFailedBulkOperation)
	route("GET", "/api/v1/firmware/images", ro, h.listFirmwareImages)
	routePerm("POST", "/api/v1/firmware/images", operators.PermFirmwareManage, h.uploadFirmwareImage)
	mux.HandleFunc("GET /api/v1/firmware/images/{id}/file", h.serveFirmwareFile) // CPE traffic, not an operator — see isPublicRoute, uninstrumented to avoid a per-device-download label blowup
	routePerm("POST", "/api/v1/devices/{id}/uploads", operators.PermUploadRequest, h.createDeviceUpload)
	route("GET", "/api/v1/devices/{id}/uploads", ro, h.listDeviceUploads)
	// A config backup can carry the device's credentials: downloading one
	// needs the same permission as requesting one, and is audited.
	routePerm("GET", "/api/v1/uploads/{id}/file", operators.PermUploadRequest, h.serveUploadedFile)
	mux.HandleFunc("PUT /api/v1/uploads/{id}/receive", metrics.InstrumentHTTP("PUT /api/v1/uploads/{id}/receive", h.receiveUpload)) // CPE traffic — see isPublicRoute

	// On-demand session capture (design docs/superpowers/specs/2026-09-14-session-capture-design.md
	// §4/§7): start/stop gated on the same troubleshooting-action
	// permission as ping/traceroute, reads plain readonly.
	routePerm("POST", "/api/v1/devices/{id}/captures", operators.PermDiagnosticsRun, h.createDeviceCapture)
	routePerm("POST", "/api/v1/captures", operators.PermDiagnosticsRun, h.createCapture)
	routePerm("POST", "/api/v1/captures/{id}/stop", operators.PermDiagnosticsRun, h.stopCapture)
	route("GET", "/api/v1/captures", ro, h.listCaptures)
	route("GET", "/api/v1/captures/{id}/events", ro, h.getCaptureEvents)
	route("GET", "/api/v1/captures/{id}/export", ro, h.exportCapture)

	return mux
}
