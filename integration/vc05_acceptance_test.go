package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/kirin7002/app_personal_agent/contract"
	"github.com/kirin7002/app_personal_agent/realtime/qwen"
	"github.com/kirin7002/app_personal_agent/vehicle/catalog"
	"github.com/kirin7002/app_personal_agent/vehicle/executor"
	"github.com/kirin7002/app_personal_agent/vehicle/mcp"
	"github.com/kirin7002/app_personal_agent/vehicle/tasks"
	"github.com/kirin7002/app_personal_agent/vehicle/turns"
	"github.com/kirin7002/app_personal_agent/voice/gateway"
)

// vc05ScriptedMedia replays programmable transcripts per voice turn over the real
// voice/gateway WebSocket protocol without requiring microphone audio.
type vc05ScriptedMedia struct {
	mu          sync.Mutex
	utterances  []string
	nextIndex   int
}

func (m *vc05ScriptedMedia) Enqueue(text string) {
	m.mu.Lock()
	m.utterances = append(m.utterances, text)
	m.mu.Unlock()
}

func (m *vc05ScriptedMedia) Connect(context.Context) (contract.S2SSession, error) {
	return &vc05ScriptedSession{parent: m}, nil
}

type vc05ScriptedSession struct {
	parent *vc05ScriptedMedia
}

func (*vc05ScriptedSession) AppendAudio(context.Context, []byte) error { return nil }

func (s *vc05ScriptedSession) Commit(context.Context) (contract.FinalTranscript, error) {
	s.parent.mu.Lock()
	defer s.parent.mu.Unlock()
	idx := s.parent.nextIndex
	s.parent.nextIndex++
	text := ""
	if idx < len(s.parent.utterances) {
		text = s.parent.utterances[idx]
	}
	return contract.FinalTranscript{
		ProviderSessionID: "vc05-s2s-session",
		InputItemID:       fmt.Sprintf("item-%d", idx+1),
		Text:              text,
	}, nil
}

func (*vc05ScriptedSession) CreateResponse(context.Context, string) (contract.S2SResponse, error) {
	return nil, fmt.Errorf("unexpected native chat response in VC05 vehicle test")
}
func (*vc05ScriptedSession) CancelResponse(context.Context) error { return nil }
func (*vc05ScriptedSession) Close() error                         { return nil }

// vc05RecordingTTS wraps any SpeechSynthesizer (or generates PCM16 frames) and records
// every Go-authored text rendered to audio + exact timing & byte counts.
type vc05TTSRecord struct {
	Text      string
	Bytes     int
	StartedAt time.Time
	FirstByte time.Time
	Elapsed   time.Duration
}

type vc05RecordingTTS struct {
	delegate contract.SpeechSynthesizer
	mu       sync.Mutex
	records  []vc05TTSRecord
}

func (r *vc05RecordingTTS) Synthesize(ctx context.Context, text string, emit func([]byte) error) error {
	start := time.Now()
	var firstByte time.Time
	total := 0
	wrappedEmit := func(pcm []byte) error {
		if firstByte.IsZero() {
			firstByte = time.Now()
		}
		total += len(pcm)
		return emit(pcm)
	}
	var err error
	if r.delegate != nil {
		err = r.delegate.Synthesize(ctx, text, wrappedEmit)
	} else {
		// Deterministic 40ms PCM16 chunk (24kHz mono * 2 bytes * 0.04s = 1920 bytes).
		err = wrappedEmit(make([]byte, 1920))
	}
	r.mu.Lock()
	r.records = append(r.records, vc05TTSRecord{
		Text:      text,
		Bytes:     total,
		StartedAt: start,
		FirstByte: firstByte,
		Elapsed:   time.Since(start),
	})
	r.mu.Unlock()
	return err
}

func (r *vc05RecordingTTS) Records() []vc05TTSRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]vc05TTSRecord, len(r.records))
	copy(out, r.records)
	return out
}

type vc05DownstreamCall struct {
	Tool      string
	Arguments map[string]any
	CommandID string
}

type vc05DownstreamServer struct {
	mu      sync.Mutex
	calls   []vc05DownstreamCall
	handler func(tool string, args map[string]any, commandID string) map[string]any
}

