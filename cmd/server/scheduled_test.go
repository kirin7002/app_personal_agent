package main

import (
	"bytes"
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
			_ = json.NewEncoder(w).Encode(runs.Run{ID: id, Status: "completed", Output: "Untrusted model reply."})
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
		if strings.HasPrefix(session, "scheduled-") {
			id = "run_weather"
			if !strings.Contains(run.Instructions, "weather.search_local") || !strings.Contains(run.Input, "杭州") {
				t.Errorf("unexpected scheduled lookup: %+v", run)
			}
			sendScheduledObservation(t, mcpURL, handle, session, mcpToken, at, 18)
			scheduledRun <- session
		} else {
			if run.Input != transcript {
				t.Errorf("unexpected utterance: %q", run.Input)
			}
			payload := map[string]any{
				"schedule":  map[string]any{"type": "once", "timezone": "Asia/Shanghai", "at": at.Format(time.RFC3339)},
				"condition": map[string]any{"metric": "outdoor_temperature_c", "city": "杭州", "operator": "lt", "value": 20},
				"action":    map[string]any{"device": "hvac", "tool": "set_power", "params": map[string]any{"power": "on"}},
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
		PromptFile: filepath.Join("..", "..", "hermes", "prompts", "vehicle_system_prompt.md"),
		SimMode:    "accepted_only", TTSMode: "tone",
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
	if !strings.Contains(reply.Text, "定时计划已设置") || reply.CommandID != "" {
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
	if got := <-scheduledRun; !strings.HasPrefix(got, "scheduled-"+createdID+"-") {
		t.Fatalf("unexpected isolated session %q", got)
	}
	plans, err := app.scheduled.Store.List(ctx, scope)
	if err != nil || len(plans) != 1 || plans[0].Latest == nil || plans[0].Latest.CommandID == "" {
		t.Fatalf("scheduled command not recorded: %v %v", plans, err)
	}
	run := plans[0].Latest
	if run.Status != string(contract.PendingDispatch) || run.Weather == nil || run.Weather.TemperatureC != 18 {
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

func sendScheduledObservation(t *testing.T, base, handle, session, token string, at time.Time, temperature float64) {
	t.Helper()
	payload := map[string]any{"area": "杭州", "result": map[string]any{
		"structuredContent": scheduler.Observation{City: "杭州市", TemperatureC: temperature, ObservedAt: at},
	}}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, base+scheduler.WeatherCallbackPath, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(contract.TurnHandleHeader, handle)
	req.Header.Set(contract.HermesSessionHeader, session)
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Errorf("weather callback returned HTTP %d", response.StatusCode)
	}
}
