package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kirin7002/app_personal_agent/contract"
	"github.com/kirin7002/app_personal_agent/vehicle/catalog"
	"github.com/kirin7002/app_personal_agent/vehicle/mcp"
	"github.com/kirin7002/app_personal_agent/vehicle/runs"
	"github.com/kirin7002/app_personal_agent/vehicle/tasks"
	"github.com/kirin7002/app_personal_agent/vehicle/turns"
)

const (
	defaultPinnedHermesPython   = "/Users/kirin/Documents/ChatGPT/personal_agent/.runtime/hermes-home/installs/b59ccf3b57118ba2/environments/caa4495d4a1446e8821e88cb9961e91b/venv/bin/python"
	defaultPinnedHermesAgentDir = "/Users/kirin/Documents/ChatGPT/personal_agent/.runtime/hermes-agent"
)

func resolvePinnedHermesRuntime(t *testing.T) (string, string) {
	t.Helper()
	python := strings.TrimSpace(os.Getenv("HERMES_PYTHON"))
	if python == "" {
		python = strings.TrimSpace(os.Getenv("H07_HERMES_PYTHON"))
	}
	if python == "" {
		if st, err := os.Stat(defaultPinnedHermesPython); err == nil && !st.IsDir() {
			python = defaultPinnedHermesPython
		}
	}
	agentDir := strings.TrimSpace(os.Getenv("HERMES_AGENT_DIR"))
	if agentDir == "" {
		agentDir = strings.TrimSpace(os.Getenv("H07_HERMES_AGENT_DIR"))
	}
	if agentDir == "" {
		if st, err := os.Stat(defaultPinnedHermesAgentDir); err == nil && st.IsDir() {
			agentDir = defaultPinnedHermesAgentDir
		}
	}
	if python == "" || agentDir == "" {
		if os.Getenv("VC04_REQUIRE_REAL_HERMES") == "1" {
			t.Fatal("pinned Hermes runtime required but HERMES_PYTHON / HERMES_AGENT_DIR not found")
		}
		t.Skip("pinned Hermes runtime not found; set HERMES_PYTHON and HERMES_AGENT_DIR to run real Hermes tests")
	}
	return python, agentDir
}

type hermesRuntimeOptions struct {
	MCPURL      string
	MCPToken    string
	ProviderAPI string
	ModelName   string
	KeyEnvName  string
	KeyEnvValue string
}

