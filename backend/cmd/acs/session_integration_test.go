package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"acs/internal/auth"
	"acs/internal/cwmp"
	"acs/internal/devices"
	"acs/internal/jobs"
	"acs/internal/observability"
	"acs/internal/parameters"
	"acs/internal/policy"
	"acs/internal/ratelimit"
	"acs/internal/sessions"
	"acs/internal/store"
	"acs/internal/templates"
)

const (
	cpeUser = "cpe-device"
	cpePass = "integration-digest-password-0123456789"
)

type mockCPE struct {
	t      *testing.T
	client *http.Client
	url    string
	cookie *http.Cookie
	nonce  string
	nc     int
	// user/pass override the shared cpeUser/cpePass credential — used to
	// exercise a per-device credential (audit C-1/P1.1 tests) without
	// touching every existing call site, which leaves these zero and
	// gets the shared credential exactly as before.
	user, pass string
}

// tryPost performs a CWMP POST and returns any transport or protocol error
// to the caller instead of aborting the test, so it is safe to call from
// any goroutine, including worker goroutines that need to record their own
// failures. It never calls t.Fatal/t.Fatalf.
func (c *mockCPE) tryPost(body string) (int, string, error) {
	c.t.Helper()
	for attempt := 0; attempt < 2; attempt++ {
		req, _ := http.NewRequest(http.MethodPost, c.url, strings.NewReader(body))
		req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
		if c.cookie != nil {
			req.AddCookie(c.cookie)
		}
		if c.nonce != "" {
			c.nc++
			req.Header.Set("Authorization", c.digest(http.MethodPost, "/cwmp"))
		}
		res, err := c.client.Do(req)
		if err != nil {
			return 0, "", err
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		for _, ck := range res.Cookies() {
			if ck.Name == "acs_session" {
				c.cookie = ck
			}
		}
		if res.StatusCode == http.StatusUnauthorized {
			hdr := res.Header.Get("WWW-Authenticate")
			m := regexp.MustCompile(`nonce="([^"]+)"`).FindStringSubmatch(hdr)
			if m == nil {
				return 0, "", fmt.Errorf("401 without a Digest nonce: %q", hdr)
			}
			c.nonce, c.nc = m[1], 0
			continue
		}
		return res.StatusCode, string(b), nil
	}
	return 0, "", fmt.Errorf("still unauthorized after answering the challenge")
}

// post performs a CWMP POST and aborts the test on any error tryPost
// returns (transport or protocol). Safe only from the goroutine running
// the test: t.Fatal elsewhere runs runtime.Goexit() and silently kills
// the caller. Concurrent callers must use tryPost and handle the error
// themselves.
func (c *mockCPE) post(body string) (int, string) {
	c.t.Helper()
	code, body2, err := c.tryPost(body)
	if err != nil {
		c.t.Fatal(err)
	}
	return code, body2
}

func (c *mockCPE) digest(method, uri string) string {
	user, pass := c.user, c.pass
	if user == "" {
		user, pass = cpeUser, cpePass
	}
	h := func(s string) string { sum := md5.Sum([]byte(s)); return hex.EncodeToString(sum[:]) }
	nc := fmt.Sprintf("%08x", c.nc)
	cnonce := "0a1b2c3d"
	ha1 := h(user + ":acs:" + pass)
	ha2 := h(method + ":" + uri)
	resp := h(strings.Join([]string{ha1, c.nonce, nc, cnonce, "auth", ha2}, ":"))
	return fmt.Sprintf(`Digest username="%s", realm="acs", nonce="%s", uri="%s", qop=auth, nc=%s, cnonce="%s", response="%s", algorithm=MD5`,
		user, c.nonce, uri, nc, cnonce, resp)
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../test/fixtures/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func periodicInform(t *testing.T) string {
	return strings.Replace(fixture(t, "inform_bootstrap.xml"), "0 BOOTSTRAP", "2 PERIODIC", 1)
}

func TestIntegration_CPESession(t *testing.T) {
	dsn := os.Getenv("ACS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("ACS_TEST_POSTGRES_DSN not set — skipping DB-backed integration test")
	}
	ctx := context.Background()
	db, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}

	metrics := observability.NewMetrics("acs-test")
	h := &handler{
		logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		auth:          auth.DigestAuthenticator{Username: cpeUser, Password: cpePass},
		devices:       devices.NewRepository(db),
		sessions:      sessions.NewRepository(db),
		jobs:          jobs.NewRepository(db),
		params:        parameters.NewRepository(db),
		auditor:       observability.NewAuditor(db),
		metrics:       metrics,
		policies:      policy.NewRepository(db),
		templates:     templates.NewRepository(db),
		ipLimiter:     ratelimit.New(1000, 1000, time.Minute),
		deviceLimiter: ratelimit.New(1000, 1000, time.Minute),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", h.handleCWMP)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cpe := &mockCPE{t: t, client: srv.Client(), url: srv.URL + "/cwmp"}
	code, body := cpe.post(periodicInform(t))
	if code != 200 || !strings.Contains(body, "InformResponse") {
		t.Fatalf("Inform → %d %s", code, body)
	}
	if cpe.cookie == nil {
		t.Fatal("no acs_session cookie after Inform")
	}
	if cpe.cookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("acs_session cookie SameSite = %v, want %v", cpe.cookie.SameSite, http.SameSiteLaxMode)
	}
	if cpe.cookie.HttpOnly != true {
		t.Fatal("acs_session cookie should be HttpOnly")
	}
	if !strings.Contains(body, "<cwmp:ID") || !strings.Contains(body, "cpe-0001") {
		t.Errorf("InformResponse must echo the request cwmp:ID: %s", body)
	}
	dev, err := h.devices.List(ctx, devices.ListParams{})
	if err != nil || dev.Total != 1 {
		t.Fatalf("device not registered from Inform: %v total=%d", err, dev.Total)
	}
	device := dev.Items[0]
	if device.Manufacturer != "Zyxel" || device.CWMPAuthMode != devices.AuthModeDigest {
		t.Errorf("device = %+v, want Zyxel via Digest", device)
	}
	cached, _ := h.params.Get(ctx, device.ID)
	if v, ok := cached["Device.DeviceInfo.SoftwareVersion"]; !ok || v.Value != "2.3.1" {
		t.Errorf("Inform parameters not cached: %+v", cached)
	}
	code, body = cpe.post("")
	if code != 200 && code != 204 {
		t.Fatalf("empty POST with no work → %d %s", code, body)
	}
	if open, _, _ := h.sessions.IsOpen(ctx, cpe.cookie.Value); open {
		t.Error("session should be closed after an empty POST with no work")
	}

	job, err := h.jobs.Create(ctx, device.ID, jobs.TypeSetParameter,
		jobs.SetParameterPayload{Parameters: []jobs.ParameterWrite{{Name: "Device.ManagementServer.PeriodicInformInterval", Value: "300", Type: "xsd:unsignedInt"}}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	cpe.cookie = nil
	if code, _ = cpe.post(periodicInform(t)); code != 200 {
		t.Fatalf("second Inform → %d", code)
	}
	code, body = cpe.post("")
	if code != 200 || !strings.Contains(body, "SetParameterValues") || !strings.Contains(body, "PeriodicInformInterval") {
		t.Fatalf("expected SetParameterValues RPC after empty POST, got %d %s", code, body)
	}
	if !strings.Contains(body, job.CommandKey) {
		t.Errorf("RPC must carry the job's CommandKey %s: %s", job.CommandKey, body)
	}
	leased, _ := h.jobs.ByID(ctx, job.ID)
	if leased.Status != jobs.StatusRPCSent {
		t.Errorf("job status after dispatch = %s, want RPC_SENT", leased.Status)
	}
	code, body = cpe.post(fixture(t, "set_parameter_values_response.xml"))
	if code != 200 && code != 204 {
		t.Fatalf("SPV response → %d", code)
	}
	done, _ := h.jobs.ByID(ctx, job.ID)
	if done.Status != jobs.StatusSuccess {
		t.Errorf("job status after SetParameterValuesResponse = %s, want SUCCESS (fault=%v)", done.Status, done.FaultString)
	}
	// A successful write queues a system:confirm read-back, sent in the same
	// session. Answer it as a real CPE would: an unanswered RPC is now
	// recovered (requeued) on the next Inform, ahead of later queued work.
	if !strings.Contains(body, "GetParameterValues") || !strings.Contains(body, "PeriodicInformInterval") {
		t.Fatalf("expected the system:confirm read-back after the SPV response, got %d %s", code, body)
	}
	readback := strings.NewReplacer(
		"Device.WiFi.SSID.1.SSID", "Device.ManagementServer.PeriodicInformInterval",
		`xsi:type="xsd:string">CorpWiFi`, `xsi:type="xsd:unsignedInt">300`,
	).Replace(fixture(t, "get_parameter_values_response.xml"))
	if code, body = cpe.post(readback); code != 200 && code != 204 {
		t.Fatalf("read-back response → %d %s", code, body)
	}
	cached, _ = h.params.Get(ctx, device.ID)
	if v, ok := cached["Device.ManagementServer.PeriodicInformInterval"]; !ok || v.Value != "300" {
		t.Errorf("read-back not cached: %+v", v)
	}

	bad, _ := h.jobs.Create(ctx, device.ID, jobs.TypeSetParameter,
		jobs.SetParameterPayload{Parameters: []jobs.ParameterWrite{{Name: "Device.Nope", Value: "1", Type: "xsd:string"}}}, "test")
	cpe.cookie = nil
	cpe.post(periodicInform(t))
	if code, body = cpe.post(""); !strings.Contains(body, "SetParameterValues") {
		t.Fatalf("expected RPC dispatch, got %d %s", code, body)
	}
	cpe.post(fixture(t, "fault.xml"))
	failed, _ := h.jobs.ByID(ctx, bad.ID)
	if failed.Status != jobs.StatusFailed || failed.FaultCode == nil || *failed.FaultCode != "9005" {
		t.Errorf("job after CWMP fault = %+v, want FAILED with fault 9005", failed)
	}

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/cwmp", bytes.NewReader([]byte(periodicInform(t))))
	req.Header.Set("Authorization", cpe.digest(http.MethodPost, "/cwmp"))
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Errorf("replayed Digest header → %d, want 401", res.StatusCode)
	}
}

func TestRepository_RefreshLivenessTransitions(t *testing.T) {
	dsn := os.Getenv("ACS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("ACS_TEST_POSTGRES_DSN not set — skipping DB-backed liveness regression test")
	}
	ctx := context.Background()
	db, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}

	repo := devices.NewRepository(db)
	if _, err := repo.PreRegister(ctx, "LIVENESS-01", "TestVendor", "001349", "NR7101", "SER1", nil, nil); err != nil {
		t.Fatalf("PreRegister: %v", err)
	}
	if _, err := repo.UpsertFromInform(ctx, cwmp.DeviceID{Manufacturer: "TestVendor", OUI: "001349", ProductClass: "NR7101", SerialNumber: "SER1"}, []string{"2 PERIODIC"}); err != nil {
		t.Fatalf("UpsertFromInform: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE devices SET online_status = 'ONLINE', last_inform_at = now() - interval '10 minutes' WHERE oui_serial = 'LIVENESS-01'`); err != nil {
		t.Fatalf("set stale device: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO devices (id, oui_serial, manufacturer, oui, product_class, serial_number, online_status, last_inform_at, first_seen_at, last_updated_at) VALUES ($1, $2, $3, $4, $5, $6, 'OFFLINE', now() - interval '3 hours', now(), now())`, uuid.MustParse("11111111-1111-4111-8111-111111111111").String(), "LIVENESS-02", "TestVendor", "001349", "NR7101", "SER2"); err != nil {
		t.Fatalf("prepare unreachable row: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO devices (id, oui_serial, manufacturer, oui, product_class, serial_number, online_status, last_inform_at, first_seen_at, last_updated_at) VALUES ($1, $2, $3, $4, $5, $6, 'ONLINE', now() - interval '2 minutes', now(), now())`, uuid.MustParse("22222222-2222-4222-8222-222222222222").String(), "LIVENESS-03", "TestVendor", "001349", "NR7101", "SER3"); err != nil {
		t.Fatalf("prepare fresh row: %v", err)
	}

	if _, _, err := repo.RefreshLiveness(ctx, 5*time.Minute, 90*time.Minute); err != nil {
		t.Fatalf("RefreshLiveness: %v", err)
	}
	for _, tc := range []struct {
		ouiSerial string
		want      string
	}{
		{"LIVENESS-01", "OFFLINE"},
		{"LIVENESS-02", "UNREACHABLE"},
		{"LIVENESS-03", "ONLINE"},
	} {
		device, err := repo.GetByOUIserial(ctx, tc.ouiSerial)
		if err != nil {
			t.Fatalf("GetByOUIserial(%s): %v", tc.ouiSerial, err)
		}
		if device.OnlineStatus != tc.want {
			t.Fatalf("device %s online_status = %q, want %q", tc.ouiSerial, device.OnlineStatus, tc.want)
		}
	}
}

func vendorInform(t *testing.T, manufacturer, oui, productClass, serial string) string {
	s := periodicInform(t)
	s = strings.Replace(s, "<Manufacturer>Zyxel</Manufacturer>", "<Manufacturer>"+manufacturer+"</Manufacturer>", 1)
	s = strings.Replace(s, "<OUI>001349</OUI>", "<OUI>"+oui+"</OUI>", 1)
	s = strings.Replace(s, "<ProductClass>NR5103</ProductClass>", "<ProductClass>"+productClass+"</ProductClass>", 1)
	s = strings.Replace(s, "<SerialNumber>S230Q12345678</SerialNumber>", "<SerialNumber>"+serial+"</SerialNumber>", 1)
	return s
}

func newTestGateway(t *testing.T) (*handler, *httptest.Server, context.Context) {
	t.Helper()
	dsn := os.Getenv("ACS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("ACS_TEST_POSTGRES_DSN not set; skipping DB-backed integration test")
	}
	ctx := context.Background()
	db, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.ExecContext(ctx, "DROP SCHEMA public CASCADE; CREATE SCHEMA public"); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	h := &handler{
		logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		auth:          auth.DigestAuthenticator{Username: cpeUser, Password: cpePass},
		devices:       devices.NewRepository(db),
		sessions:      sessions.NewRepository(db),
		jobs:          jobs.NewRepository(db),
		params:        parameters.NewRepository(db),
		auditor:       observability.NewAuditor(db),
		metrics:       observability.NewMetrics("acs-test"),
		policies:      policy.NewRepository(db),
		templates:     templates.NewRepository(db),
		ipLimiter:     ratelimit.New(100000, 100000, time.Minute),
		deviceLimiter: ratelimit.New(100000, 100000, time.Minute),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", h.handleCWMP)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return h, srv, ctx
}

// TestIntegration_SharedCredentialIsBootstrapOnly proves the legacy fleet
// credential can create a previously unknown inventory identity but cannot
// authenticate that established identity or continue into job dispatch.
func TestIntegration_SharedCredentialIsBootstrapOnly(t *testing.T) {
	h, srv, ctx := newTestGateway(t)
	h.sharedCredentialBootstrapOnly = true
	cpe := &mockCPE{t: t, client: srv.Client(), url: srv.URL + "/cwmp"}

	if code, body := cpe.post(vendorInform(t, "Huawei", "00E0FC", "CPE", "BOOTSTRAP001")); code != http.StatusOK || !strings.Contains(body, "InformResponse") {
		t.Fatalf("bootstrap Inform = %d %s, want InformResponse", code, body)
	}
	list, err := h.devices.List(ctx, devices.ListParams{})
	if err != nil || list.Total != 1 {
		t.Fatalf("bootstrap inventory count = %d, err=%v; want 1", list.Total, err)
	}
	if code, _ := cpe.post(""); code != http.StatusForbidden {
		t.Fatalf("shared credential session continuation = %d, want 403", code)
	}
	cpe.cookie = nil
	if code, _ := cpe.post(vendorInform(t, "Huawei", "00E0FC", "CPE", "BOOTSTRAP001")); code != http.StatusForbidden {
		t.Fatalf("shared credential established-device Inform = %d, want 403", code)
	}
}

func TestIntegration_CPEVendorProfiles(t *testing.T) {
	h, srv, ctx := newTestGateway(t)
	profiles := []struct{ manufacturer, oui, productClass, serial string }{
		{"Huawei", "00E0FC", "5G CPE Pro", "HW0001"},
		{"Nokia", "0005E4", "FastMile 5G", "NK0001"},
		{"Teltonika", "001E42", "RUTX50", "TK0001"},
		{"Zyxel", "001349", "NR7101", "ZX0001"},
	}
	for _, p := range profiles {
		cpe := &mockCPE{t: t, client: srv.Client(), url: srv.URL + "/cwmp"}
		if code, body := cpe.post(vendorInform(t, p.manufacturer, p.oui, p.productClass, p.serial)); code != 200 || !strings.Contains(body, "InformResponse") {
			t.Fatalf("%s Inform: %d %s", p.manufacturer, code, body)
		}
		cpe.post("")
	}
	list, err := h.devices.List(ctx, devices.ListParams{})
	if err != nil || list.Total != len(profiles) {
		t.Fatalf("devices registered = %d, want %d (%v)", list.Total, len(profiles), err)
	}
	seen := map[string]bool{}
	for _, d := range list.Items {
		seen[d.Manufacturer] = true
	}
	for _, p := range profiles {
		if !seen[p.manufacturer] {
			t.Errorf("%s not registered", p.manufacturer)
		}
	}
}

func TestIntegration_CPETransferComplete(t *testing.T) {
	h, srv, ctx := newTestGateway(t)
	cpe := &mockCPE{t: t, client: srv.Client(), url: srv.URL + "/cwmp"}
	cpe.post(periodicInform(t))
	cpe.post("")
	list, _ := h.devices.List(ctx, devices.ListParams{})
	device := list.Items[0]

	job, err := h.jobs.Create(ctx, device.ID, jobs.TypeFirmwareDownload, jobs.FirmwareDownloadPayload{
		FirmwareImageID: "img", FileType: "1 Firmware Upgrade Image", URL: "http://acs.test/fw.bin", FileSize: 1234, TargetFilename: "fw.bin",
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	cpe.cookie = nil
	cpe.post(periodicInform(t))
	code, body := cpe.post("")
	if code != 200 || !strings.Contains(body, "<cwmp:Download>") || !strings.Contains(body, job.CommandKey) {
		t.Fatalf("expected Download RPC, got %d %s", code, body)
	}
	cpe.post(fixture(t, "download_response.xml"))
	j, _ := h.jobs.ByID(ctx, job.ID)
	if j.Status != jobs.StatusAwaitingTransferComplete {
		t.Fatalf("after DownloadResponse status = %s, want AWAITING_TRANSFER_COMPLETE", j.Status)
	}

	tc := strings.Replace(fixture(t, "transfer_complete.xml"), "fw_20260804_test0001", job.CommandKey, 1)
	cpe.cookie = nil
	cpe.post(periodicInform(t))
	if code, body = cpe.post(tc); code != 200 || !strings.Contains(body, "TransferCompleteResponse") {
		t.Fatalf("TransferComplete: %d %s", code, body)
	}
	j, _ = h.jobs.ByID(ctx, job.ID)
	if j.Status != jobs.StatusSuccess {
		t.Fatalf("after TransferComplete status = %s, want SUCCESS", j.Status)
	}
	jobsBefore, _ := h.jobs.List(ctx, device.ID, nil, false)
	cpe.post(tc)
	jobsAfter, _ := h.jobs.List(ctx, device.ID, nil, false)
	if len(jobsAfter) != len(jobsBefore) {
		t.Errorf("duplicate TransferComplete created %d extra job(s)", len(jobsAfter)-len(jobsBefore))
	}
	tcFault := strings.Replace(fixture(t, "transfer_complete_fault.xml"), "fw_20260804_test0002", job.CommandKey, 1)
	cpe.post(tcFault)
	j, _ = h.jobs.ByID(ctx, job.ID)
	if j.Status != jobs.StatusSuccess {
		t.Errorf("stale fault after success changed status to %s", j.Status)
	}
	if code, _ = cpe.post(fixture(t, "transfer_complete.xml")); code != 200 {
		t.Errorf("TransferComplete with unknown command key: %d, want 200 ack", code)
	}
}

// TestIntegration_TransferCompleteDeviceBinding is the P1.1/M-2/C-1
// acceptance gate: a per-device credential bound to one device must not
// be able to complete another device's job by CommandKey alone.
func TestIntegration_TransferCompleteDeviceBinding(t *testing.T) {
	dsn := os.Getenv("ACS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("ACS_TEST_POSTGRES_DSN not set; skipping DB-backed integration test")
	}
	ctx := context.Background()
	db, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.ExecContext(ctx, "DROP SCHEMA public CASCADE; CREATE SCHEMA public"); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}

	type cred struct{ password, deviceID string }
	perDevice := map[string]cred{}
	h := &handler{
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		auth: auth.DigestAuthenticator{
			Username: cpeUser, Password: cpePass,
			Lookup: func(u string) (string, string, bool) {
				c, ok := perDevice[u]
				if !ok {
					return "", "", false
				}
				return c.password, c.deviceID, true
			},
		},
		devices:       devices.NewRepository(db),
		sessions:      sessions.NewRepository(db),
		jobs:          jobs.NewRepository(db),
		params:        parameters.NewRepository(db),
		auditor:       observability.NewAuditor(db),
		metrics:       observability.NewMetrics("acs-test"),
		policies:      policy.NewRepository(db),
		templates:     templates.NewRepository(db),
		ipLimiter:     ratelimit.New(100000, 100000, time.Minute),
		deviceLimiter: ratelimit.New(100000, 100000, time.Minute),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", h.handleCWMP)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	// Device A informs under the shared credential, then gets a per-device
	// credential bound to it (as if rotated via the REST API).
	cpeA := &mockCPE{t: t, client: srv.Client(), url: srv.URL + "/cwmp"}
	cpeA.post(periodicInform(t))
	cpeA.post("")
	listA, _ := h.devices.List(ctx, devices.ListParams{})
	deviceA := listA.Items[0]
	perDevice["cr-device-a"] = cred{password: "device-a-pass", deviceID: deviceA.ID}

	// Device B is a distinct device on the shared credential, with a
	// firmware download in flight.
	cpeB := &mockCPE{t: t, client: srv.Client(), url: srv.URL + "/cwmp"}
	bInform := vendorInform(t, "Nokia", "AABBCC", "FastMile", "SERIALB001")
	cpeB.post(bInform)
	cpeB.post("")
	listAll, _ := h.devices.List(ctx, devices.ListParams{})
	var deviceB devices.Device
	for _, d := range listAll.Items {
		if d.ID != deviceA.ID {
			deviceB = d
		}
	}
	if deviceB.ID == "" {
		t.Fatal("device B not registered")
	}
	perDevice["cr-device-b"] = cred{password: "device-b-pass", deviceID: deviceB.ID}

	// A has a queued job and a live session. B's own Digest identity must
	// not let it use A's cookie to lease that work.
	jobA, err := h.jobs.Create(ctx, deviceA.ID, jobs.TypeSetParameter,
		jobs.SetParameterPayload{Parameters: []jobs.ParameterWrite{{Name: "Device.ManagementServer.PeriodicInformInterval", Value: "600", Type: "xsd:unsignedInt"}}}, "binding-test")
	if err != nil {
		t.Fatal(err)
	}
	cpeA.cookie = nil
	cpeA.post(periodicInform(t))
	if code, body := cpeA.post(""); code != 200 || !strings.Contains(body, "SetParameterValues") {
		t.Fatalf("device A queued RPC: %d %s", code, body)
	}
	forger := &mockCPE{t: t, client: srv.Client(), url: srv.URL + "/cwmp", user: "cr-device-b", pass: "device-b-pass", cookie: cpeA.cookie}
	if code, body := forger.post(""); code != http.StatusForbidden {
		t.Fatalf("device B credential with device A session cookie → %d %s, want 403", code, body)
	}
	jobAAfter, _ := h.jobs.ByID(ctx, jobA.ID)
	if jobAAfter.Status != jobs.StatusRPCSent {
		t.Errorf("device A job after rejected cookie use = %s, want RPC_SENT", jobAAfter.Status)
	}

	job, err := h.jobs.Create(ctx, deviceB.ID, jobs.TypeFirmwareDownload, jobs.FirmwareDownloadPayload{
		FirmwareImageID: "img", FileType: "1 Firmware Upgrade Image", URL: "http://acs.test/fw.bin", FileSize: 1234, TargetFilename: "fw.bin",
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	cpeB.cookie = nil
	cpeB.post(bInform)
	code, body := cpeB.post("")
	if code != 200 || !strings.Contains(body, "<cwmp:Download>") {
		t.Fatalf("expected Download RPC, got %d %s", code, body)
	}
	cpeB.post(fixture(t, "download_response.xml"))
	j, _ := h.jobs.ByID(ctx, job.ID)
	if j.Status != jobs.StatusAwaitingTransferComplete {
		t.Fatalf("after DownloadResponse status = %s, want AWAITING_TRANSFER_COMPLETE", j.Status)
	}

	// Device A's credential (bound to a different device) tries to
	// complete device B's transfer by knowing its CommandKey.
	tc := strings.Replace(fixture(t, "transfer_complete.xml"), "fw_20260804_test0001", job.CommandKey, 1)
	forger = &mockCPE{t: t, client: srv.Client(), url: srv.URL + "/cwmp", user: "cr-device-a", pass: "device-a-pass"}
	code, body = forger.post(tc)
	if code != http.StatusForbidden {
		t.Fatalf("cross-device TransferComplete → %d %s, want 403", code, body)
	}
	j, _ = h.jobs.ByID(ctx, job.ID)
	if j.Status != jobs.StatusAwaitingTransferComplete {
		t.Errorf("job status after rejected cross-device TransferComplete = %s, want unchanged AWAITING_TRANSFER_COMPLETE", j.Status)
	}

	// The legitimate device (shared credential, its own session) still
	// completes it normally.
	code, body = cpeB.post(tc)
	if code != 200 || !strings.Contains(body, "TransferCompleteResponse") {
		t.Fatalf("legitimate TransferComplete: %d %s", code, body)
	}
	j, _ = h.jobs.ByID(ctx, job.ID)
	if j.Status != jobs.StatusSuccess {
		t.Fatalf("after legitimate TransferComplete status = %s, want SUCCESS", j.Status)
	}
}

func TestIntegration_CPEMalformed(t *testing.T) {
	_, srv, _ := newTestGateway(t)
	cpe := &mockCPE{t: t, client: srv.Client(), url: srv.URL + "/cwmp"}
	cpe.post(periodicInform(t))
	if code, _ := cpe.post("<soap-env:Envelope><unclosed>"); code != 400 {
		t.Errorf("malformed XML: %d, want 400", code)
	}
	cpe.cookie = nil
	if code, _ := cpe.post(""); code != 200 && code != 204 {
		t.Errorf("session-less empty POST: %d, want 200 or 204", code)
	}
}

func TestIntegration_CPELoad(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("ACS_TEST_LOAD_DEVICES"))
	if n <= 0 {
		t.Skip("ACS_TEST_LOAD_DEVICES not set; skipping load mode")
	}
	h, srv, ctx := newTestGateway(t)
	start := time.Now()
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cpe := &mockCPE{t: t, client: srv.Client(), url: srv.URL + "/cwmp"}
			serial := fmt.Sprintf("LOAD%06d", i)
			code, _, err := cpe.tryPost(vendorInform(t, "Zyxel", "001349", "NR7101", serial))
			if err != nil {
				errs <- fmt.Errorf("device %d Inform transport error: %w", i, err)
				return
			}
			if code != 200 {
				errs <- fmt.Errorf("device %d Inform: %d", i, code)
				return
			}
			if _, _, err := cpe.tryPost(""); err != nil {
				errs <- fmt.Errorf("device %d session close transport error: %w", i, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	failed := 0
	for range errs {
		failed++
	}
	elapsed := time.Since(start)
	list, _ := h.devices.List(ctx, devices.ListParams{})
	t.Logf("load: %d devices, %d failed, %.1f sessions/s, %d registered", n, failed, float64(n)/elapsed.Seconds(), list.Total)
	if failed > 0 || list.Total != n {
		t.Errorf("load run: %d failures, %d/%d registered", failed, list.Total, n)
	}
}

// TestTryPostReturnsTransportErrors is a regression guard for the load
// harness's failure counting. post() calls t.Fatal, which from a worker
// goroutine runs runtime.Goexit() and kills the goroutine before it can
// record the failure -- which is why a run that lost 183 of 500 devices
// still reported "0 failed". tryPost must hand the error back instead.
func TestTryPostReturnsTransportErrors(t *testing.T) {
	// A closed listener's address: nothing is accepting connections.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL + "/cwmp"
	srv.Close()

	cpe := &mockCPE{t: t, client: &http.Client{Timeout: 2 * time.Second}, url: url}
	code, _, err := cpe.tryPost("")
	if err == nil {
		t.Fatalf("tryPost against a closed server returned err = nil (code %d), want a transport error", code)
	}
	if code != 0 {
		t.Errorf("tryPost returned code %d alongside an error, want 0", code)
	}
}

// A router that enrolled with the bootstrap credential never shows this
// handler a "0 BOOTSTRAP": the bootstrap guard took that Inform and handed
// the router its own credential. Its first Inform as itself is its first
// contact, and gets what a BOOTSTRAP gets: parameter discovery, once.
func TestIntegration_FirstContactWithItsOwnCredentialStartsDiscovery(t *testing.T) {
	dsn := os.Getenv("ACS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("ACS_TEST_POSTGRES_DSN not set — skipping DB-backed integration test")
	}
	ctx := context.Background()
	db, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	deviceRepo := devices.NewRepository(db)
	// As the bootstrap guard leaves it: registered, never informed.
	enrolled, err := deviceRepo.EnsureBootstrapRegistration(ctx,
		cwmp.DeviceID{Manufacturer: "Zyxel", OUI: "001349", ProductClass: "NR5103", SerialNumber: "S230Q12345678"}, devices.DataModelRootDevice2)
	if err != nil {
		t.Fatal(err)
	}
	if enrolled.LastInformAt != nil {
		t.Fatal("a device the bootstrap guard registered must not count as having informed")
	}
	const ownUser, ownPass = "dev-own-user", "dev-own-password"
	h := &handler{
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		auth: auth.DigestAuthenticator{Lookup: func(username string) (string, string, bool) {
			if username != ownUser {
				return "", "", false
			}
			return ownPass, enrolled.ID, true
		}},
		devices:       deviceRepo,
		sessions:      sessions.NewRepository(db),
		jobs:          jobs.NewRepository(db),
		params:        parameters.NewRepository(db),
		auditor:       observability.NewAuditor(db),
		metrics:       observability.NewMetrics("acs-test-first-contact"),
		policies:      policy.NewRepository(db),
		templates:     templates.NewRepository(db),
		ipLimiter:     ratelimit.New(1000, 1000, time.Minute),
		deviceLimiter: ratelimit.New(1000, 1000, time.Minute),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", h.handleCWMP)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	discoveries := func() int {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE device_id = $1 AND type = $2`, enrolled.ID, jobs.TypeParameterDiscovery).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	cpe := &mockCPE{t: t, client: srv.Client(), url: srv.URL + "/cwmp", user: ownUser, pass: ownPass}
	if code, body := cpe.post(periodicInform(t)); code != 200 || !strings.Contains(body, "InformResponse") {
		t.Fatalf("first Inform as itself → %d %s", code, body)
	}
	if got := discoveries(); got != 1 {
		t.Fatalf("parameter discoveries after the first contact = %d, want 1", got)
	}
	// Its next Inform is an ordinary one: nothing is queued again.
	again := &mockCPE{t: t, client: srv.Client(), url: srv.URL + "/cwmp", user: ownUser, pass: ownPass}
	if code, body := again.post(periodicInform(t)); code != 200 {
		t.Fatalf("second Inform → %d %s", code, body)
	}
	if got := discoveries(); got != 1 {
		t.Errorf("parameter discoveries after a second Inform = %d, want still 1", got)
	}
}

// A request the ACS cannot parse is logged by size and hash, never by its
// content: an Inform or a read reply carries full subscriber identifiers and
// can carry secrets (security review, batch 1).
func TestIntegration_MalformedBodyIsNotLogged(t *testing.T) {
	h, srv, _ := newTestGateway(t)
	var logs strings.Builder
	h.logger = slog.New(slog.NewTextHandler(&logs, nil))
	cpe := &mockCPE{t: t, client: srv.Client(), url: srv.URL + "/cwmp"}
	cpe.post(periodicInform(t))
	body := "<soap-env:Envelope><Value>655010000000011</Value><Value>hunter2-secret</Value><unclosed>"
	if code, _ := cpe.post(body); code != 400 {
		t.Fatalf("malformed XML: %d, want 400", code)
	}
	out := logs.String()
	if !strings.Contains(out, "malformed SOAP/XML") {
		t.Fatalf("the parse error was not logged: %s", out)
	}
	if strings.Contains(out, "655010000000011") || strings.Contains(out, "hunter2-secret") {
		t.Fatalf("the request body was logged: %s", out)
	}
	if !strings.Contains(out, "body_bytes=") || !strings.Contains(out, "body_sha256=") {
		t.Fatalf("the log lacks the size and hash: %s", out)
	}
}
