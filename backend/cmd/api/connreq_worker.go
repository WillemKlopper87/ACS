package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"acs/internal/config"
	"acs/internal/connreq"
	"acs/internal/credentials"
	"acs/internal/devices"
	"acs/internal/jobs"
	"acs/internal/netguard"
	"acs/internal/observability"
	"acs/internal/parameters"
)

const (
	connReqPollInterval = 1 * time.Second        // how often the worker checks for new QUEUED CONNECTION_REQUEST jobs
	connReqWaitPoll     = 500 * time.Millisecond // how often it checks whether the CPE has re-Informed
	connReqGETTimeout   = 10 * time.Second       // v3 §5.6 pseudocode's own default
	connReqDefaultWait  = 30 * time.Second
	connReqMaxWait      = 120 * time.Second

	// cgnatPeriodicInformTarget is how aggressively the ACS asks a
	// CGNAT-stuck device to check back in on its own, once both direct and
	// Annex G Connection Request have failed to raise a session. STUN
	// can't fix symmetric NAT (the reflexive address/port it learns isn't
	// reachable from an arbitrary third party either) -- a shorter
	// self-initiated check-in is the only lever left. 5 minutes sits
	// inside the "tens of seconds to low minutes" range cmd/uspc's own
	// dispatchSweepInterval comment documents for CWMP's periodic-Inform
	// ecosystem: enough to make queued jobs land within minutes instead of
	// whatever (often hours-long) default the CPE shipped with, without
	// turning every such device into a session-every-few-seconds load.
	cgnatPeriodicInformTarget = 300 // seconds
)

// connectionRequestWorker is the background loop that turns queued
// CONNECTION_REQUEST jobs into actual outbound GETs to CPEs (build plan
// §4 Phase 3). It exists because, unlike SET_PARAMETER/GET_PARAMETER,
// nothing about receiving a CWMP request triggers this job type — the
// worker has to go looking for the work instead of having it handed to
// it by cmd/acs's session dispatch.
type connectionRequestWorker struct {
	logger      *slog.Logger
	jobs        *jobs.Repository
	devices     *devices.Repository
	credentials *credentials.Repository
	auditor     *observability.Auditor
	username    string // fallback shared credential (Phase 3) for devices with no rotated credential (Phase 6, §11.6)
	password    string
	// netPolicy bounds where ConnectionRequestURL (CPE-controlled) may
	// point (audit H-2/P1.2) — same policy the web-GUI proxy and CLI
	// bridge already enforce.
	netPolicy netguard.Policy
	// allowBasic lets the GET answer a Basic-only 401 challenge, which
	// sends the CR password in clear over http:// (connReqAllowBasic).
	allowBasic bool
	// params (optional) supplies the cached PeriodicInformInterval so the
	// CGNAT fallback never loosens an already short interval, and the
	// cached ConnReqJabberID the XMPP path addresses.
	params *parameters.Repository
	// xmpp (optional) is the ACS's XMPP client for TR-069 Annex K
	// Connection Requests (connreq_xmpp.go); nil when ACS_XMPP_* is unset,
	// which leaves the worker's behaviour exactly as before.
	xmpp xmppConnectionRequester
}

