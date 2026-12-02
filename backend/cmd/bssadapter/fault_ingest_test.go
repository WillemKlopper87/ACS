package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"acs/internal/alerting"
)

// A TMF688 caller may report an event that happened earlier, but not one
// dated in the future (security review, batch 1): fault ingestion would see
// such events as the newest for ever.
func TestTMF688RefusesFutureEventTimes(t *testing.T) {
	e, tokA, _ := twoISPsSameAccount(t)
	post := func(key string, at time.Time) int {
		rec := e.call(t, e.via(e.h.createTMF688Event), http.MethodPost, "/tmf-api/eventManagement/v4/event", tokA,
			map[string]any{"sourceKey": key, "accountId": "1001", "eventType": "TroubleTicketOpened", "eventTime": at.UTC().Format(time.RFC3339)})
		return rec.Code
	}
	if code := post("future", time.Now().Add(time.Hour)); code != http.StatusBadRequest {
		t.Fatalf("an event an hour in the future = %d, want 400", code)
	}
	if code := post("skew", time.Now().Add(time.Minute)); code/100 != 2 {
		t.Fatalf("an event a minute ahead (clock skew) = %d, want accepted", code)
	}
	if code := post("past", time.Now().Add(-24*time.Hour)); code/100 != 2 {
		t.Fatalf("an event from yesterday = %d, want accepted", code)
	}
}

// Faults are ingested in the order the ACS received them, page by page, so
// events dated in the future (stored before dates were checked) or a burst of
// events cannot keep a real CPE fault from becoming an incident.
func TestIngestTMFFaultsFollowsArrivalOrder(t *testing.T) {
	e := newSIMIncidentEnv(t, true)
	fault := func(key, code string, at time.Time) {
		t.Helper()
		payload, _ := json.Marshal(map[string]string{"protocol": "CWMP", "jobId": "job-" + key, "faultCode": code, "message": "fault " + code})
		if _, err := e.h.mappings.CreateEvent(e.ctx, key, e.acct, e.devA, "", "DeviceFault", payload, at); err != nil {
			t.Fatal(err)
		}
	}
	// A flood dated far in the future, more than one page of it.
	for i := range 60 {
		fault(fmt.Sprintf("flood-%d", i), "9002", time.Date(2099, 1, 1, 0, 0, i, 0, time.UTC))
	}
	// Then a real fault, dated now.
	fault("real-1", "9007", time.Now().UTC())

	e.h.ingestTMFFaults(e.ctx)

	var n int
	if err := e.db.QueryRowContext(e.ctx, `SELECT count(*) FROM alert_incidents WHERE device_id = $1 AND details->>'fault_code' = '9007'`, e.devA).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("incidents for the real fault = %d, want 1: it was crowded out", n)
	}
	// A fault already ingested is not ingested again on the next tick, so a
	// recovered incident is not reopened by an old event.
	if _, err := e.db.ExecContext(e.ctx, `UPDATE alert_incidents SET state = 'recovered' WHERE details->>'fault_code' = '9007'`); err != nil {
		t.Fatal(err)
	}
	e.h.ingestTMFFaults(e.ctx)
	var state string
	if err := e.db.QueryRowContext(e.ctx, `SELECT state FROM alert_incidents WHERE details->>'fault_code' = '9007'`).Scan(&state); err != nil || state != string(alerting.IncidentRecovered) {
		t.Fatalf("an already-ingested fault reopened its incident: state=%q err=%v", state, err)
	}
}
