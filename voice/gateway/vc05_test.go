package gateway

import (
	"context"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/kirin7002/app_personal_agent/contract"
)

type vc05RecordingBackend struct {
	fakeBackend
	cmdMu      sync.Mutex
	cmdStatus  map[string]contract.Status
	spokenText []string
	onTurn     func(scope contract.Scope, turn contract.VehicleTurn, b *vc05RecordingBackend) contract.SpeechReply
}

func (b *vc05RecordingBackend) ReadCommandStatus(_ context.Context, commandID string) (contract.Status, error) {
	b.cmdMu.Lock()
	defer b.cmdMu.Unlock()
	if st, ok := b.cmdStatus[commandID]; ok {
		return st, nil
	}
	return contract.PendingDispatch, nil
}

func (b *vc05RecordingBackend) SetCommandStatus(commandID string, st contract.Status) {
	b.cmdMu.Lock()
	defer b.cmdMu.Unlock()
	if b.cmdStatus == nil {
		b.cmdStatus = make(map[string]contract.Status)
	}
	b.cmdStatus[commandID] = st
}

func (b *vc05RecordingBackend) AddResult(ev contract.VehicleResultEvent) {
	b.mu.Lock()
	b.results = append(b.results, ev)
	b.mu.Unlock()
}

func (b *vc05RecordingBackend) HandleVehicleTurn(_ context.Context, turn contract.VehicleTurn) (contract.SpeechReply, error) {
	if b.onTurn != nil {
		return b.onTurn(turn.Scope, turn, b), nil
	}
	return b.fakeBackend.HandleVehicleTurn(context.Background(), turn)
}

func (b *vc05RecordingBackend) Synthesize(_ context.Context, text string, emit func([]byte) error) error {
	b.cmdMu.Lock()
	b.spokenText = append(b.spokenText, text)
	b.cmdMu.Unlock()
	return emit([]byte{8, 9, 10, 11})
}

func (b *vc05RecordingBackend) Spoken() []string {
	b.cmdMu.Lock()
	defer b.cmdMu.Unlock()
	return append([]string(nil), b.spokenText...)
}