// attemptGET checks the target against the device-network policy (audit
// H-2/P1.2) before ever attempting the GET, then builds a client whose
// Transport re-enforces that policy at dial time (rebinding-proof) and
// which never follows redirects — a CPE has no legitimate reason to 3xx a
// Connection Request, and following one would let it retarget the retry
// (sent with real credentials) somewhere the up-front check never saw.
// Same two-layer pattern webgui_handlers.go's proxy uses.
func (w *connectionRequestWorker) attemptGET(ctx context.Context, targetURL, username, password string) string {
	u, err := url.Parse(targetURL)
	if err != nil {
		return connreq.OutcomeBlockedByPolicy
	}
	if err := w.netPolicy.CheckHost(ctx, u.Hostname()); err != nil {
		w.logger.Warn("connection request target rejected by network policy", "err", err, "url", targetURL)
		return connreq.OutcomeBlockedByPolicy
	}
	client := &http.Client{
		Timeout: connReqGETTimeout,
		Transport: &http.Transport{
			DialContext: (&net.Dialer{
				Timeout: connReqGETTimeout,
				Control: w.netPolicy.DialControl,
			}).DialContext,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return connreq.Attempt(ctx, targetURL, username, password, connReqGETTimeout, client, connreq.Options{AllowBasic: w.allowBasic})
}

// connReqAllowBasicEnv opts the Connection Request GET into answering a
// Basic challenge (password in clear over http://).
const connReqAllowBasicEnv = "ACS_CONNECTION_REQUEST_ALLOW_BASIC"

// connReqAllowBasic reads connReqAllowBasicEnv. Unset means off in the
// production profile and on in the lab (the behaviour before the switch
// existed, which lab CPEs that offer only Basic rely on). Anything other
// than true/false/1/0 is an error so a typo cannot silently turn it on.
func connReqAllowBasic(getenv func(string) string, profile string) (bool, error) {
	switch v := strings.ToLower(strings.TrimSpace(getenv(connReqAllowBasicEnv))); v {
	case "":
		return profile != config.ProfileProduction, nil
	case "true", "1":
		return true, nil
	case "false", "0":
		return false, nil
	default:
		return false, fmt.Errorf("%s must be true or false, got %q", connReqAllowBasicEnv, v)
	}
}

// credentialFor resolves which username/password to use for this
// device's Connection Request GET: a per-device ACTIVE credential if
// design doc v3 §11.6's rotation flow has ever run for it, otherwise the
// shared fallback every device used before Phase 6. This is the "switch
// the ACS's Connection Request client to the new credential" step —
// implemented as "look it up fresh every time" rather than an in-memory
// client object, since there is no long-lived client here to mutate.
func (w *connectionRequestWorker) credentialFor(ctx context.Context, deviceID string) (username, password string) {
	if w.credentials == nil {
		return w.username, w.password
	}
	cred, err := w.credentials.ActiveForDevice(ctx, deviceID, credentials.TypeConnectionRequest)
	if err != nil {
		return w.username, w.password
	}
	return cred.Username, cred.Password
}

func (w *connectionRequestWorker) Run(ctx context.Context) {
	ticker := time.NewTicker(connReqPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			job, err := w.jobs.LeaseNextByType(ctx, jobs.TypeConnectionRequest)
			if err != nil {
				w.logger.Error("failed to lease connection request job", "err", err)
				continue
			}
			if job == nil {
				continue
			}
			go w.process(ctx, job)
		}
	}
}

func (w *connectionRequestWorker) process(ctx context.Context, job *jobs.Job) {
	var payload jobs.ConnectionRequestPayload
	_ = json.Unmarshal(job.Payload, &payload) // zero-value TimeoutSeconds is fine, clamped below

	wait := time.Duration(payload.TimeoutSeconds) * time.Second
	if wait <= 0 {
		wait = connReqDefaultWait
	}
	if wait > connReqMaxWait {
		wait = connReqMaxWait
	}

	device, err := w.devices.Get(ctx, job.DeviceID)
	if err != nil {
		w.logger.Error("failed to load device for connection request", "err", err, "job_id", job.ID)
		_ = w.jobs.MarkFailed(ctx, job.ID, "", "failed to load device")
		return
	}

	username, password := w.credentialFor(ctx, device.ID)
	udpAddr := ""
	if device.UDPConnectionRequestAddress != nil {
		udpAddr = *device.UDPConnectionRequestAddress
	}

	in := w.connReqInputsFor(ctx, device, udpAddr)
	if selectConnReqPath(in) == connReqPathXMPP {
		if w.attemptXMPP(ctx, device, job, in.JabberID, username, password, wait) {
			return
		}
		in.XMPPConfigured = false // fall back to the paths below
	}

	if device.ConnectionRequestURL == nil || *device.ConnectionRequestURL == "" {
		if udpAddr != "" {
			// No TCP path at all, but STUN gave us a reflexive address —
			// Annex G is the only option.
			w.attemptAnnexG(ctx, device, job, udpAddr, username, password, wait)
			return
		}
		w.logger.Warn("connection request has no URL to call", "device_id", device.ID, "job_id", job.ID)
		_ = w.jobs.MarkFailed(ctx, job.ID, "", connreq.OutcomeUnavailable)
		_ = w.devices.RecordConnectionRequestAttempt(ctx, device.ID, connreq.OutcomeUnavailable, "")
		w.audit(ctx, device.ID, job, connreq.OutcomeUnavailable)
		return
	}

	if selectConnReqPath(in) == connReqPathBehindNAT {
		// Classified behind NAT on Inform with no STUN address: a direct
		// GET to the advertised (private/CGNAT) URL cannot arrive. Do not
		// spend the dial timeout; queued work runs at the next Inform.
		// (Also reached by an XMPP-mode NAT'd device whose XMPP attempt
		// just failed — see selectConnReqPath.)
		_ = w.devices.RecordConnectionRequestAttempt(ctx, device.ID, connreq.OutcomeBehindNAT, "")
		_ = w.jobs.MarkFailed(ctx, job.ID, connreq.OutcomeBehindNAT,
			"device is behind NAT and has no STUN/Annex G address; queued work runs at its next periodic Inform")
		w.audit(ctx, device.ID, job, connreq.OutcomeBehindNAT)
		return
	}

	attemptedAt := time.Now().UTC()
	getCtx, cancel := context.WithTimeout(ctx, connReqGETTimeout)
	outcome := w.attemptGET(getCtx, *device.ConnectionRequestURL, username, password)
	cancel()

	w.logger.Info("connection request GET completed", "device_id", device.ID, "job_id", job.ID, "outcome", outcome)

	if outcome != connreq.OutcomeHTTP200 {
		if udpAddr != "" {
			// The direct GET didn't get through (CGNAT, firewall, stale
			// URL) but the device advertised a STUN-learned UDP address:
			// fall through to a TR-069 Annex G UDP Connection Request.
			w.logger.Info("direct connection request failed; trying Annex G UDP", "device_id", device.ID, "job_id", job.ID, "http_outcome", outcome, "udp_addr", udpAddr)
			w.attemptAnnexG(ctx, device, job, udpAddr, username, password, wait)
			return
		}
		_ = w.devices.RecordConnectionRequestAttempt(ctx, device.ID, outcome, "")
		_ = w.jobs.MarkFailed(ctx, job.ID, "", outcome)
		w.audit(ctx, device.ID, job, outcome)
		return
	}

	// v3 §5.6: "A successful Connection Request HTTP 200 does not
	// necessarily mean the CPE session has opened yet" — wait and see.
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		informed, err := w.devices.InformedWithEventSince(ctx, device.ID, attemptedAt, "6")
		if err != nil {
			w.logger.Error("failed to check for post-connection-request inform", "err", err, "device_id", device.ID)
		} else if informed {
			_ = w.devices.RecordConnectionRequestAttempt(ctx, device.ID, "HTTP_200_INFORM_RECEIVED", devices.ModeDirectIPv4)
			_ = w.jobs.MarkSuccess(ctx, job.ID)
			w.logger.Info("connection request succeeded", "device_id", device.ID, "job_id", job.ID)
			w.audit(ctx, device.ID, job, "HTTP_200_INFORM_RECEIVED")
			return
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(connReqWaitPoll):
		}
	}

	// GET succeeded but no Inform arrived — the CGNAT case v3 §12.4 calls
	// out specifically: the device is reachable enough to accept the wake
	// request, but can't (or didn't) open a return session. Downgrade the
	// reachability mode rather than leaving it as a fluke.
	_ = w.devices.RecordConnectionRequestAttempt(ctx, device.ID, "HTTP_200_NO_INFORM", devices.ModePeriodicFallback)
	_ = w.jobs.MarkTimeout(ctx, job.ID, "HTTP_200_NO_INFORM: no Inform with EventCode 6 within the wait window")
	w.logger.Warn("connection request timed out waiting for inform", "device_id", device.ID, "job_id", job.ID)
	w.audit(ctx, device.ID, job, "HTTP_200_NO_INFORM")
	w.tightenPeriodicInform(ctx, device)
}

