package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kirin7002/app_personal_agent/contract"
	"github.com/kirin7002/app_personal_agent/vehicle/executor"
	"github.com/kirin7002/app_personal_agent/vehicle/runs"
	"github.com/kirin7002/app_personal_agent/vehicle/scheduler"
	"github.com/kirin7002/app_personal_agent/vehicle/tasks"
	"github.com/kirin7002/app_personal_agent/vehicle/turns"
)

func TestScheduledReminderTimerEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const mcpToken = "test-timer-mcp"
	const demoToken = "test-timer-user"
	const hermesKey = "test-timer-hermes"
	const transcript = "一分钟后提醒我，我要泡个面"
	const taskText = "提醒用户：一分钟时间到了，你的泡面可以吃了"
	const reminderReply = "一分钟时间到了，你的泡面可以吃了！"
	scope := contract.Scope{UserID: "test-user", VehicleID: "sim-car", SessionID: "session-timer-1"}

	var mcpURL string
	ready := make(chan struct{})
	planID := make(chan string, 1)
	timerSession := make(chan string, 1)
	hermes := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+hermesKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/runs/") {
			id := strings.TrimPrefix(r.URL.Path, "/v1/runs/")
			output := "Untrusted model reply."
			if id == "run_timer_reminder" {
				output = reminderReply
			}
			_ = json.NewEncoder(w).Encode(runs.Run{ID: id, Status: "completed", Output: output})
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/runs" {
			http.NotFound(w, r)
			return
		}
		var run runs.StartRequest
		if err := json.NewDecoder(r.Body).Decode(&run); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		handle := r.Header.Get(contract.TurnHandleHeader)
		session := r.Header.Get(contract.HermesSessionHeader)
		if run.SessionID != session || handle == "" || r.Header.Get("Idempotency-Key") == "" {
			t.Error("missing trusted Runs admission metadata")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		<-ready
		id := "run_create_timer"
		if strings.HasPrefix(session, scheduler.TimerPrefix) {
			id = "run_timer_reminder"
			if run.Input != taskText {
				t.Errorf("unexpected timer run input: %q", run.Input)
			}
			if !strings.Contains(run.Instructions, "[定时任务自动触发]") {
				t.Errorf("missing scheduled trigger framing in instructions")
			}
			// Guard verification: recursive timer creation must be rejected.
			recursive := callMCPToolRaw(t, mcpURL+"/mcp", mcpToken, handle, session, scheduler.CreateTool, map[string]any{
				"schedule":  map[string]any{"type": "once", "delay_seconds": 60},
				"task_text": "套娃定时",
			})
			if isErr, _ := recursive["isError"].(bool); !isErr {
				t.Errorf("expected recursive create_scheduled_plan to fail, got %v", recursive)
			}
			timerSession <- session
		} else {
			if run.Input != transcript {
				t.Errorf("unexpected utterance: %q", run.Input)
			}
			payload := map[string]any{
				"schedule":  map[string]any{"type": "once", "delay_seconds": 60},
				"task_text": taskText,
				"summary":   "泡面提醒",
			}
			created := callMCPTool(t, mcpURL+"/mcp", mcpToken, handle, session, scheduler.CreateTool, payload)
			replayed := callMCPTool(t, mcpURL+"/mcp", mcpToken, handle, session, scheduler.CreateTool, payload)
			if created["plan_id"] == "" || created["plan_id"] != replayed["plan_id"] {
				t.Errorf("timer replay created a second plan: %v %v", created, replayed)
			}
			planID <- created["plan_id"].(string)
		}
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(runs.Run{ID: id, Status: "queued"})
	}))
	defer hermes.Close()

	app, err := buildApp(ctx, config{
		SQLitePath: filepath.Join(t.TempDir(), "reminder.sqlite"), HermesURL: hermes.URL,
		HermesAPIKey: hermesKey, MCPServiceToken: mcpToken, DemoAuthToken: demoToken,
		DemoUserID: scope.UserID, DemoVehicleID: scope.VehicleID,
		PromptFile: filepath.Join("..", "..", "hermes", "prompts", "vehicle_system_prompt.md"),
		SimMode:    "auto_complete", TTSMode: "tone",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	internal := httptest.NewServer(app.mcpHandler)
	defer internal.Close()
	mcpURL = internal.URL
	close(ready)
	public := httptest.NewServer(app.publicHandler)
	defer public.Close()

	reply := postUtterance(t, public.URL+"/voice/utterances", demoToken, map[string]string{
		"session_id": scope.SessionID, "vehicle_id": scope.VehicleID, "request_id": "create-noodle-1", "text": transcript,
	})
	if !strings.Contains(reply.Text, "定时任务已设置") || !strings.Contains(reply.Text, "1分钟后") || !strings.Contains(reply.Text, "泡面提醒") || reply.CommandID != "" {
		t.Fatalf("unexpected creation reply: %+v", reply)
	}
	createdID := <-planID

	plans, err := app.scheduled.Store.List(ctx, scope)
	if err != nil || len(plans) != 1 || plans[0].NextAt == nil {
		t.Fatalf("missing saved timer plan: %+v %v", plans, err)
	}
	dueAt := *plans[0].NextAt

	// Before due: nothing fires.
	app.scheduled.Now = func() time.Time { return dueAt.Add(-time.Second) }
	if claimed, err := app.scheduled.Tick(ctx); err != nil || claimed {
		t.Fatalf("claimed before due: %v %v", claimed, err)
	}

	// Subscribe to SSE ring buffer before due tick to confirm proactive push.
	_, subCh, _, _, stopSub := app.events.Subscribe(scope, app.events.Cursor(scope))
	defer stopSub()

	app.scheduled.Now = func() time.Time { return dueAt }
	if claimed, err := app.scheduled.Tick(ctx); err != nil || !claimed {
		t.Fatalf("did not claim due reminder: %v %v", claimed, err)
	}
	if got := <-timerSession; !strings.HasPrefix(got, scheduler.TimerPrefix+createdID+"-") {
		t.Fatalf("unexpected isolated timer session %q", got)
	}

	// Verify active proactive notification stored for voice gateway.
	notifs, err := app.scheduled.Store.ListActiveNotifications(ctx, scope, dueAt.Add(time.Second))
	if err != nil || len(notifs) != 1 || notifs[0].Text != reminderReply {
		t.Fatalf("unexpected proactive notifications: %+v %v", notifs, err)
	}

	// Verify SSE received timer.triggered and assistant message.upsert.
	var sawTriggered, sawAssistantMsg bool
	drainDeadline := time.After(500 * time.Millisecond)
drain:
	for {
		select {
		case ev := <-subCh:
			if ev.Event == "timer.triggered" && strings.Contains(string(ev.Data), reminderReply) {
				sawTriggered = true
			}
			if ev.Event == "message.upsert" && strings.Contains(string(ev.Data), `"role":"assistant"`) && strings.Contains(string(ev.Data), reminderReply) {
				sawAssistantMsg = true
			}
			if sawTriggered && sawAssistantMsg {
				break drain
			}
		case <-drainDeadline:
			break drain
		}
	}
	if !sawTriggered || !sawAssistantMsg {
		t.Fatalf("expected SSE proactive events (triggered=%v assistantMsg=%v)", sawTriggered, sawAssistantMsg)
	}

	plans, err = app.scheduled.Store.List(ctx, scope)
	if err != nil || len(plans) != 1 || plans[0].Status != scheduler.Finished || plans[0].Latest == nil ||
		plans[0].Latest.Status != scheduler.Completed || plans[0].Latest.ReplyText != reminderReply {
		t.Fatalf("unexpected completed reminder plan: %+v %v", plans, err)
	}
}

func TestScheduledPlanFromUtteranceToVehicleReceipt(t *testing.T) {
	testScheduledPlanFromUtteranceToVehicleReceipt(t, "")
}

func TestScheduledPlanMySQLFromUtteranceToVehicleReceipt(t *testing.T) {
	dsn := os.Getenv("P2_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set P2_MYSQL_DSN to a disposable, empty MySQL database")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, statement := range append([]string{turns.MySQLSchema}, tasks.EnsureSQLSchemaStatements()...) {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	testScheduledPlanFromUtteranceToVehicleReceipt(t, dsn)
}

func testScheduledPlanFromUtteranceToVehicleReceipt(t *testing.T, mysqlDSN string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const mcpToken = "test-scheduled-mcp"
	const demoToken = "test-scheduled-user"
	const hermesKey = "test-scheduled-hermes"
	const transcript = "明早八点，杭州低于二十度就开空调"
	const taskText = "查询杭州实时气温，如果低于20摄氏度就打开空调；否则简短告知当前气温无需开空调"
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	tomorrow := time.Now().In(loc).AddDate(0, 0, 1)
	at := time.Date(tomorrow.Year(), tomorrow.Month(), tomorrow.Day(), 8, 0, 0, 0, loc)
	scope := contract.Scope{UserID: "test-user", VehicleID: "sim-car", SessionID: "session-1"}

	var mcpURL string
	ready := make(chan struct{})
	planID := make(chan string, 1)
	scheduledRun := make(chan string, 1)
	hermes := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+hermesKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/runs/") {
			id := strings.TrimPrefix(r.URL.Path, "/v1/runs/")
			_ = json.NewEncoder(w).Encode(runs.Run{ID: id, Status: "completed", Output: "正在处理车辆指令。"})
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/runs" {
			http.NotFound(w, r)
			return
		}
		var run runs.StartRequest
		if err := json.NewDecoder(r.Body).Decode(&run); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		handle := r.Header.Get(contract.TurnHandleHeader)
		session := r.Header.Get(contract.HermesSessionHeader)
		if run.SessionID != session || handle == "" || r.Header.Get("Idempotency-Key") == "" {
			t.Error("missing trusted Runs admission metadata")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		<-ready
		id := "run_creation"
		if strings.HasPrefix(session, scheduler.TimerPrefix) {
			id = "run_timer_vehicle"
			if run.Input != taskText {
				t.Errorf("unexpected scheduled task input: %q", run.Input)
			}
			// Guard verification: background timer cannot create pending_reply tasks.
			followUp := callMCPToolRaw(t, mcpURL+"/mcp", mcpToken, handle, session, contract.CreateVehicleTask, map[string]any{
				"device": "window", "tool": "close", "params": map[string]any{},
			})
			if isErr, _ := followUp["isError"].(bool); !isErr {
				t.Errorf("expected create_vehicle_task to be rejected in timer run, got %v", followUp)
			}
			// Simulate Hermes checking weather (< 20C) and dispatching HVAC power on via Go MCP.
			dispatched := callMCPTool(t, mcpURL+"/mcp", mcpToken, handle, session, contract.DispatchVehicleCommand, map[string]any{
				"device": "hvac", "tool": "set_power", "params": map[string]any{"power": "on"},
			})
			if dispatched["command_id"] == "" {
				t.Errorf("timer vehicle dispatch failed: %v", dispatched)
			}
			scheduledRun <- session
		} else {
			if run.Input != transcript {
				t.Errorf("unexpected utterance: %q", run.Input)
			}
			// Guard verification: immediate vehicle dispatch on a future scheduled utterance must be blocked.
			blocked := callMCPToolRaw(t, mcpURL+"/mcp", mcpToken, handle, session, contract.DispatchVehicleCommand, map[string]any{
				"device": "hvac", "tool": "set_power", "params": map[string]any{"power": "on"},
			})
			if isErr, _ := blocked["isError"].(bool); !isErr {
				t.Errorf("expected immediate dispatch on future schedule utterance to be blocked, got %v", blocked)
			}

			payload := map[string]any{
				"schedule":  map[string]any{"type": "once", "timezone": "Asia/Shanghai", "at": at.Format(time.RFC3339)},
				"task_text": taskText,
				"summary":   "杭州低于20度开空调",
			}
			created := callMCPTool(t, mcpURL+"/mcp", mcpToken, handle, session, scheduler.CreateTool, payload)
			replayed := callMCPTool(t, mcpURL+"/mcp", mcpToken, handle, session, scheduler.CreateTool, payload)
			if created["plan_id"] == "" || created["plan_id"] != replayed["plan_id"] {
				t.Errorf("plan replay created a second plan: %v %v", created, replayed)
			}
			planID <- created["plan_id"].(string)
		}
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(runs.Run{ID: id, Status: "queued"})
	}))
	defer hermes.Close()

	app, err := buildApp(ctx, config{
		SQLitePath: filepath.Join(t.TempDir(), "scheduled.sqlite"), HermesURL: hermes.URL, MySQLDSN: mysqlDSN,
		HermesAPIKey: hermesKey, MCPServiceToken: mcpToken, DemoAuthToken: demoToken,
		DemoUserID: scope.UserID, DemoVehicleID: scope.VehicleID,
		CatalogMode: "demo",
		PromptFile:  filepath.Join("..", "..", "hermes", "prompts", "vehicle_system_prompt.md"),
		SimMode:     "accepted_only", TTSMode: "tone",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	internal := httptest.NewServer(app.mcpHandler)
	defer internal.Close()
	mcpURL = internal.URL
	close(ready)
	public := httptest.NewServer(app.publicHandler)
	defer public.Close()

	reply := postUtterance(t, public.URL+"/voice/utterances", demoToken, map[string]string{
		"session_id": scope.SessionID, "vehicle_id": scope.VehicleID, "request_id": "create-1", "text": transcript,
	})
	if !strings.Contains(reply.Text, "定时任务已设置") || reply.CommandID != "" {
		t.Fatalf("unexpected creation reply: %+v", reply)
	}
	createdID := <-planID
	before := at.Add(-time.Second)
	app.scheduled.Now = func() time.Time { return before }
	if claimed, err := app.scheduled.Tick(ctx); err != nil || claimed {
		t.Fatalf("claimed before due: %v %v", claimed, err)
	}
	if claimed, err := app.worker.ProcessNext(ctx); err != nil || claimed {
		t.Fatalf("dispatched during plan creation: %v %v", claimed, err)
	}

	app.scheduled.Now = func() time.Time { return at }
	app.worker.Now = app.scheduled.Now
	if claimed, err := app.scheduled.Tick(ctx); err != nil || !claimed {
		t.Fatalf("did not claim due schedule: %v %v", claimed, err)
	}
	if got := <-scheduledRun; !strings.HasPrefix(got, scheduler.TimerPrefix+createdID+"-") {
		t.Fatalf("unexpected isolated session %q", got)
	}
	plans, err := app.scheduled.Store.List(ctx, scope)
	if err != nil || len(plans) != 1 || plans[0].Latest == nil || plans[0].Latest.CommandID == "" {
		t.Fatalf("scheduled command not recorded: %v %v", plans, err)
	}
	run := plans[0].Latest
	if run.Status != string(contract.PendingDispatch) {
		t.Fatalf("unexpected run snapshot: %+v", run)
	}
	if claimed, err := app.worker.ProcessNext(ctx); err != nil || !claimed {
		t.Fatalf("executor did not dispatch: %v %v", claimed, err)
	}
	plans, err = app.scheduled.Store.List(ctx, scope)
	if err != nil || plans[0].Latest.Status != string(contract.Executing) {
		t.Fatalf("acceptance was not recorded as executing: %v %v", plans, err)
	}
	for range 2 {
		if err := app.worker.HandleReceipt(ctx, executor.VehicleReceipt{
			CommandID: run.CommandID, Status: executor.ReceiptCompleted, OccurredAt: at,
		}); err != nil {
			t.Fatal(err)
		}
	}
	plans, err = app.scheduled.Store.List(ctx, scope)
	if err != nil || plans[0].Latest.Status != string(contract.Completed) || app.simChannel.SendCount(run.CommandID) != 1 {
		t.Fatalf("completed plan has unexpected result: %v %v", plans, err)
	}
	events, err := app.taskStore.ListVehicleResults(ctx, scope, at.Add(-time.Second))
	if err != nil || len(events) != 1 || events[0].CommandID != run.CommandID || events[0].Status != contract.Completed || events[0].Params["power"] != "on" {
		t.Fatalf("unexpected vehicle result events: %v %v", events, err)
	}
}

func callMCPToolRaw(t *testing.T, url, token, handle, session, name string, args map[string]any) map[string]any {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
			"_meta": map[string]any{
				"vehicle.turn_handle":       handle,
				"vehicle.hermes_session_id": session,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(contract.TurnHandleHeader, handle)
	req.Header.Set(contract.HermesSessionHeader, session)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var rpc struct {
		Result map[string]any `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rpc); err != nil {
		t.Fatal(err)
	}
	return rpc.Result
}
