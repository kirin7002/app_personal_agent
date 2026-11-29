package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/kirin7002/app_personal_agent/contract"
	"github.com/kirin7002/app_personal_agent/vehicle/catalog"
	"github.com/kirin7002/app_personal_agent/vehicle/tasks"
)

func TestRecentTasksGroupsBatchAndShowsIndividualOutcomes(t *testing.T) {
	ctx := context.Background()
	db, err := tasks.OpenSQLite(filepath.Join(t.TempDir(), "recent.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	telemetry := catalog.NewMemoryTelemetry()
	cat := catalog.NewService(telemetry)
	store := tasks.NewSQLiteStore(db, tasks.NewCatalogValidator(cat))
	scope := contract.Scope{UserID: "demo-user", SessionID: "batch-session", VehicleID: "sim-car"}
	now := time.Now().UTC()
	request := func(id string, at time.Time) tasks.TaskWriteRequest {
		return tasks.TaskWriteRequest{
			Turn: contract.TurnContext{VehicleTurn: contract.VehicleTurn{Scope: scope, RequestID: id}},
			Now:  at,
		}
	}
	window := contract.TaskMutation{
		Operation: contract.Operation{Device: "window", Tool: "close"},
		Params:    map[string]any{"position": "rear_left"},
	}
	batch, err := store.DispatchBatch(ctx, tasks.BatchWriteRequest{
		TaskWriteRequest: request("batch", now.Add(-2*time.Second)),
		Commands: []contract.TaskMutation{
			{Operation: contract.Operation{Device: "hvac", Tool: "set_power"}, Params: map[string]any{"power": "on"}},
			window,
		},
	})
	if err != nil || len(batch.Commands) != 2 {
		t.Fatalf("register batch: %+v, %v", batch, err)
	}
	singleReq := request("independent", now.Add(-time.Second))
	singleReq.Mutation = window
	single, err := store.DispatchCommand(ctx, singleReq)
	if err != nil {
		t.Fatal(err)
	}
	app := &demoApp{
		cfg:       config{DemoUserID: scope.UserID, DemoVehicleID: scope.VehicleID, DemoAuthToken: "test-demo"},
		taskStore: store, telemetry: telemetry, events: NewEventBus(20),
	}
	read := func(session string) []contract.TaskResult {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/state?session_id="+session, nil)
		req.Header.Set("Authorization", "Bearer test-demo")
		rr := httptest.NewRecorder()
		app.handleAPIState(rr, req)
		var result struct {
			Recent []contract.TaskResult `json:"recent_tasks"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &result); rr.Code != http.StatusOK || err != nil {
			t.Fatalf("read recent tasks: %d %s (%v)", rr.Code, rr.Body, err)
		}
		return result.Recent
	}
	verify := func(parent, first, second contract.Status) {
		t.Helper()
		recent := read(scope.SessionID)
		if len(recent) != 2 || recent[0].TaskID != single.TaskID || len(recent[0].Commands) != 0 {
			t.Fatalf("expected a standalone task and one batch: %+v", recent)
		}
		group := recent[1]
		if group.Status != parent || group.TaskID != batch.Commands[0].TaskID || len(group.Commands) != 2 ||
			group.Commands[0].TaskID != batch.Commands[0].TaskID || group.Commands[0].Status != first ||
			group.Commands[1].TaskID != batch.Commands[1].TaskID || group.Commands[1].Status != second {
			t.Fatalf("unexpected batch %s: %+v", parent, group)
		}
	}

	verify(contract.PendingDispatch, contract.PendingDispatch, contract.PendingDispatch)
	for _, item := range batch.Commands {
		if err := store.MarkCommandExecuting(ctx, item.CommandID, "", now, ""); err != nil {
			t.Fatal(err)
		}
	}
	if applied, _, err := store.TransitionCommandOutcome(ctx, batch.Commands[0].CommandID, contract.Completed, "", now); err != nil || !applied {
		t.Fatalf("complete the first action: applied=%v err=%v", applied, err)
	}
	verify(contract.Executing, contract.Completed, contract.Executing)
	if applied, _, err := store.TransitionCommandOutcome(ctx, batch.Commands[1].CommandID, contract.Failed, "", now); err != nil || !applied {
		t.Fatalf("fail the second action: applied=%v err=%v", applied, err)
	}
	verify(contract.Status("partially_completed"), contract.Completed, contract.Failed)
	if recent := read("different-session"); len(recent) != 0 {
		t.Fatalf("grouping escaped the authenticated session: %+v", recent)
	}
}
