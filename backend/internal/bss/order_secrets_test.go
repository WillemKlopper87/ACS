package bss

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

const testPassphrase = "correct-horse-battery-staple"

func wifiWrites() []ParameterWrite {
	return []ParameterWrite{
		{Name: "Device.WiFi.SSID.1.SSID", Value: "Oak", Type: "string"},
		{Name: "Device.WiFi.AccessPoint.1.Security.KeyPassphrase", Value: testPassphrase, Type: "string"},
		{Name: "InternetGatewayDevice.LANDevice.1.WLANConfiguration.1.PreSharedKey.1.PreSharedKey", Value: testPassphrase, Type: "string"},
	}
}

func storedParameters(t *testing.T, r *Repository, externalOrderID string) string {
	t.Helper()
	var raw string
	if err := r.db.QueryRow(`SELECT parameters::text FROM bss_orders WHERE external_order_id = $1`, externalOrderID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	return raw
}

// An order's Wi-Fi passphrase is kept only while the order may still be
// sent (security review, batch 2): a PENDING_DISPATCH order is retried from
// its stored writes, so it keeps them; once dispatched or dead-lettered the
// secret values are gone and the other writes stay as they were.
func TestOrderSecretsAreDroppedOnceTheOrderIsSent(t *testing.T) {
	ctx, r := newMappingTestRepo(t)
	seedDevice(t, ctx, r, orderDeviceID, "S-ORDER")
	for _, id := range []string{"ord-sent", "ord-dead", "ord-retry"} {
		if _, err := r.InsertPending(ctx, id, "acct-1", "MODIFY_WIFI", orderDeviceID, wifiWrites(), ""); err != nil {
			t.Fatal(err)
		}
	}

	// A failed attempt leaves the order to be retried: the retry needs the
	// passphrase.
	if err := r.MarkDispatchFailed(ctx, testOrderID(t, r, "ord-retry"), "acs unavailable"); err != nil {
		t.Fatal(err)
	}
	pending, err := r.FindOrder(ctx, "ord-retry")
	if err != nil || pending.Status != OrderStatusPendingDispatch {
		t.Fatalf("order after one failure = %+v (%v)", pending, err)
	}
	if pending.Parameters[1].Value != testPassphrase {
		t.Fatalf("a pending order lost the passphrase its retry needs: %+v", pending.Parameters)
	}

	if err := r.MarkDispatched(ctx, testOrderID(t, r, "ord-sent"), "ck-1"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxDispatchAttempts; i++ {
		if err := r.MarkDispatchFailed(ctx, testOrderID(t, r, "ord-dead"), "acs unavailable"); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"ord-sent", "ord-dead"} {
		if raw := storedParameters(t, r, id); strings.Contains(raw, testPassphrase) {
			t.Fatalf("%s keeps the passphrase: %s", id, raw)
		}
		o, err := r.FindOrder(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		want := wifiWrites()
		want[1].Value, want[2].Value = SecretValueRedacted, SecretValueRedacted
		got, _ := json.Marshal(o.Parameters)
		if exp, _ := json.Marshal(want); string(got) != string(exp) {
			t.Fatalf("%s parameters = %s, want %s", id, got, exp)
		}
	}
}

// The fingerprint of an order request is keyed (security review, batch 2):
// an unsalted SHA-256 over a request carrying a passphrase can be guessed
// offline from a database copy. Orders stored with the earlier digest still
// recognise their retries.
func TestOrderRequestDigestIsKeyed(t *testing.T) {
	ctx, r := newMappingTestRepo(t)
	r = r.WithRequestDigestKey([]byte("digest-test-key-0123456789abcdef"))
	seedDevice(t, ctx, r, orderDeviceID, "S-ORDER")
	request := []any{"order", "MODIFY_WIFI", "gateway", "", map[string]string{"wifi_password": testPassphrase}}
	changed := []any{"order", "MODIFY_WIFI", "gateway", "", map[string]string{"wifi_password": "another-passphrase"}}

	digest := r.RequestDigest(request...)
	if _, err := r.InsertPending(ctx, "ord-keyed", "acct-1", "MODIFY_WIFI", orderDeviceID, nil, digest); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := r.db.QueryRow(`SELECT request_hash FROM bss_orders WHERE external_order_id = 'ord-keyed'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == legacyRequestDigest(request...) || strings.Contains(stored, strings.TrimPrefix(legacyRequestDigest(request...), "v1:")) {
		t.Fatalf("stored digest %q is the unkeyed SHA-256 of the request", stored)
	}
	canonical, _ := json.Marshal(request)
	sum := sha256.Sum256(canonical)
	if strings.Contains(stored, hex.EncodeToString(sum[:])) {
		t.Fatalf("stored digest %q contains the unkeyed SHA-256 of the request", stored)
	}
	id := testOrderID(t, r, "ord-keyed")
	if err := r.SameRequest(ctx, id, r.RequestDigest(request...)); err != nil {
		t.Fatalf("identical retry = %v, want same request", err)
	}
	if err := r.SameRequest(ctx, id, r.RequestDigest(changed...)); !errors.Is(err, ErrOrderRequestChanged) {
		t.Fatalf("changed request = %v, want ErrOrderRequestChanged", err)
	}
	// Under another key the stored digest cannot be compared: like an order
	// with no digest, the order ID answers with the original.
	other := r.WithRequestDigestKey([]byte("another-digest-key-0123456789abc"))
	if err := other.SameRequest(ctx, id, other.RequestDigest(changed...)); err != nil {
		t.Fatalf("digest under a rotated key = %v, want not compared", err)
	}

	// An order stored with the earlier unkeyed digest.
	if _, err := r.InsertPending(ctx, "ord-v1", "acct-1", "MODIFY_WIFI", orderDeviceID, nil, legacyRequestDigest(request...)); err != nil {
		t.Fatal(err)
	}
	old := testOrderID(t, r, "ord-v1")
	if err := r.SameRequest(ctx, old, r.RequestDigest(request...)); err != nil {
		t.Fatalf("retry of a v1-digest order = %v, want same request", err)
	}
	if err := r.SameRequest(ctx, old, r.RequestDigest(changed...)); !errors.Is(err, ErrOrderRequestChanged) {
		t.Fatalf("changed request against a v1-digest order = %v, want ErrOrderRequestChanged", err)
	}
}

// Migration 0109 scrubs orders that ended before secrets were dropped, and
// leaves the pending ones (still to be sent) alone.
func TestMigrationScrubsEndedOrdersSecrets(t *testing.T) {
	ctx, r := newMappingTestRepo(t)
	seedDevice(t, ctx, r, orderDeviceID, "S-ORDER")
	writes := append(wifiWrites(), ParameterWrite{Name: "Device.X_VENDOR.AdminPassword", Value: testPassphrase, Type: "string"},
		ParameterWrite{Name: "Device.X_VENDOR.ClientSecret", Value: testPassphrase, Type: "string"})
	for _, id := range []string{"old-sent", "old-dead", "old-pending"} {
		if _, err := r.InsertPending(ctx, id, "acct-1", "MODIFY_WIFI", orderDeviceID, writes, ""); err != nil {
			t.Fatal(err)
		}
	}
	// As the rows were before this change: ended, passphrase kept.
	if _, err := r.db.ExecContext(ctx, `UPDATE bss_orders SET status = CASE external_order_id WHEN 'old-sent' THEN 'DISPATCHED' ELSE 'DEAD_LETTERED' END WHERE external_order_id IN ('old-sent', 'old-dead')`); err != nil {
		t.Fatal(err)
	}
	sql, err := os.ReadFile("../store/migrations/0109_bss_orders_scrub_secrets.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.ExecContext(ctx, string(sql)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"old-sent", "old-dead"} {
		if raw := storedParameters(t, r, id); strings.Contains(raw, testPassphrase) || !strings.Contains(raw, `"Oak"`) {
			t.Fatalf("%s after the migration: %s", id, raw)
		}
	}
	if raw := storedParameters(t, r, "old-pending"); strings.Count(raw, testPassphrase) != 4 {
		t.Fatalf("a pending order lost the writes it is still to send: %s", raw)
	}
}
