package scheduler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kirin7002/app_personal_agent/contract"
	"github.com/kirin7002/app_personal_agent/vehicle/catalog"
	"github.com/kirin7002/app_personal_agent/vehicle/runs"
	"github.com/kirin7002/app_personal_agent/vehicle/tasks"
)

type fakeWeatherRun struct {
	meta   contract.TurnMetadata
	start  func(contract.TurnMetadata)
	starts int
}

func (f *fakeWeatherRun) Start(_ context.Context, _ runs.StartRequest, meta contract.TurnMetadata, _ string) (runs.Run, error) {
	f.starts++
	f.meta = meta
	if f.start != nil {
		f.start(meta)
	}
	return runs.Run{ID: "weather"}, nil
}
func (f *fakeWeatherRun) Wait(context.Context, string) (runs.Run, error) {
	return runs.Run{ID: "weather", Status: "completed", Output: "杭州18度。"}, nil
}

func fixture(t *testing.T, path string) *Service {
	t.Helper()
	db, err := tasks.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store, err := Open(context.Background(), db, false)
	if err != nil {
		t.Fatal(err)
	}
	validator := tasks.NewCatalogValidator(catalog.NewService(nil))
	return &Service{
		Store: store, Tasks: tasks.NewSQLiteStore(db, validator), Validator: validator, Runs: &fakeWeatherRun{},
		VehicleState: func(context.Context, contract.Scope) (bool, bool) { return true, true },
	}
}

func create(t *testing.T, s *Service, at time.Time, kind string) Plan {
	t.Helper()
	loc := time.FixedZone("UTC+8", 8*60*60)
	p, err := s.Create(context.Background(), contract.TurnContext{VehicleTurn: contract.VehicleTurn{
		Scope:     contract.Scope{UserID: "user", VehicleID: "car", SessionID: "test"},
		RequestID: "request-1", FinalTranscript: contract.FinalTranscript{Text: "明早八点杭州低于二十度就开空调"},
	}}, Spec{
		Schedule:  Schedule{Type: kind, At: at.In(loc), Timezone: "Asia/Shanghai"},
		Condition: Condition{City: "杭州", Metric: "outdoor_temperature_c", Operator: "lt", Value: 20},
		Action:    Action{Operation: contract.Operation{Device: "hvac", Tool: "set_power"}, Params: map[string]any{"power": "on"}},
	}, at.Add(-time.Hour), nil)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func observationRequest(meta contract.TurnMetadata, observed Observation, token string) *http.Request {
	payload, _ := json.Marshal(map[string]any{"area": "杭州", "result": map[string]any{"structuredContent": observed}})
	r := httptest.NewRequest(http.MethodPost, WeatherCallbackPath, strings.NewReader(string(payload)))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set(contract.TurnHandleHeader, meta.TurnHandle)
	r.Header.Set(contract.HermesSessionHeader, meta.HermesSessionID)
	return r
}

func TestOccurrenceDecision(t *testing.T) {
	at := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name, want, city        string
		offset, observed        time.Duration
		temperature             float64
		bound, online, callback bool
	}{
		{name: "equal threshold", want: ConditionNotMet, city: "杭州", temperature: 20, bound: true, online: true, callback: true},
		{name: "model output ignored", want: ConditionUnknown, bound: true, online: true},
		{name: "wrong city", want: ConditionUnknown, city: "南京", temperature: 18, bound: true, online: true, callback: true},
		{name: "old observation", want: ConditionUnknown, city: "杭州", temperature: 18, observed: -time.Hour, bound: true, online: true, callback: true},
		{name: "offline", want: VehicleOffline, city: "杭州", temperature: 18, bound: true, callback: true},
		{name: "unbound", want: Paused},
		{name: "missed", want: Missed, offset: GracePeriod + time.Second, bound: true, online: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := fixture(t, filepath.Join(t.TempDir(), "plans.sqlite"))
			p := create(t, s, at, "once")
			ctx := context.Background()
			s.Now = func() time.Time { return at.Add(tt.offset) }
			s.VehicleState = func(context.Context, contract.Scope) (bool, bool) { return tt.bound, tt.online }
			weather := s.Runs.(*fakeWeatherRun)
			if tt.callback {
				weather.start = func(meta contract.TurnMetadata) {
					obs := Observation{City: tt.city, TemperatureC: tt.temperature, ObservedAt: at.Add(tt.observed)}
					handler := s.WeatherHandler("test-secret")
					bad := httptest.NewRecorder()
					handler.ServeHTTP(bad, observationRequest(meta, obs, "wrong-secret"))
					if bad.Code != http.StatusUnauthorized {
						t.Errorf("bad token returned %d", bad.Code)
					}
					rec := httptest.NewRecorder()
					handler.ServeHTTP(rec, observationRequest(meta, obs, "test-secret"))
					if rec.Code != http.StatusNoContent && rec.Code != http.StatusUnprocessableEntity {
						t.Errorf("unexpected status %d", rec.Code)
					}
				}
			}
			if claimed, err := s.Tick(ctx); err != nil || !claimed {
				t.Fatalf("tick: %v %v", claimed, err)
			}
			plans, err := s.Store.List(ctx, p.Scope)
			if err != nil || len(plans) != 1 || plans[0].Latest == nil {
				t.Fatalf("list: %v %v", plans, err)
			}
			if run := plans[0].Latest; run.Status != tt.want || run.CommandID != "" {
				t.Fatalf("got run %+v, want %s with no command", run, tt.want)
			}
			if tt.want == Paused && plans[0].Status != Paused {
				t.Fatalf("unbound plan: %+v", plans[0])
			}
			if tt.want == Missed && (weather.starts != 0 || plans[0].Status != Finished) {
				t.Fatalf("missed plan started weather or stayed open: %+v", plans[0])
			}
			if _, err := s.Tasks.ClaimNextCommand(ctx, "validator", time.Second, at); err != nil {
				t.Fatal(err)
			} else if command, err := s.Tasks.ReadTurnProgress(ctx, p.Scope, "scheduled-"+plans[0].Latest.ID); err != contract.ErrTurnHasNoWrite {
				t.Fatalf("unexpected task progress: %+v %v", command, err)
			}
		})
	}
}

