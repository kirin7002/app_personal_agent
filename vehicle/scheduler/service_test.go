package scheduler

import (
	"context"
	"encoding/json"
	"errors"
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

type fakeTurnExecutor struct {
	mu       sync.Mutex
	requests []contract.ScheduledTurnRequest
	fn       func(context.Context, contract.ScheduledTurnRequest) (contract.SpeechReply, error)
}

func (f *fakeTurnExecutor) HandleScheduledTurn(ctx context.Context, req contract.ScheduledTurnRequest) (contract.SpeechReply, error) {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	fn := f.fn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return contract.SpeechReply{RunID: "run-timer-1", Text: "一分钟时间到了，你的泡面可以吃了。"}, nil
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
		Store: store, Tasks: tasks.NewSQLiteStore(db, validator), Validator: validator,
		Runs:  &fakeWeatherRun{},
		Turns: &fakeTurnExecutor{},
		VehicleState: func(context.Context, contract.Scope) (bool, bool) {
			return true, true
		},
	}
}

func create(t *testing.T, s *Service, at time.Time, kind string) Plan {
	t.Helper()
	loc := time.FixedZone("UTC+8", 8*60*60)
	p, err := s.Create(context.Background(), contract.TurnContext{VehicleTurn: contract.VehicleTurn{
		Scope:     contract.Scope{UserID: "user", VehicleID: "car", SessionID: "test"},
		RequestID: "request-1", FinalTranscript: contract.FinalTranscript{Text: "明早八点杭州低于二十度就开空调"},
	}}, Spec{
		Kind:      KindConditional,
		Schedule:  Schedule{Type: kind, At: at.In(loc), Timezone: "Asia/Shanghai"},
		Condition: &Condition{City: "杭州", Metric: "outdoor_temperature_c", Operator: "lt", Value: 20},
		Action:    &Action{Operation: contract.Operation{Device: "hvac", Tool: "set_power"}, Params: map[string]any{"power": "on"}},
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

func TestPromptTimerRelativeDelayAndNotification(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 30, 1, 0, 0, 0, time.UTC)
	s := fixture(t, filepath.Join(t.TempDir(), "prompt-timer.sqlite"))
	s.Now = func() time.Time { return now }

	var (
		triggered []TriggerEvent
		notified  []contract.ProactiveNotification
	)
	s.OnTrigger = func(ev TriggerEvent) { triggered = append(triggered, ev) }
	s.OnNotification = func(n contract.ProactiveNotification) { notified = append(notified, n) }

	turn := contract.TurnContext{VehicleTurn: contract.VehicleTurn{
		Scope:           contract.Scope{UserID: "user", VehicleID: "car", SessionID: "sess-1"},
		VoiceTurnID:     "turn-1",
		RequestID:       "req-1",
		FinalTranscript: contract.FinalTranscript{Text: "一分钟后提醒我，我要泡个面"},
	}}
	spec := Spec{
		Kind:     KindPrompt,
		Schedule: Schedule{Type: "once", DelaySeconds: 60},
		TaskText: "提醒用户：一分钟时间到了，你的泡面可以吃了",
		Summary:  "泡面提醒",
	}
	plan, err := s.Create(ctx, turn, spec, now, nil)
	if err != nil {
		t.Fatalf("create timer: %v", err)
	}
	if plan.Schedule.Timezone != DefaultTimezone {
		t.Fatalf("expected default timezone %s, got %s", DefaultTimezone, plan.Schedule.Timezone)
	}
	if !plan.Schedule.At.Equal(now.Add(time.Minute)) {
		t.Fatalf("expected trigger at %v, got %v", now.Add(time.Minute), plan.Schedule.At)
	}

	// Idempotent retry 3 seconds later with the same delay_seconds must return the exact same plan.
	replayed, err := s.Create(ctx, turn, spec, now.Add(3*time.Second), nil)
	if err != nil {
		t.Fatalf("idempotent replay failed: %v", err)
	}
	if replayed.ID != plan.ID || !replayed.Schedule.At.Equal(plan.Schedule.At) {
		t.Fatalf("replay mismatch: got %+v want %+v", replayed, plan)
	}

	// Changing task_text in the same turn must conflict.
	conflictSpec := spec
	conflictSpec.TaskText = "提醒用户喝水"
	if _, err := s.Create(ctx, turn, conflictSpec, now.Add(4*time.Second), nil); err == nil {
		t.Fatal("expected idempotency conflict for different task_text")
	}

	// Confirmation reply should describe the relative timer clearly.
	replyText, err := s.CreateReply(ctx, turn)
	if err != nil || !strings.Contains(replyText, "1分钟后") || !strings.Contains(replyText, "泡面提醒") {
		t.Fatalf("unexpected create reply: %q %v", replyText, err)
	}

	// Before due: not claimed.
	s.Now = func() time.Time { return now.Add(59 * time.Second) }
	if claimed, err := s.Tick(ctx); err != nil || claimed {
		t.Fatalf("claimed too early: %v %v", claimed, err)
	}

	// At due time: runs HandleScheduledTurn and persists proactive notification.
	due := now.Add(time.Minute)
	s.Now = func() time.Time { return due }
	if claimed, err := s.Tick(ctx); err != nil || !claimed {
		t.Fatalf("expected claim at due time: %v %v", claimed, err)
	}
	if len(triggered) != 1 || triggered[0].Summary != "泡面提醒" {
		t.Fatalf("unexpected trigger events: %+v", triggered)
	}
	if len(notified) != 1 || !strings.Contains(notified[0].Text, "泡面") {
		t.Fatalf("unexpected notifications: %+v", notified)
	}

	// Stored active notification should be readable by voice gateway.
	active, err := s.Store.ListActiveNotifications(ctx, turn.Scope, due.Add(time.Second))
	if err != nil || len(active) != 1 || active[0].NotificationID != notified[0].NotificationID {
		t.Fatalf("unexpected active notifications: %+v %v", active, err)
	}
	// Expired notification should not be returned.
	expired, err := s.Store.ListActiveNotifications(ctx, turn.Scope, due.Add(NotificationTTL+time.Second))
	if err != nil || len(expired) != 0 {
		t.Fatalf("expected expired notification filtered out: %+v %v", expired, err)
	}

	plans, err := s.Store.List(ctx, turn.Scope)
	if err != nil || len(plans) != 1 || plans[0].Status != Finished || plans[0].Latest == nil {
		t.Fatalf("unexpected plan state: %+v %v", plans, err)
	}
	if plans[0].Latest.Status != Completed || plans[0].Latest.NotificationID != notified[0].NotificationID || plans[0].Latest.ReplyText != notified[0].Text {
		t.Fatalf("unexpected latest execution: %+v", plans[0].Latest)
	}
}

func TestPromptTimerDispatchesVehicleCommandAndSkipsDuplicateNotification(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 30, 1, 0, 0, 0, time.UTC)
	s := fixture(t, filepath.Join(t.TempDir(), "prompt-vehicle.sqlite"))
	s.Now = func() time.Time { return now }

	var (
		notified int
		commands []string
	)
	s.OnNotification = func(contract.ProactiveNotification) { notified++ }
	s.OnCommand = func(id string) { commands = append(commands, id) }
	s.Turns = &fakeTurnExecutor{
		fn: func(_ context.Context, req contract.ScheduledTurnRequest) (contract.SpeechReply, error) {
			if req.TaskText != "关闭空调" {
				t.Errorf("unexpected task text %q", req.TaskText)
			}
			return contract.SpeechReply{
				RunID:     "run-ac-off",
				TaskID:    "task-1",
				CommandID: "cmd-ac-off",
				Status:    contract.PendingDispatch,
				Text:      "正在处理车辆指令。",
			}, nil
		},
	}

	turn := contract.TurnContext{VehicleTurn: contract.VehicleTurn{
		Scope:           contract.Scope{UserID: "user", VehicleID: "car", SessionID: "sess-1"},
		VoiceTurnID:     "turn-2",
		RequestID:       "req-2",
		FinalTranscript: contract.FinalTranscript{Text: "2分钟后把空调关了"},
	}}
	if _, err := s.Create(ctx, turn, Spec{
		Kind:     KindPrompt,
		Schedule: Schedule{Type: "once", DelaySeconds: 120},
		TaskText: "关闭空调",
	}, now, nil); err != nil {
		t.Fatal(err)
	}

	s.Now = func() time.Time { return now.Add(2 * time.Minute) }
	if claimed, err := s.Tick(ctx); err != nil || !claimed {
		t.Fatalf("tick: %v %v", claimed, err)
	}
	if notified != 0 {
		t.Fatalf("vehicle command timer should not emit duplicate proactive notification, got %d", notified)
	}
	if len(commands) != 1 || commands[0] != "cmd-ac-off" {
		t.Fatalf("expected command wakeup for cmd-ac-off, got %v", commands)
	}
	plans, err := s.Store.List(ctx, turn.Scope)
	if err != nil || len(plans) != 1 || plans[0].Latest == nil || plans[0].Latest.Status != Enqueued || plans[0].Latest.CommandID != "cmd-ac-off" {
		t.Fatalf("unexpected plan snapshot: %+v %v", plans, err)
	}
}

func TestPromptTimerAcceptsNaturalPhrasingWithoutKeywordGate(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 30, 1, 0, 0, 0, time.UTC)
	s := fixture(t, filepath.Join(t.TempDir(), "natural-timer.sqlite"))
	s.Now = func() time.Time { return now }

	for i, text := range []string{"帮我计时30秒", "给我来个三分钟泡面", "过会儿喊我一声"} {
		turn := contract.TurnContext{VehicleTurn: contract.VehicleTurn{
			Scope:           contract.Scope{UserID: "user", VehicleID: "car", SessionID: "sess-natural"},
			RequestID:       "req-natural-" + string(rune('a'+i)),
			FinalTranscript: contract.FinalTranscript{Text: text},
		}}
		plan, err := s.Create(ctx, turn, Spec{
			Kind:     KindPrompt,
			Schedule: Schedule{Type: "once", DelaySeconds: 30},
			TaskText: "提醒用户：30秒计时结束",
			Summary:  "30秒计时",
		}, now, nil)
		if err != nil {
			t.Fatalf("Create failed for natural phrasing %q: %v", text, err)
		}
		if plan.ID == "" {
			t.Fatalf("expected plan_id for %q", text)
		}
	}
}

