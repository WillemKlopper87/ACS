package credentials

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// EnsurePendingCWMPDigest mints a new pending CPE->ACS Digest credential for
// a device and revokes any earlier pending one. The device row is locked for
// the transaction so concurrent bootstrap Informs cannot create multiple live
// pending identities for the same device.
//
// It never hands out an existing pending credential: the bootstrap credential
// is shared by every unprovisioned router, so whoever holds it can send a
// bootstrap Inform for a serial that is mid-graduation. Re-serving the pending
// secret would give them the real router's credential. A device that retries
// bootstrap simply gets the new one. replaced reports that an earlier
// pending credential was revoked, so the caller can make that visible: it is
// normal for a device retrying bootstrap, and also what a bootstrap holder
// racing a real device mid-graduation looks like.
//
// The credential remains PENDING until cmd/acs receives a later Inform that
// authenticates with it and whose OUI/ProductClass/Serial resolves to this same
// DeviceID. Merely proving the HTTP Digest secret is intentionally insufficient
// to activate it.
func (r *Repository) EnsurePendingCWMPDigest(ctx context.Context, deviceID string) (cred *Credential, replaced bool, err error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, fmt.Errorf("begin ensure pending CWMP credential tx: %w", err)
	}
	defer tx.Rollback()

	// Serialize bootstrap graduation per device using the row the credential's
	// foreign key already depends on. This is narrower than a table lock and
	// also proves the target device still exists before creating a secret.
	var lockedDeviceID string
	if err := tx.QueryRowContext(ctx, `SELECT id::text FROM devices WHERE id = $1 FOR UPDATE`, deviceID).Scan(&lockedDeviceID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, ErrNotFound
		}
		return nil, false, fmt.Errorf("lock bootstrap device: %w", err)
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE device_credentials SET status = $3, revoked_at = now()
		WHERE device_id = $1 AND credential_type = $2 AND status = $4`,
		deviceID, TypeCWMPDigest, StatusRevoked, StatusPending)
	if err != nil {
		return nil, false, fmt.Errorf("revoke earlier pending CWMP credential: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		replaced = true
	}

	username, password, err := GenerateUsernamePasswordForType(TypeCWMPDigest)
	if err != nil {
		return nil, false, err
	}
	encryptedPassword, err := r.encrypt(password)
	if err != nil {
		return nil, false, err
	}

	var nextVersion int
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(version), 0) + 1 FROM device_credentials
		WHERE device_id = $1 AND credential_type = $2`, deviceID, TypeCWMPDigest).Scan(&nextVersion); err != nil {
		return nil, false, fmt.Errorf("compute next CWMP Digest credential version: %w", err)
	}

	id := uuid.New().String()
	commandKey := bootstrapCommandKey(id)
	row := tx.QueryRowContext(ctx, `
		INSERT INTO device_credentials (id, device_id, credential_type, version, username, password, command_key)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING `+credColumns,
		id, deviceID, TypeCWMPDigest, nextVersion, username, encryptedPassword, commandKey)
	cred, err = r.scanCredential(row)
	if err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("commit pending CWMP credential tx: %w", err)
	}
	return cred, replaced, nil
}

// bootstrapCommandKey derives the credential-install ParameterKey from the
// credential ID. TR-069 limits ParameterKey to string(32) and strict CPEs
// (Nokia FastMile/Beacon) fault 9003 on longer keys, so this is
// "bootstrap-" + 22 hex digits of the UUID: exactly 32 characters.
func bootstrapCommandKey(id string) string {
	return "bootstrap-" + strings.ReplaceAll(id, "-", "")[:22]
}
