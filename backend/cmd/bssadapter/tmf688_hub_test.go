package main

import (
	"net/http"
	"strings"
	"testing"

	"acs/internal/bss"
)

// The TMF688 hub creates the same webhook subscription /bss/v1/webhooks
// does, so it applies the same save-time checks (security review, batch 2):
// https in production, a real signing secret, a host the policy allows.
func TestTMF688HubChecksTheWebhookTarget(t *testing.T) {
	e := newBindingEnv(t)
	e.h.webhooks = bss.NewWebhookRepository(e.db)
	e.h.requireHTTPSWebhooks = true // the production profile
	tokA := bindingToken(t, e.custA, false)
	good := strings.Repeat("s", 32)
	hub := func(callback, secret, account string) int {
		rec := e.call(t, e.via(e.h.createTMF688Hub), http.MethodPost, "/tmf-api/eventManagement/v4/hub", tokA,
			map[string]any{"callback": callback, "secret": secret, "accountId": account, "eventTypes": []string{"JOB_COMPLETED"}})
		return rec.Code
	}
	for name, c := range map[string]struct{ callback, secret, account string }{
		"plain http":          {"http://203.0.113.10/hook", good, "A.1"},
		"one-character key":   {"https://203.0.113.10/hook", "x", "A.1"},
		"not a URL":           {"https://[::1", good, "A.1"},
		"loopback host":       {"https://127.0.0.1/hook", good, "A.1"},
		"metadata service":    {"https://169.254.169.254/hook", good, "A.1"},
		"control byte in id":  {"https://203.0.113.10/hook", good, "A.\x01"},
		"over-long accountId": {"https://203.0.113.10/hook", good, strings.Repeat("a", maxIdentifierBytes+1)},
	} {
		if code := hub(c.callback, c.secret, c.account); code != http.StatusBadRequest {
			t.Errorf("%s: hub = %d, want 400", name, code)
		}
	}
	var n int
	if err := e.db.QueryRowContext(e.ctx, `SELECT count(*) FROM webhook_subscriptions`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("subscriptions after refused hubs = %d (%v), want 0", n, err)
	}
	if code := hub("https://203.0.113.10/hook", good, "A.1"); code != http.StatusCreated {
		t.Fatalf("a valid hub = %d, want 201", code)
	}
}
