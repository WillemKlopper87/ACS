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
	// Let every event settle (ingestion only reads rows a little old).
	if _, err := e.db.ExecContext(e.ctx, `UPDATE tmf_events SET received_at = received_at - interval '1 minute'`); err != nil {
		t.Fatal(err)
	}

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

// received_at is set when the inserting transaction starts, so a row can
// become visible after a row with a later received_at. Ingestion only reads
// rows older than a settle window, so the cursor never passes a row that
// has not committed yet.
func TestIngestTMFFaultsWaitsForLateCommits(t *testing.T) {
	e := newSIMIncidentEnv(t, true)
	fault := func(key, code string, receivedAgo time.Duration) {
		t.Helper()
		payload, _ := json.Marshal(map[string]string{"protocol": "CWMP", "jobId": "job-" + key, "faultCode": code, "message": "fault " + code})
		ev, err := e.h.mappings.CreateEvent(e.ctx, key, e.acct, e.devA, "", "DeviceFault", payload, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.db.ExecContext(e.ctx, `UPDATE tmf_events SET received_at = now() - $2::interval WHERE id = $1`, ev.ID, fmt.Sprintf("%d milliseconds", receivedAgo.Milliseconds())); err != nil {
			t.Fatal(err)
		}
	}
	count := func(code string) int {
		t.Helper()
		var n int
		if err := e.db.QueryRowContext(e.ctx, `SELECT count(*) FROM alert_incidents WHERE details->>'fault_code' = $1`, code).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// B committed first, received 2s ago.
	fault("late-b", "9002", 2*time.Second)
	e.h.ingestTMFFaults(e.ctx)
	// A commits only now, but its transaction started earlier: 3s ago.
	fault("late-a", "9007", 3*time.Second)
	// Both settle.
	if _, err := e.db.ExecContext(e.ctx, `UPDATE tmf_events SET received_at = received_at - interval '1 minute' WHERE source_key IN ('late-a','late-b')`); err != nil {
		t.Fatal(err)
	}
	e.h.ingestTMFFaults(e.ctx)
	if count("9002") != 1 || count("9007") != 1 {
		t.Fatalf("incidents: 9002=%d 9007=%d, want 1 each (the late commit was skipped)", count("9002"), count("9007"))
	}
}

// A fault that fails to ingest for a passing reason (a database error) is
// retried on the next tick rather than skipped; one that keeps failing is
// given up after a few tries so it cannot stop every later fault.
func TestIngestTMFFaultsRetriesThenGivesUp(t *testing.T) {
	e := newSIMIncidentEnv(t, true)
	t.Cleanup(func() {
		_, _ = e.db.ExecContext(e.ctx, `DROP TRIGGER IF EXISTS fail_incidents ON alert_incidents; DROP FUNCTION IF EXISTS fail_incidents()`)
	})
	fault := func(key, code string) {
		t.Helper()
		payload, _ := json.Marshal(map[string]string{"protocol": "CWMP", "jobId": "job-" + key, "faultCode": code, "message": "fault " + code})
		ev, err := e.h.mappings.CreateEvent(e.ctx, key, e.acct, e.devA, "", "DeviceFault", payload, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.db.ExecContext(e.ctx, `UPDATE tmf_events SET received_at = now() - interval '1 minute' WHERE id = $1`, ev.ID); err != nil {
			t.Fatal(err)
		}
	}
	count := func(code string) int {
		t.Helper()
		var n int
		if err := e.db.QueryRowContext(e.ctx, `SELECT count(*) FROM alert_incidents WHERE details->>'fault_code' = $1`, code).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	breakIncidents := func(code string) {
		t.Helper()
		if _, err := e.db.ExecContext(e.ctx, fmt.Sprintf(`CREATE OR REPLACE FUNCTION fail_incidents() RETURNS trigger AS $f$
			BEGIN IF NEW.details->>'fault_code' = '%s' THEN RAISE EXCEPTION 'injected'; END IF; RETURN NEW; END $f$ LANGUAGE plpgsql;
			DROP TRIGGER IF EXISTS fail_incidents ON alert_incidents;
			CREATE TRIGGER fail_incidents BEFORE INSERT ON alert_incidents FOR EACH ROW EXECUTE FUNCTION fail_incidents()`, code)); err != nil {
			t.Fatal(err)
		}
	}

	fault("retry-1", "9007")
	breakIncidents("9007")
	e.h.ingestTMFFaults(e.ctx)
	if _, err := e.db.ExecContext(e.ctx, `DROP TRIGGER fail_incidents ON alert_incidents`); err != nil {
		t.Fatal(err)
	}
	e.h.ingestTMFFaults(e.ctx)
	if count("9007") != 1 {
		t.Fatalf("incidents for a fault that failed once = %d, want 1 (it was skipped, not retried)", count("9007"))
	}

	// A fault that never ingests must not hold back the next one.
	fault("poison", "9001")
	fault("after-poison", "9003")
	breakIncidents("9001")
	for range maxFaultIngestAttempts + 1 {
		e.h.ingestTMFFaults(e.ctx)
	}
	if count("9003") != 1 {
		t.Fatalf("incidents for the fault after a failing one = %d, want 1", count("9003"))
	}
}
