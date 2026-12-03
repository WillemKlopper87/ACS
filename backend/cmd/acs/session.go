// CWMP session handling: the HTTP entry point, Inform, the per-request
// dispatch loop, TransferComplete, and session close (split out of
// main.go, audit P3.1).
package main

import (
	"crypto/sha256"
	"encoding/hex"

	"acs/internal/captures"
	"acs/internal/connreq"
	"acs/internal/cwmp"
	"acs/internal/devices"
	"acs/internal/devices/adapters"
	"acs/internal/jobs"
	"acs/internal/parameters"
	"acs/internal/simwatch"
	"acs/internal/tmf/telemetry"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// remoteIP strips the port from r.RemoteAddr so a client is rate-limited
// per address, not per ephemeral source port.
func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// readCWMPBody accepts the encodings seen on real CWMP stacks while
// keeping both the encoded and decoded forms under maxBodyBytes. A 415
// for an unsupported content-coding is intentionally distinct from a
// malformed SOAP 400: compliant CPEs can retry without compression.
// "deflate" is tried as zlib-wrapped RFC 1950 first and then raw RFC 1951
// because both interpretations exist in older embedded HTTP libraries.
func readCWMPBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	encoded, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}

	encoding := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding")))
	if idx := strings.IndexByte(encoding, ','); idx >= 0 {
		// Stacked content-codings are not useful for CWMP and are rare in
		// embedded CPEs. Reject them explicitly rather than decoding in an
		// ambiguous order.
		return nil, &unsupportedEncodingError{encoding: encoding}
	}

	var reader io.Reader = bytes.NewReader(encoded)
	var closer io.Closer
	switch encoding {
	case "", "identity":
	case "gzip", "x-gzip":
		gz, err := gzip.NewReader(reader)
		if err != nil {
			return nil, err
		}
		reader, closer = gz, gz
	case "deflate":
		zr, err := zlib.NewReader(reader)
		if err == nil {
			reader, closer = zr, zr
		} else {
			fr := flate.NewReader(bytes.NewReader(encoded))
			reader, closer = fr, fr
		}
	default:
		return nil, &unsupportedEncodingError{encoding: encoding}
	}
	if closer != nil {
		defer closer.Close()
	}

	decoded, err := io.ReadAll(io.LimitReader(reader, int64(maxBodyBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(decoded) > maxBodyBytes {
		return nil, fmt.Errorf("decoded CWMP body exceeds %d bytes", maxBodyBytes)
	}
	return decoded, nil
}

type unsupportedEncodingError struct{ encoding string }

func (e *unsupportedEncodingError) Error() string {
	return "unsupported Content-Encoding: " + e.encoding
}

// handleCWMP implements the Phase 2 session shape:
//
//	Inform            -> upsert device, open session, InformResponse
//	anything else     -> complete any in-flight job's response, then
//	                     dispatch the next queued job or close the session
func (h *handler) handleCWMP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "CWMP requires POST", http.StatusMethodNotAllowed)
		return
	}
	h.onboardingListener.observe(r)

	if !h.ipLimiter.Allow(remoteIP(r)) {
		h.metrics.RateLimitRejectedTotal.Inc()
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}

	if r.URL.Path != "/cwmp" {
		h.logger.Debug("CWMP POST on non-standard path (device ACS URL differs from /cwmp)", "path", r.URL.Path, "remote", r.RemoteAddr)
	}

	authMode := devices.AuthModeNone
	// bound is the device identity this request's credential asserts
	// (audit C-1) — empty fields mean the shared fleet credential was
	// used, which asserts no device identity at all (the pre-existing,
	// documented compatibility tradeoff of a shared secret). A per-device
	// credential or a cert with a CommonName does assert one, and
	// handleInform below must reject any Inform that claims a different
	// device than what actually authenticated it.
	var bound inboundIdentity
	mtlsAuthenticated := r.TLS != nil && len(r.TLS.PeerCertificates) > 0
	if mtlsAuthenticated {
		authMode = devices.AuthModeMTLS
		bound.mtlsNaturalKey = strings.TrimSpace(r.TLS.PeerCertificates[0].Subject.CommonName)
	} else if h.auth.Enabled() {
		ok, stale, identity := h.auth.Verify(r)
		if !ok {
			result := "bad_credentials"
			switch {
			case strings.TrimSpace(r.Header.Get("Authorization")) == "":
				result = "challenge" // normal first request of every Digest session
			case stale:
				result = "stale"
			}
			h.metrics.CWMPAuthTotal.WithLabelValues(result).Inc()
			h.logger.Warn("authentication failed or missing", "remote", r.RemoteAddr, "result", result)
			h.captureAuthFailure(r.Context(), remoteIP(r))
			// Drain the unauthenticated encoded body before the challenge so
			// keep-alive survives on CPEs that retry the same connection.
			_, _ = io.Copy(io.Discard, r.Body)
			if stale {
				h.auth.ChallengeStale(w)
			} else {
				h.auth.Challenge(w)
			}
			return
		}
		h.metrics.CWMPAuthTotal.WithLabelValues("ok").Inc()
		bound.credentialDeviceID = identity.BoundDeviceID
		bound.credentialUsername = identity.Username
		bound.sharedCredential = identity.SharedCredential
		authMode = devices.AuthModeDigest
	}

	raw, err := readCWMPBody(w, r)
	if err != nil {
		if _, unsupported := err.(*unsupportedEncodingError); unsupported {
			w.Header().Set("Accept-Encoding", "identity, gzip, deflate")
			http.Error(w, err.Error(), http.StatusUnsupportedMediaType)
			return
		}
		h.logger.Warn("failed to read/decode request body (possibly oversized)", "err", err, "remote", r.RemoteAddr)
		http.Error(w, "body too large, unreadable, or invalidly compressed", http.StatusBadRequest)
		return
	}

	env, err := cwmp.ParseEnvelope(raw)
	if err != nil {
		// Never the body itself: an Inform or a read reply carries full
		// subscriber identifiers and can carry secrets. Size and hash are
		// enough to match the request against a packet capture.
		sum := sha256.Sum256(raw)
		h.logger.Error("malformed SOAP/XML", "err", err, "remote", r.RemoteAddr, "body_bytes", len(raw), "body_sha256", hex.EncodeToString(sum[:8]))
		http.Error(w, "malformed XML", http.StatusBadRequest)
		return
	}

	deviceKey := remoteIP(r)
	if env.Body.Inform != nil {
		deviceKey = env.Body.Inform.DeviceId.NaturalKey()
	} else if cookie, err := r.Cookie("acs_session"); err == nil {
		deviceKey = cookie.Value
	}
	if bound.sharedCredential && h.sharedCredentialBootstrapOnly && env.Body.Inform == nil {
		http.Error(w, "shared credential is restricted to device bootstrap", http.StatusForbidden)
		return
	}
	if !h.deviceLimiter.Allow(deviceKey) {
		h.metrics.RateLimitRejectedTotal.Inc()
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}

	ctx := r.Context()
	respID := env.Header.ID
	if respID == "" {
		respID = cwmp.NewID()
	}
	ns := cwmp.DetectCWMPNamespace(raw)

	if env.Body.Inform != nil {
		h.handleInform(ctx, w, r, env.Body.Inform, authMode, bound, respID, ns)
		return
	}

	if env.Body.TransferComplete != nil {
		h.handleTransferComplete(ctx, w, env.Body.TransferComplete, bound, respID, ns)
		return
	}

	if method, ok := writeCPEInitiatedReply(w, env.Body, respID, ns); ok {
		h.logger.Info("answered CPE-initiated RPC", "method", method, "remote", r.RemoteAddr)
		return
	}

	h.dispatch(ctx, w, r, env.Body, bound)
}

