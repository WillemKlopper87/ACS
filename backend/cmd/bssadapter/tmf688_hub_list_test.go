package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"acs/internal/bss"
)

// Account IDs are unique per customer only: listing hubs must not show A
// the hub B registered for its own account of the same ID.
func TestTMF688HubListingIsPerCustomer(t *testing.T) {
	e, tokA, tokB := twoISPsSameAccount(t)
	e.h.webhooks = bss.NewWebhookRepository(e.db)
	secret := strings.Repeat("s", 32)
	for tok, cb := range map[string]string{tokA: "https://203.0.113.10/a", tokB: "https://203.0.113.11/b"} {
		rec := e.call(t, e.via(e.h.createTMF688Hub), http.MethodPost, "/tmf-api/eventManagement/v4/hub", tok,
			map[string]any{"callback": cb, "secret": secret, "accountId": "1001", "eventTypes": []string{"JOB_COMPLETED"}})
		if rec.Code != http.StatusCreated {
			t.Fatalf("hub %s = %d %s", cb, rec.Code, rec.Body)
		}
	}
	for tok, want := range map[string]string{tokA: "https://203.0.113.10/a", tokB: "https://203.0.113.11/b"} {
		rec := e.call(t, e.via(e.h.listTMF688Hubs), http.MethodGet, "/tmf-api/eventManagement/v4/hub", tok, nil)
		var hubs []map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &hubs); rec.Code != http.StatusOK || err != nil {
			t.Fatalf("list hubs = %d %s", rec.Code, rec.Body)
		}
		if len(hubs) != 1 || hubs[0]["callback"] != want {
			t.Fatalf("hubs listed = %v, want only %s", hubs, want)
		}
	}
	// A legacy client that only lists "1001" cannot tell which customer's
	// 1001 it means, so it sees neither ISP's hub.
	listed, err := signListedToken("")
	if err != nil {
		t.Fatal(err)
	}
	rec := e.call(t, e.via(e.h.listTMF688Hubs), http.MethodGet, "/tmf-api/eventManagement/v4/hub", listed, nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "203.0.113.") {
		t.Fatalf("account-listed client lists hubs = %d %s, want none", rec.Code, rec.Body)
	}
}
