// Webhooks (build plan §5.4 firm-up): an outbox pattern, the same shape
// as internal/jobs's durable queue — a subscription describes where to
// deliver which event types, a delivery is one queued attempt, and a
// worker (cmd/bssadapter/webhook_worker.go) drains PENDING deliveries
// with retry/backoff, HMAC-signed. Currently the only event type is
// JOB_COMPLETED, produced by polling bss_orders' underlying job status
// via the same ACSClient.GetJobStatus Workflow C already uses — this
// package owns delivery, not detecting completion.
package bss

import (
	"context"
	"crypto/cipher"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"acs/internal/accounts"
	"acs/internal/store"
)

var ErrSubscriptionNotFound = errors.New("webhook subscription not found")

// WebhookSubscription is a row of webhook_subscriptions. JSON tags matter
// here for the same reason as AccountDeviceMapping — the admin panel
// encodes this struct directly.
type WebhookSubscription struct {
	ID        string  `json:"id"`
	AccountID *string `json:"account_id"` // nil = fleet-wide
	// AccountKey is the registry key of the account ("" when fleet-wide).
	AccountKey string    `json:"-"`
	TargetURL  string    `json:"target_url"`
	Secret     string    `json:"secret"`
	EventTypes []string  `json:"event_types"`
	CreatedAt  time.Time `json:"created_at"`
}

// WebhookDelivery is a row of webhook_deliveries.
type WebhookDelivery struct {
	ID             string
	SubscriptionID string
	TargetURL      string
	Secret         string
	// PreviousSecret signs too while a secret rotation overlaps.
	PreviousSecret string
	// SecretError is set when the stored secret could not be opened.
	SecretError   string
	EventType     string
	Payload       json.RawMessage
	Status        string
	Attempts      int
	LastAttemptAt *time.Time
	CreatedAt     time.Time
}

type WebhookRepository struct {
	db *sql.DB
	// aead seals signing secrets at rest (webhook_secrets.go); nil when
	// no key is configured.
	aead cipher.AEAD
}

func NewWebhookRepository(db *sql.DB) *WebhookRepository {
	return &WebhookRepository{db: db}
}

func (r *WebhookRepository) CreateSubscription(ctx context.Context, accountID *string, targetURL, secret string, eventTypes []string) (*WebhookSubscription, error) {
	id := uuid.New().String()
	// A fleet-wide subscription names no account, by ID or by key.
	var accountKey *string
	if accountID != nil {
		key, err := accounts.Ensure(ctx, r.db, *accountID)
		if err != nil {
			return nil, err
		}
		accountKey = &key
	}
	stored, err := r.sealSecret(id, secret)
	if err != nil {
		return nil, fmt.Errorf("seal webhook secret: %w", err)
	}
	row := r.db.QueryRowContext(ctx, `
		INSERT INTO webhook_subscriptions (id, account_id, account_key, target_url, secret, event_types)
		VALUES ($1, $2, $6, $3, $4, $5)
		RETURNING id, account_id, account_key::text, target_url, secret, event_types, created_at`,
		id, accountID, targetURL, stored, store.StringArray(eventTypes), accountKey)
	sub, err := scanSubscription(row)
	if err != nil {
		return nil, err
	}
	sub.Secret = secret // the caller's own value, not the stored form
	return sub, nil
}

func (r *WebhookRepository) ListSubscriptions(ctx context.Context) ([]WebhookSubscription, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id, account_id, account_key::text, target_url, secret, event_types, created_at FROM webhook_subscriptions ORDER BY created_at ASC`)
	if err != nil {
		return nil, fmt.Errorf("list webhook subscriptions: %w", err)
	}
	defer rows.Close()

	var out []WebhookSubscription
	for rows.Next() {
		s, err := scanSubscription(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *s)
	}
	return out, rows.Err()
}

// ListSubscriptionsForAccount returns only subscriptions owned by one
// account. Fleet-wide subscriptions are intentionally excluded: an
// account-scoped BSS OAuth client must never discover another integration's
// fleet receiver through an account listing.
func (r *WebhookRepository) ListSubscriptionsForAccount(ctx context.Context, accountID string) ([]WebhookSubscription, error) {
	accountKey, err := accounts.Resolve(ctx, r.db, accountID)
	if err != nil {
		return nil, err
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT id, account_id, account_key::text, target_url, secret, event_types, created_at
		FROM webhook_subscriptions WHERE account_key = $1 ORDER BY created_at ASC`, accountKey)
	if err != nil {
		return nil, fmt.Errorf("list account webhook subscriptions: %w", err)
	}
	defer rows.Close()
	var out []WebhookSubscription
	for rows.Next() {
		s, err := scanSubscription(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *s)
	}
	return out, rows.Err()
}