// writeCPEInitiatedReply answers a CPE-initiated request other than Inform
// and TransferComplete: GetRPCMethods gets its response, any other request
// method gets Fault 8000. Without this, such a request parsed as an empty
// POST and the ACS replied with an unrelated RPC, which strict CPE stacks
// treat as a protocol error and abort the session. It reports the method
// name and whether it wrote a reply.
func writeCPEInitiatedReply(w http.ResponseWriter, body cwmp.InboundBody, respID, ns string) (string, bool) {
	var out []byte
	method := "GetRPCMethods"
	switch {
	case body.GetRPCMethods != nil:
		out = cwmp.RenderGetRPCMethodsResponseNS(respID, ns)
	case body.UnsupportedRequest() != "":
		method = body.UnsupportedRequest()
		out = cwmp.RenderMethodNotSupportedFaultNS(respID, ns)
	default:
		return "", false
	}
	w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
	return method, true
}

// captureAuthFailure records only the fact that a CWMP request failed
// authentication. It intentionally stores no request body or Authorization
// header. This is useful for remote-IP captures because an unauthenticated
// CPE cannot yet be correlated to a device identity.
func (h *handler) captureAuthFailure(ctx context.Context, ip string) {
	if h.captures == nil || ip == "" {
		return
	}
	sessions, err := h.captures.ActiveMatch(ctx, "CWMP", "", ip)
	if err != nil {
		h.logger.Error("failed to check active captures for auth failure", "err", err, "remote_ip", ip)
		return
	}
	for _, s := range sessions {
		if err := h.captures.RecordEventWhileUnresolved(ctx, s.ID, "inbound", "AuthenticationFailure", "CWMP authentication failed", nil); err != nil {
			h.logger.Error("failed to record CWMP auth failure capture", "err", err, "session_id", s.ID)
		}
	}
}

// inboundIdentity is what this request's credential asserts about device
// identity (audit C-1). mTLS sets mtlsNaturalKey. A per-device Digest/Basic
// credential sets both credentialDeviceID and credentialUsername so the
// caller can first enforce the device binding and only then run any credential
// lifecycle hook. All fields empty means the shared fleet credential asserted
// no device-specific identity.
type inboundIdentity struct {
	credentialDeviceID string
	credentialUsername string
	mtlsNaturalKey     string
	sharedCredential   bool
}