func TestVC05AcceptedFeedbackAndFastTerminalMerge(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Case 1: Fast terminal result arrives within FastResultMergeWindow -> 1 merged playback only!
	backendFast := &vc05RecordingBackend{
		onTurn: func(scope contract.Scope, turn contract.VehicleTurn, b *vc05RecordingBackend) contract.SpeechReply {
			b.SetCommandStatus("C-FAST", contract.PendingDispatch)
			go func() {
				time.Sleep(25 * time.Millisecond)
				b.SetCommandStatus("C-FAST", contract.Executing)
				time.Sleep(30 * time.Millisecond)
				b.SetCommandStatus("C-FAST", contract.Completed)
				b.AddResult(contract.VehicleResultEvent{
					Scope:      scope,
					Operation:  contract.Operation{Device: "window", Tool: "car_window_ctrl"},
					EventID:    "C-FAST:completed",
					RequestID:  turn.RequestID,
					TaskID:     "T-FAST",
					CommandID:  "C-FAST",
					Status:     contract.Completed,
					OccurredAt: time.Now().UTC(),
				})
			}()
			return contract.SpeechReply{
				VoiceTurnID: turn.VoiceTurnID,
				RequestID:   turn.RequestID,
				TaskID:      "T-FAST",
				CommandID:   "C-FAST",
				Status:      contract.PendingDispatch,
				Text:        "正在处理车辆指令。",
			}
		},
	}
	srvFast := httptest.NewServer(&Gateway{
		Auth:                  backendFast,
		Media:                 &fakeFactory{},
		Turns:                 backendFast,
		Pending:               backendFast,
		Results:               backendFast,
		Commands:              backendFast,
		TTS:                   backendFast,
		AcceptWaitTimeout:     500 * time.Millisecond,
		FastResultMergeWindow: 150 * time.Millisecond,
		ResultPollInterval:    25 * time.Millisecond,
	})
	defer srvFast.Close()

	sockFast, genFast := dial(t, ctx, srvFast)
	utterance(t, ctx, sockFast, genFast, "turn-fast", 1)
	repFast := until(t, ctx, sockFast, contract.SpeechReplyEvent)
	if repFast.Reply == nil || repFast.Reply.Status != contract.Completed || repFast.Reply.Text != "" {
		t.Fatalf("fast-merged reply should carry terminal status and empty reply text, got %+v", repFast.Reply)
	}
	resFast := until(t, ctx, sockFast, contract.VehicleResult)
	if resFast.Result == nil || resFast.Result.CommandID != "C-FAST" {
		t.Fatalf("expected C-FAST VehicleResult, got %+v", resFast)
	}
	stopFast := until(t, ctx, sockFast, contract.PlaybackStop)
	if stopFast.Reason != "completed" {
		t.Fatalf("expected completed playback stop, got %+v", stopFast)
	}
	spokenFast := backendFast.Spoken()
	if len(spokenFast) != 1 || spokenFast[0] != "车窗已调整完成。" {
		t.Fatalf("fast-merge must synthesize EXACTLY 1 result announcement, got %v", spokenFast)
	}

	// Case 2: Downstream confirms acceptance, terminal result arrives later -> 2 playbacks (accepted + result).
	backendSlow := &vc05RecordingBackend{
		onTurn: func(scope contract.Scope, turn contract.VehicleTurn, b *vc05RecordingBackend) contract.SpeechReply {
			b.SetCommandStatus("C-SLOW", contract.PendingDispatch)
			go func() {
				time.Sleep(25 * time.Millisecond)
				b.SetCommandStatus("C-SLOW", contract.Executing)
				time.Sleep(220 * time.Millisecond)
				b.SetCommandStatus("C-SLOW", contract.Completed)
				b.AddResult(contract.VehicleResultEvent{
					Scope:      scope,
					Operation:  contract.Operation{Device: "hvac", Tool: "ac_ctrl"},
					EventID:    "C-SLOW:completed",
					RequestID:  turn.RequestID,
					TaskID:     "T-SLOW",
					CommandID:  "C-SLOW",
					Status:     contract.Completed,
					OccurredAt: time.Now().UTC(),
				})
			}()
			return contract.SpeechReply{
				VoiceTurnID: turn.VoiceTurnID,
				RequestID:   turn.RequestID,
				TaskID:      "T-SLOW",
				CommandID:   "C-SLOW",
				Status:      contract.PendingDispatch,
				Text:        "正在处理车辆指令。",
			}
		},
	}
	srvSlow := httptest.NewServer(&Gateway{
		Auth:                  backendSlow,
		Media:                 &fakeFactory{},
		Turns:                 backendSlow,
		Pending:               backendSlow,
		Results:               backendSlow,
		Commands:              backendSlow,
		TTS:                   backendSlow,
		AcceptWaitTimeout:     500 * time.Millisecond,
		FastResultMergeWindow: 80 * time.Millisecond,
		ResultPollInterval:    25 * time.Millisecond,
	})
	defer srvSlow.Close()

	sockSlow, genSlow := dial(t, ctx, srvSlow)
	utterance(t, ctx, sockSlow, genSlow, "turn-slow", 1)
	repSlow := until(t, ctx, sockSlow, contract.SpeechReplyEvent)
	if repSlow.Reply == nil || repSlow.Reply.Status != contract.Executing || repSlow.Reply.Text != "指令已下发。" {
		t.Fatalf("expected downstream-confirmed accepted reply, got %+v", repSlow.Reply)
	}
	stopAcc := until(t, ctx, sockSlow, contract.PlaybackStop)
	if stopAcc.Reason != "completed" {
		t.Fatalf("expected accepted playback stop, got %+v", stopAcc)
	}
	resSlow := until(t, ctx, sockSlow, contract.VehicleResult)
	if resSlow.Result == nil || resSlow.Result.CommandID != "C-SLOW" {
		t.Fatalf("expected delayed C-SLOW VehicleResult, got %+v", resSlow)
	}
	stopRes := until(t, ctx, sockSlow, contract.PlaybackStop)
	if stopRes.Reason != "completed" {
		t.Fatalf("expected result playback stop, got %+v", stopRes)
	}
	spokenSlow := backendSlow.Spoken()
	if len(spokenSlow) != 2 || spokenSlow[0] != "正在处理，稍等一下。" || spokenSlow[1] != "空调调好了。" {
		t.Fatalf("expected concise progress and completion announcements, got %v", spokenSlow)
	}
}