func startPinnedHermesWithProvider(t *testing.T, ctx context.Context, opts hermesRuntimeOptions) (*runs.Client, string) {
	t.Helper()
	python, install := resolvePinnedHermesRuntime(t)
	repo, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	commitBytes, err := exec.CommandContext(ctx, "git", "-C", install, "rev-parse", "HEAD").Output()
	if err != nil || !strings.HasPrefix(string(commitBytes), "72c88037") {
		t.Fatalf("expected pinned Hermes commit 72c88037, got %q err=%v", strings.TrimSpace(string(commitBytes)), err)
	}

	base, port := localAddress(t)
	home := t.TempDir()
	apiToken := rand.Text()
	modelName := opts.ModelName
	if modelName == "" {
		modelName = "mock-vehicle-model"
	}
	keyEnv := opts.KeyEnvName
	if keyEnv == "" {
		keyEnv = "MOCK_ANTHROPIC_KEY"
	}
	keyVal := opts.KeyEnvValue
	if keyVal == "" {
		keyVal = "sk-ant-mock-vc04-test-key"
	}

	cfg := map[string]any{
		"model": map[string]any{
			"default":        modelName,
			"provider":       "custom:vehicle-vc04",
			"context_length": 65536,
		},
		"providers": map[string]any{
			"vehicle-vc04": map[string]any{
				"api":            opts.ProviderAPI,
				"key_env":        keyEnv,
				"transport":      "anthropic_messages",
				"default_model":  modelName,
				"context_length": 65536,
				"discover_models": false,
			},
		},
		"auth":              map[string]any{"adopt_external_logins": false},
		"updates":           map[string]any{"check": false},
		"memory":            map[string]any{"memory_enabled": false, "user_profile_enabled": false},
		"auxiliary": map[string]any{
			"title_generation": map[string]any{
				"enabled":               false,
				"model_upgrade_enabled": false,
			},
		},
		"agent":             map[string]any{"max_turns": 6},
		"tools":             map[string]any{"tool_search": map[string]any{"enabled": "off"}},
		"toolsets":          []string{"mcp-vehicle"},
		"platform_toolsets": map[string]any{"api_server": []string{"mcp-vehicle"}},
		"mcp_servers": map[string]any{
			"vehicle": map[string]any{
				"url":                    opts.MCPURL,
				"headers":                map[string]string{"Authorization": "Bearer " + opts.MCPToken},
				"strict_redirect_headers": true,
				"timeout":                15,
				"connect_timeout":        10,
				"trust":                  "full",
				"sampling":               map[string]any{"enabled": false},
			},
		},
		"gateway": map[string]any{
			"api_server": map[string]any{
				"enabled":             true,
				"host":                "127.0.0.1",
				"port":                port,
				"max_concurrent_runs": 8,
			},
		},
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), data, 0600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(home, "gateway.log")
	logs, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}

	childCtx, stop := context.WithCancel(ctx)
	child := exec.CommandContext(childCtx, python, "-m", "hermes.gateway_launcher")
	child.Dir = repo
	child.Env = append(os.Environ(),
		"HERMES_HOME="+home,
		"HERMES_AGENT_DIR="+install,
		"PYTHONPATH="+install+string(os.PathListSeparator)+repo,
		"API_SERVER_KEY="+apiToken,
		"API_SERVER_ENABLED=true",
		keyEnv+"="+keyVal,
		"PYTHONUNBUFFERED=1",
		"PYTHONDONTWRITEBYTECODE=1",
	)
	child.Stdout, child.Stderr = logs, logs
	if err := child.Start(); err != nil {
		stop()
		logs.Close()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- child.Wait(); close(done) }()
	t.Cleanup(func() {
		stop()
		<-done
		logs.Close()
	})

	httpClient := &http.Client{Timeout: 2 * time.Second}
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			rawLog, _ := os.ReadFile(logPath)
			t.Fatalf("pinned Hermes exited before readiness: %v\nlog:\n%s", err, string(rawLog))
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-timer.C:
			rawLog, _ := os.ReadFile(logPath)
			t.Fatalf("pinned Hermes health check timed out\nlog:\n%s", string(rawLog))
		case <-ticker.C:
			resp, err := httpClient.Get(base + "/health")
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					client, err := runs.New(base, apiToken, nil)
					if err != nil {
						t.Fatal(err)
					}
					client.RetryAdmission = true
					return client, logPath
				}
			}
		}
	}
}

type mockModelPlan struct {
	ToolName  string
	ToolInput map[string]any
	ReplyText string
	Delay     time.Duration
}

type countableAnthropicMock struct {
	mu              sync.Mutex
	totalCalls      int
	callsByUserText map[string]int
	requestLog      []string
	lastUserHistory []string
	seq             atomic.Uint64
	planForUser     func(userText string, hasToolResult bool) mockModelPlan
}

func newCountableAnthropicMock(planner func(userText string, hasToolResult bool) mockModelPlan) *countableAnthropicMock {
	return &countableAnthropicMock{
		callsByUserText: make(map[string]int),
		planForUser:     planner,
	}
}

func (m *countableAnthropicMock) TotalCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.totalCalls
}

func (m *countableAnthropicMock) CallsFor(userText string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.callsByUserText[userText]
}

func (m *countableAnthropicMock) RequestLog() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.requestLog...)
}

func (m *countableAnthropicMock) LastUserHistory() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.lastUserHistory...)
}

