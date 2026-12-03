package bss

import (
	"acs/internal/accounts"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

type AlarmRecord struct {
	ID, SourceKey, AccountID, DeviceID, ServiceID, AlarmType, Severity, State, ProbableCause, SpecificProblem string
	RaisedAt                                                                                                  time.Time
	ClearedAt                                                                                                 *time.Time
	Details                                                                                                   json.RawMessage
}
type EventRecord struct {
	ID, SourceKey, AccountID, DeviceID, ServiceID, EventType string
	EventTime                                                time.Time
	Payload                                                  json.RawMessage
	// CustomerID and Seq are assigned on insert (migration 0090): the ACS
	// customer the event belongs to and its per-customer sequence number.
	CustomerID string
	Seq        int64
	// ReceivedAt is when the ACS stored the event (server time), unlike
	// EventTime, which the sender chooses.
	ReceivedAt time.Time
}
type ServiceProblemRecord struct {
	ID, ExternalID, AccountID, ServiceID, Status, Priority, ProblemType, Description string
	RelatedAlarmID                                                                   string
	CreatedAt                                                                        time.Time
	ResolvedAt                                                                       *time.Time
	Resolution                                                                       string
	RelatedEventIDs, AffectedResourceIDs                                             []string
	Impact, Severity, RootCause                                                      string
	ResolutionDate                                                                   *time.Time
}

// SubjectMappedToAccount reports whether deviceID and serviceID, each of
// which may be empty, name what an event or alarm reported for accountID
// may be about: a device currently mapped to that account (as the caller
// resolves the ID), and a service (a mapping ID) that is one of the
// account's current mappings, of that device when both are given. With no
// account (a global client) they must name an existing device and
// mapping. A malformed ID is simply not mapped, so the caller can answer
// "not yours" and "does not exist" alike.
func (r *Repository) SubjectMappedToAccount(ctx context.Context, accountID, deviceID, serviceID string) (bool, error) {
	if deviceID == "" && serviceID == "" {
		return true, nil
	}
	for _, id := range []string{deviceID, serviceID} {
		if _, err := uuid.Parse(id); id != "" && (err != nil || len(id) != 36) {
			return false, nil
		}
	}
	var ok bool
	if strings.TrimSpace(accountID) == "" {
		err := r.db.QueryRowContext(ctx, `SELECT
			($1 = '' OR EXISTS (SELECT 1 FROM devices WHERE id = NULLIF($1, '')::uuid)) AND
			($2 = '' OR EXISTS (SELECT 1 FROM account_device_mappings WHERE id = NULLIF($2, '')::uuid AND ($1 = '' OR device_id = NULLIF($1, '')::uuid)))`,
			deviceID, serviceID).Scan(&ok)
		if err != nil {
			return false, fmt.Errorf("check event subject: %w", err)
		}
		return ok, nil
	}
	accountKey, err := accounts.Resolve(ctx, r.db, accountID)
	if err != nil {
		return false, err
	}
	if accountKey == accounts.None {
		return false, nil
	}
	err = r.db.QueryRowContext(ctx, `SELECT
		($2 = '' OR EXISTS (SELECT 1 FROM account_device_mappings WHERE account_key = $1::uuid AND device_id = NULLIF($2, '')::uuid AND unassigned_at IS NULL)) AND
		($3 = '' OR EXISTS (SELECT 1 FROM account_device_mappings WHERE account_key = $1::uuid AND id = NULLIF($3, '')::uuid AND unassigned_at IS NULL AND ($2 = '' OR device_id = NULLIF($2, '')::uuid)))`,
		accountKey, deviceID, serviceID).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("check event subject: %w", err)
	}
	return ok, nil
}