type batchFastMergeBackend struct {
	vc05RecordingBackend
	dispatchEvents []contract.VehicleResultEvent
}

func (b *batchFastMergeBackend) ListVehicleDispatchEvents(_ context.Context, _ contract.Scope, _ time.Time) ([]contract.VehicleResultEvent, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]contract.VehicleResultEvent(nil), b.dispatchEvents...), nil
}

func TestBatchFeedbackPrefersCompletedResultsOverRedundantDispatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	now := time.Now().UTC()
	backend := &batchFastMergeBackend{}
	backend.onTurn = func(scope contract.Scope, turn contract.VehicleTurn, b *vc05RecordingBackend) contract.SpeechReply {
		b.mu.Lock()
		backend.dispatchEvents = []contract.VehicleResultEvent{
			{
				Scope: scope, Operation: contract.Operation{Device: "hvac", Tool: "ac_ctrl"},
				EventID: "C1:dispatch_accepted", RequestID: turn.RequestID, TaskID: "T1", CommandID: "C1",
				Status: contract.DispatchAccepted, BatchSize: 2, Params: map[string]any{"power": "on"}, OccurredAt: now,
			},
			{
				Scope: scope, Operation: contract.Operation{Device: "window", Tool: "car_window_ctrl"},
				EventID: "C2:dispatch_accepted", RequestID: turn.RequestID, TaskID: "T2", CommandID: "C2",
				Status: contract.DispatchAccepted, BatchSize: 2, Params: map[string]any{"open_pct": "0"}, OccurredAt: now,
			},
		}
		b.results = []contract.VehicleResultEvent{
			{
				Scope: scope, Operation: contract.Operation{Device: "hvac", Tool: "ac_ctrl"},
				EventID: "C1:completed", RequestID: turn.RequestID, TaskID: "T1", CommandID: "C1",
				Status: contract.Completed, BatchSize: 2, Params: map[string]any{"power": "on"}, OccurredAt: now,
			},
			{
				Scope: scope, Operation: contract.Operation{Device: "window", Tool: "car_window_ctrl"},
				EventID: "C2:completed", RequestID: turn.RequestID, TaskID: "T2", CommandID: "C2",
				Status: contract.Completed, BatchSize: 2, Params: map[string]any{"open_pct": "0"}, OccurredAt: now,
			},
		}
		b.mu.Unlock()
		return contract.SpeechReply{
			VoiceTurnID: turn.VoiceTurnID,
			RequestID:   turn.RequestID,
			Status:      contract.PendingDispatch,
			BatchSize:   2,
		}
	}

	srv := httptest.NewServer(&Gateway{
		Auth:               backend,
		Media:              &fakeFactory{},
		Turns:              backend,
		Pending:            backend,
		Results:            backend,
		TTS:                backend,
		ResultPollInterval: 20 * time.Millisecond,
	})
	defer srv.Close()

	sock, gen := dial(t, ctx, srv)
	utterance(t, ctx, sock, gen, "turn-batch-fast", 1)
	_ = until(t, ctx, sock, contract.SpeechReplyEvent)
	stop := until(t, ctx, sock, contract.PlaybackStop)
	if stop.Reason != "completed" {
		t.Fatalf("expected merged batch result playback stop, got %+v", stop)
	}
	// Allow one extra poll cycle to confirm superseded dispatch events are never replayed.
	time.Sleep(60 * time.Millisecond)

	spoken := backend.Spoken()
	if len(spoken) != 1 || spoken[0] != "空调已打开，车窗已关闭。" {
		t.Fatalf("expected single merged terminal announcement without redundant dispatch playback, got %v", spoken)
	}
}