// ListSubscriptionsForAccountKeys returns the subscriptions of the
// accounts with these registry keys. Like ListSubscriptionsForAccount it
// leaves out fleet-wide subscriptions, and it matches on the key, not the
// account ID, which two customers can share.
func (r *WebhookRepository) ListSubscriptionsForAccountKeys(ctx context.Context, keys []string) ([]WebhookSubscription, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT id, account_id, account_key::text, target_url, secret, event_types, created_at
		FROM webhook_subscriptions WHERE account_key = ANY($1::uuid[]) ORDER BY created_at ASC`, store.StringArray(keys))
	if err != nil {
		return nil, fmt.Errorf("list accounts' webhook subscriptions: %w", err)
	}
	defer rows.Close()
	var out []WebhookSubscription
	for rows.Next() {
		s, err := scanSubscription(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *s)
	}
	return out, rows.Err()
}

// SubscriptionByID returns a subscription for authorization before a
// destructive action. It deliberately returns ErrSubscriptionNotFound so the
// caller can make both missing and cross-account rows non-enumerable.
func (r *WebhookRepository) SubscriptionByID(ctx context.Context, id string) (*WebhookSubscription, error) {
	scoped, scope := scopeArgs(ctx)
	row := r.db.QueryRowContext(ctx, `
		SELECT id, account_id, account_key::text, target_url, secret, event_types, created_at
		FROM webhook_subscriptions WHERE id = $1 AND ($2 = false OR `+subscriptionOwner+` = $3)`, id, scoped, scope)
	s, err := scanSubscription(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSubscriptionNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get webhook subscription: %w", err)
	}
	return s, nil
}

func (r *WebhookRepository) DeleteSubscription(ctx context.Context, id string) error {
	res, err := r.db.ExecContext(ctx, `DELETE FROM webhook_subscriptions WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("delete webhook subscription: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrSubscriptionNotFound
	}
	return nil
}