// attemptAnnexG sends the Annex G UDP wake-up (internal/connreq.SendUDP)
// and waits for the CPE's EventCode 6 Inform, the only delivery signal
// UDP offers. Success records ModeSTUNAnnexG so later requests know this
// device is reached that way.
func (w *connectionRequestWorker) attemptAnnexG(ctx context.Context, device *devices.Device, job *jobs.Job, udpAddr, username, password string, wait time.Duration) {
	attemptedAt := time.Now().UTC()
	if outcome := w.sendAnnexG(ctx, udpAddr, username, password); outcome != "" {
		w.logger.Warn("annex g udp connection request not sent", "outcome", outcome, "device_id", device.ID, "job_id", job.ID)
		_ = w.devices.RecordConnectionRequestAttempt(ctx, device.ID, outcome, "")
		_ = w.jobs.MarkFailed(ctx, job.ID, "", outcome)
		w.audit(ctx, device.ID, job, outcome)
		return
	}
	w.logger.Info("annex g udp connection request sent", "device_id", device.ID, "job_id", job.ID, "udp_addr", udpAddr)

	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		informed, err := w.devices.InformedWithEventSince(ctx, device.ID, attemptedAt, "6")
		if err != nil {
			w.logger.Error("failed to check for post-connection-request inform", "err", err, "device_id", device.ID)
		} else if informed {
			_ = w.devices.RecordConnectionRequestAttempt(ctx, device.ID, connreq.OutcomeUDPInformReceived, devices.ModeSTUNAnnexG)
			_ = w.jobs.MarkSuccess(ctx, job.ID)
			w.logger.Info("annex g connection request succeeded", "device_id", device.ID, "job_id", job.ID)
			w.audit(ctx, device.ID, job, connreq.OutcomeUDPInformReceived)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(connReqWaitPoll):
		}
	}
	_ = w.devices.RecordConnectionRequestAttempt(ctx, device.ID, connreq.OutcomeUDPNoInform, devices.ModePeriodicFallback)
	_ = w.jobs.MarkTimeout(ctx, job.ID, connreq.OutcomeUDPNoInform+": no Inform with EventCode 6 within the wait window after the UDP wake-up")
	w.logger.Warn("annex g connection request timed out waiting for inform", "device_id", device.ID, "job_id", job.ID)
	w.audit(ctx, device.ID, job, connreq.OutcomeUDPNoInform)
	w.tightenPeriodicInform(ctx, device)
}