func TestClaimRecoveryAndReconcileExistingCommand(t *testing.T) {
	at := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	ctx := context.Background()
	file := filepath.Join(t.TempDir(), "shared.sqlite")
	a, b := fixture(t, file), fixture(t, file)
	p := create(t, a, at, "daily")
	var wg sync.WaitGroup
	claims := make(chan *job, 2)
	for _, service := range []*Service{a, b} {
		wg.Go(func() {
			j, err := service.Store.claim(ctx, at)
			if err != nil {
				t.Error(err)
			}
			claims <- j
		})
	}
	wg.Wait()
	close(claims)
	var job *job
	for j := range claims {
		if j == nil {
			continue
		}
		if job != nil {
			t.Fatal("same occurrence was claimed twice")
		}
		job = j
	}
	if job == nil {
		t.Fatal("occurrence was not claimed")
	}

	// Simulate a crash after the command transaction committed but before the
	// scheduled occurrence was linked to that command.
	persisted, err := a.Tasks.DispatchCommand(ctx, tasks.TaskWriteRequest{
		Turn:     contract.TurnContext{VehicleTurn: contract.VehicleTurn{Scope: p.Scope, RequestID: job.requestID()}},
		Mutation: contract.TaskMutation{Operation: p.Action.Operation, Params: p.Action.Params}, Now: at,
	})
	if err != nil {
		t.Fatal(err)
	}
	b.Now = func() time.Time { return at.Add(GracePeriod + time.Second) }
	if claimed, err := b.Tick(ctx); err != nil || !claimed {
		t.Fatalf("recovery: %v %v", claimed, err)
	}
	plans, err := b.Store.List(ctx, p.Scope)
	if err != nil || len(plans) != 1 || plans[0].Latest == nil {
		t.Fatalf("list: %v %v", plans, err)
	}
	if plans[0].Latest.CommandID != persisted.CommandID || plans[0].Latest.Status != string(contract.PendingDispatch) {
		t.Fatalf("did not reconcile original command: %+v", plans[0].Latest)
	}
	if plans[0].NextAt == nil || !plans[0].NextAt.Equal(at.Add(24*time.Hour)) {
		t.Fatalf("unexpected next occurrence: %v", plans[0].NextAt)
	}
	if b.Runs.(*fakeWeatherRun).starts != 0 {
		t.Fatal("recovery repeated weather lookup")
	}
	cmd, err := b.Tasks.GetCommand(ctx, persisted.CommandID)
	if err != nil {
		t.Fatal(err)
	}
	reason, err := b.BeforeSend(ctx, cmd.VehicleCommand, b.now())
	if err != nil || reason == "" {
		t.Fatalf("late command would have been sent: %q %v", reason, err)
	}
}

func TestPlanManagementUsesUserAndVehicleScope(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	now := at.Add(-time.Hour)
	s := fixture(t, filepath.Join(t.TempDir(), "management.sqlite"))
	p := create(t, s, at, "weekly")
	turn := contract.TurnContext{VehicleTurn: contract.VehicleTurn{Scope: p.Scope, RequestID: "manage"}}
	turn.Scope.SessionID = "another-session"
	if paused, err := s.Store.Update(ctx, turn, p.ID, "pause", now, nil); err != nil || paused.Status != Paused {
		t.Fatalf("pause: %v %v", paused, err)
	}
	if claimed, err := s.Store.claim(ctx, at); err != nil || claimed != nil {
		t.Fatalf("paused plan was claimed: %v %v", claimed, err)
	}
	if resumed, err := s.Store.Update(ctx, turn, p.ID, "resume", at, nil); err != nil || resumed.NextAt == nil || !resumed.NextAt.Equal(at.AddDate(0, 0, 7)) {
		t.Fatalf("resume: %v %v", resumed, err)
	}
	intruder := turn
	intruder.Scope.VehicleID = "other-car"
	if _, err := s.Store.Update(ctx, intruder, p.ID, "cancel", now, nil); err == nil {
		t.Fatal("other vehicle cancelled the plan")
	}
	if plans, err := s.Store.List(ctx, intruder.Scope); err != nil || len(plans) != 0 {
		t.Fatalf("other vehicle saw plans: %v %v", plans, err)
	}
	if cancelled, err := s.Store.Update(ctx, turn, p.ID, "cancel", now, nil); err != nil || cancelled.Status != Cancelled || cancelled.NextAt != nil {
		t.Fatalf("cancel: %v %v", cancelled, err)
	}
}

func TestDecodeBailianWeatherObservation(t *testing.T) {
	result := json.RawMessage(`{
		"content":[{"type":"text","text":"{\"city\":\"杭州\",\"code\":0,\"ret_code\":0,\"current\":\"{\\\"temperature\\\":\\\"10\\\",\\\"temperature_time\\\":\\\"08:00\\\"}\",\"today\":\"{\\\"day\\\":\\\"20261130\\\"}\"}"}],
		"isError":false
	}`)
	obs, err := decodeWeather(result)
	wantAt := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	if err != nil || obs.City != "杭州" || obs.TemperatureC != 10 || !obs.ObservedAt.Equal(wantAt) {
		t.Fatalf("unexpected Bailian observation %+v: %v", obs, err)
	}
}