func (r *Repository) CreateEvent(ctx context.Context, sourceKey, accountID, deviceID, serviceID, eventType string, payload json.RawMessage, at time.Time) (*EventRecord, error) {
	accountKey, err := r.accountKeyForWrite(ctx, accountID, deviceID)
	if err != nil {
		return nil, err
	}
	id := uuid.New().String()
	var e EventRecord
	err = r.db.QueryRowContext(ctx, `INSERT INTO tmf_events (id,source_key,account_id,account_key,device_id,service_id,event_type,event_time,payload) VALUES ($1,$2,NULLIF($3,''),NULLIF($9,'')::uuid,NULLIF($4,'')::uuid,NULLIF($5,'')::uuid,$6,$7,$8) ON CONFLICT ((COALESCE(customer_id::text,'')), source_key) DO NOTHING RETURNING id,source_key,COALESCE(account_id,''),COALESCE(device_id::text,''),COALESCE(service_id::text,''),event_type,event_time,payload,COALESCE(customer_id::text,''),seq`, id, sourceKey, accountID, deviceID, serviceID, eventType, at, payload, accountKey).Scan(&e.ID, &e.SourceKey, &e.AccountID, &e.DeviceID, &e.ServiceID, &e.EventType, &e.EventTime, &e.Payload, &e.CustomerID, &e.Seq)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("create TMF event: %w", err)
	}
	return &e, nil
}

func (r *Repository) CreateAlarm(ctx context.Context, sourceKey, accountID, deviceID, serviceID, alarmType, severity, cause, problem string, details json.RawMessage) (*AlarmRecord, error) {
	accountKey, err := r.accountKeyForWrite(ctx, accountID, deviceID)
	if err != nil {
		return nil, err
	}
	id := uuid.New().String()
	var a AlarmRecord
	err = r.db.QueryRowContext(ctx, `INSERT INTO tmf_alarms (id,source_key,account_id,account_key,device_id,service_id,alarm_type,perceived_severity,probable_cause,specific_problem,details) VALUES ($1,$2,NULLIF($3,''),NULLIF($11,'')::uuid,NULLIF($4,'')::uuid,NULLIF($5,'')::uuid,$6,$7,$8,$9,$10) ON CONFLICT ((COALESCE(account_key::text,'')), source_key) DO NOTHING RETURNING id,source_key,COALESCE(account_id,''),COALESCE(device_id::text,''),COALESCE(service_id::text,''),alarm_type,perceived_severity,state,COALESCE(probable_cause,''),COALESCE(specific_problem,''),raised_at,cleared_at,details`, id, sourceKey, accountID, deviceID, serviceID, alarmType, severity, cause, problem, details, accountKey).Scan(&a.ID, &a.SourceKey, &a.AccountID, &a.DeviceID, &a.ServiceID, &a.AlarmType, &a.Severity, &a.State, &a.ProbableCause, &a.SpecificProblem, &a.RaisedAt, &a.ClearedAt, &a.Details)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("create TMF alarm: %w", err)
	}
	return &a, nil
}

func (r *Repository) FindEvent(ctx context.Context, id string) (*EventRecord, error) {
	return r.findEvent(ctx, id, "")
}
func (r *Repository) FindEventForAccount(ctx context.Context, id, accountID string) (*EventRecord, error) {
	return r.findEvent(ctx, id, accountID)
}
func (r *Repository) findEvent(ctx context.Context, id, accountID string) (*EventRecord, error) {
	scoped, scope := scopeArgs(ctx)
	accountKey, err := r.accountFilter(ctx, accountID)
	if err != nil {
		return nil, err
	}
	var e EventRecord
	err = r.db.QueryRowContext(ctx, `SELECT id,source_key,COALESCE(account_id,''),COALESCE(device_id::text,''),COALESCE(service_id::text,''),event_type,event_time,payload FROM tmf_events WHERE (id::text=$1 OR source_key=$1) AND ($2='' OR account_key=NULLIF($2,'')::uuid) AND ($3=false OR COALESCE(customer_id::text,'')=$4) ORDER BY (id::text=$1) DESC LIMIT 1`, id, accountKey, scoped, scope).Scan(&e.ID, &e.SourceKey, &e.AccountID, &e.DeviceID, &e.ServiceID, &e.EventType, &e.EventTime, &e.Payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find TMF event: %w", err)
	}
	return &e, nil
}

