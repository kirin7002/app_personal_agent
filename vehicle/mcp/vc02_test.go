package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kirin7002/app_personal_agent/contract"
	"github.com/kirin7002/app_personal_agent/vehicle/catalog"
	"github.com/kirin7002/app_personal_agent/vehicle/tasks"
	"github.com/kirin7002/app_personal_agent/vehicle/turns"
)

type vc02CallResult struct {
	HTTPStatus        int
	IsError           bool
	StructuredContent json.RawMessage
	Meta              map[string]any
}

func (r vc02CallResult) shortCircuit() bool {
	if r.Meta == nil {
		return false
	}
	v, ok := r.Meta[MetaShortCircuitKey].(bool)
	return ok && v
}

func newVC02BasicEnv(t *testing.T, onEnqueued func(string)) *testEnv {
	t.Helper()
	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	tel := catalog.NewMemoryTelemetry()
	cat, err := catalog.NewBasicControlService(tel)
	if err != nil {
		t.Fatalf("NewBasicControlService: %v", err)
	}
	turnStore := turns.NewMemoryStore()
	taskStore := tasks.NewMemoryStore(tasks.NewCatalogValidator(cat))
	env := &testEnv{
		now:       now,
		tel:       tel,
		cat:       cat,
		turnStore: turnStore,
		taskStore: taskStore,
	}
	env.server = NewServer(Config{
		ServiceToken:      "svc-secret",
		Turns:             turnStore,
		Tasks:             taskStore,
		Catalog:           cat,
		Now:               func() time.Time { return env.now },
		OnCommandEnqueued: onEnqueued,
	})
	return env
}