func (m *countableAnthropicMock) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/messages") {
		http.NotFound(w, r)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	var req struct {
		Model    string `json:"model"`
		Stream   bool   `json:"stream"`
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}

	userText := ""
	hasToolResult := false
	var userHistory []string
	for idx, msg := range req.Messages {
		if msg.Role != "user" {
			continue
		}
		isLast := idx == len(req.Messages)-1
		switch c := msg.Content.(type) {
		case string:
			if strings.TrimSpace(c) != "" {
				userText = strings.TrimSpace(c)
				userHistory = append(userHistory, userText)
			}
		case []any:
			for _, part := range c {
				pm, ok := part.(map[string]any)
				if !ok {
					continue
				}
				switch pm["type"] {
				case "text":
					if s, ok := pm["text"].(string); ok && strings.TrimSpace(s) != "" {
						userText = strings.TrimSpace(s)
						userHistory = append(userHistory, userText)
					}
				case "tool_result":
					if isLast {
						hasToolResult = true
					}
				}
			}
		}
	}

	m.mu.Lock()
	m.totalCalls++
	m.callsByUserText[userText]++
	m.lastUserHistory = userHistory
	m.requestLog = append(m.requestLog, fmt.Sprintf("#%d msgs=%d hasToolResult=%v user=%q", m.totalCalls, len(req.Messages), hasToolResult, userText))
	m.mu.Unlock()

	plan := m.planForUser(userText, hasToolResult)
	if plan.Delay > 0 {
		time.Sleep(plan.Delay)
	}

	idNum := m.seq.Add(1)
	msgID := fmt.Sprintf("msg_vc04_%d", idNum)
	model := req.Model
	if model == "" {
		model = "mock-vehicle-model"
	}

	if req.Stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		flusher, _ := w.(http.Flusher)
		writeSSE := func(ev string, payload any) {
			b, _ := json.Marshal(payload)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev, b)
			if flusher != nil {
				flusher.Flush()
			}
		}
		writeSSE("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id":            msgID,
				"type":          "message",
				"role":          "assistant",
				"content":       []any{},
				"model":         model,
				"stop_reason":   nil,
				"stop_sequence": nil,
				"usage":         map[string]any{"input_tokens": 32, "output_tokens": 1},
			},
		})
		if plan.ToolName != "" {
			toolID := fmt.Sprintf("toolu_vc04_%d", idNum)
			inputJSON, _ := json.Marshal(plan.ToolInput)
			writeSSE("content_block_start", map[string]any{
				"type":  "content_block_start",
				"index": 0,
				"content_block": map[string]any{
					"type":  "tool_use",
					"id":    toolID,
					"name":  plan.ToolName,
					"input": map[string]any{},
				},
			})
			writeSSE("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": 0,
				"delta": map[string]any{
					"type":         "input_json_delta",
					"partial_json": string(inputJSON),
				},
			})
			writeSSE("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
			writeSSE("message_delta", map[string]any{
				"type":  "message_delta",
				"delta": map[string]any{"stop_reason": "tool_use", "stop_sequence": nil},
				"usage": map[string]any{"output_tokens": 24},
			})
		} else {
			reply := plan.ReplyText
			if reply == "" {
				reply = "已处理完成。"
			}
			writeSSE("content_block_start", map[string]any{
				"type":  "content_block_start",
				"index": 0,
				"content_block": map[string]any{
					"type": "text",
					"text": "",
				},
			})
			writeSSE("content_block_delta", map[string]any{
				"type":  "content_block_delta",
				"index": 0,
				"delta": map[string]any{
					"type": "text_delta",
					"text": reply,
				},
			})
			writeSSE("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
			writeSSE("message_delta", map[string]any{
				"type":  "message_delta",
				"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil},
				"usage": map[string]any{"output_tokens": 16},
			})
		}
		writeSSE("message_stop", map[string]any{"type": "message_stop"})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if plan.ToolName != "" {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          msgID,
			"type":        "message",
			"role":        "assistant",
			"model":       model,
			"stop_reason": "tool_use",
			"content": []map[string]any{{
				"type":  "tool_use",
				"id":    fmt.Sprintf("toolu_vc04_%d", idNum),
				"name":  plan.ToolName,
				"input": plan.ToolInput,
			}},
			"usage": map[string]any{"input_tokens": 32, "output_tokens": 24},
		})
		return
	}
	reply := plan.ReplyText
	if reply == "" {
		reply = "已处理完成。"
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":          msgID,
		"type":        "message",
		"role":        "assistant",
		"model":       model,
		"stop_reason": "end_turn",
		"content": []map[string]any{{
			"type": "text",
			"text": reply,
		}},
		"usage": map[string]any{"input_tokens": 32, "output_tokens": 16},
	})
}

