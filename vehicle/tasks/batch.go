package tasks

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/kirin7002/app_personal_agent/contract"
)

func BatchFingerprint(commands []contract.TaskMutation) string {
	payload, _ := json.Marshal(commands)
	sum := sha256.Sum256(append([]byte(OpKindDispatchBatch+":"), payload...))
	return hex.EncodeToString(sum[:])
}

func validateBatchShape(commands []contract.TaskMutation) error {
	if len(commands) < 2 {
		return &contract.BusinessError{Code: contract.InvalidArgument, Message: "批量车控至少需要两个独立动作"}
	}
	devices := make(map[string]bool, len(commands))
	for _, cmd := range commands {
		if cmd.Device == "" || cmd.Tool == "" || cmd.TaskID != "" || devices[cmd.Device] {
			return &contract.BusinessError{Code: contract.InvalidArgument, Message: "批量车控需要不同设备上的新指令"}
		}
		devices[cmd.Device] = true
	}
	return nil
}

func registeredBatch(items []contract.TaskResult) contract.TaskResult {
	return contract.TaskResult{
		TaskID: items[0].TaskID, CommandID: items[0].CommandID,
		Status: contract.PendingDispatch, Commands: items,
	}
}

func batchCommands(raw []byte) ([]contract.TaskResult, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var result contract.TaskResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	return result.Commands, nil
}

func batchSize(raw []byte) (int, error) {
	commands, err := batchCommands(raw)
	return len(commands), err
}

func batchProgress(commands []contract.TaskResult) contract.TaskProgress {
	ids := make([]string, 0, len(commands))
	for _, item := range commands {
		ids = append(ids, item.TaskID)
	}
	return contract.TaskProgress{
		Status: contract.PendingDispatch, BatchSize: len(commands), BatchTaskIDs: ids,
	}
}

type batchSQLStore interface {
	now(time.Time) time.Time
	lockTurnInTx(context.Context, *sql.Tx, TaskWriteRequest, time.Time) (contract.TurnContext, error)
	lookupTurnWriteTx(context.Context, *sql.Tx, string, string, string) (*contract.TaskResult, error)
	createAndDispatchTx(context.Context, *sql.Tx, contract.TurnContext, string, TaskWriteRequest, time.Time) (contract.TaskResult, error)
	insertTurnWriteTx(context.Context, *sql.Tx, string, string, string, string, contract.TaskResult, time.Time) error
}

func dispatchBatchSQL(ctx context.Context, db *sql.DB, store batchSQLStore, req BatchWriteRequest) (contract.TaskResult, error) {
	if err := validateBatchShape(req.Commands); err != nil {
		return contract.TaskResult{}, err
	}
	now := store.now(req.Now)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return contract.TaskResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	turn, err := store.lockTurnInTx(ctx, tx, req.TaskWriteRequest, now)
	if err != nil {
		return contract.TaskResult{}, err
	}
	key := scopeKey(turn.Scope)
	fingerprint := req.Fingerprint
	if fingerprint == "" {
		fingerprint = BatchFingerprint(req.Commands)
	}
	replay, err := store.lookupTurnWriteTx(ctx, tx, key, turn.RequestID, fingerprint)
	if err != nil {
		return contract.TaskResult{}, err
	}
	if replay != nil {
		return *replay, tx.Commit()
	}
	items := make([]contract.TaskResult, 0, len(req.Commands))
	for _, command := range req.Commands {
		write := req.TaskWriteRequest
		write.Mutation = command
		item, err := store.createAndDispatchTx(ctx, tx, turn, key, write, now)
		if err != nil {
			return contract.TaskResult{}, err
		}
		item.Operation = &command.Operation
		items = append(items, item)
	}
	result := registeredBatch(items)
	if err := store.insertTurnWriteTx(ctx, tx, key, turn.RequestID, OpKindDispatchBatch, fingerprint, result, now); err != nil {
		return contract.TaskResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return contract.TaskResult{}, err
	}
	return result, nil
}

func (s *SQLiteStore) DispatchBatch(ctx context.Context, req BatchWriteRequest) (contract.TaskResult, error) {
	if s.Validator == nil {
		return contract.TaskResult{}, fmt.Errorf("tasks validator is required")
	}
	return dispatchBatchSQL(ctx, s.DB, s, req)
}

func (s *MySQLStore) DispatchBatch(ctx context.Context, req BatchWriteRequest) (contract.TaskResult, error) {
	if s.Validator == nil {
		return contract.TaskResult{}, fmt.Errorf("tasks validator is required")
	}
	return dispatchBatchSQL(ctx, s.DB, s, req)
}

func (m *MemoryStore) DispatchBatch(ctx context.Context, req BatchWriteRequest) (contract.TaskResult, error) {
	if m.Validator == nil {
		return contract.TaskResult{}, fmt.Errorf("tasks validator is required")
	}
	if err := validateBatchShape(req.Commands); err != nil {
		return contract.TaskResult{}, err
	}
	now := m.now(req.Now)
	m.mu.Lock()
	defer m.mu.Unlock()
	turn := req.Turn
	if req.MemLock != nil {
		locked, err := req.MemLock(ctx, now)
		if err != nil {
			return contract.TaskResult{}, err
		}
		turn = locked
	}
	if !turn.Scope.Valid() || turn.RequestID == "" {
		return contract.TaskResult{}, &contract.BusinessError{Code: contract.TurnContextInvalid, Message: "invalid turn context"}
	}
	fingerprint := req.Fingerprint
	if fingerprint == "" {
		fingerprint = BatchFingerprint(req.Commands)
	}
	key := turnWriteKey{scopeKey: scopeKey(turn.Scope), requestID: turn.RequestID}
	if previous, exists := m.turnWrites[key]; exists {
		if previous.Fingerprint == fingerprint {
			return previous.Result, nil
		}
		return contract.TaskResult{}, &contract.BusinessError{Code: contract.IdempotencyConflict, Message: "同一轮次已提交另一项操作"}
	}
	normalized := make([]map[string]any, 0, len(req.Commands))
	for _, command := range req.Commands {
		value, err := m.Validator.ValidateTaskParams(turn.Scope.VehicleID, command.Operation, command.Params, true)
		if err != nil {
			return contract.TaskResult{}, err
		}
		normalized = append(normalized, value.Normalized)
	}
	if m.FailOutboxInsertOnce {
		m.FailOutboxInsertOnce = false
		return contract.TaskResult{}, fmt.Errorf("simulated outbox write failure")
	}
	items := make([]contract.TaskResult, 0, len(req.Commands))
	for i, command := range req.Commands {
		item := m.addCommandLocked(turn, command.Operation, normalized[i], now)
		item.Operation = &command.Operation
		items = append(items, item)
	}
	result := registeredBatch(items)
	m.turnWrites[key] = turnWriteRecord{
		OperationKind: OpKindDispatchBatch, Fingerprint: fingerprint,
		TaskID: result.TaskID, CommandID: result.CommandID, Result: result, CreatedAt: now,
	}
	return result, nil
}
