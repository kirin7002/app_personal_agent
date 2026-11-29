package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kirin7002/app_personal_agent/contract"
	"github.com/kirin7002/app_personal_agent/vehicle/catalog"
	"github.com/kirin7002/app_personal_agent/vehicle/tasks"
)

type recordedMCPToolCall struct {
	Name      string
	Arguments map[string]any
	CommandID string
	SessionID string
}

type mockBusinessDownstream struct {
	mu           sync.Mutex
	initCalls    int
	toolCalls    []recordedMCPToolCall
	confirmCalls []map[string]any
	queryCalls   int

	useSSE        bool
	nextHandler   func(toolName string, args map[string]any, commandID string) (int, map[string]any)
	confirmResult func(payload map[string]any) (int, map[string]any)
	queryStatus   map[string]map[string]any
}

func newMockBusinessDownstream() *mockBusinessDownstream {
	return &mockBusinessDownstream{
		queryStatus: make(map[string]map[string]any),
	}
}

func (m *mockBusinessDownstream) mcpHandler(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer biz-secret" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
			Meta      map[string]any `json:"_meta"`
		} `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	switch req.Method {
	case "initialize":
		m.mu.Lock()
		m.initCalls++
		m.mu.Unlock()
		w.Header().Set("Mcp-Session-Id", "BIZ-SESSION-1")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result": map[string]any{
				"protocolVersion": "2025-11-25",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "mock-business-mcp", "version": "1.0"},
			},
		})
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "tools/call":
		cmdID := r.Header.Get("X-Command-Id")
		m.mu.Lock()
		m.toolCalls = append(m.toolCalls, recordedMCPToolCall{
			Name:      req.Params.Name,
			Arguments: req.Params.Arguments,
			CommandID: cmdID,
			SessionID: r.Header.Get("Mcp-Session-Id"),
		})
		handler := m.nextHandler
		useSSE := m.useSSE
		m.mu.Unlock()

		status := http.StatusOK
		result := map[string]any{
			"isError": false,
			"structuredContent": map[string]any{
				"status":        "accepted",
				"downstream_id": "DOWN-" + cmdID,
			},
		}
		if handler != nil {
			status, result = handler(req.Params.Name, req.Params.Arguments, cmdID)
		}
		if status >= 400 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(result)
			return
		}
		envelope := map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  result,
		}
		if useSSE {
			w.Header().Set("Content-Type", "text/event-stream")
			raw, _ := json.Marshal(envelope)
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", raw)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(envelope)
	default:
		http.Error(w, "unknown method", http.StatusNotFound)
	}
}

func (m *mockBusinessDownstream) confirmHandler(w http.ResponseWriter, r *http.Request) {
	var payload map[string]any
	_ = json.NewDecoder(r.Body).Decode(&payload)
	m.mu.Lock()
	m.confirmCalls = append(m.confirmCalls, payload)
	fn := m.confirmResult
	m.mu.Unlock()

	status := http.StatusOK
	resp := map[string]any{
		"status":        "accepted",
		"downstream_id": "CFM-" + r.Header.Get("X-Command-Id"),
	}
	if fn != nil {
		status, resp = fn(payload)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(resp)
}

func (m *mockBusinessDownstream) queryHandler(w http.ResponseWriter, r *http.Request) {
	cmdID := r.URL.Query().Get("command_id")
	m.mu.Lock()
	m.queryCalls++
	rec, ok := m.queryStatus[cmdID]
	m.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(rec)
}

func TestVC03All19BasicControlToolsDispatchAndSessionReuse(t *testing.T) {
	tel := catalog.NewMemoryTelemetry()
	cat, err := catalog.NewBasicControlService(tel)
	if err != nil {
		t.Fatalf("NewBasicControlService: %v", err)
	}
	mock := newMockBusinessDownstream()
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", mock.mcpHandler)
	mux.HandleFunc("/confirm", mock.confirmHandler)
	mux.HandleFunc("/query", mock.queryHandler)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	poiVerifier := NewMemoryPOIVerifier(TrustedPOI{
		ID:        "B000A83M61",
		Name:      "北京首都国际机场T3航站楼",
		Address:   "北京市顺义区首都机场三号航站楼",
		Longitude: 116.6143,
		Latitude:  40.0801,
		Source:    "amap_http",
	})

	ch, err := NewBusinessMCPChannel(BusinessMCPConfig{
		EndpointURL:        srv.URL + "/mcp",
		BearerToken:        "biz-secret",
		ConfirmEndpointURL: srv.URL + "/confirm",
		QueryEndpointURL:   srv.URL + "/query",
		Catalog:            cat,
		POIVerifier:        poiVerifier,
	})
	if err != nil {
		t.Fatalf("NewBusinessMCPChannel: %v", err)
	}

	type toolCase struct {
		op           contract.Operation
		params       map[string]any
		expectedArgs map[string]any
	}
	cases := []toolCase{
		{
			op:           contract.Operation{Device: "hvac", Tool: "ac_ctrl"},
			params:       map[string]any{"power": "on", "temperature": "24", "wind_level": "3"},
			expectedArgs: map[string]any{"power": "on", "temperature": "24", "wind_level": "3"},
		},
		{
			op:           contract.Operation{Device: "seat", Tool: "seat_heat_ctrl"},
			params:       map[string]any{"positionList": "left_front,right_front", "power": "on", "level": 2},
			expectedArgs: map[string]any{"positionList": "left_front,right_front", "power": "on", "level": float64(2)},
		},
		{
			op:           contract.Operation{Device: "seat", Tool: "seat_vent_ctrl"},
			params:       map[string]any{"positionList": "left_front", "power": "on", "level": 1},
			expectedArgs: map[string]any{"positionList": "left_front", "power": "on", "level": float64(1)},
		},
		{
			op:           contract.Operation{Device: "seat", Tool: "row23_mode_ctrl"},
			params:       map[string]any{"operate": "reset"},
			expectedArgs: map[string]any{"operate": "reset"},
		},
		{
			op:           contract.Operation{Device: "lock", Tool: "car_lock_ctrl"},
			params:       map[string]any{"operate": "lock"},
			expectedArgs: map[string]any{"operate": "lock"},
		},
		{
			op:           contract.Operation{Device: "window", Tool: "car_window_ctrl"},
			params:       map[string]any{"open_pct": "0"},
			expectedArgs: map[string]any{"open_pct": "0"},
		},
		{
			op:           contract.Operation{Device: "door", Tool: "sliding_door_ctrl"},
			params:       map[string]any{"positionList": "secondRowDriverSide", "operate": "100"},
			expectedArgs: map[string]any{"positionList": "secondRowDriverSide", "operate": "100"},
		},
		{
			op:           contract.Operation{Device: "trunk", Tool: "front_trunk_ctrl"},
			params:       map[string]any{"operate": "100"},
			expectedArgs: map[string]any{"operate": "100"},
		},
		{
			op:           contract.Operation{Device: "trunk", Tool: "trunk_ctrl"},
			params:       map[string]any{"operate": "true"},
			expectedArgs: map[string]any{"operate": "true"},
		},
		{
			op:           contract.Operation{Device: "sunroof", Tool: "sunroof_ctrl"},
			params:       map[string]any{"operate": "10"},
			expectedArgs: map[string]any{"operate": "10"},
		},
		{
			op:           contract.Operation{Device: "sunshade", Tool: "sunshade_ctrl"},
			params:       map[string]any{"operate": "0"},
			expectedArgs: map[string]any{"operate": "0"},
		},
		{
			op:           contract.Operation{Device: "steering_wheel", Tool: "steer_wheel_heat_ctrl"},
			params:       map[string]any{"power": "on"},
			expectedArgs: map[string]any{"power": "on"},
		},
		{
			op:           contract.Operation{Device: "mirror", Tool: "mirror_heat_ctrl"},
			params:       map[string]any{"power": "on"},
			expectedArgs: map[string]any{"power": "on"},
		},
		{
			op:           contract.Operation{Device: "battery", Tool: "bat_heat_ctrl"},
			params:       map[string]any{"operate": "ptcon"},
			expectedArgs: map[string]any{"operate": "ptcon"},
		},
		{
			op:           contract.Operation{Device: "charging", Tool: "charge_start_stop_ctrl"},
			params:       map[string]any{"operate": "start"},
			expectedArgs: map[string]any{"operate": "start"},
		},
		{
			op:           contract.Operation{Device: "charging", Tool: "charger_unlock_ctrl"},
			params:       map[string]any{"operate": "unlock"},
			expectedArgs: map[string]any{"operate": "unlock"},
		},
		{
			op:           contract.Operation{Device: "charging", Tool: "healthy_charge_ctrl"},
			params:       map[string]any{"operate": "on"},
			expectedArgs: map[string]any{"operate": "on"},
		},
		{
			op:           contract.Operation{Device: "horn", Tool: "horn_honk_ctrl"},
			params:       map[string]any{"operate": "true"},
			expectedArgs: map[string]any{"operate": "true"},
		},
		{
			op: contract.Operation{Device: "navigation", Tool: "navi_ctrl"},
			params: map[string]any{
				"id":        "B000A83M61",
				"name":      "北京首都国际机场T3航站楼",
				"address":   "北京市顺义区首都机场三号航站楼",
				"longitude": "116.6143",
				"latitude":  "40.0801",
			},
			expectedArgs: map[string]any{
				"id":        "B000A83M61",
				"name":      "北京首都国际机场T3航站楼",
				"address":   "北京市顺义区首都机场三号航站楼",
				"longitude": "116.6143",
				"latitude":  "40.0801",
			},
		},
	}

	if len(cases) != len(catalog.BasicControlTools()) {
		t.Fatalf("test cases must cover all %d basic control tools, got %d", len(catalog.BasicControlTools()), len(cases))
	}

	ctx := context.Background()
	scope := contract.Scope{UserID: "U1", SessionID: "S1", VehicleID: "VCL1"}
	seenTools := make(map[string]bool)

	for i, tc := range cases {
		// Alternate SSE and JSON responses to verify both Streamable HTTP encodings.
		mock.mu.Lock()
		mock.useSSE = (i%2 == 1)
		mock.mu.Unlock()

		cmdID := fmt.Sprintf("CMD-%02d", i+1)
		resp, err := ch.SendCommand(ctx, contract.VehicleCommand{
			Scope:     scope,
			TaskID:    fmt.Sprintf("T-%02d", i+1),
			CommandID: cmdID,
			RequestID: fmt.Sprintf("R-%02d", i+1),
			Operation: tc.op,
			Params:    tc.params,
		})
		if err != nil {
			t.Fatalf("tool %s unexpected error: %v", tc.op.Tool, err)
		}
		if resp.Kind != OutcomeAccepted || resp.DownstreamID != "DOWN-"+cmdID {
			t.Fatalf("tool %s expected OutcomeAccepted with DOWN-%s, got %+v", tc.op.Tool, cmdID, resp)
		}
		seenTools[tc.op.Tool] = true
	}

	// Ensure all 19 BasicControlTools were exercised.
	for _, toolName := range catalog.BasicControlTools() {
		if !seenTools[toolName] {
			t.Errorf("missing verification for basic control tool %q", toolName)
		}
	}

	mock.mu.Lock()
	defer mock.mu.Unlock()
	if mock.initCalls != 1 {
		t.Fatalf("expected MCP session reuse (1 initialize call across 19 tool calls), got %d", mock.initCalls)
	}
	if len(mock.toolCalls) != 19 {
		t.Fatalf("expected 19 downstream tools/call requests, got %d", len(mock.toolCalls))
	}
	for i, tc := range cases {
		got := mock.toolCalls[i]
		if got.Name != tc.op.Tool {
			t.Errorf("call[%d] tool name = %q, want %q", i, got.Name, tc.op.Tool)
		}
		if got.SessionID != "BIZ-SESSION-1" {
			t.Errorf("call[%d] (%s) missing reused Mcp-Session-Id, got %q", i, got.Name, got.SessionID)
		}
		if !reflect.DeepEqual(got.Arguments, tc.expectedArgs) {
			t.Errorf("call[%d] (%s) args mismatch:\ngot:  %#v\nwant: %#v", i, got.Name, got.Arguments, tc.expectedArgs)
		}
	}
}

func TestVC03StatusMappingTwoStepConfirmPOIGuardAndWindowScope(t *testing.T) {
	now := time.Date(2026, 11, 29, 11, 0, 0, 0, time.UTC)
	tel := catalog.NewMemoryTelemetry()
	cat, err := catalog.NewBasicControlService(tel)
	if err != nil {
		t.Fatalf("NewBasicControlService: %v", err)
	}
	mock := newMockBusinessDownstream()
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", mock.mcpHandler)
	mux.HandleFunc("/confirm", mock.confirmHandler)
	mux.HandleFunc("/query", mock.queryHandler)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	poiVerifier := NewMemoryPOIVerifier(TrustedPOI{
		ID:        "B000A83M61",
		Name:      "北京首都国际机场T3航站楼",
		Address:   "北京市顺义区首都机场三号航站楼",
		Longitude: 116.6143,
		Latitude:  40.0801,
		Source:    "amap_http",
	})

	ch, err := NewBusinessMCPChannel(BusinessMCPConfig{
		EndpointURL:        srv.URL + "/mcp",
		BearerToken:        "biz-secret",
		ConfirmEndpointURL: srv.URL + "/confirm",
		QueryEndpointURL:   srv.URL + "/query",
		Catalog:            cat,
		POIVerifier:        poiVerifier,
	})
	if err != nil {
		t.Fatalf("NewBusinessMCPChannel: %v", err)
	}

	taskStore := tasks.NewMemoryStore(tasks.NewCatalogValidator(cat))
	worker := NewWorker("vc03-worker", taskStore, cat, ch)
	worker.Now = func() time.Time { return now }
	worker.ConfirmTimeout = 30 * time.Second
	worker.RetryBackoff = 1 * time.Second

	var events []contract.VehicleResultEvent
	worker.OnEvent = func(ev contract.VehicleResultEvent) {
		events = append(events, ev)
	}

	ctx := context.Background()
	scope := contract.Scope{UserID: "U1", SessionID: "S1", VehicleID: "VCL1"}
	enqueue := func(reqID string, op contract.Operation, params map[string]any) contract.TaskResult {
		t.Helper()
		res, err := taskStore.DispatchCommand(ctx, tasks.TaskWriteRequest{
			Turn: contract.TurnContext{
				VehicleTurn: contract.VehicleTurn{
					Scope:       scope,
					VoiceTurnID: "VT-" + reqID,
					RequestID:   reqID,
				},
			},
			Mutation: contract.TaskMutation{Operation: op, Params: params},
			Now:      now,
		})
		if err != nil {
			t.Fatalf("DispatchCommand(%s): %v", reqID, err)
		}
		return res
	}

	// 1. Explicit accepted ("ok") -> advances ONLY to executing, NO terminal event until receipt webhook!
	mock.nextHandler = func(toolName string, args map[string]any, commandID string) (int, map[string]any) {
		return http.StatusOK, map[string]any{
			"isError": false,
			"structuredContent": map[string]any{
				"status":        "ok",
				"downstream_id": "ACC-1",
			},
		}
	}
	rAcc := enqueue("R-ACC", contract.Operation{Device: "hvac", Tool: "ac_ctrl"}, map[string]any{"power": "on", "temperature": "24"})
	if _, err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("ProcessNext accepted: %v", err)
	}
	cmdAcc, _ := taskStore.GetCommand(ctx, rAcc.CommandID)
	if cmdAcc.Status != contract.Executing {
		t.Fatalf("generic ok response must advance ONLY to executing, got %s", cmdAcc.Status)
	}
	if len(events) != 0 {
		t.Fatalf("accepted command must not emit terminal event before receipt, got %+v", events)
	}

	// Deliver authenticated async receipt via BusinessReceiptHandler -> transitions to completed!
	receiptHandler := BusinessReceiptHandler(worker, "webhook-secret")
	receiptBody, _ := json.Marshal(map[string]any{
		"command_id":    rAcc.CommandID,
		"downstream_id": "ACC-1",
		"status":        "completed",
		"occurred_at":   now.Add(2 * time.Second).Format(time.RFC3339),
	})
	// Unauthenticated request rejected.
	rrUnauth := httptest.NewRecorder()
	receiptHandler.ServeHTTP(rrUnauth, httptest.NewRequest(http.MethodPost, "/vehicle/receipt", bytes.NewReader(receiptBody)))
	if rrUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated receipt, got %d", rrUnauth.Code)
	}
	// Authenticated request accepted and completes command.
	reqAuth := httptest.NewRequest(http.MethodPost, "/vehicle/receipt", bytes.NewReader(receiptBody))
	reqAuth.Header.Set("Authorization", "Bearer webhook-secret")
	rrAuth := httptest.NewRecorder()
	receiptHandler.ServeHTTP(rrAuth, reqAuth)
	if rrAuth.Code != http.StatusOK {
		t.Fatalf("expected 200 for authenticated receipt, got %d body=%s", rrAuth.Code, rrAuth.Body.String())
	}
	if len(events) != 1 || events[0].CommandID != rAcc.CommandID || events[0].Status != contract.Completed {
		t.Fatalf("expected 1 completed event for %s, got %+v", rAcc.CommandID, events)
	}

	// 2. Two-step command generation + HTTP confirm -> posts confirm_cmds to /confirm and maps accepted -> query completed.
	mock.nextHandler = func(toolName string, args map[string]any, commandID string) (int, map[string]any) {
		return http.StatusOK, map[string]any{
			"isError": false,
			"structuredContent": map[string]any{
				"status":           "confirm_required",
				"requires_confirm": true,
				"downstream_id":    "GEN-2",
				"confirm_cmds":     []map[string]any{{"tool": toolName, "args": args}},
			},
		}
	}
	rCfm := enqueue("R-CFM", contract.Operation{Device: "trunk", Tool: "trunk_ctrl"}, map[string]any{"operate": "true"})
	if _, err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("ProcessNext two-step confirm: %v", err)
	}
	cmdCfm, _ := taskStore.GetCommand(ctx, rCfm.CommandID)
	if cmdCfm.Status != contract.Executing || cmdCfm.DownstreamID != "CFM-"+rCfm.CommandID {
		t.Fatalf("two-step confirm should reach executing with confirm downstream ID, got status=%s downstream=%s", cmdCfm.Status, cmdCfm.DownstreamID)
	}
	mock.mu.Lock()
	confirmCount := len(mock.confirmCalls)
	mock.queryStatus[rCfm.CommandID] = map[string]any{
		"command_id":    rCfm.CommandID,
		"downstream_id": cmdCfm.DownstreamID,
		"status":        "completed",
		"occurred_at":   now.Add(3 * time.Second).Format(time.RFC3339),
	}
	mock.mu.Unlock()
	if confirmCount != 1 {
		t.Fatalf("expected 1 HTTP confirm POST, got %d", confirmCount)
	}
	if err := worker.ReconcileCommand(ctx, rCfm.CommandID); err != nil {
		t.Fatalf("ReconcileCommand query: %v", err)
	}
	if len(events) != 2 || events[1].CommandID != rCfm.CommandID || events[1].Status != contract.Completed {
		t.Fatalf("expected query reconciliation to complete %s, got %+v", rCfm.CommandID, events)
	}

	// 2b. Two-step confirm required when ConfirmEndpointURL is unset -> safely rejected (never falsely accepted).
	chNoConfirm, err := NewBusinessMCPChannel(BusinessMCPConfig{
		EndpointURL: srv.URL + "/mcp",
		BearerToken: "biz-secret",
		Catalog:     cat,
	})
	if err != nil {
		t.Fatalf("NewBusinessMCPChannel no-confirm: %v", err)
	}
	respNoCfm, err := chNoConfirm.SendCommand(ctx, contract.VehicleCommand{
		Scope:     scope,
		TaskID:    "T-NOCFM",
		CommandID: "C-NOCFM",
		RequestID: "R-NOCFM",
		Operation: contract.Operation{Device: "trunk", Tool: "trunk_ctrl"},
		Params:    map[string]any{"operate": "true"},
	})
	if err != nil || respNoCfm.Kind != OutcomeRejected {
		t.Fatalf("missing confirm endpoint must reject confirm_required tool safely, got resp=%+v err=%v", respNoCfm, err)
	}

	// 3. Downstream business failure (isError: true) -> Worker emits failed.
	mock.nextHandler = func(toolName string, args map[string]any, commandID string) (int, map[string]any) {
		return http.StatusOK, map[string]any{
			"isError": true,
			"structuredContent": map[string]any{
				"code":    "VEHICLE_OFFLINE",
				"message": "vehicle is offline",
			},
		}
	}
	rFail := enqueue("R-FAIL", contract.Operation{Device: "lock", Tool: "car_lock_ctrl"}, map[string]any{"operate": "lock"})
	if _, err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("ProcessNext failed: %v", err)
	}
	if len(events) != 3 || events[2].CommandID != rFail.CommandID || events[2].Status != contract.Failed {
		t.Fatalf("expected failed event for %s, got %+v", rFail.CommandID, events)
	}

	// 4. Retryable error (HTTP 503) followed by completed on retry -> succeeds cleanly!
	var retryAttempts atomic.Int32
	mock.nextHandler = func(toolName string, args map[string]any, commandID string) (int, map[string]any) {
		if retryAttempts.Add(1) == 1 {
			return http.StatusServiceUnavailable, map[string]any{"message": "gateway busy"}
		}
		return http.StatusOK, map[string]any{
			"isError": false,
			"structuredContent": map[string]any{
				"status":        "completed",
				"confirmed":     true,
				"downstream_id": "RETRY-OK",
			},
		}
	}
	rRetry := enqueue("R-RETRY", contract.Operation{Device: "horn", Tool: "horn_honk_ctrl"}, map[string]any{"operate": "true"})
	if _, err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("ProcessNext retry 1: %v", err)
	}
	cmdRetry1, _ := taskStore.GetCommand(ctx, rRetry.CommandID)
	if cmdRetry1.Status != contract.PendingDispatch {
		t.Fatalf("retryable 503 should keep command in pending_dispatch for backoff retry, got %s", cmdRetry1.Status)
	}
	now = now.Add(2 * time.Second)
	if _, err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("ProcessNext retry 2: %v", err)
	}
	if len(events) != 4 || events[3].CommandID != rRetry.CommandID || events[3].Status != contract.Completed {
		t.Fatalf("expected completed event on retry for %s, got %+v", rRetry.CommandID, events)
	}

	// 5. Timeout / uncertain without receipt or query resolution -> result_unknown after ConfirmTimeout!
	mock.nextHandler = func(toolName string, args map[string]any, commandID string) (int, map[string]any) {
		return http.StatusGatewayTimeout, map[string]any{"message": "gateway timeout"}
	}
	rTimeout := enqueue("R-TIMEOUT", contract.Operation{Device: "sunroof", Tool: "sunroof_ctrl"}, map[string]any{"operate": "10"})
	if _, err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("ProcessNext timeout: %v", err)
	}
	cmdTO, _ := taskStore.GetCommand(ctx, rTimeout.CommandID)
	if cmdTO.Status != contract.Executing {
		t.Fatalf("gateway timeout should enter executing for reconciliation, got %s", cmdTO.Status)
	}
	now = now.Add(35 * time.Second)
	if err := worker.ReconcileCommand(ctx, rTimeout.CommandID); err != nil {
		t.Fatalf("ReconcileCommand timeout: %v", err)
	}
	if len(events) != 5 || events[4].CommandID != rTimeout.CommandID || events[4].Status != contract.ResultUnknown {
		t.Fatalf("expected result_unknown after confirm timeout for %s, got %+v", rTimeout.CommandID, events)
	}

	// 6. navi_ctrl untrusted / fabricated POI MUST be rejected before any downstream call!
	mock.mu.Lock()
	callsBefore := len(mock.toolCalls)
	mock.mu.Unlock()
	respBadPOI, err := ch.SendCommand(ctx, contract.VehicleCommand{
		Scope:     scope,
		TaskID:    "T-BADPOI",
		CommandID: "C-BADPOI",
		RequestID: "R-BADPOI",
		Operation: contract.Operation{Device: "navigation", Tool: "navi_ctrl"},
		Params: map[string]any{
			"id":        "FAKE-999",
			"name":      "虚构目的地",
			"address":   "虚构地址",
			"longitude": "120.1234",
			"latitude":  "30.1234",
		},
	})
	if err != nil || respBadPOI.Kind != OutcomeRejected {
		t.Fatalf("untrusted POI must be rejected before dispatch, got resp=%+v err=%v", respBadPOI, err)
	}

	// 7. car_window_ctrl whole-vehicle scope check: single-window position arg MUST be rejected!
	respSingleWin, err := ch.SendCommand(ctx, contract.VehicleCommand{
		Scope:     scope,
		TaskID:    "T-SINGLEWIN",
		CommandID: "C-SINGLEWIN",
		RequestID: "R-SINGLEWIN",
		Operation: contract.Operation{Device: "window", Tool: "car_window_ctrl"},
		Params:    map[string]any{"position": "rear_left", "open_pct": "0"},
	})
	if err != nil || respSingleWin.Kind != OutcomeRejected {
		t.Fatalf("car_window_ctrl must reject unsupported per-window position param, got resp=%+v err=%v", respSingleWin, err)
	}

	mock.mu.Lock()
	callsAfter := len(mock.toolCalls)
	mock.mu.Unlock()
	if callsAfter != callsBefore {
		t.Fatalf("rejected untrusted POI / single-window calls must send 0 downstream MCP requests, got %d", callsAfter-callsBefore)
	}
}
