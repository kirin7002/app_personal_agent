package scheduler

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kirin7002/app_personal_agent/contract"
)

//go:embed schema.sql
var schema string

type Store struct {
	db    *sql.DB
	mysql bool
}

func Open(ctx context.Context, db *sql.DB, mysql bool) (*Store, error) {
	store := &Store{db: db, mysql: mysql}
	if mysql {
		// Manually migrated deployments can use an account without DDL privileges.
		rows, err := db.QueryContext(ctx, "SELECT p.id, r.id FROM scheduled_plans p JOIN scheduled_runs r ON p.id = r.plan_id LIMIT 0")
		if err == nil {
			return store, rows.Close()
		}
	}
	for _, query := range strings.Split(schema, ";") {
		if strings.TrimSpace(query) != "" {
			if _, err := db.ExecContext(ctx, query); err != nil {
				return nil, fmt.Errorf("initialize scheduled plans: %w", err)
			}
		}
	}
	return store, nil
}

func hash(parts ...string) string {
	data, _ := json.Marshal(parts)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func ownerKey(scope contract.Scope) string { return hash(scope.UserID, scope.VehicleID) }

func lockSuffix(mysql bool) string {
	if mysql {
		return " FOR UPDATE"
	}
	return ""
}

const planColumns = "id, scope_json, spec_json, status, revision, next_at"

type scanner interface{ Scan(...any) error }

func scanPlan(row scanner) (Plan, error) {
	var plan Plan
	var scope, spec string
	var next sql.NullInt64
	if err := row.Scan(&plan.ID, &scope, &spec, &plan.Status, &plan.revision, &next); err != nil {
		return plan, err
	}
	if err := json.Unmarshal([]byte(scope), &plan.Scope); err != nil {
		return plan, err
	}
	if err := json.Unmarshal([]byte(spec), &plan.Spec); err != nil {
		return plan, err
	}
	if next.Valid {
		date := time.UnixMilli(next.Int64).UTC()
		plan.NextAt = &date
	}
	return plan, nil
}

func (s *Store) Created(ctx context.Context, turn contract.TurnContext) (Plan, error) {
	return scanPlan(s.db.QueryRowContext(ctx, "SELECT "+planColumns+" FROM scheduled_plans WHERE id = ?", planID(turn)))
}

func planID(turn contract.TurnContext) string {
	return hash(ownerKey(turn.Scope), turn.Scope.SessionID, turn.RequestID)[:32]
}

func (s *Store) Create(ctx context.Context, turn contract.TurnContext, spec Spec, now time.Time, lock TurnLock) (Plan, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Plan{}, err
	}
	defer tx.Rollback()
	if lock != nil {
		trusted, err := lock(ctx, tx, now)
		if err != nil {
			return Plan{}, err
		}
		if trusted.Scope != turn.Scope || trusted.RequestID != turn.RequestID {
			return Plan{}, Invalid("turn changed")
		}
	}
	id := planID(turn)
	encoded, err := json.Marshal(spec)
	if err != nil {
		return Plan{}, err
	}
	plan, err := scanPlan(tx.QueryRowContext(ctx, "SELECT "+planColumns+" FROM scheduled_plans WHERE id = ?"+lockSuffix(s.mysql), id))
	if err == nil {
		existing, _ := json.Marshal(plan.Spec)
		if string(existing) != string(encoded) {
			return Plan{}, &contract.BusinessError{Code: contract.IdempotencyConflict, Message: "this turn already created a different scheduled plan"}
		}
		return plan, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Plan{}, err
	}
	scope, _ := json.Marshal(turn.Scope)
	next := spec.Schedule.At
	_, err = tx.ExecContext(ctx, `INSERT INTO scheduled_plans
		(id, owner_key, request_key, scope_json, spec_json, status, revision, next_at)
		VALUES (?, ?, ?, ?, ?, ?, 1, ?)`, id, ownerKey(turn.Scope), hash(turn.Scope.SessionID, turn.RequestID),
		string(scope), string(encoded), Active, next.UnixMilli())
	if err != nil {
		return Plan{}, err
	}
	return Plan{ID: id, Spec: spec, Scope: turn.Scope, Status: Active, NextAt: &next, revision: 1}, tx.Commit()
}

func (s *Store) List(ctx context.Context, scope contract.Scope) ([]Plan, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+planColumns+" FROM scheduled_plans WHERE owner_key = ? ORDER BY CASE WHEN next_at IS NULL THEN 1 ELSE 0 END, next_at, id LIMIT 30", ownerKey(scope))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	plans := make([]Plan, 0)
	for rows.Next() {
		p, err := scanPlan(rows)
		if err != nil {
			return nil, err
		}
		plans = append(plans, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for i := range plans {
		p := &plans[i]
		run, err := s.latest(ctx, p.ID, p.Condition.City)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			p.Latest = &run
		}
	}
	return plans, nil
}