func (d *vc05DownstreamServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		} `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	switch req.Method {
	case "initialize":
		w.Header().Set("Mcp-Session-Id", "VC05-BIZ-SESS")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result": map[string]any{
				"protocolVersion": "2025-11-25",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "vc05-business-mcp", "version": "1.0"},
			},
		})
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "tools/call":
		cmdID := r.Header.Get("X-Command-Id")
		d.mu.Lock()
		d.calls = append(d.calls, vc05DownstreamCall{
			Tool:      req.Params.Name,
			Arguments: req.Params.Arguments,
			CommandID: cmdID,
		})
		fn := d.handler
		d.mu.Unlock()

		sc := map[string]any{
			"status":        "accepted",
			"downstream_id": "DOWN-" + cmdID,
		}
		if fn != nil {
			sc = fn(req.Params.Name, req.Params.Arguments, cmdID)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result": map[string]any{
				"isError":           false,
				"structuredContent": sc,
			},
		})
	default:
		http.NotFound(w, r)
	}
}

type vc05StaticAuth struct {
	token  string
	userID string
}

func (a vc05StaticAuth) Authenticate(_ context.Context, bearer, sessionID, vehicleID string) (contract.Scope, error) {
	if bearer != a.token {
		return contract.Scope{}, fmt.Errorf("unauthorized")
	}
	return contract.Scope{UserID: a.userID, SessionID: sessionID, VehicleID: vehicleID}, nil
}

func vc05DialWS(t *testing.T, ctx context.Context, wsURL, token, sessionID, vehicleID string) (*websocket.Conn, uint64) {
	t.Helper()
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	if err != nil {
		t.Fatalf("dial WS: %v", err)
	}
	format := contract.InputFormat()
	if err := wsjson.Write(ctx, conn, contract.CarFrame{
		Type:        contract.SessionOpen,
		SessionID:   sessionID,
		VehicleID:   vehicleID,
		InputFormat: &format,
	}); err != nil {
		conn.CloseNow()
		t.Fatalf("write session.open: %v", err)
	}
	for {
		var frame contract.CarFrame
		if err := wsjson.Read(ctx, conn, &frame); err != nil {
			conn.CloseNow()
			t.Fatalf("read session.ready: %v", err)
		}
		if frame.Type == contract.SessionReady {
			return conn, frame.ConnectionGeneration
		}
	}
}

func vc05SendUtterance(t *testing.T, ctx context.Context, conn *websocket.Conn, gen uint64, voiceTurnID string) {
	t.Helper()
	for _, f := range []contract.CarFrame{
		{Type: contract.SpeechStarted, ConnectionGeneration: gen, VoiceTurnID: voiceTurnID},
		{Type: contract.AudioInput, ConnectionGeneration: gen, VoiceTurnID: voiceTurnID, Sequence: 1, Audio: []byte{1, 2, 3, 4}},
		{Type: contract.SpeechEnded, ConnectionGeneration: gen, VoiceTurnID: voiceTurnID},
	} {
		if err := wsjson.Write(ctx, conn, f); err != nil {
			t.Fatalf("write utterance frame %s: %v", f.Type, err)
		}
	}
}

func vc05ReadUntil(t *testing.T, ctx context.Context, conn *websocket.Conn, wantType string) contract.CarFrame {
	t.Helper()
	for {
		var frame contract.CarFrame
		if err := wsjson.Read(ctx, conn, &frame); err != nil {
			t.Fatalf("awaiting %s: %v", wantType, err)
		}
		if frame.Type == wantType {
			return frame
		}
		if frame.Type == contract.SessionError {
			t.Fatalf("session error while awaiting %s: %s", wantType, frame.Reason)
		}
	}
}

func vc05PostReceipt(t *testing.T, url, token, commandID, downstreamID, status, reason string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"command_id":    commandID,
		"downstream_id": downstreamID,
		"status":        status,
		"reason":        reason,
		"occurred_at":   time.Now().UTC().Format(time.RFC3339Nano),
	})
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post receipt: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("post receipt HTTP %d", resp.StatusCode)
	}
}

// TestVC05JointEndToEndAcceptance exercises VC01–VC05 together across real pinned Hermes 72c88037,
// real Go MCP, real SQLite persistence, real Outbox Worker + BusinessMCPChannel, real receipt
// webhook, and real voice/gateway WebSocket across all acceptance scenarios:
//   1. Success with delayed receipt (2 playbacks: accepted + result, 1 Hermes model call)
//   2. Fast-arriving terminal result merge (1 merged result playback, 1 Hermes model call)
//   3. Downstream failure receipt (accepted + failure playback)
//   4. Confirmation timeout -> result_unknown playback
//   5. Duplicate receipt idempotency (0 duplicate events or playbacks)
//   6. WebSocket disconnect & reconnect with durable SQLite playback receipt settlement
func TestVC05JointEndToEndAcceptance(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	// 1. VC01 Basic Control Catalog (19 tools) + SQLite persistence.
	tel := catalog.NewMemoryTelemetry()
	tel.Set("VCL_VC05", "hvac.power", "on", time.Now().UTC())
	cat, err := catalog.NewBasicControlService(tel)
	if err != nil {
		t.Fatalf("NewBasicControlService: %v", err)
	}
	db, err := tasks.OpenSQLite(filepath.Join(t.TempDir(), "vc05.sqlite"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer db.Close()

	turnStore := turns.NewSQLiteStore(db)
	taskStore := tasks.NewSQLiteStore(db, tasks.NewCatalogValidator(cat))

	// 2. VC03 Controllable Downstream Business MCP Server + BusinessMCPChannel + Worker.
	downstream := &vc05DownstreamServer{
		handler: func(tool string, args map[string]any, commandID string) map[string]any {
			if tool == "car_window_ctrl" {
				// Fast terminal completion (triggers VC05 single-playback merge!).
				return map[string]any{
					"status":        "completed",
					"confirmed":     true,
					"downstream_id": "DOWN-FAST-" + commandID,
				}
			}
			return map[string]any{
				"status":        "accepted",
				"downstream_id": "DOWN-" + commandID,
			}
		},
	}
	downstreamSrv := httptest.NewServer(downstream)
	defer downstreamSrv.Close()

	bizChannel, err := executor.NewBusinessMCPChannel(executor.BusinessMCPConfig{
		EndpointURL: downstreamSrv.URL,
		Catalog:     cat,
		Capabilities: &executor.ChannelCapabilities{
			SupportsIdempotency:      true,
			SupportsStatusQuery:      false,
			SupportsTelemetryConfirm: false,
			RetryWindow:              1 * time.Minute,
			ConfirmTimeout:           300 * time.Millisecond,
			ReconcileWindow:          5 * time.Minute,
		},
	})
	if err != nil {
		t.Fatalf("NewBusinessMCPChannel: %v", err)
	}

	worker := executor.NewWorker("vc05-worker", taskStore, cat, bizChannel)
	worker.PollInterval = 40 * time.Millisecond
	worker.ConfirmTimeout = 300 * time.Millisecond

	var (
		stageMu      sync.Mutex
		dispatchByID = make(map[string]executor.StageEvent)
	)
	worker.OnStage = func(ev executor.StageEvent) {
		if ev.Stage == "executor.dispatch" && ev.Status == "done" {
			stageMu.Lock()
			dispatchByID[ev.CommandID] = ev
			stageMu.Unlock()
		}
	}

	workerCtx, stopWorker := context.WithCancel(ctx)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		_ = worker.Run(workerCtx)
	}()
	defer func() {
		stopWorker()
		<-workerDone
	}()

	// Receipt webhook server (VC03).
	receiptToken := "vc05-receipt-token"
	receiptSrv := httptest.NewServer(executor.BusinessReceiptHandler(worker, receiptToken))
	defer receiptSrv.Close()

	// 3. VC02 Real Go MCP Server with instant worker wakeup.
	mcpToken := "vc05-mcp-token"
	mcpSrv := httptest.NewServer(mcp.NewServer(mcp.Config{
		ServiceToken:      mcpToken,
		RequireMeta:       true,
		Turns:             turnStore,
		Tasks:             taskStore,
		Catalog:           cat,
		OnCommandEnqueued: func(string) { worker.Notify() },
	}))
	defer mcpSrv.Close()

	// 4. VC04 Real Pinned Hermes 72c88037 + Countable Anthropic Mock Model Server.
	mockModel := newCountableAnthropicMock(func(userText string, hasToolResult bool) mockModelPlan {
		if hasToolResult {
			return mockModelPlan{ReplyText: "unexpected second model call"}
		}
		switch {
		case strings.Contains(userText, "把空调风量调到3档"):
			return mockModelPlan{
				ToolName: "mcp__vehicle__dispatch_vehicle_command",
				ToolInput: map[string]any{
					"device": "hvac", "tool": "ac_ctrl",
					"params": map[string]any{"wind_level": "3"}, // VC02 fills power="on"
				},
			}
		case strings.Contains(userText, "把车窗全部关上"):
			return mockModelPlan{
				ToolName: "mcp__vehicle__dispatch_vehicle_command",
				ToolInput: map[string]any{
					"device": "window", "tool": "car_window_ctrl",
					"params": map[string]any{"open_pct": "0"},
				},
			}
		case strings.Contains(userText, "帮我锁车"):
			return mockModelPlan{
				ToolName: "mcp__vehicle__dispatch_vehicle_command",
				ToolInput: map[string]any{
					"device": "lock", "tool": "car_lock_ctrl",
					"params": map[string]any{"operate": "lock"},
				},
			}
		case strings.Contains(userText, "打开天窗"):
			return mockModelPlan{
				ToolName: "mcp__vehicle__dispatch_vehicle_command",
				ToolInput: map[string]any{
					"device": "sunroof", "tool": "sunroof_ctrl",
					"params": map[string]any{"operate": "10"},
				},
			}
		case strings.Contains(userText, "打开后备箱"):
			return mockModelPlan{
				ToolName: "mcp__vehicle__dispatch_vehicle_command",
				ToolInput: map[string]any{
					"device": "trunk", "tool": "trunk_ctrl",
					"params": map[string]any{"operate": "true"},
				},
			}
		default:
			return mockModelPlan{ReplyText: "未识别"}
		}
	})
	modelSrv := httptest.NewServer(mockModel)
	defer modelSrv.Close()

	hermesClient, _ := startPinnedHermesWithProvider(t, ctx, hermesRuntimeOptions{
		MCPURL:      mcpSrv.URL,
		MCPToken:    mcpToken,
		ProviderAPI: modelSrv.URL,
		ModelName:   "mock-vehicle-model",
	})

	promptBytes, err := os.ReadFile(filepath.Join("..", "hermes", "prompts", "vehicle_system_prompt.md"))
	if err != nil {
		t.Fatal(err)
	}

	var (
		turnEvMu sync.Mutex
		turnEvs  []turns.TurnEvent
	)
	turnSvc := &turns.Service{
		Store:          turnStore,
		Pending:        taskStore,
		Capabilities:   cat,
		Progress:       taskStore,
		Runs:           hermesClient,
		Instructions:   string(promptBytes),
		RetryAdmission: true,
		OnEvent: func(ev turns.TurnEvent) {
			turnEvMu.Lock()
			turnEvs = append(turnEvs, ev)
			turnEvMu.Unlock()
		},
	}

	// 5. VC05 Voice Gateway with downstream acceptance feedback & fast-result merge.
	media := &vc05ScriptedMedia{}
	tts := &vc05RecordingTTS{}
	gwAuth := vc05StaticAuth{token: "car-vc05-token", userID: "U-VC05"}
	gw := &gateway.Gateway{
		Auth:    gwAuth,
		Media:   media,
		Turns:   turnSvc,
		Pending: taskStore,
		Results: taskStore,
		Commands: gateway.CommandStatusFunc(func(ctx context.Context, commandID string) (contract.Status, error) {
			cmd, err := taskStore.GetCommand(ctx, commandID)
			if err != nil {
				return "", err
			}
			return cmd.Status, nil
		}),
		AcceptWaitTimeout:     2 * time.Second,
		FastResultMergeWindow: 120 * time.Millisecond,
		ResultPollInterval:    30 * time.Millisecond,
		TTS:                   tts,
	}
	gwSrv := httptest.NewServer(gw)
	defer gwSrv.Close()
	wsURL := "ws" + strings.TrimPrefix(gwSrv.URL, "http")

	sessionID := "S-VC05-" + rand.Text()[:6]
	vehicleID := "VCL_VC05"
	conn, gen := vc05DialWS(t, ctx, wsURL, "car-vc05-token", sessionID, vehicleID)
	defer conn.CloseNow()

	// === Scenario 1: Success with delayed receipt (2 playbacks: accepted + result, 1 Hermes call) ===
	t1Start := time.Now()
	media.Enqueue("把空调风量调到3档")
	vc05SendUtterance(t, ctx, conn, gen, "turn-1-ac")

	rep1Frame := vc05ReadUntil(t, ctx, conn, contract.SpeechReplyEvent)
	if rep1Frame.Reply == nil || rep1Frame.Reply.Status != contract.Executing || rep1Frame.Reply.Text != "指令已下发。" {
		t.Fatalf("S1 expected downstream-confirmed accepted reply, got %+v", rep1Frame.Reply)
	}
	pbAcc1 := vc05ReadUntil(t, ctx, conn, contract.PlaybackStart)
	_ = vc05ReadUntil(t, ctx, conn, contract.AudioOutput)
	firstAudioLatency1 := time.Since(t1Start)
	stopAcc1 := vc05ReadUntil(t, ctx, conn, contract.PlaybackStop)
	if stopAcc1.Reason != "completed" {
		t.Fatalf("S1 accepted playback failed: %+v", stopAcc1)
	}
	_ = wsjson.Write(ctx, conn, contract.CarFrame{Type: contract.PlaybackAck, PlaybackID: pbAcc1.PlaybackID, PlaybackGeneration: pbAcc1.PlaybackGeneration})

	// Deliver delayed completed receipt via VC03 webhook.
	stageMu.Lock()
	disp1 := dispatchByID[rep1Frame.Reply.CommandID]
	stageMu.Unlock()
	vc05PostReceipt(t, receiptSrv.URL, receiptToken, rep1Frame.Reply.CommandID, disp1.DownstreamID, "completed", "")

	res1Frame := vc05ReadUntil(t, ctx, conn, contract.VehicleResult)
	if res1Frame.Result == nil || res1Frame.Result.Status != contract.Completed {
		t.Fatalf("S1 expected completed VehicleResult, got %+v", res1Frame)
	}
	pbRes1 := vc05ReadUntil(t, ctx, conn, contract.PlaybackStart)
	_ = vc05ReadUntil(t, ctx, conn, contract.AudioOutput)
	stopRes1 := vc05ReadUntil(t, ctx, conn, contract.PlaybackStop)
	if stopRes1.Reason != "completed" {
		t.Fatalf("S1 result playback failed: %+v", stopRes1)
	}
	_ = wsjson.Write(ctx, conn, contract.CarFrame{Type: contract.PlaybackAck, PlaybackID: pbRes1.PlaybackID, PlaybackGeneration: pbRes1.PlaybackGeneration})

	if got := mockModel.CallsFor("把空调风量调到3档"); got != 1 {
		t.Fatalf("S1 expected 1 Hermes model call, got %d", got)
	}
	recsAfterS1 := tts.Records()
	if len(recsAfterS1) != 2 || recsAfterS1[0].Text != "正在处理，稍等一下。" || recsAfterS1[1].Text != "空调调好了。" {
		t.Fatalf("S1 expected concise progress and completion announcements, got %+v", recsAfterS1)
	}

	// Collect S1 segmented latencies from TurnEvents & executor stage.
	var recallMs, hermesMs int64
	turnEvMu.Lock()
	for _, ev := range turnEvs {
		if ev.RequestID == rep1Frame.Reply.RequestID && ev.DurationMs != nil {
			if ev.Stage == "catalog.recall" {
				recallMs = *ev.DurationMs
			} else if ev.Stage == "hermes.run" && ev.Status == "done" {
				hermesMs = *ev.DurationMs
			}
		}
	}
	turnEvMu.Unlock()
	t.Logf("VC05 S1 (Delayed Success) metrics: hermes_model_calls=1 s2s_playbacks=2 recall_ms=%d hermes_ms=%d dispatch_ms=%d first_audio_ms=%d | ids: voice_turn_id=%s request_id=%s run_id=%s task_id=%s command_id=%s downstream_id=%s event_id=%s playback_ids=[%s,%s]",
		recallMs, hermesMs, disp1.DurationMs, firstAudioLatency1.Milliseconds(),
		rep1Frame.Reply.VoiceTurnID, rep1Frame.Reply.RequestID, rep1Frame.Reply.RunID,
		rep1Frame.Reply.TaskID, rep1Frame.Reply.CommandID, disp1.DownstreamID,
		res1Frame.Result.EventID, pbAcc1.PlaybackID, pbRes1.PlaybackID)

	// === Scenario 5 (inline): Duplicate receipt idempotency on S1 command ===
	vc05PostReceipt(t, receiptSrv.URL, receiptToken, rep1Frame.Reply.CommandID, disp1.DownstreamID, "completed", "")
	vc05PostReceipt(t, receiptSrv.URL, receiptToken, rep1Frame.Reply.CommandID, disp1.DownstreamID, "completed", "")
	time.Sleep(80 * time.Millisecond)
	if len(tts.Records()) != 2 {
		t.Fatalf("S5 duplicate receipts must produce 0 extra S2S playbacks, got %d total", len(tts.Records()))
	}

	// === Scenario 2: Fast-arriving terminal result merge (1 merged S2S playback, 1 Hermes call) ===
	s2CountBefore := len(tts.Records())
	t2Start := time.Now()
	media.Enqueue("把车窗全部关上")
	vc05SendUtterance(t, ctx, conn, gen, "turn-2-win-fast")

	rep2Frame := vc05ReadUntil(t, ctx, conn, contract.SpeechReplyEvent)
	if rep2Frame.Reply == nil || rep2Frame.Reply.Status != contract.Completed || rep2Frame.Reply.Text != "" {
		t.Fatalf("S2 fast-merge reply should carry completed status and empty reply text, got %+v", rep2Frame.Reply)
	}
	res2Frame := vc05ReadUntil(t, ctx, conn, contract.VehicleResult)
	pbRes2 := vc05ReadUntil(t, ctx, conn, contract.PlaybackStart)
	_ = vc05ReadUntil(t, ctx, conn, contract.AudioOutput)
	firstAudioLatency2 := time.Since(t2Start)
	stopRes2 := vc05ReadUntil(t, ctx, conn, contract.PlaybackStop)
	if stopRes2.Reason != "completed" {
		t.Fatalf("S2 merged playback failed: %+v", stopRes2)
	}
	_ = wsjson.Write(ctx, conn, contract.CarFrame{Type: contract.PlaybackAck, PlaybackID: pbRes2.PlaybackID, PlaybackGeneration: pbRes2.PlaybackGeneration})

	if got := mockModel.CallsFor("把车窗全部关上"); got != 1 {
		t.Fatalf("S2 expected 1 Hermes model call, got %d; log=%v", got, mockModel.RequestLog())
	}
	recsAfterS2 := tts.Records()[s2CountBefore:]
	if len(recsAfterS2) != 1 || recsAfterS2[0].Text != "车窗已调整完成。" {
		t.Fatalf("S2 fast-merge expected EXACTLY 1 S2S playback [车窗已调整完成。], got %+v", recsAfterS2)
	}
	t.Logf("VC05 S2 (Fast-Merge Success) metrics: hermes_model_calls=1 s2s_playbacks=1 first_audio_ms=%d | ids: request_id=%s run_id=%s task_id=%s command_id=%s event_id=%s playback_id=%s",
		firstAudioLatency2.Milliseconds(), rep2Frame.Reply.RequestID, rep2Frame.Reply.RunID,
		rep2Frame.Reply.TaskID, rep2Frame.Reply.CommandID, res2Frame.Result.EventID, pbRes2.PlaybackID)

	// === Scenario 3: Downstream failure receipt ===
	s3CountBefore := len(tts.Records())
	media.Enqueue("帮我锁车")
	vc05SendUtterance(t, ctx, conn, gen, "turn-3-lock-fail")

	rep3Frame := vc05ReadUntil(t, ctx, conn, contract.SpeechReplyEvent)
	pbAcc3 := vc05ReadUntil(t, ctx, conn, contract.PlaybackStart)
	_ = vc05ReadUntil(t, ctx, conn, contract.PlaybackStop)
	_ = wsjson.Write(ctx, conn, contract.CarFrame{Type: contract.PlaybackAck, PlaybackID: pbAcc3.PlaybackID, PlaybackGeneration: pbAcc3.PlaybackGeneration})

	vc05PostReceipt(t, receiptSrv.URL, receiptToken, rep3Frame.Reply.CommandID, "", "failed", "door ajar")
	res3Frame := vc05ReadUntil(t, ctx, conn, contract.VehicleResult)
	if res3Frame.Result == nil || res3Frame.Result.Status != contract.Failed {
		t.Fatalf("S3 expected failed VehicleResult, got %+v", res3Frame)
	}
	pbRes3 := vc05ReadUntil(t, ctx, conn, contract.PlaybackStart)
	_ = vc05ReadUntil(t, ctx, conn, contract.PlaybackStop)
	_ = wsjson.Write(ctx, conn, contract.CarFrame{Type: contract.PlaybackAck, PlaybackID: pbRes3.PlaybackID, PlaybackGeneration: pbRes3.PlaybackGeneration})

	recsAfterS3 := tts.Records()[s3CountBefore:]
	if len(recsAfterS3) != 2 || recsAfterS3[1].Text != "这次没操作成功。" {
		t.Fatalf("S3 expected failure playback, got %+v", recsAfterS3)
	}
	t.Logf("VC05 S3 (Failure Receipt) metrics: hermes_model_calls=%d s2s_playbacks=%d command_id=%s event_id=%s status=%s",
		mockModel.CallsFor("帮我锁车"), len(recsAfterS3), rep3Frame.Reply.CommandID, res3Frame.Result.EventID, res3Frame.Result.Status)

	// === Scenario 4: Confirmation timeout -> result_unknown ===
	s4CountBefore := len(tts.Records())
	media.Enqueue("打开天窗")
	vc05SendUtterance(t, ctx, conn, gen, "turn-4-sunroof-timeout")

	rep4Frame := vc05ReadUntil(t, ctx, conn, contract.SpeechReplyEvent)
	pbAcc4 := vc05ReadUntil(t, ctx, conn, contract.PlaybackStart)
	_ = vc05ReadUntil(t, ctx, conn, contract.PlaybackStop)
	_ = wsjson.Write(ctx, conn, contract.CarFrame{Type: contract.PlaybackAck, PlaybackID: pbAcc4.PlaybackID, PlaybackGeneration: pbAcc4.PlaybackGeneration})

	// No receipt sent; wait past 300ms ConfirmTimeout and trigger reconciliation!
	time.Sleep(350 * time.Millisecond)
	if err := worker.ReconcileCommand(ctx, rep4Frame.Reply.CommandID); err != nil {
		t.Fatalf("S4 ReconcileCommand: %v", err)
	}
	res4Frame := vc05ReadUntil(t, ctx, conn, contract.VehicleResult)
	if res4Frame.Result == nil || res4Frame.Result.Status != contract.ResultUnknown {
		t.Fatalf("S4 expected result_unknown VehicleResult, got %+v", res4Frame)
	}
	pbRes4 := vc05ReadUntil(t, ctx, conn, contract.PlaybackStart)
	_ = vc05ReadUntil(t, ctx, conn, contract.PlaybackStop)
	_ = wsjson.Write(ctx, conn, contract.CarFrame{Type: contract.PlaybackAck, PlaybackID: pbRes4.PlaybackID, PlaybackGeneration: pbRes4.PlaybackGeneration})

	recsAfterS4 := tts.Records()[s4CountBefore:]
	if len(recsAfterS4) != 2 || recsAfterS4[1].Text != "车上还没确认结果。" {
		t.Fatalf("S4 expected result_unknown playback, got %+v", recsAfterS4)
	}
	t.Logf("VC05 S4 (Timeout result_unknown) metrics: hermes_model_calls=%d s2s_playbacks=%d command_id=%s event_id=%s status=%s",
		mockModel.CallsFor("打开天窗"), len(recsAfterS4), rep4Frame.Reply.CommandID, res4Frame.Result.EventID, res4Frame.Result.Status)

	// === Scenario 6: WebSocket disconnect & reconnect + durable SQLite playback receipt dedup ===
	s6CountBefore := len(tts.Records())
	media.Enqueue("打开后备箱")
	vc05SendUtterance(t, ctx, conn, gen, "turn-6-trunk-reconnect")

	rep6Frame := vc05ReadUntil(t, ctx, conn, contract.SpeechReplyEvent)
	pbAcc6 := vc05ReadUntil(t, ctx, conn, contract.PlaybackStart)
	_ = vc05ReadUntil(t, ctx, conn, contract.PlaybackStop)
	_ = wsjson.Write(ctx, conn, contract.CarFrame{Type: contract.PlaybackAck, PlaybackID: pbAcc6.PlaybackID, PlaybackGeneration: pbAcc6.PlaybackGeneration})

	// Disconnect client BEFORE terminal receipt arrives.
	_ = conn.Close(websocket.StatusNormalClosure, "client_offline")
	time.Sleep(50 * time.Millisecond)

	// Deliver completed receipt while client is offline!
	vc05PostReceipt(t, receiptSrv.URL, receiptToken, rep6Frame.Reply.CommandID, "", "completed", "")
	time.Sleep(50 * time.Millisecond)

	// Reconnect #1: must immediately receive persisted VehicleResult and play result audio once.
	conn2, _ := vc05DialWS(t, ctx, wsURL, "car-vc05-token", sessionID, vehicleID)
	res6Frame := vc05ReadUntil(t, ctx, conn2, contract.VehicleResult)
	for res6Frame.Result == nil || res6Frame.Result.CommandID != rep6Frame.Reply.CommandID {
		res6Frame = vc05ReadUntil(t, ctx, conn2, contract.VehicleResult)
	}
	pbRes6 := vc05ReadUntil(t, ctx, conn2, contract.PlaybackStart)
	_ = vc05ReadUntil(t, ctx, conn2, contract.AudioOutput)
	stopRes6 := vc05ReadUntil(t, ctx, conn2, contract.PlaybackStop)
	if stopRes6.Reason != "completed" {
		t.Fatalf("S6 reconnect playback failed: %+v", stopRes6)
	}
	// Acknowledge result playback -> persists durable SQLite playback receipt!
	_ = wsjson.Write(ctx, conn2, contract.CarFrame{Type: contract.PlaybackAck, PlaybackID: pbRes6.PlaybackID, PlaybackGeneration: pbRes6.PlaybackGeneration})
	time.Sleep(80 * time.Millisecond)
	_ = conn2.Close(websocket.StatusNormalClosure, "done")

	recsAfterS6 := tts.Records()[s6CountBefore:]
	if len(recsAfterS6) != 2 || recsAfterS6[1].Text != "后备箱已操作完成。" {
		t.Fatalf("S6 reconnect expected a progress announcement and then the trunk result, got %+v", recsAfterS6)
	}

	// Reconnect #2: already-settled result MUST NOT replay audio!
	s6CountAfterAck := len(tts.Records())
	conn3, _ := vc05DialWS(t, ctx, wsURL, "car-vc05-token", sessionID, vehicleID)
	defer conn3.CloseNow()
	time.Sleep(150 * time.Millisecond)
	if len(tts.Records()) != s6CountAfterAck {
		t.Fatalf("S6 second reconnect after PlaybackAck must NOT replay audio, got %d extra playbacks", len(tts.Records())-s6CountAfterAck)
	}

	t.Logf("VC05 S6 (Reconnect + Durable Ack) verified: hermes_model_calls=%d total_model_calls=%d total_s2s_playbacks=%d command_id=%s event_id=%s playback_id=%s",
		mockModel.CallsFor("打开后备箱"), mockModel.TotalCalls(), len(tts.Records()),
		rep6Frame.Reply.CommandID, res6Frame.Result.EventID, pbRes6.PlaybackID)
}

// TestVC05LiveBailianAndQwenS2S runs real pinned Hermes 72c88037 + live Bailian LLM (counted
// via local reverse proxy -> 1 API call) + real Go MCP + BusinessMCPChannel (controllable mock
// downstream vehicle MCP) + real voice/gateway + REAL Qwen Realtime S2S read-aloud audio synthesis!
// Opt-in via VC05_LIVE=1 with DASHSCOPE_API_KEY set.
func TestVC05LiveBailianAndQwenS2S(t *testing.T) {
	if os.Getenv("VC05_LIVE") != "1" {
		t.Skip("set VC05_LIVE=1 and DASHSCOPE_API_KEY to run live Bailian + Qwen S2S VC05 verification")
	}
	apiKey := strings.TrimSpace(os.Getenv("DASHSCOPE_API_KEY"))
	if apiKey == "" {
		t.Fatal("DASHSCOPE_API_KEY is required when VC05_LIVE=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	// Counting reverse proxy in front of live Bailian Anthropic endpoint.
	upstreamURL, err := url.Parse("https://dashscope.aliyuncs.com/apps/anthropic")
	if err != nil {
		t.Fatal(err)
	}
	var bailianCalls atomic.Int32
	proxy := httputil.NewSingleHostReverseProxy(upstreamURL)
	origDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		origDirector(req)
		req.Host = upstreamURL.Host
	}
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/messages") {
			bailianCalls.Add(1)
		}
		proxy.ServeHTTP(w, r)
	}))
	defer proxySrv.Close()

	// Real Qwen Realtime S2S factory for Go-authored read-aloud audio synthesis.
	qwenFactory, err := qwen.New(qwen.Config{
		APIKey:      apiKey,
		Region:      "cn-beijing",
		WorkspaceID: strings.TrimSpace(os.Getenv("DASHSCOPE_WORKSPACE_ID")),
	})
	if err != nil {
		t.Fatalf("qwen.New: %v", err)
	}
	qwenTTS := &vc05RecordingTTS{
		delegate: contractTTSFunc(func(ctx context.Context, text string, emit func([]byte) error) error {
			_, err := qwenFactory.SpeakWithStyle(ctx, text, "", emit)
			return err
		}),
	}

	tel := catalog.NewMemoryTelemetry()
	tel.Set("VCL_VC05_LIVE", "hvac.power", "on", time.Now().UTC())
	cat, err := catalog.NewBasicControlService(tel)
	if err != nil {
		t.Fatal(err)
	}
	db, err := tasks.OpenSQLite(filepath.Join(t.TempDir(), "vc05-live.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	turnStore := turns.NewSQLiteStore(db)
	taskStore := tasks.NewSQLiteStore(db, tasks.NewCatalogValidator(cat))

	// Controllable downstream vehicle MCP (simulated vehicle side; LLM & S2S are live!).
	downstream := &vc05DownstreamServer{
		handler: func(tool string, args map[string]any, commandID string) map[string]any {
			return map[string]any{
				"status":        "completed",
				"confirmed":     true,
				"downstream_id": "LIVE-SIM-VEH-" + commandID,
			}
		},
	}
	downstreamSrv := httptest.NewServer(downstream)
	defer downstreamSrv.Close()

	bizChannel, err := executor.NewBusinessMCPChannel(executor.BusinessMCPConfig{
		EndpointURL: downstreamSrv.URL,
		Catalog:     cat,
	})
	if err != nil {
		t.Fatal(err)
	}
	worker := executor.NewWorker("vc05-live-worker", taskStore, cat, bizChannel)
	worker.PollInterval = 40 * time.Millisecond

	workerCtx, stopWorker := context.WithCancel(ctx)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		_ = worker.Run(workerCtx)
	}()
	defer func() {
		stopWorker()
		<-workerDone
	}()

	mcpToken := "vc05-live-mcp-secret"
	mcpSrv := httptest.NewServer(mcp.NewServer(mcp.Config{
		ServiceToken:      mcpToken,
		RequireMeta:       true,
		Turns:             turnStore,
		Tasks:             taskStore,
		Catalog:           cat,
		OnCommandEnqueued: func(string) { worker.Notify() },
	}))
	defer mcpSrv.Close()

	hermesClient, logPath := startPinnedHermesWithProvider(t, ctx, hermesRuntimeOptions{
		MCPURL:      mcpSrv.URL,
		MCPToken:    mcpToken,
		ProviderAPI: proxySrv.URL,
		ModelName:   "deepseek-v4.1-flash-1017",
		KeyEnvName:  "DASHSCOPE_API_KEY",
		KeyEnvValue: apiKey,
	})

	promptBytes, err := os.ReadFile(filepath.Join("..", "hermes", "prompts", "vehicle_system_prompt.md"))
	if err != nil {
		t.Fatal(err)
	}
	var (
		turnEvMu sync.Mutex
		turnEvs  []turns.TurnEvent
	)
	turnSvc := &turns.Service{
		Store:          turnStore,
		Pending:        taskStore,
		Capabilities:   cat,
		Progress:       taskStore,
		Runs:           hermesClient,
		Instructions:   string(promptBytes),
		RetryAdmission: true,
		OnEvent: func(ev turns.TurnEvent) {
			turnEvMu.Lock()
			turnEvs = append(turnEvs, ev)
			turnEvMu.Unlock()
		},
	}

	media := &vc05ScriptedMedia{}
	gw := &gateway.Gateway{
		Auth:    vc05StaticAuth{token: "car-live-token", userID: "U-VC05-LIVE"},
		Media:   media,
		Turns:   turnSvc,
		Pending: taskStore,
		Results: taskStore,
		Commands: gateway.CommandStatusFunc(func(ctx context.Context, commandID string) (contract.Status, error) {
			cmd, err := taskStore.GetCommand(ctx, commandID)
			if err != nil {
				return "", err
			}
			return cmd.Status, nil
		}),
		AcceptWaitTimeout:     2 * time.Second,
		FastResultMergeWindow: 300 * time.Millisecond,
		ResultPollInterval:    40 * time.Millisecond,
		TTS:                   qwenTTS,
	}
	gwSrv := httptest.NewServer(gw)
	defer gwSrv.Close()
	wsURL := "ws" + strings.TrimPrefix(gwSrv.URL, "http")

	sessionID := "S-VC05-LIVE-" + rand.Text()[:6]
	conn, gen := vc05DialWS(t, ctx, wsURL, "car-live-token", sessionID, "VCL_VC05_LIVE")
	defer conn.CloseNow()

	tStart := time.Now()
	media.Enqueue("把车窗全部关上")
	vc05SendUtterance(t, ctx, conn, gen, "turn-live-win")

	repFrame := vc05ReadUntil(t, ctx, conn, contract.SpeechReplyEvent)
	if repFrame.Reply == nil || repFrame.Reply.CommandID == "" {
		rawLog, _ := os.ReadFile(logPath)
		t.Fatalf("live turn did not dispatch command: reply=%+v\nlog:\n%s", repFrame.Reply, string(rawLog))
	}
	resFrame := vc05ReadUntil(t, ctx, conn, contract.VehicleResult)
	pbStart := vc05ReadUntil(t, ctx, conn, contract.PlaybackStart)
	firstAudio := vc05ReadUntil(t, ctx, conn, contract.AudioOutput)
	firstAudioMs := time.Since(tStart).Milliseconds()
	pbStop := vc05ReadUntil(t, ctx, conn, contract.PlaybackStop)
	totalMs := time.Since(tStart).Milliseconds()
	if pbStop.Reason != "completed" || len(firstAudio.Audio) == 0 {
		t.Fatalf("live Qwen S2S playback failed: stop=%+v first_audio_bytes=%d", pbStop, len(firstAudio.Audio))
	}

	if calls := bailianCalls.Load(); calls != 1 {
		t.Fatalf("expected 1 live Bailian LLM call, got %d", calls)
	}
	ttsRecs := qwenTTS.Records()
	if len(ttsRecs) != 1 || ttsRecs[0].Bytes == 0 {
		t.Fatalf("expected 1 merged live Qwen S2S playback with audio bytes, got %+v", ttsRecs)
	}

	var recallMs, hermesMs int64
	turnEvMu.Lock()
	for _, ev := range turnEvs {
		if ev.RequestID == repFrame.Reply.RequestID && ev.DurationMs != nil {
			if ev.Stage == "catalog.recall" {
				recallMs = *ev.DurationMs
			} else if ev.Stage == "hermes.run" && ev.Status == "done" {
				hermesMs = *ev.DurationMs
			}
		}
	}
	turnEvMu.Unlock()

	t.Logf("VC05 LIVE (Bailian deepseek-v4.1-flash-1017 + Qwen S2S ReadAloud + Simulated Vehicle MCP): bailian_llm_calls=%d qwen_s2s_playbacks=%d qwen_s2s_audio_bytes=%d qwen_s2s_text=%q | recall_ms=%d hermes_ms=%d s2s_first_byte_ms=%d e2e_first_audio_ms=%d e2e_total_ms=%d | ids: voice_turn_id=%s request_id=%s run_id=%s task_id=%s command_id=%s event_id=%s playback_id=%s",
		bailianCalls.Load(), len(ttsRecs), ttsRecs[0].Bytes, ttsRecs[0].Text,
		recallMs, hermesMs, ttsRecs[0].FirstByte.Sub(ttsRecs[0].StartedAt).Milliseconds(), firstAudioMs, totalMs,
		repFrame.Reply.VoiceTurnID, repFrame.Reply.RequestID, repFrame.Reply.RunID,
		repFrame.Reply.TaskID, repFrame.Reply.CommandID, resFrame.Result.EventID, pbStart.PlaybackID)
}

type contractTTSFunc func(ctx context.Context, text string, emit func([]byte) error) error

func (f contractTTSFunc) Synthesize(ctx context.Context, text string, emit func([]byte) error) error {
	return f(ctx, text, emit)
}