func TestVC04RealHermesSingleInferenceErrorsAndConcurrency(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// 1. Start Go Basic Control Catalog (19 tools) + Memory stores + real Go MCP server.
	now := time.Now().UTC()
	tel := catalog.NewMemoryTelemetry()
	tel.Set("VCL_VC04", "hvac.power", "on", now)
	cat, err := catalog.NewBasicControlService(tel)
	if err != nil {
		t.Fatalf("NewBasicControlService: %v", err)
	}
	cat.SetVehicleProfile(catalog.VehicleProfile{
		VehicleID:     "VCL_NO_SUNROOF",
		Model:         "BASE_TRIM",
		ManualVersion: "v1",
		DisabledOps:   map[contract.Operation]bool{{Device: "sunroof", Tool: "sunroof_ctrl"}: true},
	})

	turnStore := turns.NewMemoryStore()
	taskStore := tasks.NewMemoryStore(tasks.NewCatalogValidator(cat))

	var (
		auditMu     sync.Mutex
		auditEvents []mcp.ToolAuditEvent
	)
	mcpToken := "vc04-mcp-secret"
	mcpSrv := httptest.NewServer(mcp.NewServer(mcp.Config{
		ServiceToken: mcpToken,
		RequireMeta:  true,
		Turns:        turnStore,
		Tasks:        taskStore,
		Catalog:      cat,
		OnToolCall: func(ev mcp.ToolAuditEvent) {
			if ev.Status != "running" {
				auditMu.Lock()
				auditEvents = append(auditEvents, ev)
				auditMu.Unlock()
			}
		},
	}))
	defer mcpSrv.Close()

	// 2. Start countable Anthropic mock model server.
	mockModel := newCountableAnthropicMock(func(userText string, hasToolResult bool) mockModelPlan {
		if hasToolResult {
			switch {
			case strings.Contains(userText, "打开天窗"):
				return mockModelPlan{ReplyText: "当前车辆不支持天窗控制。"}
			case strings.Contains(userText, "打开座椅加热"):
				return mockModelPlan{ReplyText: "请问要打开哪个位置的座椅加热？"}
			default:
				return mockModelPlan{ReplyText: "已完成处理。"}
			}
		}
		switch {
		case strings.Contains(userText, "把空调风量调到3档"):
			return mockModelPlan{
				ToolName: "mcp__vehicle__dispatch_vehicle_command",
				ToolInput: map[string]any{
					"device": "hvac",
					"tool":   "ac_ctrl",
					"params": map[string]any{"wind_level": "3"}, // VC02 completes power="on"
				},
			}
		case strings.Contains(userText, "把车窗全部关上"):
			return mockModelPlan{
				ToolName: "mcp__vehicle__dispatch_vehicle_command",
				ToolInput: map[string]any{
					"device": "window",
					"tool":   "car_window_ctrl",
					"params": map[string]any{"open_pct": "0"},
				},
				Delay: 40 * time.Millisecond,
			}
		case strings.Contains(userText, "打开天窗"):
			return mockModelPlan{
				ToolName: "mcp__vehicle__dispatch_vehicle_command",
				ToolInput: map[string]any{
					"device": "sunroof",
					"tool":   "sunroof_ctrl",
					"params": map[string]any{"operate": "10"},
				},
			}
		case strings.Contains(userText, "打开座椅加热"):
			return mockModelPlan{
				ToolName: "mcp__vehicle__create_vehicle_task",
				ToolInput: map[string]any{
					"device": "seat",
					"tool":   "seat_heat_ctrl",
					"params": map[string]any{"power": "on"},
				},
				Delay: 20 * time.Millisecond,
			}
		default:
			return mockModelPlan{ReplyText: "请问有什么可以帮您？"}
		}
	})
	modelSrv := httptest.NewServer(mockModel)
	defer modelSrv.Close()

	// 3. Launch real pinned Hermes 72c88037 with turn_binding_adapter installed.
	hermesClient, logPath := startPinnedHermesWithProvider(t, ctx, hermesRuntimeOptions{
		MCPURL:      mcpSrv.URL,
		MCPToken:    mcpToken,
		ProviderAPI: modelSrv.URL,
		ModelName:   "mock-vehicle-model",
	})

	var (
		sseMu     sync.Mutex
		sseByRun  = make(map[string][]string)
	)
	hermesClient.OnStreamEvent = func(runID, eventType string, _ json.RawMessage) {
		sseMu.Lock()
		sseByRun[runID] = append(sseByRun[runID], eventType)
		sseMu.Unlock()
	}

	promptBytes, err := os.ReadFile(filepath.Join("..", "hermes", "prompts", "vehicle_system_prompt.md"))
	if err != nil {
		t.Fatalf("read system prompt: %v", err)
	}
	turnSvc := &turns.Service{
		Store:          turnStore,
		Pending:        taskStore,
		Capabilities:   cat,
		Progress:       taskStore,
		Runs:           hermesClient,
		Instructions:   string(promptBytes),
		RetryAdmission: true,
	}

	// --- Scenario 1: Single complete command with VC02 power completion -> 1 model call, 1 tool call, 1 run.completed ---
	scope1 := contract.Scope{UserID: "U-VC04", SessionID: "S-SINGLE", VehicleID: "VCL_VC04"}
	reply1, err := turnSvc.HandleVehicleTurn(ctx, contract.VehicleTurn{
		Scope:           scope1,
		VoiceTurnID:     "VT-VC04-1",
		RequestID:       "REQ-VC04-1",
		FinalTranscript: contract.FinalTranscript{ProviderSessionID: "Q1", InputItemID: "I1", Text: "把空调风量调到3档"},
	})
	if err != nil {
		rawLog, _ := os.ReadFile(logPath)
		t.Fatalf("Scenario 1 HandleVehicleTurn failed: %v\nlog:\n%s", err, string(rawLog))
	}
	if reply1.Status != contract.PendingDispatch || reply1.TaskID == "" || reply1.CommandID == "" || reply1.RunID == "" {
		t.Fatalf("Scenario 1 unexpected reply: %+v", reply1)
	}
	if got := mockModel.CallsFor("把空调风量调到3档"); got != 1 {
		rawLog, _ := os.ReadFile(logPath)
		t.Fatalf("Scenario 1 expected EXACTLY 1 model call (short-circuit), got %d\nlog:\n%s", got, string(rawLog))
	}
	// Verify SSE preserved tool.started, tool.completed, and run.completed!
	sseMu.Lock()
	run1SSE := append([]string(nil), sseByRun[reply1.RunID]...)
	sseMu.Unlock()
	hasToolStarted, hasToolCompleted, hasRunCompleted := false, false, false
	for _, evType := range run1SSE {
		switch evType {
		case "tool.started":
			hasToolStarted = true
		case "tool.completed":
			hasToolCompleted = true
		case "run.completed":
			hasRunCompleted = true
		}
	}
	if !hasToolStarted || !hasToolCompleted || !hasRunCompleted {
		t.Fatalf("Scenario 1 missing expected SSE lifecycle events (tool.started=%v tool.completed=%v run.completed=%v), got %v",
			hasToolStarted, hasToolCompleted, hasRunCompleted, run1SSE)
	}
	// Verify completed outbox command contains Go-completed power="on".
	cmd1, err := taskStore.GetCommand(ctx, reply1.CommandID)
	if err != nil || cmd1.Params["power"] != "on" || cmd1.Params["wind_level"] != "3" {
		t.Fatalf("Scenario 1 expected completed outbox {power:on, wind_level:3}, got cmd=%+v err=%v", cmd1, err)
	}

	// --- Scenario 2: MCP error result (disabled tool) -> MUST NOT short-circuit (2 model calls) ---
	scopeErr := contract.Scope{UserID: "U-VC04", SessionID: "S-ERR", VehicleID: "VCL_NO_SUNROOF"}
	replyErr, err := turnSvc.HandleVehicleTurn(ctx, contract.VehicleTurn{
		Scope:           scopeErr,
		VoiceTurnID:     "VT-VC04-ERR",
		RequestID:       "REQ-VC04-ERR",
		FinalTranscript: contract.FinalTranscript{ProviderSessionID: "Q2", InputItemID: "I2", Text: "打开天窗"},
	})
	if err != nil {
		t.Fatalf("Scenario 2 HandleVehicleTurn failed: %v", err)
	}
	if replyErr.CommandID != "" {
		t.Fatalf("Scenario 2 disabled tool must not register a command, got %+v", replyErr)
	}
	if got := mockModel.CallsFor("打开天窗"); got != 2 {
		t.Fatalf("Scenario 2 error MCP result MUST NOT short-circuit (want 2 model calls), got %d", got)
	}
	if !strings.Contains(replyErr.Text, "不支持天窗") {
		t.Fatalf("Scenario 2 expected model error reply after 2nd inference, got %q", replyErr.Text)
	}

	// --- Scenario 3: Concurrent Runs (Run A short-circuits while Run B creates pending_reply without short-circuit) ---
	scopeA := contract.Scope{UserID: "U-A", SessionID: "S-CONC-A", VehicleID: "VCL_VC04"}
	scopeB := contract.Scope{UserID: "U-B", SessionID: "S-CONC-B", VehicleID: "VCL_VC04"}

	var (
		wg             sync.WaitGroup
		replyA, replyB contract.SpeechReply
		errA, errB     error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		replyA, errA = turnSvc.HandleVehicleTurn(ctx, contract.VehicleTurn{
			Scope:           scopeA,
			VoiceTurnID:     "VT-CONC-A",
			RequestID:       "REQ-CONC-A",
			FinalTranscript: contract.FinalTranscript{ProviderSessionID: "QA", InputItemID: "IA", Text: "把车窗全部关上"},
		})
	}()
	go func() {
		defer wg.Done()
		replyB, errB = turnSvc.HandleVehicleTurn(ctx, contract.VehicleTurn{
			Scope:           scopeB,
			VoiceTurnID:     "VT-CONC-B",
			RequestID:       "REQ-CONC-B",
			FinalTranscript: contract.FinalTranscript{ProviderSessionID: "QB", InputItemID: "IB", Text: "打开座椅加热"},
		})
	}()
	wg.Wait()

	if errA != nil || errB != nil {
		t.Fatalf("Scenario 3 concurrent runs failed: errA=%v errB=%v", errA, errB)
	}
	if replyA.Status != contract.PendingDispatch || replyA.CommandID == "" {
		t.Fatalf("Scenario 3 Run A expected pending_dispatch, got %+v", replyA)
	}
	if replyB.Status != contract.PendingReply || replyB.CommandID != "" || replyB.TaskID == "" {
		t.Fatalf("Scenario 3 Run B expected pending_reply without command, got %+v", replyB)
	}
	if gotA := mockModel.CallsFor("把车窗全部关上"); gotA != 1 {
		t.Fatalf("Scenario 3 Run A expected 1 model call (short-circuit), got %d", gotA)
	}
	if gotB := mockModel.CallsFor("打开座椅加热"); gotB != 2 {
		t.Fatalf("Scenario 3 Run B MUST NOT be prematurely ended by Run A (want 2 model calls), got %d", gotB)
	}

	auditMu.Lock()
	var scTrueCount, scFalseCount int
	for _, ev := range auditEvents {
		if ev.ShortCircuit {
			scTrueCount++
		} else {
			scFalseCount++
		}
	}
	auditMu.Unlock()
	if scTrueCount != 2 || scFalseCount != 2 {
		t.Fatalf("expected 2 short-circuit MCP calls and 2 non-short-circuit MCP calls, got scTrue=%d scFalse=%d", scTrueCount, scFalseCount)
	}

	t.Logf("VC04 real Hermes 72c88037 verified: total_model_calls=%d (single_dispatch=1, error=2, concurrent_dispatch=1, concurrent_pending_reply=2), sse_events_run1=%v",
		mockModel.TotalCalls(), run1SSE)
}