func (h *handler) handleInform(ctx context.Context, w http.ResponseWriter, r *http.Request, inform *cwmp.Inform, authMode string, bound inboundIdentity, respID, ns string) {
	h.metrics.InformsTotal.Inc()
	events := inform.EventCodes()

	// Normalized once, here, before anything (NaturalKey, storage) reads
	// DeviceId — some CPE firmware varies OUI case/separators between
	// Informs, and an unnormalized OUI would make the same physical
	// device look like a different identity depending on which form it
	// happened to send (cwmp.DeviceID.NormalizeOUI's doc comment).
	inform.DeviceId = inform.DeviceId.Normalized()

	if inform.DeviceId.OUI == "" || inform.DeviceId.SerialNumber == "" {
		h.logger.Warn("Inform rejected: OUI and SerialNumber are required for a device identity", "remote", r.RemoteAddr)
		http.Error(w, "Inform DeviceId requires OUI and SerialNumber", http.StatusBadRequest)
		return
	}
	naturalKey := inform.DeviceId.NaturalKey()
	if bound.sharedCredential && h.sharedCredentialBootstrapOnly {
		if _, err := h.devices.GetByOUIserial(ctx, naturalKey); err == nil {
			http.Error(w, "shared credential cannot authenticate an established device", http.StatusForbidden)
			return
		} else if !errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
	}

	// audit C-1: a credential bound to one device must not be able to
	// author another device's Inform — that would let its holder receive
	// the victim device's queued jobs (including parameter writes with
	// secrets), mark its jobs complete/failed, or get auto-provisioning
	// templates pushed to it under a forged manufacturer/model match.
	// firstContact: this is the first Inform the device has made as itself.
	// A router that enrolled with the fleet's bootstrap credential sent its
	// "0 BOOTSTRAP" to the bootstrap guard, which only handed it its own
	// credential; this handler never sees that event. Without this the
	// work done on a first contact (parameter discovery, auto-provisioning
	// templates, mesh adoption) never ran for such a router, and a status
	// refresh could ask only for uptime.
	firstContact := false
	if bound.credentialDeviceID != "" {
		existing, err := h.devices.GetByOUIserial(ctx, naturalKey)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			h.logger.Error("failed to resolve device for identity binding check", "err", err, "natural_key", naturalKey)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if err != nil || existing.ID != bound.credentialDeviceID {
			h.logger.Warn("Inform rejected: per-device credential does not match the claimed device identity",
				"bound_device_id", bound.credentialDeviceID, "claimed_natural_key", naturalKey, "remote", r.RemoteAddr)
			http.Error(w, "device identity mismatch", http.StatusForbidden)
			return
		}
		firstContact = existing.LastInformAt == nil
		// HTTP Digest proof alone must never graduate a PENDING credential.
		// Only after the Inform's natural identity resolves to the exact
		// credential-bound DeviceID may the caller-owned lifecycle hook run.
		if bound.credentialUsername != "" && h.auth.OnAuthenticated != nil {
			h.auth.OnAuthenticated(bound.credentialUsername)
		}
	}
	if bound.mtlsNaturalKey != "" && bound.mtlsNaturalKey != naturalKey {
		h.logger.Warn("Inform rejected: mTLS certificate CommonName does not match the claimed device identity",
			"cert_cn", bound.mtlsNaturalKey, "claimed_natural_key", naturalKey, "remote", r.RemoteAddr)
		http.Error(w, "device identity mismatch", http.StatusForbidden)
		return
	}

	device, err := h.devices.UpsertFromInform(ctx, inform.DeviceId, events)
	if err != nil {
		h.logger.Error("failed to upsert device", "err", err, "oui_serial", inform.DeviceId.NaturalKey())
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	h.captureInbound(ctx, naturalKey, remoteIP(r), device.ID, "Inform",
		fmt.Sprintf("Inform (events: %v)", events), inform, r.Header.Get("Authorization"))

	if err := h.devices.UpdateAuthMode(ctx, device.ID, authMode); err != nil {
		h.logger.Error("failed to record device auth mode", "err", err, "device_id", device.ID)
	}

	if len(inform.ParameterList) > 0 {
		h.cacheParameterValues(ctx, device.ID, inform.ParameterList, parameters.SourceInform)

		if url := extractConnectionRequestURL(inform.ParameterList); url != "" {
			if err := h.devices.UpdateConnectionRequestURL(ctx, device.ID, url); err != nil {
				h.logger.Error("failed to update connection request url", "err", err, "device_id", device.ID)
			}
			if behind, known := connectionRequestBehindNAT(url, remoteIP(r)); known {
				if err := h.devices.ClassifyConnectionRequestNAT(ctx, device.ID, behind); err != nil {
					h.logger.Error("failed to classify connection request reachability", "err", err, "device_id", device.ID)
				}
			}
		}

		if addr, natDetected, ok := extractSTUNStatus(inform.ParameterList); ok {
			if err := h.devices.UpdateSTUNStatus(ctx, device.ID, addr, natDetected); err != nil {
				h.logger.Error("failed to update stun status", "err", err, "device_id", device.ID)
			}
		}
	}

	h.assignDeviceProfile(ctx, device, inform.DeviceId)
	h.correlateValueChangeEvents(ctx, device, inform.Event, inform.ParameterList)
	h.enforcePolicies(ctx, device, inform.ParameterList)
	h.reconcileOnboarding(ctx, device, true)

	if inform.HasEventCode("0") || firstContact {
		h.applyAutoProvisioningTemplates(ctx, device)
		h.autoDiscoverParameters(ctx, device)
		h.adoptMeshSatellites(ctx, device)
	} else if informHasEvent(inform, "1 BOOT") {
		h.refreshGatewayInfoOnBoot(ctx, device.ID)
	}

	if inform.HasEventCode("6") {
		if err := h.devices.MarkInformedAfterConnectionRequest(ctx, device.ID); err != nil {
			h.logger.Error("failed to mark informed-after-connection-request", "err", err, "device_id", device.ID)
		}
	}

	session, err := h.sessions.Open(ctx, device.ID, events, ns)
	if err != nil {
		h.logger.Error("failed to open session", "err", err, "device_id", device.ID)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.metrics.SessionsOpenedTotal.Inc()

	if err := h.auditor.Record(ctx, "system", device.ID, "Inform", map[string]any{
		"event_codes":    events,
		"session_id":     session.ID,
		"cwmp_namespace": ns,
	}); err != nil {
		h.logger.Error("failed to write audit record", "err", err)
	}

	h.logger.Info("Inform received",
		"device_id", device.ID,
		"oui_serial", device.OUISerial,
		"manufacturer", device.Manufacturer,
		"events", events,
		"session_id", session.ID,
		"cwmp_namespace", ns,
	)
	h.onboardingListener.onboarded(device.ID, r.RemoteAddr)
	h.recoverAbandonedDiscovery(ctx, device.ID)
	h.recoverDroppedSessionJobs(ctx, device.ID, inform.Event)
	h.releaseAwaitingDiagnostics(ctx, device.ID, inform.HasEventCode(cwmp.EventDiagnosticsComplete))
	h.maybeQueueWiFiInsights(ctx, device.ID)
	h.maybeQueueCPEMetrics(ctx, device)
	h.maybeQueueSIMWatch(ctx, device)

	http.SetCookie(w, &http.Cookie{
		Name:     "acs_session",
		Value:    session.ID,
		Path:     "/",
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil,
		HttpOnly: true,
	})
	w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(cwmp.RenderInformResponseNS(respID, ns))
}

// assignDeviceProfile records catalog provenance after identity persistence.
// Exact model matches are qualified; vendor fallbacks remain read-only.
func (h *handler) assignDeviceProfile(ctx context.Context, device *devices.Device, id cwmp.DeviceID) {
	if h.profiles == nil || device == nil {
		return
	}
	firmware := ""
	if h.params != nil {
		if values, err := h.params.Get(ctx, device.ID); err == nil {
			firmware = values["Device.DeviceInfo.SoftwareVersion"].Value
			if firmware == "" {
				firmware = values["InternetGatewayDevice.DeviceInfo.SoftwareVersion"].Value
			}
		}
	}
	match := h.profiles.MatchFirmwareProfile(id.Manufacturer, id.ProductClass, firmware)
	if match.MatchedBy == "" {
		if err := h.devices.ClearProfileAssignment(ctx, device.ID); err != nil {
			h.logger.Warn("failed to clear stale device profile", "err", err, "device_id", device.ID)
		}
		return
	}
	evidence, err := json.Marshal(map[string]string{
		"manufacturer": id.Manufacturer, "product_class": id.ProductClass,
		"catalog_vendor": match.Catalog.Vendor, "catalog_model": match.Catalog.Model,
		"spec_version": match.Catalog.SpecVersion, "source": "cwmp_inform",
	})
	if err != nil {
		h.logger.Warn("failed to encode device profile evidence", "err", err, "device_id", device.ID)
		return
	}
	if err := h.devices.AssignProfile(ctx, device.ID, adapters.ProfileID(match.Catalog), match.MatchedBy, match.Qualified, evidence); err != nil {
		h.logger.Warn("failed to assign device profile", "err", err, "device_id", device.ID)
	}
}

// captureInbound writes a redacted capture_events row for every ACTIVE
// session matching this request (design §4/§5) -- naturalKey covers
// 'device'/'identity' modes, remoteIP covers 'remote_ip'. deviceID,
// once known, backfills any 'identity'-mode session's device_id
// (design §4: "once the device does authenticate for real, the
// session's device_id is backfilled"). No-op (not an error) if nothing
// is capturing right now -- the common case, so this must stay a cheap
// single indexed query: the redacted body is only built (captureInformBody,
// a string-builder pass plus two redaction calls per parameter) once
// ActiveMatch has confirmed there is at least one session to write it to,
// not for every Inform in the fleet regardless of whether anything is
// watching. Also a no-op if h.captures itself is nil, which only happens
// in tests/handlers assembled without a captures repository (production's
// main.go always sets one).
func (h *handler) captureInbound(ctx context.Context, naturalKey, remoteIP, deviceID, kind, summary string, inform *cwmp.Inform, authHeader string) {
	if h.captures == nil {
		return
	}
	sessions, err := h.captures.ActiveMatch(ctx, "CWMP", naturalKey, remoteIP)
	if err != nil {
		h.logger.Error("failed to check active captures", "err", err, "natural_key", naturalKey)
		return
	}
	if len(sessions) == 0 {
		return
	}
	redactedBody := captureInformBody(inform, authHeader)
	for _, s := range sessions {
		if deviceID != "" {
			if err := h.captures.RecordEventForDevice(ctx, s.ID, deviceID, "inbound", kind, summary, redactedBody); err != nil {
				h.logger.Error("failed to correlate and record capture event", "err", err, "session_id", s.ID)
			}
		} else if err := h.captures.RecordEventWhileUnresolved(ctx, s.ID, "inbound", kind, summary, redactedBody); err != nil {
			h.logger.Error("failed to record capture event", "err", err, "session_id", s.ID)
		}
	}
}

// captureInformBody renders a redacted, human-readable summary of an
// Inform for capture storage -- the Authorization header (redacted per
// RedactAuthHeader) plus every parameter the Inform carried, with any
// sensitive value masked via RedactParamValue.
func captureInformBody(inform *cwmp.Inform, authHeader string) *string {
	var b strings.Builder
	fmt.Fprintf(&b, "Authorization: %s\n", captures.RedactAuthHeader(authHeader))
	fmt.Fprintf(&b, "DeviceId: OUI=%s ProductClass=%s SerialNumber=%s\n",
		inform.DeviceId.OUI, inform.DeviceId.ProductClass, inform.DeviceId.SerialNumber)
	for _, p := range inform.ParameterList {
		fmt.Fprintf(&b, "%s = %s\n", p.Name, captures.RedactParamValue(p.Name, p.Value))
	}
	s := b.String()
	return &s
}

// dispatch handles every non-Inform POST on an open session: if a job's
// RPC was already in flight, complete it with this response/fault; then
// try to lease the next queued job for the device and send its RPC, or
// close the session if there's no more work (design doc v3 §5.4).
func (h *handler) dispatch(ctx context.Context, w http.ResponseWriter, r *http.Request, body cwmp.InboundBody, bound inboundIdentity) {
	cookie, err := r.Cookie("acs_session")
	if err != nil {
		h.logger.Warn("request outside a known session (missing session cookie); nothing to do", "remote", r.RemoteAddr)
		h.respondEmpty(w)
		return
	}

	session, err := h.sessions.Get(ctx, cookie.Value)
	if err != nil {
		h.logger.Warn("request for unknown session", "session_id", cookie.Value, "remote", r.RemoteAddr)
		h.respondEmpty(w)
		return
	}
	if session.IsClosed() {
		h.logger.Warn("request for already-closed session", "session_id", cookie.Value, "remote", r.RemoteAddr)
		h.respondEmpty(w)
		return
	}
	if bound.credentialDeviceID != "" && bound.credentialDeviceID != session.DeviceID {
		h.logger.Warn("dispatch rejected: authenticated credential is bound to a different device than the session",
			"session_id", session.ID, "session_device_id", session.DeviceID, "bound_device_id", bound.credentialDeviceID)
		http.Error(w, "device identity mismatch", http.StatusForbidden)
		return
	}
	if bound.mtlsNaturalKey != "" {
		device, err := h.devices.Get(ctx, session.DeviceID)
		if err != nil || device.OUISerial != bound.mtlsNaturalKey {
			h.logger.Warn("dispatch rejected: mTLS certificate does not match the session's device",
				"session_id", session.ID, "session_device_id", session.DeviceID, "cert_cn", bound.mtlsNaturalKey)
			http.Error(w, "device identity mismatch", http.StatusForbidden)
			return
		}
	}

	if session.CurrentJobID != nil {
		h.completeJob(ctx, session.DeviceID, *session.CurrentJobID, body)
		if err := h.sessions.SetCurrentJob(ctx, session.ID, ""); err != nil {
			h.logger.Error("failed to clear in-flight job", "err", err, "session_id", session.ID)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
	}

	job, err := h.jobs.Lease(ctx, session.DeviceID)
	if err == nil && job == nil && h.reconcileOnboardingAtSessionEnd(ctx, session.DeviceID) {
		job, err = h.jobs.Lease(ctx, session.DeviceID)
	}
	if err != nil {
		h.logger.Error("failed to lease next job", "err", err, "device_id", session.DeviceID)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if job == nil {
		h.closeSession(ctx, w, session.ID, session.DeviceID)
		return
	}

	if err := h.sessions.SetCurrentJob(ctx, session.ID, job.ID); err != nil {
		h.logger.Error("failed to record in-flight job", "err", err, "session_id", session.ID, "job_id", job.ID)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	if h.params != nil {
		if err := h.jobs.BindFirmware(ctx, job); err != nil {
			_ = h.jobs.MarkFailed(ctx, job.ID, "FIRMWARE_CHANGED", err.Error())
			h.respondEmpty(w)
			return
		}
	}
	rendered, err := h.openSecretHandles(ctx, job)
	if err != nil {
		// The handle was used by an earlier dispatch of this job (a
		// retry), expired while the job waited, or the key is missing.
		// The BSS stores the secret again and sends a new order.
		h.logger.Warn("job's secret handle cannot be opened; failing it", "job_id", job.ID, "err", err)
		if err := h.jobs.MarkFailed(ctx, job.ID, "SECRET_HANDLE_UNAVAILABLE", err.Error()); err != nil {
			h.logger.Error("failed to mark job failed", "err", err, "job_id", job.ID)
		}
		h.respondEmpty(w)
		return
	}
	requestBody, ok := h.renderJobRequest(rendered)
	if !ok {
		h.logger.Error("job has unrenderable payload; failing it", "job_id", job.ID, "type", job.Type)
		if err := h.jobs.MarkFailed(ctx, job.ID, "", "unrenderable job payload"); err != nil {
			h.logger.Error("failed to mark job failed", "err", err, "job_id", job.ID)
		}
		h.respondEmpty(w)
		return
	}
	requestBody = cwmp.RewriteCWMPNamespace(requestBody, session.CWMPNamespace)

	h.logger.Info("dispatching job RPC", "job_id", job.ID, "command_key", job.CommandKey,
		"type", job.Type, "device_id", session.DeviceID, "session_id", session.ID,
		"cwmp_namespace", session.CWMPNamespace)

	h.captureOutbound(ctx, session.DeviceID, job.Type, fmt.Sprintf("dispatching %s (command_key=%s)", job.Type, job.CommandKey), requestBody)

	w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(requestBody)
}

// captureOutbound is captureInbound's counterpart for a dispatch this
// process itself is sending, always device-scoped (no remote-address
// ambiguity for an outbound RPC) -- so it only ever needs the device's
// own natural key resolved via deviceID, not a separate remote-IP path.
// Also a no-op if h.captures is nil (see captureInbound). Like
// captureInbound, the redacted body (captureDispatchBody, a regex pass
// over the rendered RPC) is only built once ActiveMatch confirms a
// session is actually watching, not for every dispatched RPC fleet-wide.
func (h *handler) captureOutbound(ctx context.Context, deviceID, kind, summary string, requestBody []byte) {
	if h.captures == nil {
		return
	}
	device, err := h.devices.Get(ctx, deviceID)
	if err != nil {
		h.logger.Error("failed to resolve device for outbound capture check", "err", err, "device_id", deviceID)
		return
	}
	sessions, err := h.captures.ActiveMatch(ctx, "CWMP", device.OUISerial, "")
	if err != nil {
		h.logger.Error("failed to check active captures", "err", err, "device_id", deviceID)
		return
	}
	if len(sessions) == 0 {
		return
	}
	redactedBody := captureDispatchBody(kind, requestBody)
	for _, s := range sessions {
		if err := h.captures.RecordEvent(ctx, s.ID, "outbound", kind, summary, redactedBody); err != nil {
			h.logger.Error("failed to record capture event", "err", err, "session_id", s.ID)
		}
	}
}

// paramValueStructPattern matches one <Name>...</Name><Value ...>...
// </Value> pair in the exact shape internal/cwmp/rpc.go's
// RenderSetParameterValues emits for each parameter of a
// SetParameterValues request:
//
//	<ParameterValueStruct><Name>NAME</Name><Value xsi:type="xsd:string">VALUE</Value></ParameterValueStruct>
//
// RPC types that carry no parameter values (GetParameterValues, Reboot,
// etc.) simply have no <Name>/<Value> pairs to match, so their bodies
// pass through captureDispatchBody unchanged.
var paramValueStructPattern = regexp.MustCompile(`(?s)<Name>(.*?)</Name>(\s*<Value[^>]*>)(.*?)(</Value>)`)

// passwordElementPattern matches a <Password>...</Password> element's
// content -- the shape internal/cwmp/download.go's RenderDownload and
// upload.go's RenderUpload emit for the file-server credential a
// Download/Upload RPC carries:
//
//	<Password>SECRET</Password>
//
// Unlike a SetParameterValues value (which an operator troubleshooting
// a session genuinely needs to see to confirm what was sent), this
// file-server password has no diagnostic value and is always a live
// credential for these two RPC types -- so it is masked unconditionally,
// not name-pattern-matched like RedactParamValue.
var passwordElementPattern = regexp.MustCompile(`(?s)(<Password>)(.*?)(</Password>)`)

// captureDispatchBody redacts an outbound CWMP RPC's raw XML body for
// capture storage: it finds every <Name>/<Value> pair the body carries
// (SetParameterValues is the only RPC type with redaction-relevant
// parameter content) and masks any value whose parameter name looks
// sensitive via captures.RedactParamValue, then -- for Download/Upload
// jobType specifically -- also masks the <Password> element's content
// unconditionally, since that is always a live file-server credential
// for those two RPC types, never diagnostic data. Everything else in
// the body -- envelope, namespaces, attributes, whitespace -- is left
// exactly as rendered. This is a second, capture-only parse of the
// already-rendered body purely for display; its output is never fed
// back into the live CWMP session, so it deliberately does a narrow
// text-level substitution rather than a full XML decode/re-encode round
// trip (which risks mangling the envelope's namespace prefixes for no
// benefit here).
func captureDispatchBody(jobType string, requestBody []byte) *string {
	out := paramValueStructPattern.ReplaceAllStringFunc(string(requestBody), func(m string) string {
		parts := paramValueStructPattern.FindStringSubmatch(m)
		name, valueOpenTag, value, valueCloseTag := parts[1], parts[2], parts[3], parts[4]
		redacted := captures.RedactParamValue(name, value)
		if redacted == value {
			return m
		}
		return "<Name>" + name + "</Name>" + valueOpenTag + redacted + valueCloseTag
	})
	if jobType == jobs.TypeFirmwareDownload || jobType == jobs.TypeUpload {
		marker := captures.RedactParamValue("Password", "")
		out = passwordElementPattern.ReplaceAllString(out, "${1}"+marker+"${3}")
	}
	return &out
}

// handleTransferComplete acks the CPE's TransferComplete RPC and
// completes whichever job its CommandKey names — found by CommandKey,
// not by any session state, since this may be a session that never
// dispatched anything itself (build plan §4 Phase 4).
//
// audit P1.1/M-2: CommandKey alone identifies a job but does not prove the
// sender is the job's device — CommandKeys are 32-bit and appear in REST
// responses, audit rows and logs, so any authenticated CPE that learns
// another device's CommandKey could otherwise mark that transfer
// FAILED, which (via rollout.FailureRate) can force a fleet-wide
// rollback. bound is the identity this specific request's credential
// actually authenticated (audit C-1, resolved in handleCWMP); when it
// asserts a device, that device must equal job.DeviceID.
func (h *handler) handleTransferComplete(ctx context.Context, w http.ResponseWriter, tc *cwmp.TransferComplete, bound inboundIdentity, respID, ns string) {
	job, err := h.jobs.ByCommandKey(ctx, tc.CommandKey)
	if err != nil {
		h.logger.Warn("TransferComplete for unrecognized command_key", "command_key", tc.CommandKey, "err", err)
		w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(cwmp.RenderTransferCompleteResponseNS(respID, ns))
		return
	}

	if bound.credentialDeviceID != "" && bound.credentialDeviceID != job.DeviceID {
		h.logger.Warn("TransferComplete rejected: authenticated credential is bound to a different device than the job",
			"command_key", tc.CommandKey, "job_id", job.ID, "job_device_id", job.DeviceID, "bound_device_id", bound.credentialDeviceID)
		http.Error(w, "device identity mismatch", http.StatusForbidden)
		return
	}
	if bound.mtlsNaturalKey != "" {
		device, err := h.devices.Get(ctx, job.DeviceID)
		if err != nil || device.OUISerial != bound.mtlsNaturalKey {
			h.logger.Warn("TransferComplete rejected: mTLS certificate does not match the job's device",
				"command_key", tc.CommandKey, "job_id", job.ID, "job_device_id", job.DeviceID, "cert_cn", bound.mtlsNaturalKey)
			http.Error(w, "device identity mismatch", http.StatusForbidden)
			return
		}
	}

	if jobs.LateTransferReconcilable(job) {
		// The ACS had given up on this transfer (lease/session lost or
		// deadline passed) but the device is now reporting its real outcome:
		// apply it rather than leaving a possibly successful flash FAILED.
		h.logger.Info("reconciling late TransferComplete for a transfer the ACS had given up on",
			"command_key", tc.CommandKey, "job_id", job.ID, "previous_fault", *job.FaultCode)
	} else if job.Status != jobs.StatusAwaitingTransferComplete && job.Status != jobs.StatusRPCSent {
		h.logger.Info("duplicate or late TransferComplete ignored", "command_key", tc.CommandKey, "job_id", job.ID, "status", job.Status)
		w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(cwmp.RenderTransferCompleteResponseNS(respID, ns))
		return
	}

	if tc.IsFault() {
		if err := h.jobs.MarkFailed(ctx, job.ID, tc.FaultStruct.FaultCode, tc.FaultStruct.FaultString); err != nil {
			h.logger.Error("failed to mark job failed", "err", err, "job_id", job.ID)
		}
		h.auditFailure(ctx, job.DeviceID, job, tc.FaultStruct.FaultCode, tc.FaultStruct.FaultString)
	} else {
		h.markJobSuccess(ctx, job.DeviceID, job)

		if job.Type == jobs.TypeFirmwareDownload {
			confirm, err := h.jobs.Create(ctx, job.DeviceID, jobs.TypeGetParameter,
				jobs.GetParameterPayload{Paths: []string{"Device.DeviceInfo.SoftwareVersion"}}, "system:confirm")
			if err != nil {
				h.logger.Error("failed to queue post-firmware version confirmation", "err", err, "device_id", job.DeviceID)
			} else {
				h.metrics.JobsCreatedTotal.WithLabelValues(jobs.TypeGetParameter).Inc()
				h.logger.Info("queued post-firmware version confirmation", "job_id", confirm.ID, "command_key", confirm.CommandKey, "device_id", job.DeviceID)
			}
		}
	}

	w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(cwmp.RenderTransferCompleteResponseNS(respID, ns))
}

func (h *handler) cacheParameterValues(ctx context.Context, deviceID string, list []cwmp.ParameterValueStruct, source string) {
	if len(list) == 0 {
		return
	}
	values := make(map[string]parameters.CachedValue, len(list))
	now := time.Now().UTC()
	// The SIM is judged against the cache before the cache is overwritten.
	sim, skipIdentity := h.judgeSIM(ctx, deviceID, list)
	for _, p := range list {
		// A blank identity (SIM pulled, sentinel) never replaces the known
		// one: the next SIM would otherwise look like the first and a swap
		// through a blank reading would go unnoticed.
		if simwatch.IsIdentityPath(p.Name) && (skipIdentity || (h.simWatch != nil && simwatch.IsBlank(p.Value))) {
			continue
		}
		values[p.Name] = parameters.CachedValue{Value: p.Value, UpdatedAt: now, Source: source}
	}
	if sim != nil {
		for _, path := range sim.Clear {
			values[path] = parameters.CachedValue{Value: "", UpdatedAt: now, Source: source}
		}
	}
	changes := h.detectCellularStateChanges(ctx, deviceID, list)
	if err := h.params.Upsert(ctx, deviceID, values); err != nil {
		h.logger.Error("failed to upsert parameter cache", "err", err, "device_id", deviceID, "source", source)
		return
	}
	h.publishCellularStateChanges(ctx, deviceID, changes, now)
	if sim != nil && (sim.Verdict.Kind == simwatch.KindNotice || sim.Verdict.Kind == simwatch.KindAlert) {
		h.publishSIMChange(ctx, deviceID, sim, now)
	}
	if hasGatewayInfo(list) {
		h.refreshGatewayLink(ctx, deviceID)
	}
}

// detectCellularStateChanges compares reported cellular state paths against
// the previously cached value, before the new values overwrite it. It only
// looks at CellularStateFields (registration status, operator, cell, RAT,
// SIM status, APN) — continuous telemetry such as RSSI is deliberately
// excluded so a BSS/OSS event subscriber sees state transitions, not every
// poll interval.
func (h *handler) detectCellularStateChanges(ctx context.Context, deviceID string, list []cwmp.ParameterValueStruct) map[string]telemetry.CellularStateChange {
	if h.tmfEvents == nil {
		return nil
	}
	var candidates map[string]cwmp.ParameterValueStruct
	for _, p := range list {
		if _, ok := adapters.MatchCellularStatePath(p.Name); !ok {
			continue
		}
		if candidates == nil {
			candidates = make(map[string]cwmp.ParameterValueStruct)
		}
		candidates[p.Name] = p
	}
	if len(candidates) == 0 {
		return nil
	}
	cached, err := h.params.Get(ctx, deviceID)
	if err != nil {
		h.logger.Warn("failed to read cached cellular state for change detection", "err", err, "device_id", deviceID)
		return nil
	}
	var changes map[string]telemetry.CellularStateChange
	// Sentinel "no value" placeholders compare as empty, so a value that is
	// merely absent on both sides is not reported as a state change.
	stateValue := func(v string) string {
		if adapters.IsCellularSentinel(v) {
			return ""
		}
		return v
	}
	for path, p := range candidates {
		old, existed := cached[path]
		oldValue, newValue := stateValue(old.Value), stateValue(p.Value)
		if existed && oldValue == newValue {
			continue
		}
		if !existed && newValue == "" {
			continue
		}
		if changes == nil {
			changes = make(map[string]telemetry.CellularStateChange)
		}
		changes[path] = telemetry.CellularStateChange{Old: oldValue, New: newValue}
	}
	return changes
}

func (h *handler) publishCellularStateChanges(ctx context.Context, deviceID string, changes map[string]telemetry.CellularStateChange, at time.Time) {
	if h.tmfEvents == nil || len(changes) == 0 {
		return
	}
	account := telemetry.DeviceAccount(ctx, h.tmfEvents, deviceID)
	if err := telemetry.PublishCellularStateChanged(ctx, h.tmfEvents, account, deviceID, "CWMP", changes, at); err != nil {
		h.logger.Warn("failed to publish cellular state event", "error", err, "device_id", deviceID)
	}
}

// connectionRequestBehindNAT compares the host of a CPE's advertised
// ConnectionRequestURL with the source address of its Inform. known is
// false when the URL host is a name rather than an IP literal (no safe
// comparison) or either address is unparsable.
func connectionRequestBehindNAT(rawURL, informSource string) (behind, known bool) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Hostname() == "" {
		return false, false
	}
	advertised := net.ParseIP(u.Hostname())
	source := net.ParseIP(informSource)
	if advertised == nil || source == nil {
		return false, false
	}
	return !advertised.Equal(source), true
}

// recoverDroppedSessionJobs runs on every Inform. A CPE has one CWMP session
// at a time, so any session-dispatched job still RPC_SENT was sent in an
// earlier session the CPE ended without answering (Nokia FastMile drops
// sessions mid-exchange without a fault). Without this, such jobs waited for
// the 15-minute lease, and Download/Upload/Reboot were then dead-lettered as
// LEASE_EXPIRED_UNSAFE_RETRY even when they had executed — a successful
// firmware flash could be counted as failed and trigger a rollout rollback.
func (h *handler) recoverDroppedSessionJobs(ctx context.Context, deviceID string, events []cwmp.EventStruct) {
	dropped, err := h.jobs.DroppedSessionJobs(ctx, deviceID)
	if err != nil {
		h.logger.Error("load dropped-session jobs", "err", err, "device_id", deviceID)
		return
	}
	if len(dropped) == 0 {
		return
	}
	methodKeys := map[string]map[string]bool{}
	for _, e := range events {
		if method, ok := strings.CutPrefix(strings.TrimSpace(e.EventCode), "M "); ok {
			if methodKeys[method] == nil {
				methodKeys[method] = map[string]bool{}
			}
			methodKeys[method][e.CommandKey] = true
		}
	}
	diagnosticsComplete := cwmp.Inform{Event: events}.HasEventCode(cwmp.EventDiagnosticsComplete)
	for _, job := range dropped {
		action := jobs.ClassifyDroppedSessionJob(job, methodKeys, diagnosticsComplete)
		applied, err := h.jobs.ApplyDroppedSessionAction(ctx, job, action)
		if err != nil {
			h.logger.Error("recover dropped-session job", "err", err, "job_id", job.ID)
			continue
		}
		if !applied {
			continue
		}
		outcome := map[jobs.DroppedSessionAction]string{
			jobs.DroppedRequeue: "requeued", jobs.DroppedSucceeded: "succeeded (confirmed by Inform event)",
			jobs.DroppedAwaitTransfer: "awaiting TransferComplete", jobs.DroppedFailed: "failed: outcome unknown, needs review",
			jobs.DroppedDiagnosticsTriggered: "diagnostic trigger confirmed by 8 DIAGNOSTICS COMPLETE; polling for the result",
		}[action]
		h.logger.Warn("recovered job from a CWMP session the CPE dropped", "device_id", deviceID, "job_id", job.ID,
			"command_key", job.CommandKey, "type", job.Type, "outcome", outcome)
		if action == jobs.DroppedSucceeded {
			h.metrics.JobsCompletedTotal.WithLabelValues(job.Type, jobs.StatusSuccess).Inc()
		}
	}
}

func extractConnectionRequestURL(list []cwmp.ParameterValueStruct) string {
	for _, p := range list {
		switch p.Name {
		case "Device.ManagementServer.ConnectionRequestURL",
			"InternetGatewayDevice.ManagementServer.ConnectionRequestURL":
			return p.Value
		}
	}
	return ""
}

// extractSTUNStatus reads the STUN/NAT parameters from an Inform. The
// UDPConnectionRequestAddress is CPE-controlled and is later dialled by
// cmd/api's Annex G path, so only a literal IP:port is kept (normalised);
// anything else -- a hostname, a missing or zero port, garbage -- is
// stored as empty, which clears the device's address rather than keeping
// a stale one. cmd/api still applies the device-network policy at send
// time; this is the first of the two checks, not the only one.
func extractSTUNStatus(list []cwmp.ParameterValueStruct) (addr string, natDetected bool, ok bool) {
	for _, p := range list {
		switch p.Name {
		case "Device.ManagementServer.UDPConnectionRequestAddress",
			"InternetGatewayDevice.ManagementServer.UDPConnectionRequestAddress":
			addr = ""
			if ap, err := connreq.ParseUDPAddress(p.Value); err == nil {
				addr = ap.String()
			}
			ok = true
		case "Device.ManagementServer.NATDetected",
			"InternetGatewayDevice.ManagementServer.NATDetected":
			natDetected = p.Value == "1" || strings.EqualFold(p.Value, "true")
		}
	}
	return addr, natDetected, ok
}

func (h *handler) closeSession(ctx context.Context, w http.ResponseWriter, sessionID, deviceID string) {
	if err := h.sessions.Close(ctx, sessionID, "NO_PENDING_RPCS"); err != nil {
		h.logger.Error("failed to close session", "err", err, "session_id", sessionID)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if err := h.auditor.Record(ctx, "system", deviceID, "SessionClosed", map[string]any{
		"session_id": sessionID,
		"reason":     "NO_PENDING_RPCS",
	}); err != nil {
		h.logger.Error("failed to write audit record", "err", err)
	}

	h.logger.Info("session closed", "session_id", sessionID, "device_id", deviceID, "reason", "NO_PENDING_RPCS")
	h.respondEmpty(w)
}

func (h *handler) respondEmpty(w http.ResponseWriter) {
	// TR-069's normal no-more-RPCs response is HTTP 204 with no entity.
	// A compatibility escape hatch retains the old HTTP 200-empty
	// behavior for a known-broken vendor without making it the fleet-wide
	// default: ACS_CWMP_EMPTY_RESPONSE_STATUS=200.
	if envOr("ACS_CWMP_EMPTY_RESPONSE_STATUS", "204") == "200" {
		w.Header().Set("Content-Type", "text/xml")
		w.WriteHeader(http.StatusOK)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
