package integration

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"
	"github.com/kirin7002/app_personal_agent/contract"
	"github.com/kirin7002/app_personal_agent/vehicle/catalog"
	"github.com/kirin7002/app_personal_agent/vehicle/executor"
	"github.com/kirin7002/app_personal_agent/vehicle/mcp"
	"github.com/kirin7002/app_personal_agent/vehicle/tasks"
	"github.com/kirin7002/app_personal_agent/vehicle/turns"
	"github.com/kirin7002/app_personal_agent/voice/gateway"
)

func TestVehicleBatchEndsOneRunAndReportsDispatchThenResults(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	db, err := tasks.OpenSQLite(filepath.Join(t.TempDir(), "batch.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cat, err := catalog.NewBasicControlService(nil)
	if err != nil {
		t.Fatal(err)
	}
	turnStore := turns.NewSQLiteStore(db)
	taskStore := tasks.NewSQLiteStore(db, tasks.NewCatalogValidator(cat))
	sim := executor.NewSimulatedChannel(nil)
	sim.Mode = executor.SimAcceptedOnly
	worker := executor.NewWorker("batch-worker", taskStore, cat, sim)
	workerCtx, stopWorker := context.WithCancel(ctx)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		_ = worker.Run(workerCtx)
	}()
	defer func() { stopWorker(); <-workerDone }()

	mcpServer := httptest.NewServer(mcp.NewServer(mcp.Config{
		ServiceToken: "batch-mcp", RequireMeta: true, Turns: turnStore,
		Tasks: taskStore, Catalog: cat, OnCommandEnqueued: func(string) { worker.Notify() },
	}))
	defer mcpServer.Close()
	const input = "关闭车窗，关闭空调。"
	model := newCountableAnthropicMock(func(_ string, hasToolResult bool) mockModelPlan {
		if hasToolResult {
			return mockModelPlan{ReplyText: "unexpected second model request"}
		}
		return mockModelPlan{
			ToolName: "mcp__vehicle__dispatch_vehicle_batch",
			ToolInput: map[string]any{"commands": []map[string]any{
				{"device": "window", "tool": "car_window_ctrl", "params": map[string]any{"open_pct": "0"}},
				{"device": "hvac", "tool": "ac_ctrl", "params": map[string]any{"power": "off"}},
			}},
		}
	})
	modelServer := httptest.NewServer(model)
	defer modelServer.Close()
	client, _ := startPinnedHermesWithProvider(t, ctx, hermesRuntimeOptions{
		MCPURL: mcpServer.URL, MCPToken: "batch-mcp", ProviderAPI: modelServer.URL,
	})
	prompt, err := os.ReadFile(filepath.Join("..", "hermes", "prompts", "vehicle_system_prompt.md"))
	if err != nil {
		t.Fatal(err)
	}
	media, tts := &vc05ScriptedMedia{}, &vc05RecordingTTS{}
	gwServer := httptest.NewServer(&gateway.Gateway{
		Auth: vc05StaticAuth{token: "car-batch", userID: "U-batch"}, Media: media,
		Turns: &turns.Service{
			Store: turnStore, Pending: taskStore, Capabilities: cat, Progress: taskStore,
			Runs: client, Instructions: string(prompt),
		},
		Pending: taskStore, Results: taskStore, TTS: tts, ResultPollInterval: 20 * time.Millisecond,
	})
	defer gwServer.Close()
	conn, generation := vc05DialWS(t, ctx, "ws"+strings.TrimPrefix(gwServer.URL, "http"), "car-batch", "S-batch", "V-batch")
	defer conn.CloseNow()
	media.Enqueue(input)
	vc05SendUtterance(t, ctx, conn, generation, "batch-turn")
	frame := vc05ReadUntil(t, ctx, conn, contract.SpeechReplyEvent)
	if frame.Reply == nil || frame.Reply.BatchSize != 2 || frame.Reply.Text != "" {
		t.Fatalf("expected batch registration without premature speech: %+v", frame.Reply)
	}
	commandByTool := make(map[string]string)
	for range 2 {
		dispatched := vc05ReadUntil(t, ctx, conn, contract.VehicleDispatch).Result
		if dispatched.BatchSize != 2 || dispatched.Status != contract.DispatchAccepted {
			t.Fatalf("invalid dispatch phase: %+v", dispatched)
		}
		commandByTool[dispatched.Tool] = dispatched.CommandID
	}
	settle := func() {
		t.Helper()
		start := vc05ReadUntil(t, ctx, conn, contract.PlaybackStart)
		_ = vc05ReadUntil(t, ctx, conn, contract.AudioOutput)
		_ = vc05ReadUntil(t, ctx, conn, contract.PlaybackStop)
		if err := wsjson.Write(ctx, conn, contract.CarFrame{
			Type: contract.PlaybackAck, PlaybackID: start.PlaybackID, PlaybackGeneration: start.PlaybackGeneration,
		}); err != nil {
			t.Fatal(err)
		}
	}
	settle()
	if got := tts.Records(); len(got) != 1 || !strings.Contains(got[0].Text, "关闭车窗指令已下发") ||
		!strings.Contains(got[0].Text, "关闭空调指令已下发") {
		t.Fatalf("expected one grouped acceptance playback, got %+v", got)
	}

	for tool, result := range map[string]executor.ReceiptStatus{"car_window_ctrl": executor.ReceiptCompleted, "ac_ctrl": executor.ReceiptFailed} {
		for range 2 {
			if err := worker.HandleReceipt(ctx, executor.VehicleReceipt{CommandID: commandByTool[tool], Status: result}); err != nil {
				t.Fatal(err)
			}
		}
	}
	results := make(map[string]contract.Status)
	for range 2 {
		result := vc05ReadUntil(t, ctx, conn, contract.VehicleResult).Result
		results[result.Tool] = result.Status
		if result.CommandID != commandByTool[result.Tool] {
			t.Fatalf("result does not match dispatch: %+v", result)
		}
	}
	if results["car_window_ctrl"] != contract.Completed || results["ac_ctrl"] != contract.Failed {
		t.Fatalf("wrong terminal results: %+v", results)
	}
	settle()
	if got := tts.Records(); len(got) != 2 || !strings.Contains(got[1].Text, "车窗已关闭") ||
		!strings.Contains(got[1].Text, "没能关闭空调") {
		t.Fatalf("expected one separate terminal playback, got %+v", got)
	}
	if got := model.CallsFor(input); got != 1 {
		t.Fatalf("expected one model request, got %d", got)
	}
}