func callToolWithResultMeta(e *testEnv, t *testing.T, handle, sessionID, toolName string, args map[string]any) vc02CallResult {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      toolName,
			"arguments": args,
			"_meta": map[string]any{
				MetaTurnHandleKey:    handle,
				MetaHermesSessionKey: sessionID,
			},
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer svc-secret")
	req.Header.Set(contract.TurnHandleHeader, handle)
	req.Header.Set(contract.HermesSessionHeader, sessionID)
	rr := httptest.NewRecorder()
	e.server.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		return vc02CallResult{HTTPStatus: rr.Code, IsError: true, StructuredContent: rr.Body.Bytes()}
	}
	var rpcResp struct {
		Result struct {
			IsError           bool            `json:"isError"`
			StructuredContent json.RawMessage `json:"structuredContent"`
			Meta              map[string]any  `json:"_meta"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &rpcResp); err != nil {
		t.Fatalf("decode rpc response: %v body=%s", err, rr.Body.String())
	}
	return vc02CallResult{
		HTTPStatus:        rr.Code,
		IsError:           rpcResp.Result.IsError,
		StructuredContent: rpcResp.Result.StructuredContent,
		Meta:              rpcResp.Result.Meta,
	}
}

func TestVC02ServerCompletionOutboxAndShortCircuitSignal(t *testing.T) {
	var enqueued []string
	env := newVC02BasicEnv(t, func(cmdID string) {
		enqueued = append(enqueued, cmdID)
	})
	ctx := context.Background()
	scope := contract.Scope{UserID: "U1", SessionID: "S1", VehicleID: "VCL_BASIC"}

	// 1. Fresh telemetry hvac.power="on": wind-only ac_ctrl completes power="on",
	//    persists 1 outbox command with stable ID, and returns _meta["vehicle.short_circuit"]=true.
	env.tel.Set(scope.VehicleID, "hvac.power", "on", env.now.Add(-2*time.Second))
	env.registerTurn(t, scope, "REQ-WIND1", "TH-WIND1", "HS1", "把空调风量调到3档")

	r1 := callToolWithResultMeta(env, t, "TH-WIND1", "HS1", contract.DispatchVehicleCommand, map[string]any{
		"device": "hvac",
		"tool":   "ac_ctrl",
		"params": map[string]any{"wind_level": "3"},
	})
	if r1.IsError {
		t.Fatalf("expected wind-only ac_ctrl to succeed with server power completion, got %s", string(r1.StructuredContent))
	}
	if !r1.shortCircuit() {
		t.Fatalf("expected _meta[%q]=true for complete new dispatch, got meta=%v", MetaShortCircuitKey, r1.Meta)
	}
	var tr1 contract.TaskResult
	if err := json.Unmarshal(r1.StructuredContent, &tr1); err != nil {
		t.Fatalf("decode task result: %v", err)
	}
	if tr1.Status != contract.PendingDispatch || tr1.TaskID == "" || tr1.CommandID == "" {
		t.Fatalf("unexpected task result: %+v", tr1)
	}
	if len(enqueued) != 1 || enqueued[0] != tr1.CommandID {
		t.Fatalf("expected OnCommandEnqueued once with %s, got %v", tr1.CommandID, enqueued)
	}

	// Verify Outbox record contains completed power="on" and stays pending_dispatch (terminal state only via receipt).
	cmd, err := env.taskStore.GetCommand(ctx, tr1.CommandID)
	if err != nil {
		t.Fatalf("GetCommand: %v", err)
	}
	if cmd.Status != contract.PendingDispatch {
		t.Fatalf("command must stay pending_dispatch before receipt, got %s", cmd.Status)
	}
	if cmd.Params["power"] != "on" || cmd.Params["wind_level"] != "3" {
		t.Fatalf("expected completed params {power:on, wind_level:3}, got %v", cmd.Params)
	}

	// 2. Exact replay in same turn returns identical task_id/command_id and does NOT duplicate outbox or enqueue hook.
	r1Replay := callToolWithResultMeta(env, t, "TH-WIND1", "HS1", contract.DispatchVehicleCommand, map[string]any{
		"device": "hvac",
		"tool":   "ac_ctrl",
		"params": map[string]any{"wind_level": "3"},
	})
	if r1Replay.IsError || !r1Replay.shortCircuit() {
		t.Fatalf("expected exact replay to succeed with same short_circuit meta, got err=%v meta=%v raw=%s", r1Replay.IsError, r1Replay.Meta, string(r1Replay.StructuredContent))
	}
	var tr1Replay contract.TaskResult
	_ = json.Unmarshal(r1Replay.StructuredContent, &tr1Replay)
	if tr1Replay.TaskID != tr1.TaskID || tr1Replay.CommandID != tr1.CommandID {
		t.Fatalf("replay must return stable IDs (%s/%s), got %+v", tr1.TaskID, tr1.CommandID, tr1Replay)
	}
	if len(enqueued) != 1 {
		t.Fatalf("replay must not re-fire OnCommandEnqueued, got %v", enqueued)
	}

	// 3. Different params in same turn -> IDEMPOTENCY_CONFLICT and NO short_circuit.
	r1Conflict := callToolWithResultMeta(env, t, "TH-WIND1", "HS1", contract.DispatchVehicleCommand, map[string]any{
		"device": "hvac",
		"tool":   "ac_ctrl",
		"params": map[string]any{"wind_level": "5"},
	})
	if !r1Conflict.IsError || decodeBizErr(t, r1Conflict.StructuredContent).Code != contract.IdempotencyConflict {
		t.Fatalf("expected IDEMPOTENCY_CONFLICT, got err=%v raw=%s", r1Conflict.IsError, string(r1Conflict.StructuredContent))
	}
	if r1Conflict.shortCircuit() {
		t.Fatalf("IDEMPOTENCY_CONFLICT must NEVER emit short_circuit")
	}

	// 4. Relative wind tune ("把空调风量调大一档") when telemetry is off -> completes power="on" via business rule.
	env.tel.Set(scope.VehicleID, "hvac.power", "off", env.now.Add(-2*time.Second))
	env.registerTurn(t, scope, "REQ-WIND2", "TH-WIND2", "HS1", "把空调风量调大一档")
	r2 := callToolWithResultMeta(env, t, "TH-WIND2", "HS1", contract.DispatchVehicleCommand, map[string]any{
		"device": "hvac",
		"tool":   "ac_ctrl",
		"params": map[string]any{"wind_level_tune": "+1"},
	})
	if r2.IsError || !r2.shortCircuit() {
		t.Fatalf("expected relative wind tune to succeed and short-circuit, got err=%v raw=%s", r2.IsError, string(r2.StructuredContent))
	}
	var tr2 contract.TaskResult
	_ = json.Unmarshal(r2.StructuredContent, &tr2)
	cmd2, _ := env.taskStore.GetCommand(ctx, tr2.CommandID)
	if cmd2.Params["power"] != "on" || cmd2.Params["wind_level_tune"] != "+1" {
		t.Fatalf("unexpected completed params for relative wind tune: %v", cmd2.Params)
	}

	// 5. Disable-only sub-feature ("关闭风挡除霜") respects trusted telemetry power state:
	//    5a. telemetry hvac.power="off" -> preserves power="off" (never turns AC on).
	env.tel.Set(scope.VehicleID, "hvac.power", "off", env.now.Add(-1*time.Second))
	env.registerTurn(t, scope, "REQ-DEF1", "TH-DEF1", "HS1", "关闭风挡除霜")
	rDefOff := callToolWithResultMeta(env, t, "TH-DEF1", "HS1", contract.DispatchVehicleCommand, map[string]any{
		"device": "hvac",
		"tool":   "ac_ctrl",
		"params": map[string]any{"windshield_switch": "off"},
	})
	if rDefOff.IsError || !rDefOff.shortCircuit() {
		t.Fatalf("expected defrost-off with fresh telemetry off to succeed, got err=%v raw=%s", rDefOff.IsError, string(rDefOff.StructuredContent))
	}
	var trDefOff contract.TaskResult
	_ = json.Unmarshal(rDefOff.StructuredContent, &trDefOff)
	cmdDefOff, _ := env.taskStore.GetCommand(ctx, trDefOff.CommandID)
	if cmdDefOff.Params["power"] != "off" {
		t.Fatalf("defrost-off with AC off must keep power=off, got %v", cmdDefOff.Params)
	}

	//    5b. telemetry hvac.power="on" -> preserves power="on" (does not shut AC down).
	env.tel.Set(scope.VehicleID, "hvac.power", "on", env.now.Add(-1*time.Second))
	env.registerTurn(t, scope, "REQ-DEF2", "TH-DEF2", "HS1", "关闭风挡除霜")
	rDefOn := callToolWithResultMeta(env, t, "TH-DEF2", "HS1", contract.DispatchVehicleCommand, map[string]any{
		"device": "hvac",
		"tool":   "ac_ctrl",
		"params": map[string]any{"windshield_switch": "off"},
	})
	if rDefOn.IsError || !rDefOn.shortCircuit() {
		t.Fatalf("expected defrost-off with fresh telemetry on to succeed, got err=%v raw=%s", rDefOn.IsError, string(rDefOn.StructuredContent))
	}
	var trDefOn contract.TaskResult
	_ = json.Unmarshal(rDefOn.StructuredContent, &trDefOn)
	cmdDefOn, _ := env.taskStore.GetCommand(ctx, trDefOn.CommandID)
	if cmdDefOn.Params["power"] != "on" {
		t.Fatalf("defrost-off with AC on must preserve power=on, got %v", cmdDefOn.Params)
	}

	//    5c. Stale telemetry for disable-only sub-feature -> refuses to guess power, NO short_circuit!
	env.tel.Set(scope.VehicleID, "hvac.power", "on", env.now.Add(-5*time.Minute))
	env.registerTurn(t, scope, "REQ-DEF3", "TH-DEF3", "HS1", "关闭风挡除霜")
	rDefStale := callToolWithResultMeta(env, t, "TH-DEF3", "HS1", contract.DispatchVehicleCommand, map[string]any{
		"device": "hvac",
		"tool":   "ac_ctrl",
		"params": map[string]any{"windshield_switch": "off"},
	})
	if !rDefStale.IsError || decodeBizErr(t, rDefStale.StructuredContent).Code != contract.InvalidArgument {
		t.Fatalf("stale telemetry on disable-only sub-feature must refuse guessing power (INVALID_ARGUMENT), got err=%v raw=%s", rDefStale.IsError, string(rDefStale.StructuredContent))
	}
	if rDefStale.shortCircuit() {
		t.Fatalf("failed validation must NEVER emit short_circuit")
	}

	// 6. charger_unlock_ctrl single-value operate completion ("解锁充电枪" with empty params).
	env.registerTurn(t, scope, "REQ-CHG1", "TH-CHG1", "HS1", "帮我解锁充电枪")
	rChg := callToolWithResultMeta(env, t, "TH-CHG1", "HS1", contract.DispatchVehicleCommand, map[string]any{
		"device": "charging",
		"tool":   "charger_unlock_ctrl",
		"params": map[string]any{},
	})
	if rChg.IsError || !rChg.shortCircuit() {
		t.Fatalf("expected charger_unlock_ctrl completion to succeed, got err=%v raw=%s", rChg.IsError, string(rChg.StructuredContent))
	}
	var trChg contract.TaskResult
	_ = json.Unmarshal(rChg.StructuredContent, &trChg)
	cmdChg, _ := env.taskStore.GetCommand(ctx, trChg.CommandID)
	if cmdChg.Params["operate"] != "unlock" {
		t.Fatalf("expected charger_unlock_ctrl operate=unlock, got %v", cmdChg.Params)
	}
}

func TestVC02ShortCircuitNegativeAndBoundaryGuards(t *testing.T) {
	env := newVC02BasicEnv(t, nil)
	ctx := context.Background()
	scope := contract.Scope{UserID: "U1", SessionID: "S1", VehicleID: "VCL_BASIC"}

	// Configure a vehicle that disables sunroof_ctrl (wrong vehicle / unsupported model check).
	env.cat.SetVehicleProfile(catalog.VehicleProfile{
		VehicleID:     "VCL_NO_SUNROOF",
		Model:         "BASE_TRIM",
		ManualVersion: "v1",
		DisabledOps:   map[contract.Operation]bool{{Device: "sunroof", Tool: "sunroof_ctrl"}: true},
	})

	// 1. Disabled tool on vehicle -> CAPABILITY_UNAVAILABLE, no short_circuit.
	noSunroofScope := contract.Scope{UserID: "U1", SessionID: "S1", VehicleID: "VCL_NO_SUNROOF"}
	env.registerTurn(t, noSunroofScope, "REQ-DIS1", "TH-DIS1", "HS1", "打开天窗")
	rDis := callToolWithResultMeta(env, t, "TH-DIS1", "HS1", contract.DispatchVehicleCommand, map[string]any{
		"device": "sunroof",
		"tool":   "sunroof_ctrl",
		"params": map[string]any{"operate": "10"},
	})
	if !rDis.IsError || decodeBizErr(t, rDis.StructuredContent).Code != contract.CapabilityUnavailable || rDis.shortCircuit() {
		t.Fatalf("disabled tool must fail with CAPABILITY_UNAVAILABLE and no short_circuit, got %+v", rDis)
	}

	// 2. Invalid params (temperature out of bounds) -> INVALID_ARGUMENT, no short_circuit.
	env.registerTurn(t, scope, "REQ-INV1", "TH-INV1", "HS1", "打开空调调到99度")
	rInv := callToolWithResultMeta(env, t, "TH-INV1", "HS1", contract.DispatchVehicleCommand, map[string]any{
		"device": "hvac",
		"tool":   "ac_ctrl",
		"params": map[string]any{"power": "on", "temperature": "99"},
	})
	if !rInv.IsError || rInv.shortCircuit() {
		t.Fatalf("invalid temperature must fail without short_circuit, got err=%v sc=%v raw=%s", rInv.IsError, rInv.shortCircuit(), string(rInv.StructuredContent))
	}

	// 3. Cancelled turn -> TURN_CONTEXT_INVALID, no short_circuit.
	env.registerTurn(t, scope, "REQ-CAN1", "TH-CAN1", "HS1", "把车窗全部关上")
	_ = env.turnStore.Cancel(ctx, scope, "VT-REQ-CAN1")
	rCan := callToolWithResultMeta(env, t, "TH-CAN1", "HS1", contract.DispatchVehicleCommand, map[string]any{
		"device": "window",
		"tool":   "car_window_ctrl",
		"params": map[string]any{"open_pct": "0"},
	})
	if !rCan.IsError || decodeBizErr(t, rCan.StructuredContent).Code != contract.TurnContextInvalid || rCan.shortCircuit() {
		t.Fatalf("cancelled turn must fail with TURN_CONTEXT_INVALID and no short_circuit, got %+v", rCan)
	}

	// 4. Read-only utterance -> CLARIFICATION_REQUIRED, no short_circuit.
	env.registerTurn(t, scope, "REQ-RO1", "TH-RO1", "HS1", "空调开着吗？")
	rRO := callToolWithResultMeta(env, t, "TH-RO1", "HS1", contract.DispatchVehicleCommand, map[string]any{
		"device": "hvac",
		"tool":   "ac_ctrl",
		"params": map[string]any{"power": "on"},
	})
	if !rRO.IsError || decodeBizErr(t, rRO.StructuredContent).Code != contract.ClarificationRequired || rRO.shortCircuit() {
		t.Fatalf("read-only query must fail without short_circuit, got %+v", rRO)
	}

	// 5. Negation utterance -> CLARIFICATION_REQUIRED, no short_circuit.
	env.registerTurn(t, scope, "REQ-NEG1", "TH-NEG1", "HS1", "别打开空调")
	rNeg := callToolWithResultMeta(env, t, "TH-NEG1", "HS1", contract.DispatchVehicleCommand, map[string]any{
		"device": "hvac",
		"tool":   "ac_ctrl",
		"params": map[string]any{"power": "on"},
	})
	if !rNeg.IsError || decodeBizErr(t, rNeg.StructuredContent).Code != contract.ClarificationRequired || rNeg.shortCircuit() {
		t.Fatalf("negation utterance must fail without short_circuit, got %+v", rNeg)
	}

	// 6. create_vehicle_task (pending_reply) -> succeeds, MUST NOT emit short_circuit.
	env.registerTurn(t, scope, "REQ-CRT1", "TH-CRT1", "HS1", "打开座椅加热")
	rCreate := callToolWithResultMeta(env, t, "TH-CRT1", "HS1", contract.CreateVehicleTask, map[string]any{
		"device": "seat",
		"tool":   "seat_heat_ctrl",
		"params": map[string]any{"power": "on"},
	})
	if rCreate.IsError || rCreate.shortCircuit() {
		t.Fatalf("create_vehicle_task must succeed without short_circuit, got err=%v sc=%v raw=%s", rCreate.IsError, rCreate.shortCircuit(), string(rCreate.StructuredContent))
	}
	var trPending contract.TaskResult
	_ = json.Unmarshal(rCreate.StructuredContent, &trPending)
	if trPending.Status != contract.PendingReply {
		t.Fatalf("expected pending_reply, got %+v", trPending)
	}

	// 7. Resuming an existing pending_reply task (task_id != "") -> succeeds, MUST NOT emit short_circuit
	//    so multi-turn orchestration continues using the standard path.
	env.registerTurn(t, scope, "REQ-RES1", "TH-RES1", "HS1", "主驾", contract.CandidateVersion{TaskID: trPending.TaskID, Version: 1})
	rResume := callToolWithResultMeta(env, t, "TH-RES1", "HS1", contract.DispatchVehicleCommand, map[string]any{
		"task_id": trPending.TaskID,
		"device":  "seat",
		"tool":    "seat_heat_ctrl",
		"params":  map[string]any{"positionList": "left_front"},
	})
	if rResume.IsError || rResume.shortCircuit() {
		t.Fatalf("resumed pending task dispatch must succeed WITHOUT short_circuit, got err=%v sc=%v raw=%s", rResume.IsError, rResume.shortCircuit(), string(rResume.StructuredContent))
	}

	// 8. Read tools (list_vehicle_tasks, search_vehicle_capabilities) -> NEVER emit short_circuit.
	env.registerTurn(t, scope, "REQ-LIST1", "TH-LIST1", "HS1", "查一下任务")
	rList := callToolWithResultMeta(env, t, "TH-LIST1", "HS1", contract.ListVehicleTasks, map[string]any{})
	if rList.IsError || rList.shortCircuit() {
		t.Fatalf("read tool must not emit short_circuit, got err=%v sc=%v", rList.IsError, rList.shortCircuit())
	}

	// 9. Outbox persistence failure -> returns error, rolled back, MUST NOT emit short_circuit.
	env.taskStore.FailOutboxInsertOnce = true
	env.registerTurn(t, scope, "REQ-FAIL1", "TH-FAIL1", "HS1", "把车窗全部关上")
	rFail := callToolWithResultMeta(env, t, "TH-FAIL1", "HS1", contract.DispatchVehicleCommand, map[string]any{
		"device": "window",
		"tool":   "car_window_ctrl",
		"params": map[string]any{"open_pct": "0"},
	})
	if !rFail.IsError || rFail.shortCircuit() {
		t.Fatalf("store fault must fail without short_circuit, got err=%v sc=%v raw=%s", rFail.IsError, rFail.shortCircuit(), string(rFail.StructuredContent))
	}
	if _, progErr := env.taskStore.ReadTurnProgress(ctx, scope, "REQ-FAIL1"); progErr == nil {
		t.Fatalf("rolled-back store fault must leave no persisted turn progress")
	}
}