// TestVC04LiveBailianModelSingleInference runs real Hermes 72c88037 against live Bailian
// through a local counting reverse proxy to prove 1 upstream LLM API request on a real model.
// Opt-in via VC04_LIVE_MODEL=1 with DASHSCOPE_API_KEY set.
func TestVC04LiveBailianModelSingleInference(t *testing.T) {
	if os.Getenv("VC04_LIVE_MODEL") != "1" {
		t.Skip("set VC04_LIVE_MODEL=1 and DASHSCOPE_API_KEY to run live Bailian VC04 verification")
	}
	apiKey := strings.TrimSpace(os.Getenv("DASHSCOPE_API_KEY"))
	if apiKey == "" {
		t.Fatal("DASHSCOPE_API_KEY is required when VC04_LIVE_MODEL=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// Counting reverse proxy in front of live Bailian Anthropic endpoint.
	upstreamURL, err := url.Parse("https://dashscope.aliyuncs.com/apps/anthropic")
	if err != nil {
		t.Fatal(err)
	}
	var upstreamCalls atomic.Int32
	proxy := httputil.NewSingleHostReverseProxy(upstreamURL)
	origDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		origDirector(req)
		req.Host = upstreamURL.Host
	}
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/messages") {
			upstreamCalls.Add(1)
		}
		proxy.ServeHTTP(w, r)
	}))
	defer proxySrv.Close()

	now := time.Now().UTC()
	tel := catalog.NewMemoryTelemetry()
	tel.Set("VCL_LIVE", "hvac.power", "on", now)
	cat, err := catalog.NewBasicControlService(tel)
	if err != nil {
		t.Fatal(err)
	}
	turnStore := turns.NewMemoryStore()
	taskStore := tasks.NewMemoryStore(tasks.NewCatalogValidator(cat))
	mcpToken := "vc04-live-mcp-secret"

	var mcpCalls atomic.Int32
	mcpSrv := httptest.NewServer(mcp.NewServer(mcp.Config{
		ServiceToken: mcpToken,
		RequireMeta:  true,
		Turns:        turnStore,
		Tasks:        taskStore,
		Catalog:      cat,
		OnToolCall: func(ev mcp.ToolAuditEvent) {
			if ev.Status != "running" {
				mcpCalls.Add(1)
			}
		},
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

	var sseEvents []string
	var sseMu sync.Mutex
	hermesClient.OnStreamEvent = func(_, eventType string, _ json.RawMessage) {
		sseMu.Lock()
		sseEvents = append(sseEvents, eventType)
		sseMu.Unlock()
	}

	promptBytes, err := os.ReadFile(filepath.Join("..", "hermes", "prompts", "vehicle_system_prompt.md"))
	if err != nil {
		t.Fatal(err)
	}
	turnSvc := &turns.Service{
		Store:          turnStore,
		Pending:        taskStore,
		Capabilities:   cat,
		Progress:       taskStore,
		Runs:           hermesClient,
		Instructions:   string(promptBytes),
		RetryAdmission: true,
	}

	start := time.Now()
	scope := contract.Scope{UserID: "U-LIVE", SessionID: "S-LIVE-" + rand.Text()[:6], VehicleID: "VCL_LIVE"}
	reply, err := turnSvc.HandleVehicleTurn(ctx, contract.VehicleTurn{
		Scope:           scope,
		VoiceTurnID:     "VT-LIVE-1",
		RequestID:       "REQ-LIVE-1",
		FinalTranscript: contract.FinalTranscript{ProviderSessionID: "QL1", InputItemID: "IL1", Text: "把车窗全部关上"},
	})
	elapsed := time.Since(start)
	if err != nil {
		rawLog, _ := os.ReadFile(logPath)
		t.Fatalf("live Bailian turn failed: %v\nlog:\n%s", err, string(rawLog))
	}
	if reply.Status != contract.PendingDispatch || reply.CommandID == "" {
		rawLog, _ := os.ReadFile(logPath)
		t.Fatalf("expected pending_dispatch from live Bailian model, got %+v\nlog:\n%s", reply, string(rawLog))
	}
	if calls := upstreamCalls.Load(); calls != 1 {
		t.Fatalf("expected EXACTLY 1 live Bailian API call (short-circuit), got %d", calls)
	}
	cmd, _ := taskStore.GetCommand(ctx, reply.CommandID)
	t.Logf("VC04 LIVE Bailian verified: model=deepseek-v4.1-flash-1017 upstream_api_calls=%d mcp_calls=%d elapsed=%s task_id=%s command_id=%s run_id=%s op=%s.%s params=%v sse=%v",
		upstreamCalls.Load(), mcpCalls.Load(), elapsed.Round(time.Millisecond), reply.TaskID, reply.CommandID, reply.RunID,
		cmd.Operation.Device, cmd.Operation.Tool, cmd.Params, sseEvents)

	batchScope := scope
	batchScope.SessionID += "-batch"
	beforeModel, beforeMCP := upstreamCalls.Load(), mcpCalls.Load()
	batchReply, err := turnSvc.HandleVehicleTurn(ctx, contract.VehicleTurn{
		Scope: batchScope, VoiceTurnID: "VT-LIVE-BATCH", RequestID: "REQ-LIVE-BATCH",
		FinalTranscript: contract.FinalTranscript{ProviderSessionID: "QL1", InputItemID: "IL-BATCH", Text: "关闭车窗，关闭空调。"},
	})
	if err != nil || batchReply.BatchSize != 2 || batchReply.Status != contract.PendingDispatch {
		t.Fatalf("live batch must register two commands, got %+v, %v", batchReply, err)
	}
	if delta := upstreamCalls.Load() - beforeModel; delta != 1 || mcpCalls.Load()-beforeMCP != 1 {
		t.Fatalf("live batch must use one model call and one MCP call, got model=%d, MCP=%d", delta, mcpCalls.Load()-beforeMCP)
	}
	t.Log("Live batch verified: one model call, one MCP call, two registered commands")

	// Keep unused bytes import satisfied if refactored later.
	_ = bytes.NewReader
}

func TestVC04HistoryWindowLimitedToRecent10Turns(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	cat, err := catalog.NewBasicControlService(catalog.NewMemoryTelemetry())
	if err != nil {
		t.Fatal(err)
	}
	turnStore := turns.NewMemoryStore()
	taskStore := tasks.NewMemoryStore(tasks.NewCatalogValidator(cat))
	mcpToken := "vc04-hist-mcp-secret"
	mcpSrv := httptest.NewServer(mcp.NewServer(mcp.Config{
		ServiceToken: mcpToken,
		RequireMeta:  true,
		Turns:        turnStore,
		Tasks:        taskStore,
		Catalog:      cat,
	}))
	defer mcpSrv.Close()

	mockModel := newCountableAnthropicMock(func(userText string, hasToolResult bool) mockModelPlan {
		return mockModelPlan{ReplyText: "收到：" + userText}
	})
	modelSrv := httptest.NewServer(mockModel)
	defer modelSrv.Close()

	hermesClient, _ := startPinnedHermesWithProvider(t, ctx, hermesRuntimeOptions{
		MCPURL:      mcpSrv.URL,
		MCPToken:    mcpToken,
		ProviderAPI: modelSrv.URL,
		ModelName:   "mock-vehicle-model",
	})

	turnSvc := &turns.Service{
		Store:          turnStore,
		Pending:        taskStore,
		Capabilities:   cat,
		Progress:       taskStore,
		Runs:           hermesClient,
		Instructions:   "vehicle history window test",
		RetryAdmission: true,
	}

	scope := contract.Scope{UserID: "U-HIST", SessionID: "S-HIST-10", VehicleID: "VCL_HIST"}
	for i := 1; i <= 12; i++ {
		text := fmt.Sprintf("测试第%d轮对话", i)
		_, err := turnSvc.HandleVehicleTurn(ctx, contract.VehicleTurn{
			Scope:           scope,
			VoiceTurnID:     fmt.Sprintf("VT-HIST-%d", i),
			RequestID:       fmt.Sprintf("REQ-HIST-%d", i),
			FinalTranscript: contract.FinalTranscript{ProviderSessionID: "QH", InputItemID: fmt.Sprintf("IH-%d", i), Text: text},
		})
		if err != nil {
			t.Fatalf("turn %d failed: %v", i, err)
		}
	}

	// On turn 12, the model must receive at most 10 historical turns (turns 2..11) + current turn 12 = 11 user messages.
	gotUsers := mockModel.LastUserHistory()
	if len(gotUsers) != 11 {
		t.Fatalf("expected 10 historical turns + 1 current turn (11 user messages), got %d: %v", len(gotUsers), gotUsers)
	}
	if !strings.Contains(gotUsers[0], "测试第2轮对话") {
		t.Fatalf("expected oldest retained historical turn to be turn 2 (turn 1 trimmed), got first=%q all=%v", gotUsers[0], gotUsers)
	}
	if !strings.Contains(gotUsers[len(gotUsers)-1], "测试第12轮对话") {
		t.Fatalf("expected current turn to be turn 12, got last=%q", gotUsers[len(gotUsers)-1])
	}
	t.Logf("Real Hermes 72c88037 10-turn sliding window verified: turn 12 sent %d user turns (first=%q, last=%q)",
		len(gotUsers), gotUsers[0], gotUsers[len(gotUsers)-1])
}