func (r *Repository) FindAlarm(ctx context.Context, id string) (*AlarmRecord, error) {
	return r.findAlarm(ctx, id, "")
}
func (r *Repository) FindAlarmForAccount(ctx context.Context, id, accountID string) (*AlarmRecord, error) {
	return r.findAlarm(ctx, id, accountID)
}
func (r *Repository) findAlarm(ctx context.Context, id, accountID string) (*AlarmRecord, error) {
	scoped, scope := scopeArgs(ctx)
	accountKey, err := r.accountFilter(ctx, accountID)
	if err != nil {
		return nil, err
	}
	var a AlarmRecord
	err = r.db.QueryRowContext(ctx, `SELECT id,source_key,COALESCE(account_id,''),COALESCE(device_id::text,''),COALESCE(service_id::text,''),alarm_type,perceived_severity,state,COALESCE(probable_cause,''),COALESCE(specific_problem,''),raised_at,cleared_at,details FROM tmf_alarms WHERE (id::text=$1 OR source_key=$1) AND ($2='' OR account_key=NULLIF($2,'')::uuid) AND ($3=false OR `+alarmOwner+`=$4) ORDER BY (id::text=$1) DESC LIMIT 1`, id, accountKey, scoped, scope).Scan(&a.ID, &a.SourceKey, &a.AccountID, &a.DeviceID, &a.ServiceID, &a.AlarmType, &a.Severity, &a.State, &a.ProbableCause, &a.SpecificProblem, &a.RaisedAt, &a.ClearedAt, &a.Details)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find TMF alarm: %w", err)
	}
	return &a, nil
}

