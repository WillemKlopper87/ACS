package credentials_test

import (
	"context"
	"errors"
	"os"
	"testing"

	"acs/internal/credentials"
	"acs/internal/cwmp"
	"acs/internal/devices"
	"acs/internal/store"
)

// Whoever holds the shared bootstrap credential can send a bootstrap Inform
// for any serial that is not yet established. If a PENDING credential for that
// serial already exists (the real router is mid-graduation), it must not be
// handed out again: each bootstrap Inform gets a fresh secret and the earlier
// one stops working (security review, batch 1, finding 2).
func TestBootstrapRotatesInsteadOfReservingPendingCredential(t *testing.T) {
	dsn := os.Getenv("ACS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("ACS_TEST_POSTGRES_DSN not set — skipping DB-backed integration test")
	}
	ctx := context.Background()
	db, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.ExecContext(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}

	device, err := devices.NewRepository(db).EnsureBootstrapRegistration(ctx,
		cwmp.DeviceID{Manufacturer: "Test", OUI: "001122", ProductClass: "R1", SerialNumber: "ROTATE-1"}, devices.DataModelRootDevice2)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := credentials.NewRepository(db, "")
	if err != nil {
		t.Fatal(err)
	}

	first, replaced, err := repo.EnsurePendingCWMPDigest(ctx, device.ID)
	if err != nil {
		t.Fatal(err)
	}
	if replaced {
		t.Fatal("the first pending credential reported replacing one")
	}
	second, replaced, err := repo.EnsurePendingCWMPDigest(ctx, device.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !replaced {
		t.Fatal("rotating a pending credential did not report the replacement")
	}
	if second.ID == first.ID || second.Password == first.Password {
		t.Fatal("a second bootstrap Inform was handed the same PENDING credential")
	}
	if second.Status != credentials.StatusPending {
		t.Fatalf("new credential status = %q, want PENDING", second.Status)
	}
	old, err := repo.ByID(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if old.Status != credentials.StatusRevoked {
		t.Fatalf("earlier PENDING credential status = %q, want REVOKED", old.Status)
	}
	// A device authenticating with the revoked credential just as it was
	// revoked must not bring it back: Activate only promotes PENDING.
	if _, err := repo.Activate(ctx, first.ID); !errors.Is(err, credentials.ErrNotPending) {
		t.Fatalf("Activate(revoked) err = %v, want ErrNotPending", err)
	}
	if old, _ := repo.ByID(ctx, first.ID); old.Status != credentials.StatusRevoked {
		t.Fatalf("revoked credential status after Activate = %q, want REVOKED", old.Status)
	}
}