func TestPromptTimerRejectsRecursiveCreate(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 30, 1, 0, 0, 0, time.UTC)
	s := fixture(t, filepath.Join(t.TempDir(), "recursive.sqlite"))

	timerTurn := contract.TurnContext{VehicleTurn: contract.VehicleTurn{
		Scope:           contract.Scope{UserID: "user", VehicleID: "car", SessionID: "sess-1"},
		VoiceTurnID:     "timer-run-1",
		RequestID:       "timer-run-1",
		FinalTranscript: contract.FinalTranscript{ProviderSessionID: "scheduler", InputItemID: "run-1", Text: "一分钟后提醒我再设一个定时"},
	}}
	_, err := s.Create(ctx, timerTurn, Spec{
		Kind:     KindPrompt,
		Schedule: Schedule{Type: "once", DelaySeconds: 60},
		TaskText: "再提醒一次",
	}, now, nil)
	if err == nil {
		t.Fatal("expected recursive timer creation to be rejected")
	}
}

func TestIntentAndBlocksImmediateDispatch(t *testing.T) {
	cases := []struct {
		text        string
		wantIntent  bool
		wantBlocked bool
	}{
		{"一分钟后提醒我，我要泡个面", true, true},
		{"30秒后提醒我喝水", true, true},
		{"半小时后关空调", true, true},
		{"2分钟后把空调关了", true, true},
		{"明早八点杭州低于二十度就开空调", true, true},
		{"下午一点半提醒我开会", true, true},
		{"一点钟叫我", true, true},
		{"每天晚上10点提醒我充电", true, true},
		{"提醒我下车带伞", true, false},
		{"把空调调高一点", false, false},
		{"把温度调低一点", false, false},
		{"今天太热了，把空调打开", false, false},
		{"把左后窗关上", false, false},
		{"现在几点了", false, false},
	}
	for _, tc := range cases {
		if got := Intent(tc.text); got != tc.wantIntent {
			t.Errorf("Intent(%q) = %v, want %v", tc.text, got, tc.wantIntent)
		}
		if got := BlocksImmediateDispatch(tc.text); got != tc.wantBlocked {
			t.Errorf("BlocksImmediateDispatch(%q) = %v, want %v", tc.text, got, tc.wantBlocked)
		}
	}
}