// MatchingSubscriptions returns every subscription that should receive
// eventType for accountID — fleet-wide (account_id NULL) or scoped to
// this specific account, and only if eventType is in its event_types.
func (r *WebhookRepository) MatchingSubscriptions(ctx context.Context, accountID, eventType string) ([]WebhookSubscription, error) {
	accountKey, err := accounts.Resolve(ctx, r.db, accountID)
	if err != nil {
		return nil, err
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT id, account_id, account_key::text, target_url, secret, event_types, created_at
		FROM webhook_subscriptions
		WHERE (account_key IS NULL OR account_key = $1) AND $2 = ANY(event_types)`,
		accountKey, eventType)
	if err != nil {
		return nil, fmt.Errorf("match webhook subscriptions: %w", err)
	}
	defer rows.Close()

	var out []WebhookSubscription
	for rows.Next() {
		s, err := scanSubscription(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *s)
	}
	return out, rows.Err()
}

// EnqueueDelivery queues one delivery attempt row — PENDING, zero
// attempts, picked up by the delivery worker's next poll.
func (r *WebhookRepository) EnqueueDelivery(ctx context.Context, subscriptionID, eventType string, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal webhook payload: %w", err)
	}
	_, err = r.db.ExecContext(ctx, `
		INSERT INTO webhook_deliveries (id, subscription_id, event_type, payload)
		VALUES ($1, $2, $3, $4)`,
		uuid.New().String(), subscriptionID, eventType, body)
	if err != nil {
		return fmt.Errorf("enqueue webhook delivery: %w", err)
	}
	return nil
}

// DispatchTMFEvents fans out newly persisted TMF events to matching hubs.
// The ledger and delivery row are inserted in one statement, so polling is
// safe across bssadapter restarts and multiple adapter instances.
func (r *WebhookRepository) DispatchTMFEvents(ctx context.Context, since time.Time, limit int) (int, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	res, err := r.db.ExecContext(ctx, `
		WITH candidates AS (
			SELECT e.id, e.event_type, e.account_id, e.device_id, e.service_id,
			       e.event_time, e.source_key, e.payload, e.seq, e.customer_id, s.id AS subscription_id
			FROM tmf_events e
			JOIN webhook_subscriptions s
			  ON (s.account_key IS NULL OR s.account_key = e.account_key)
			 AND e.event_type = ANY(s.event_types)
			LEFT JOIN tmf_webhook_dispatches d
			  ON d.event_id = e.id AND d.subscription_id = s.id
			WHERE e.event_time >= $1 AND d.event_id IS NULL
			ORDER BY e.event_time ASC
			LIMIT $2
		), claimed AS (
			INSERT INTO tmf_webhook_dispatches (event_id, subscription_id)
			SELECT id, subscription_id FROM candidates
			ON CONFLICT DO NOTHING
			RETURNING event_id, subscription_id
		)
		INSERT INTO webhook_deliveries (id, subscription_id, event_type, payload)
		SELECT gen_random_uuid(), c.subscription_id, c.event_type,
		       -- The integration envelope (docs/integration/09-events.md), plus
		       -- the original TMF688 keys for subscribers that predate it.
		       jsonb_build_object('id', c.id, 'type', c.event_type,
		         'occurred_at', to_char(c.event_time AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),
		         'sequence', c.seq, 'customer_id', c.customer_id, 'account_id', c.account_id,
		         'device', CASE WHEN c.device_id IS NULL THEN NULL
		                   ELSE jsonb_build_object('id', c.device_id, 'oui_serial', (SELECT oui_serial FROM devices WHERE id = c.device_id)) END,
		         'data', c.payload,
		         'eventId', c.id, 'eventType', c.event_type,
		         'eventTime', c.event_time, 'sourceKey', c.source_key,
		         'accountId', c.account_id, 'deviceId', c.device_id,
		         'serviceId', c.service_id, 'event', c.payload)
		FROM candidates c JOIN claimed x ON x.event_id = c.id AND x.subscription_id = c.subscription_id`, since, limit)
	if err != nil {
		return 0, fmt.Errorf("dispatch TMF events: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// maxDeliveryAttempts caps retries before a delivery is left FAILED for
// good — same "don't retry forever" shape as diagnostics' max_attempts.
const maxDeliveryAttempts = 8

// DueDeliveries returns PENDING deliveries whose next retry is due —
// exponential backoff (2^attempts minutes, capped by maxDeliveryAttempts)
// so a target that's down doesn't get hammered every poll tick.
func (r *WebhookRepository) DueDeliveries(ctx context.Context, limit int) ([]WebhookDelivery, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT d.id, d.subscription_id, s.target_url, s.secret,
		       CASE WHEN s.previous_secret_expires_at > now() THEN COALESCE(s.previous_secret, '') ELSE '' END,
		       d.event_type, d.payload, d.status, d.attempts, d.last_attempt_at, d.created_at
		FROM webhook_deliveries d
		JOIN webhook_subscriptions s ON s.id = d.subscription_id
		WHERE d.status = 'PENDING'
		  AND d.attempts < $1
		  AND (d.last_attempt_at IS NULL OR d.last_attempt_at < now() - (power(2, d.attempts) || ' minutes')::interval)
		ORDER BY d.created_at ASC
		LIMIT $2`, maxDeliveryAttempts, limit)
	if err != nil {
		return nil, fmt.Errorf("list due webhook deliveries: %w", err)
	}
	defer rows.Close()

	var out []WebhookDelivery
	for rows.Next() {
		var d WebhookDelivery
		var lastAttempt sql.NullTime
		if err := rows.Scan(&d.ID, &d.SubscriptionID, &d.TargetURL, &d.Secret, &d.PreviousSecret, &d.EventType, &d.Payload, &d.Status, &d.Attempts, &lastAttempt, &d.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan webhook delivery: %w", err)
		}
		if lastAttempt.Valid {
			t := lastAttempt.Time
			d.LastAttemptAt = &t
		}
		// Opened here, to sign with. A secret that cannot be opened makes
		// the delivery unsignable: it is returned with SecretError set and
		// the worker records the attempt as failed.
		if d.Secret, err = r.openSecret(d.SubscriptionID, d.Secret); err != nil {
			d.SecretError = err.Error()
		}
		if d.PreviousSecret, err = r.openSecret(d.SubscriptionID, d.PreviousSecret); err != nil {
			d.PreviousSecret = ""
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (r *WebhookRepository) MarkDelivered(ctx context.Context, id string) error {
	_, err := r.db.ExecContext(ctx, `UPDATE webhook_deliveries SET status = 'DELIVERED', attempts = attempts + 1, last_attempt_at = now() WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("mark webhook delivery delivered: %w", err)
	}
	return nil
}

// MarkAttemptFailed records a failed delivery attempt — status stays
// PENDING (to retry) unless this attempt exhausted maxDeliveryAttempts,
// in which case it's left FAILED for an operator to investigate rather
// than retried forever.
func (r *WebhookRepository) MarkAttemptFailed(ctx context.Context, id, reason string) error {
	_, err := r.db.ExecContext(ctx, `
		UPDATE webhook_deliveries
		SET attempts = attempts + 1, last_attempt_at = now(), last_error = NULLIF($3, ''),
		    status = CASE WHEN attempts + 1 >= $2 THEN 'FAILED' ELSE 'PENDING' END
		WHERE id = $1`, id, maxDeliveryAttempts, reason)
	if err != nil {
		return fmt.Errorf("mark webhook delivery attempt failed: %w", err)
	}
	return nil
}

func scanSubscription(s scanner) (*WebhookSubscription, error) {
	var sub WebhookSubscription
	var accountID, accountKey sql.NullString
	var eventTypes store.StringArray
	if err := s.Scan(&sub.ID, &accountID, &accountKey, &sub.TargetURL, &sub.Secret, &eventTypes, &sub.CreatedAt); err != nil {
		return nil, fmt.Errorf("scan webhook subscription: %w", err)
	}
	if accountID.Valid {
		sub.AccountID = &accountID.String
	}
	sub.AccountKey = accountKey.String
	sub.EventTypes = []string(eventTypes)
	// A sealed secret is opened only to sign a delivery (DueDeliveries);
	// a listing never carries it.
	if strings.HasPrefix(sub.Secret, sealedPrefix) {
		sub.Secret = ""
	}
	return &sub, nil
}