func (s *Store) latest(ctx context.Context, id, city string) (Execution, error) {
	var run Execution
	var at int64
	var observed sql.NullInt64
	var temperature sql.NullFloat64
	var command sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT r.id, r.scheduled_at,
		       CASE WHEN c.status = 'failed' AND c.last_error = ? THEN 'missed' ELSE COALESCE(c.status, r.status) END,
		       r.temperature_c, r.observed_at, r.command_id
		FROM scheduled_runs r LEFT JOIN vehicle_command_outbox c ON c.command_id = r.command_id
		WHERE r.plan_id = ? ORDER BY r.scheduled_at DESC LIMIT 1`, expiredDispatchReason, id).
		Scan(&run.ID, &at, &run.Status, &temperature, &observed, &command)
	run.ScheduledAt, run.CommandID = time.UnixMilli(at).UTC(), command.String
	if observed.Valid && temperature.Valid {
		run.Weather = &Observation{City: city, TemperatureC: temperature.Float64, ObservedAt: time.UnixMilli(observed.Int64).UTC()}
	}
	return run, err
}

func (s *Store) Update(ctx context.Context, turn contract.TurnContext, id, operation string, now time.Time, lock TurnLock) (Plan, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Plan{}, err
	}
	defer tx.Rollback()
	if lock != nil {
		trusted, err := lock(ctx, tx, now)
		if err != nil {
			return Plan{}, err
		}
		if trusted.Scope != turn.Scope || trusted.RequestID != turn.RequestID {
			return Plan{}, Invalid("turn changed")
		}
	}
	p, err := scanPlan(tx.QueryRowContext(ctx, "SELECT "+planColumns+" FROM scheduled_plans WHERE id = ? AND owner_key = ?"+lockSuffix(s.mysql), id, ownerKey(turn.Scope)))
	if errors.Is(err, sql.ErrNoRows) {
		return Plan{}, Invalid("scheduled plan not found")
	}
	if err != nil {
		return Plan{}, err
	}
	next, status := p.NextAt, p.Status
	switch operation {
	case "cancel":
		next, status = nil, Cancelled
	case "pause":
		if status != Active && status != Paused {
			return Plan{}, Invalid("scheduled plan cannot be paused")
		}
		next, status = nil, Paused
	case "resume":
		switch status {
		case Paused:
			next = p.Schedule.next(now)
			if next == nil {
				return Plan{}, Invalid("the one-time schedule has already passed")
			}
			status = Active
		case Active:
		default:
			return Plan{}, Invalid("scheduled plan cannot be resumed")
		}
	default:
		return Plan{}, Invalid("operation must be pause, resume, or cancel")
	}
	if p.Status != status {
		if _, err := tx.ExecContext(ctx, "UPDATE scheduled_plans SET revision = revision + 1, status = ?, next_at = ? WHERE id = ?", status, millis(next), p.ID); err != nil {
			return Plan{}, err
		}
		p.Status, p.NextAt = status, next
	}
	return p, tx.Commit()
}

func millis(at *time.Time) any {
	if at == nil {
		return nil
	}
	return at.UnixMilli()
}

func (s *Store) claim(ctx context.Context, now time.Time) (*job, error) {
	var options *sql.TxOptions
	if s.mysql {
		options = &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	}
	tx, err := s.db.BeginTx(ctx, options)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	lock := ""
	if s.mysql {
		lock = " FOR UPDATE SKIP LOCKED"
	}
	var id, planID string
	var revision, scheduled int64
	err = tx.QueryRowContext(ctx, `SELECT id, plan_id, plan_revision, scheduled_at
		FROM scheduled_runs WHERE status = ? AND lease_until <= ? ORDER BY scheduled_at LIMIT 1`+lock,
		Running, now.UnixMilli()).Scan(&id, &planID, &revision, &scheduled)
	if err == nil {
		plan, err := scanPlan(tx.QueryRowContext(ctx, "SELECT "+planColumns+" FROM scheduled_plans WHERE id = ?", planID))
		if err != nil {
			return nil, err
		}
		plan.revision = revision
		job := job{Execution: Execution{ID: id, ScheduledAt: time.UnixMilli(scheduled).UTC(), Status: Running}, plan: plan, lease: rand.Text()}
		if err := tx.QueryRowContext(ctx, "SELECT weather_handle FROM scheduled_runs WHERE id = ?", id).Scan(&job.weatherHandle); err != nil {
			return nil, err
		}
		_, err = tx.ExecContext(ctx, "UPDATE scheduled_runs SET lease_token = ?, lease_until = ? WHERE id = ?", job.lease, now.Add(leasePeriod).UnixMilli(), id)
		if err != nil {
			return nil, err
		}
		return &job, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	plan, err := scanPlan(tx.QueryRowContext(ctx, "SELECT "+planColumns+" FROM scheduled_plans WHERE status = ? AND next_at <= ? ORDER BY next_at, id LIMIT 1"+lock,
		Active, now.UnixMilli()))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	at := *plan.NextAt
	job := job{Execution: Execution{ID: rand.Text(), ScheduledAt: at, Status: Running}, plan: plan, lease: rand.Text(), weatherHandle: rand.Text()}
	if !now.Before(at.Add(GracePeriod)) {
		job.Status = Missed
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO scheduled_runs
		(id, plan_id, plan_revision, scheduled_at, status, lease_token, lease_until, weather_handle)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, job.ID, plan.ID, plan.revision, at.UnixMilli(), job.Status, job.lease, now.Add(leasePeriod).UnixMilli(), job.weatherHandle); err != nil {
		return nil, err
	}
	next := plan.Schedule.next(now)
	// The one-time plan remains active while its only claim is in flight.
	status := plan.Status
	if next == nil && job.Status == Missed {
		status = Finished
	}
	if _, err := tx.ExecContext(ctx, "UPDATE scheduled_plans SET next_at = ?, status = ? WHERE id = ?", millis(next), status, plan.ID); err != nil {
		return nil, err
	}
	return &job, tx.Commit()
}

func (s *Store) authorized(ctx context.Context, tx *sql.Tx, j job, now time.Time) error {
	var status string
	var revision int64
	err := tx.QueryRowContext(ctx, "SELECT status, revision FROM scheduled_plans WHERE id = ?"+lockSuffix(s.mysql), j.plan.ID).Scan(&status, &revision)
	if err != nil {
		return err
	}
	if status != Active || revision != j.plan.revision {
		return errLease
	}
	err = tx.QueryRowContext(ctx, `SELECT id FROM scheduled_runs
		WHERE id = ? AND lease_token = ? AND status = ? AND lease_until > ?`+lockSuffix(s.mysql),
		j.ID, j.lease, Running, now.UnixMilli()).Scan(new(string))
	if errors.Is(err, sql.ErrNoRows) {
		return errLease
	}
	return err
}

func (s *Store) complete(ctx context.Context, j job, status, command string, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Lock in the same order as dispatch for MySQL.
	var planStatus string
	var revision int64
	err = tx.QueryRowContext(ctx, "SELECT status, revision FROM scheduled_plans WHERE id = ?"+lockSuffix(s.mysql), j.plan.ID).Scan(&planStatus, &revision)
	if err != nil {
		return err
	}
	if command == "" {
		switch {
		case planStatus == Paused:
			status = Paused
		case planStatus == Cancelled || revision != j.plan.revision:
			status = Cancelled
		}
	}
	result, err := tx.ExecContext(ctx, `UPDATE scheduled_runs SET status = ?, command_id = NULLIF(?, ''), lease_token = NULL, lease_until = NULL
		WHERE id = ? AND lease_token = ? AND status = ? AND lease_until > ?`,
		status, command, j.ID, j.lease, j.Status, now.UnixMilli())
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errLease
	}
	if j.plan.Schedule.Type == "once" {
		if _, err := tx.ExecContext(ctx, "UPDATE scheduled_plans SET status = ? WHERE id = ? AND status = ? AND revision = ?", Finished, j.plan.ID, Active, j.plan.revision); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) observation(ctx context.Context, j job) (*Observation, error) {
	var temperature sql.NullFloat64
	var at sql.NullInt64
	err := s.db.QueryRowContext(ctx, "SELECT temperature_c, observed_at FROM scheduled_runs WHERE id = ?", j.ID).Scan(&temperature, &at)
	if err != nil || !at.Valid || !temperature.Valid {
		return nil, err
	}
	return &Observation{City: j.plan.Condition.City, TemperatureC: temperature.Float64, ObservedAt: time.UnixMilli(at.Int64).UTC()}, nil
}

func (s *Store) pauseUnbound(ctx context.Context, j job) error {
	_, err := s.db.ExecContext(ctx, `UPDATE scheduled_plans SET status = ?, next_at = NULL, revision = revision + 1
		WHERE id = ? AND revision = ? AND status = ?`, Paused, j.plan.ID, j.plan.revision, Active)
	return err
}
