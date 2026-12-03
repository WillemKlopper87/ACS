package main

import (
	"net/http"
	"testing"
)

// A TMF688 event or TMF642 alarm is about a device or service of its own
// account (security review, batch 2): ISP A cannot attach one to ISP B's
// device, even though both call their account "1001", and cannot tell B's
// device from one that does not exist.
func TestTMFEventsAndAlarmsNameOnlyTheAccountsOwnDevices(t *testing.T) {
	e, tokA, _ := twoISPsSameAccount(t)
	ids := map[string]struct{ device, service string }{}
	for _, serial := range []string{"DEV-A", "DEV-B"} {
		var d, s string
		if err := e.db.QueryRowContext(e.ctx, `SELECT m.device_id::text, m.id::text FROM account_device_mappings m
			JOIN devices d ON d.id = m.device_id WHERE d.oui_serial = $1 AND m.unassigned_at IS NULL`, "001122-"+serial).Scan(&d, &s); err != nil {
			t.Fatal(err)
		}
		ids[serial] = struct{ device, service string }{d, s}
	}
	const missing = "6f1c9a52-3d0e-4b8a-9c41-2f6e8d7b0a13"
	n := 0
	event := func(device, service string) (int, string) {
		n++
		rec := e.call(t, e.via(e.h.createTMF688Event), http.MethodPost, "/tmf-api/eventManagement/v4/event", tokA,
			map[string]any{"sourceKey": "ev-" + string(rune('a'+n)), "accountId": "1001", "deviceId": device, "serviceId": service, "eventType": "TroubleTicketOpened"})
		return rec.Code, rec.Body.String()
	}
	alarm := func(device, service string) (int, string) {
		n++
		rec := e.call(t, e.via(e.h.createTMF642Alarm), http.MethodPost, "/tmf-api/alarmManagement/v4/alarm", tokA,
			map[string]any{"sourceKey": "al-" + string(rune('a'+n)), "accountId": "1001", "deviceId": device, "serviceId": service, "alarmType": "QualityOfServiceAlarm", "perceivedSeverity": "major"})
		return rec.Code, rec.Body.String()
	}
	for name, post := range map[string]func(string, string) (int, string){"event": event, "alarm": alarm} {
		_, foreign := post(ids["DEV-B"].device, "")
		for what, c := range map[string]struct{ device, service string }{
			"B's device":           {ids["DEV-B"].device, ""},
			"B's service":          {"", ids["DEV-B"].service},
			"A's device, B's svc":  {ids["DEV-A"].device, ids["DEV-B"].service},
			"a device not there":   {missing, ""},
			"a service not there":  {"", missing},
			"not an id":            {"not-a-uuid", ""},
			"a non-canonical uuid": {"{" + missing + "}", ""},
		} {
			code, body := post(c.device, c.service)
			if code != http.StatusBadRequest {
				t.Errorf("%s naming %s = %d %s, want 400", name, what, code, body)
			}
			if body != foreign {
				t.Errorf("%s naming %s answers %s, B's device %s: an existence oracle", name, what, body, foreign)
			}
		}
		for what, c := range map[string]struct{ device, service string }{
			"its device":            {ids["DEV-A"].device, ""},
			"its service":           {"", ids["DEV-A"].service},
			"its device and svc":    {ids["DEV-A"].device, ids["DEV-A"].service},
			"no device, no service": {"", ""},
		} {
			if code, body := post(c.device, c.service); code != http.StatusCreated {
				t.Errorf("%s naming %s = %d %s, want 201", name, what, code, body)
			}
		}
	}
	var leaked int
	if err := e.db.QueryRowContext(e.ctx, `SELECT (SELECT count(*) FROM tmf_events WHERE device_id = $1::uuid) + (SELECT count(*) FROM tmf_alarms WHERE device_id = $1::uuid)`, ids["DEV-B"].device).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("events and alarms on B's device = %d (%v), want 0", leaked, err)
	}
}
