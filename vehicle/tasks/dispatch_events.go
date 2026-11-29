package tasks

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/kirin7002/app_personal_agent/contract"
)

// insertBatchDispatchEvent keeps the dispatch phase independent from the
// terminal result while using the same durable event table and retention.
func insertBatchDispatchEvent(ctx context.Context, tx *sql.Tx, prefix, commandID string, status contract.Status, at any) error {
	_, err := tx.ExecContext(ctx, prefix+` INTO vehicle_result_events
		(event_id, scope_key, user_id, session_id, vehicle_id, device, tool, request_id, task_id, command_id, status, occurred_at)
		SELECT ?, c.scope_key, c.user_id, c.session_id, c.vehicle_id, c.device, c.tool,
		       c.request_id, c.task_id, c.command_id, ?, ?
		FROM vehicle_command_outbox c
		JOIN vehicle_turn_writes w ON w.scope_key = c.scope_key AND w.request_id = c.request_id
		WHERE c.command_id = ? AND w.operation_kind = ?`,
		stableEventID(commandID, status), status, at, commandID, OpKindDispatchBatch)
	return err
}

func setBatchEventDetails(event *contract.VehicleResultEvent, batchJSON, paramsJSON []byte) error {
	count, err := batchSize(batchJSON)
	if err != nil || count == 0 {
		return err
	}
	event.BatchSize = count
	if len(paramsJSON) != 0 {
		return json.Unmarshal(paramsJSON, &event.Params)
	}
	return nil
}

func (m *MemoryStore) addBatchDispatchEventLocked(command *OutboxCommand, status contract.Status, at time.Time) {
	write := m.turnWrites[turnWriteKey{scopeKey: scopeKey(command.Scope), requestID: command.RequestID}]
	if write.OperationKind != OpKindDispatchBatch {
		return
	}
	id := stableEventID(command.CommandID, status)
	if _, exists := m.events[id]; !exists {
		m.events[id] = contract.VehicleResultEvent{
			Scope: command.Scope, Operation: command.Operation, EventID: id,
			RequestID: command.RequestID, TaskID: command.TaskID, CommandID: command.CommandID,
			Status: status, OccurredAt: at,
		}
	}
}