func (r *Repository) ListEvents(ctx context.Context, accountID string, limit int) ([]EventRecord, error) {
	accountKey, err := r.accountFilter(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := r.db.QueryContext(ctx, `SELECT id,source_key,COALESCE(account_id,''),COALESCE(device_id::text,''),COALESCE(service_id::text,''),event_type,event_time,payload FROM tmf_events WHERE ($1='' OR account_key=NULLIF($1,'')::uuid) ORDER BY event_time DESC LIMIT $2`, accountKey, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EventRecord
	for rows.Next() {
		var e EventRecord
		if err := rows.Scan(&e.ID, &e.SourceKey, &e.AccountID, &e.DeviceID, &e.ServiceID, &e.EventType, &e.EventTime, &e.Payload); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListFaultEventsAfter returns DeviceFault events received after the cursor
// (received_at, id), oldest first, across every customer. Fault ingestion
// walks this instead of the newest events by sender-chosen time.
//
// received_at is set when the inserting transaction starts, so a row can
// become visible after one with a later received_at. Only rows received
// more than settle ago (by the database clock) are returned, so a cursor
// built from these rows never passes one that has not committed yet.
func (r *Repository) ListFaultEventsAfter(ctx context.Context, afterAt time.Time, afterID string, settle time.Duration, limit int) ([]EventRecord, error) {
	if afterID == "" {
		afterID = "00000000-0000-0000-0000-000000000000"
	}
	rows, err := r.db.QueryContext(ctx, `SELECT id,source_key,COALESCE(account_id,''),COALESCE(device_id::text,''),COALESCE(service_id::text,''),event_type,event_time,payload,received_at
		FROM tmf_events WHERE event_type = 'DeviceFault' AND (received_at, id) > ($1::timestamptz, $2::uuid)
		  AND received_at < now() - make_interval(secs => $4::float8)
		ORDER BY received_at, id LIMIT $3`, afterAt, afterID, limit, settle.Seconds())
	if err != nil {
		return nil, fmt.Errorf("list fault events: %w", err)
	}
	defer rows.Close()
	var out []EventRecord
	for rows.Next() {
		var e EventRecord
		if err := rows.Scan(&e.ID, &e.SourceKey, &e.AccountID, &e.DeviceID, &e.ServiceID, &e.EventType, &e.EventTime, &e.Payload, &e.ReceivedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (r *Repository) ListAlarms(ctx context.Context, accountID, state string, limit int) ([]AlarmRecord, error) {
	accountKey, err := r.accountFilter(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := r.db.QueryContext(ctx, `SELECT id,source_key,COALESCE(account_id,''),COALESCE(device_id::text,''),COALESCE(service_id::text,''),alarm_type,perceived_severity,state,COALESCE(probable_cause,''),COALESCE(specific_problem,''),raised_at,cleared_at,details FROM tmf_alarms WHERE ($1='' OR account_key=NULLIF($1,'')::uuid) AND ($2='' OR state=$2) ORDER BY raised_at DESC LIMIT $3`, accountKey, state, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AlarmRecord
	for rows.Next() {
		var a AlarmRecord
		if err := rows.Scan(&a.ID, &a.SourceKey, &a.AccountID, &a.DeviceID, &a.ServiceID, &a.AlarmType, &a.Severity, &a.State, &a.ProbableCause, &a.SpecificProblem, &a.RaisedAt, &a.ClearedAt, &a.Details); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (r *Repository) UpdateAlarmState(ctx context.Context, id, state string) error {
	return r.updateAlarmState(ctx, id, "", state)
}
func (r *Repository) UpdateAlarmStateForAccount(ctx context.Context, id, accountID, state string) error {
	return r.updateAlarmState(ctx, id, accountID, state)
}
func (r *Repository) updateAlarmState(ctx context.Context, id, accountID, state string) error {
	accountKey, err := r.accountFilter(ctx, accountID)
	if err != nil {
		return err
	}
	var cleared any
	if state == "cleared" {
		cleared = time.Now().UTC()
	}
	res, err := r.db.ExecContext(ctx, `UPDATE tmf_alarms SET state=$2, cleared_at=$3 WHERE id=$1 AND ($4='' OR account_key=NULLIF($4,'')::uuid)`, id, state, cleared, accountKey)
	if err != nil {
		return fmt.Errorf("update TMF alarm: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// ClearAlarm closes only a raised alarm belonging to accountID and the
// device/condition pair. Events are retained separately in tmf_events.
func (r *Repository) ClearAlarm(ctx context.Context, accountID, deviceID, sourceKey string) error {
	accountKey, err := r.accountFilter(accounts.ForDevice(ctx, deviceID), accountID)
	if err != nil {
		return err
	}
	res, err := r.db.ExecContext(ctx, `UPDATE tmf_alarms SET state='cleared', cleared_at=COALESCE(cleared_at, now()) WHERE source_key=$1 AND account_key=NULLIF($2,'')::uuid AND device_id=$3::uuid AND state='raised'`, sourceKey, accountKey, deviceID)
	if err != nil {
		return fmt.Errorf("clear TMF alarm: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// RecoveredFault is a DeviceFault alarm RecoverDeviceFaults cleared.
type RecoveredFault struct {
	AccountID, Code, ConditionKey string
}

// RecoverDeviceFaults clears a device's raised or acknowledged DeviceFault
// alarms from protocol whose failing job was of jobType, and returns the
// ones it cleared: a later job of that type succeeding shows the condition
// is gone. Clearing and returning in one statement means each alarm
// recovers once, however many jobs succeed.
func (r *Repository) RecoverDeviceFaults(ctx context.Context, deviceID, protocol, jobType string) ([]RecoveredFault, error) {
	rows, err := r.db.QueryContext(ctx, `UPDATE tmf_alarms a SET state = 'cleared', cleared_at = now()
		  FROM jobs j
		 WHERE a.device_id = $1::uuid AND a.alarm_type = 'DeviceFault' AND a.state IN ('raised', 'acknowledged')
		   AND a.details->>'protocol' = $2 AND j.id::text = a.details->>'jobId' AND j.type = $3
		RETURNING COALESCE(a.account_id, ''), COALESCE(a.probable_cause, ''), a.source_key`, deviceID, protocol, jobType)
	if err != nil {
		return nil, fmt.Errorf("recover device faults: %w", err)
	}
	defer rows.Close()
	var out []RecoveredFault
	for rows.Next() {
		var f RecoveredFault
		if err := rows.Scan(&f.AccountID, &f.Code, &f.ConditionKey); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (r *Repository) CreateServiceProblem(ctx context.Context, externalID, accountID, serviceID, problemType, description, priority, alarmID string) (*ServiceProblemRecord, error) {
	return r.CreateServiceProblemRich(ctx, externalID, accountID, serviceID, problemType, description, priority, alarmID, nil, nil, "", "", "")
}

func (r *Repository) CreateServiceProblemRich(ctx context.Context, externalID, accountID, serviceID, problemType, description, priority, alarmID string, eventIDs, resourceIDs []string, impact, severity, rootCause string) (*ServiceProblemRecord, error) {
	accountKey, err := r.accountKeyForWrite(ctx, accountID, "")
	if err != nil {
		return nil, err
	}
	id := uuid.New().String()
	var p ServiceProblemRecord
	var storedEventIDs, storedResourceIDs []byte
	events, _ := json.Marshal(eventIDs)
	resources, _ := json.Marshal(resourceIDs)
	err = r.db.QueryRowContext(ctx, `INSERT INTO tmf_service_problems (id,external_id,account_id,account_key,service_id,problem_type,description,priority,related_alarm_id,related_event_ids,affected_resource_ids,impact,severity,root_cause) VALUES ($1,NULLIF($2,''),$3,NULLIF($14,'')::uuid,NULLIF($4,'')::uuid,$5,$6,NULLIF($7,''),NULLIF($8,'')::uuid,$9,$10,NULLIF($11,''),NULLIF($12,''),NULLIF($13,'')) RETURNING id,COALESCE(external_id,''),account_id,COALESCE(service_id::text,''),status,COALESCE(priority,''),problem_type,description,COALESCE(related_alarm_id::text,''),created_at,resolved_at,COALESCE(resolution,''),related_event_ids,affected_resource_ids,COALESCE(impact,''),COALESCE(severity,''),COALESCE(root_cause,''),resolution_date`, id, externalID, accountID, serviceID, problemType, description, priority, alarmID, events, resources, impact, severity, rootCause, accountKey).Scan(&p.ID, &p.ExternalID, &p.AccountID, &p.ServiceID, &p.Status, &p.Priority, &p.ProblemType, &p.Description, &p.RelatedAlarmID, &p.CreatedAt, &p.ResolvedAt, &p.Resolution, &storedEventIDs, &storedResourceIDs, &p.Impact, &p.Severity, &p.RootCause, &p.ResolutionDate)
	if err != nil {
		return nil, fmt.Errorf("create service problem: %w", err)
	}
	if err := json.Unmarshal(storedEventIDs, &p.RelatedEventIDs); err != nil {
		return nil, fmt.Errorf("decode related event ids: %w", err)
	}
	if err := json.Unmarshal(storedResourceIDs, &p.AffectedResourceIDs); err != nil {
		return nil, fmt.Errorf("decode affected resource ids: %w", err)
	}
	return &p, nil
}

func (r *Repository) FindServiceProblem(ctx context.Context, id string) (*ServiceProblemRecord, error) {
	return r.findServiceProblem(ctx, id, "")
}

func (r *Repository) FindServiceProblemForAccount(ctx context.Context, id, accountID string) (*ServiceProblemRecord, error) {
	return r.findServiceProblem(ctx, id, accountID)
}

func (r *Repository) findServiceProblem(ctx context.Context, id, accountID string) (*ServiceProblemRecord, error) {
	scoped, scope := scopeArgs(ctx)
	accountKey, err := r.accountFilter(ctx, accountID)
	if err != nil {
		return nil, err
	}
	var p ServiceProblemRecord
	var storedEventIDs, storedResourceIDs []byte
	err = r.db.QueryRowContext(ctx, `SELECT id,COALESCE(external_id,''),account_id,COALESCE(service_id::text,''),status,COALESCE(priority,''),problem_type,description,COALESCE(related_alarm_id::text,''),created_at,resolved_at,COALESCE(resolution,''),related_event_ids,affected_resource_ids,COALESCE(impact,''),COALESCE(severity,''),COALESCE(root_cause,''),resolution_date FROM tmf_service_problems WHERE (id=$1 OR external_id=$1) AND ($2='' OR account_key=NULLIF($2,'')::uuid) AND ($3=false OR `+problemOwner+`=$4) ORDER BY (id=$1) DESC LIMIT 1`, id, accountKey, scoped, scope).Scan(&p.ID, &p.ExternalID, &p.AccountID, &p.ServiceID, &p.Status, &p.Priority, &p.ProblemType, &p.Description, &p.RelatedAlarmID, &p.CreatedAt, &p.ResolvedAt, &p.Resolution, &storedEventIDs, &storedResourceIDs, &p.Impact, &p.Severity, &p.RootCause, &p.ResolutionDate)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find service problem: %w", err)
	}
	if err := json.Unmarshal(storedEventIDs, &p.RelatedEventIDs); err != nil {
		return nil, fmt.Errorf("decode related event ids: %w", err)
	}
	if err := json.Unmarshal(storedResourceIDs, &p.AffectedResourceIDs); err != nil {
		return nil, fmt.Errorf("decode affected resource ids: %w", err)
	}
	return &p, nil
}

func (r *Repository) UpdateServiceProblemStatus(ctx context.Context, id, accountID, status, resolution string) error {
	accountKey, err := r.accountFilter(ctx, accountID)
	if err != nil {
		return err
	}
	var resolved any
	if status == "resolved" || status == "closed" {
		resolved = time.Now().UTC()
	}
	res, err := r.db.ExecContext(ctx, `UPDATE tmf_service_problems SET status=$3,resolution=NULLIF($4,''),resolved_at=$5,resolution_date=$5 WHERE id=$1 AND account_key=NULLIF($2,'')::uuid`, id, accountKey, status, resolution, resolved)
	if err != nil {
		return fmt.Errorf("update service problem: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (r *Repository) ListServiceProblems(ctx context.Context, accountID, status string, limit int) ([]ServiceProblemRecord, error) {
	accountKey, err := r.accountFilter(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := r.db.QueryContext(ctx, `SELECT id,COALESCE(external_id,''),account_id,COALESCE(service_id::text,''),status,COALESCE(priority,''),problem_type,description,COALESCE(related_alarm_id::text,''),created_at,resolved_at,COALESCE(resolution,''),related_event_ids,affected_resource_ids,COALESCE(impact,''),COALESCE(severity,''),COALESCE(root_cause,''),resolution_date FROM tmf_service_problems WHERE ($1='' OR account_key=NULLIF($1,'')::uuid) AND ($2='' OR status=$2) ORDER BY created_at DESC LIMIT $3`, accountKey, status, limit)
	if err != nil {
		return nil, fmt.Errorf("list service problems: %w", err)
	}
	defer rows.Close()
	var out []ServiceProblemRecord
	for rows.Next() {
		var p ServiceProblemRecord
		var eventIDs, resourceIDs []byte
		if err := rows.Scan(&p.ID, &p.ExternalID, &p.AccountID, &p.ServiceID, &p.Status, &p.Priority, &p.ProblemType, &p.Description, &p.RelatedAlarmID, &p.CreatedAt, &p.ResolvedAt, &p.Resolution, &eventIDs, &resourceIDs, &p.Impact, &p.Severity, &p.RootCause, &p.ResolutionDate); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(eventIDs, &p.RelatedEventIDs); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(resourceIDs, &p.AffectedResourceIDs); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