// sendAnnexG sends the UDP wake-up under the same device-network policy
// as the HTTP path (attemptGET): UDPConnectionRequestAddress is as CPE-
// controlled as ConnectionRequestURL, and the datagram carries the CR
// username and an HMAC keyed by the CR password. connreq.SendUDP accepts
// only a literal IP:port and checks it before dialling and at dial time.
// It returns "" when the datagrams were sent, otherwise the outcome:
// OutcomeBlockedByPolicy for a refused target, OutcomeUDPSendFailed for
// anything else.
func (w *connectionRequestWorker) sendAnnexG(ctx context.Context, udpAddr, username, password string) string {
	sendCtx, cancel := context.WithTimeout(ctx, connReqGETTimeout)
	defer cancel()
	err := connreq.SendUDP(sendCtx, udpAddr, username, password, w.netPolicy.CheckIP)
	switch {
	case err == nil:
		return ""
	case errors.Is(err, connreq.ErrBlockedByPolicy):
		w.logger.Warn("annex g udp connection request target rejected by network policy", "err", err)
		return connreq.OutcomeBlockedByPolicy
	default:
		w.logger.Warn("annex g udp connection request failed to send", "err", err)
		return connreq.OutcomeUDPSendFailed
	}
}

// tightenPeriodicInform queues a one-time SetParameterValues lowering a
// CGNAT-stuck device's own check-in interval, once both direct and Annex G
// Connection Request have failed to raise a session (see
// cgnatPeriodicInformTarget). It's idempotency-keyed per device so repeated
// failed connection-request attempts don't requeue it, and it deliberately
// doesn't wait for or confirm the result -- like any other queued job, it
// lands whenever the device's *current* (possibly long) interval next
// brings it in, and every job after that benefits from the new one.
func (w *connectionRequestWorker) tightenPeriodicInform(ctx context.Context, device *devices.Device) {
	path := "Device.ManagementServer.PeriodicInformInterval"
	if device.DataModelRoot == devices.DataModelRootIGD1 {
		path = "InternetGatewayDevice.ManagementServer.PeriodicInformInterval"
	}
	// Only ever tighten: a device already informing at or below the target
	// (the Nokia FastMile was at 60 s) must not be loosened to 300 s.
	if w.params != nil {
		if cached, err := w.params.Get(ctx, device.ID); err == nil {
			if current, err := strconv.Atoi(strings.TrimSpace(cached[path].Value)); err == nil && current > 0 && current <= cgnatPeriodicInformTarget {
				return
			}
		}
	}
	payload := jobs.SetParameterPayload{Parameters: []jobs.ParameterWrite{
		{Name: path, Value: strconv.Itoa(cgnatPeriodicInformTarget), Type: "xsd:unsignedInt"},
	}}
	if _, err := w.jobs.CreateWithIdempotency(ctx, device.ID, jobs.TypeSetParameter, payload, "system:cgnat-fallback", "cgnat-periodic-inform-tighten"); err != nil {
		w.logger.Warn("failed to queue periodic-inform tightening for CGNAT-stuck device", "err", err, "device_id", device.ID)
	}
}

// audit records the ConnectionRequest action (design doc v3 §11.8 lists
// it explicitly, alongside SetParameterValues/Download/Reboot/... — every
// write-shaped action the ACS performs gets an audit entry).
func (w *connectionRequestWorker) audit(ctx context.Context, deviceID string, job *jobs.Job, outcome string) {
	if err := w.auditor.Record(ctx, "system", deviceID, "ConnectionRequest", map[string]any{
		"job_id": job.ID, "command_key": job.CommandKey, "outcome": outcome,
	}); err != nil {
		w.logger.Error("failed to write audit record", "err", err)
	}
}