func TestActionClauseTurn(t *testing.T) {
	turn := contract.TurnContext{VehicleTurn: contract.VehicleTurn{
		FinalTranscript: contract.FinalTranscript{
			Text: "查询杭州实时气温，如果低于20摄氏度就打开空调；否则简短告知当前气温无需开空调",
		},
	}}
	got := ActionClauseTurn(turn)
	if got.FinalTranscript.Text != "打开空调" {
		t.Fatalf("got %q, want %q", got.FinalTranscript.Text, "打开空调")
	}
}

func TestPromptTimerFailedRunMarkedFailed(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 30, 1, 0, 0, 0, time.UTC)
	s := fixture(t, filepath.Join(t.TempDir(), "failed-timer.sqlite"))
	s.Now = func() time.Time { return now }
	s.Turns = &fakeTurnExecutor{
		fn: func(context.Context, contract.ScheduledTurnRequest) (contract.SpeechReply, error) {
			return contract.SpeechReply{RunID: "run-err"}, errors.New("hermes unavailable")
		},
	}
	turn := contract.TurnContext{VehicleTurn: contract.VehicleTurn{
		Scope:           contract.Scope{UserID: "user", VehicleID: "car", SessionID: "sess-1"},
		RequestID:       "req-fail",
		FinalTranscript: contract.FinalTranscript{Text: "10秒后提醒我"},
	}}
	if _, err := s.Create(ctx, turn, Spec{
		Kind:     KindPrompt,
		Schedule: Schedule{Type: "once", DelaySeconds: 10},
		TaskText: "提醒用户测试",
	}, now, nil); err != nil {
		t.Fatal(err)
	}
	s.Now = func() time.Time { return now.Add(10 * time.Second) }
	if claimed, err := s.Tick(ctx); err != nil || !claimed {
		t.Fatalf("tick: %v %v", claimed, err)
	}
	plans, err := s.Store.List(ctx, turn.Scope)
	if err != nil || len(plans) != 1 || plans[0].Latest == nil || plans[0].Latest.Status != Failed || !strings.Contains(plans[0].Latest.ErrorMessage, "hermes unavailable") {
		t.Fatalf("unexpected failed plan state: %+v %v", plans, err)
	}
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
	var claimedJob *job
	for j := range claims {
		if j == nil {
			continue
		}
		if claimedJob != nil {
			t.Fatal("same occurrence was claimed twice")
		}
		claimedJob = j
	}
	if claimedJob == nil {
		t.Fatal("occurrence was not claimed")
	}

	// Simulate a crash after the command transaction committed but before the
	// scheduled occurrence was linked to that command.
	persisted, err := a.Tasks.DispatchCommand(ctx, tasks.TaskWriteRequest{
		Turn:     contract.TurnContext{VehicleTurn: contract.VehicleTurn{Scope: p.Scope, RequestID: claimedJob.requestID()}},
		Mutation: contract.TaskMutation{Operation: p.Action.Operation, Params: p.Action.Params}, Now: at,
	})
	if err != nil {
		t.Fatal(err)
	}
	b.Now = func() time.Time { return at.Add(leasePeriod + time.Second) }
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
