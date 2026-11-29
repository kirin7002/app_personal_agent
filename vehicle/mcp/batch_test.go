package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/kirin7002/app_personal_agent/contract"
	"github.com/kirin7002/app_personal_agent/vehicle/catalog"
	"github.com/kirin7002/app_personal_agent/vehicle/tasks"
)

func TestCompoundRequestRejectsPartialWritesAndReplaysBatch(t *testing.T) {
	env := newTestEnv()
	cat, err := catalog.NewBasicControlService(env.tel)
	if err != nil {
		t.Fatal(err)
	}
	env.cat = cat
	env.taskStore = tasks.NewMemoryStore(tasks.NewCatalogValidator(cat))
	env.server.cfg.Catalog = cat
	env.server.cfg.Tasks = env.taskStore
	scope := contract.Scope{UserID: "U", SessionID: "S", VehicleID: "VCL1"}
	env.registerTurn(t, scope, "batch-request", "batch-handle", "batch-session", "关闭车窗，关闭空调。")

	window := map[string]any{"device": "window", "tool": "car_window_ctrl", "params": map[string]any{"open_pct": "0"}}
	hvac := map[string]any{"device": "hvac", "tool": "ac_ctrl", "params": map[string]any{"power": "off"}}
	call := func(tool string, args map[string]any) (bool, json.RawMessage) {
		t.Helper()
		_, isError, raw := env.callTool(t, "svc-secret", "batch-handle", "batch-session", tool, args, nil)
		return isError, raw
	}
	isError, raw := call(contract.DispatchVehicleCommand, window)
	if !isError || decodeBizErr(t, raw).Code != contract.ClarificationRequired {
		t.Fatalf("expected single command to be rejected, got %s", raw)
	}
	bad := map[string]any{"device": "hvac", "tool": "ac_ctrl", "params": map[string]any{"power": "on"}}
	isError, raw = call(contract.DispatchVehicleBatch, map[string]any{"commands": []map[string]any{window, bad}})
	if !isError || decodeBizErr(t, raw).Code != contract.ClarificationRequired {
		t.Fatalf("expected mismatched command to be rejected, got %s", raw)
	}
	if cmd, err := env.taskStore.ClaimNextCommand(context.Background(), "test", 0, env.now); err != nil || cmd != nil {
		t.Fatalf("invalid batch left an outbox command: %+v %v", cmd, err)
	}

	args := map[string]any{"commands": []map[string]any{window, hvac}}
	isError, raw = call(contract.DispatchVehicleBatch, args)
	var first contract.TaskResult
	if err := json.Unmarshal(raw, &first); err != nil || isError || len(first.Commands) != 2 {
		t.Fatalf("expected two queued commands, got %s (decode error %v)", raw, err)
	}
	isError, raw = call(contract.DispatchVehicleBatch, args)
	var replay contract.TaskResult
	if err := json.Unmarshal(raw, &replay); err != nil || isError || len(replay.Commands) != 2 ||
		replay.Commands[0].CommandID != first.Commands[0].CommandID || replay.Commands[1].CommandID != first.Commands[1].CommandID {
		t.Fatalf("replayed batch must return both original command IDs, got %s", raw)
	}
	isError, raw = call(contract.DispatchVehicleBatch, map[string]any{"commands": []map[string]any{window, bad}})
	if !isError || decodeBizErr(t, raw).Code != contract.IdempotencyConflict {
		t.Fatalf("expected changed batch to conflict, got %s", raw)
	}
}
