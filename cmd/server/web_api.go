package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/kirin7002/app_personal_agent/contract"
	"github.com/kirin7002/app_personal_agent/vehicle/executor"
	"github.com/kirin7002/app_personal_agent/vehicle/scheduler"
	"github.com/kirin7002/app_personal_agent/vehicle/tasks"
)

//go:embed web
var embeddedWebDir embed.FS

var defaultDemoSuggestions = []string{
	"把车窗关一下",
	"打开空调调到24度",
	"左后窗关了吗",
	"儿童锁怎么用",
}

func (a *demoApp) webFS() fs.FS {
	if strings.TrimSpace(a.cfg.WebDir) != "" {
		return os.DirFS(a.cfg.WebDir)
	}
	sub, err := fs.Sub(embeddedWebDir, "web")
	if err != nil {
		return embeddedWebDir
	}
	return sub
}

func (a *demoApp) probeHermesHealth(ctx context.Context) bool {
	base := strings.TrimRight(strings.TrimSpace(a.cfg.HermesURL), "/")
	if base == "" {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, base+"/health", nil)
	if err != nil {
		return false
	}
	client := &http.Client{
		Timeout: 1500 * time.Millisecond,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

// handleAPIConfig serves GET /api/config.
func (a *demoApp) handleAPIConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "GET required", http.StatusMethodNotAllowed)
		return
	}
	if _, ok := a.authorizeRequest(r); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	profile := a.catalog.Profile(a.cfg.DemoVehicleID)
	delayEnabled, delayMinMs, delayMaxMs := a.simResponseDelayState()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"storage":                    a.storageKind,
		"catalog_mode":               a.cfg.CatalogMode,
		"catalog_version":            a.catalog.Version,
		"channel_mode":               a.channelMode,
		"hermes_url":                 a.cfg.HermesURL,
		"hermes_ready":               a.probeHermesHealth(r.Context()),
		"voice_enabled":              a.voiceEnabled,
		"tts_backend":                a.ttsBackend,
		"sim_mode":                   a.simModeLabel(),
		"sim_response_delay_enabled": delayEnabled,
		"sim_response_delay_min_ms":  delayMinMs,
		"sim_response_delay_max_ms":  delayMaxMs,
		"debug_enabled":              a.cfg.DebugEndpoints,
		"default_vehicle": map[string]any{
			"vehicle_id":     profile.VehicleID,
			"model":          profile.Model,
			"manual_version": profile.ManualVersion,
			"min_temp_c":     profile.MinTempC,
			"max_temp_c":     profile.MaxTempC,
		},
		"suggestions": defaultDemoSuggestions,
	})
}

// handleAPISimSettings serves GET/POST /api/sim/settings to toggle simulated
// vehicle asynchronous response delay (1-3s random) at runtime from the Web Demo.
func (a *demoApp) handleAPISimSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "GET or POST required", http.StatusMethodNotAllowed)
		return
	}
	if _, ok := a.authorizeRequest(r); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodPost {
		if a.simChannel == nil {
			http.Error(w, "simulated vehicle channel is not active", http.StatusConflict)
			return
		}
		var req struct {
			ResponseDelayEnabled *bool `json:"response_delay_enabled"`
		}
		dec := json.NewDecoder(io.LimitReader(r.Body, 4<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil || req.ResponseDelayEnabled == nil {
			http.Error(w, "invalid payload: response_delay_enabled boolean is required", http.StatusBadRequest)
			return
		}
		a.simChannel.SetResponseDelay(*req.ResponseDelayEnabled, executor.DefaultSimResponseDelayMin, executor.DefaultSimResponseDelayMax)
		if a.logger != nil {
			a.logger.Info("simulated vehicle response delay updated",
				"enabled", *req.ResponseDelayEnabled,
				"min_ms", executor.DefaultSimResponseDelayMin.Milliseconds(),
				"max_ms", executor.DefaultSimResponseDelayMax.Milliseconds(),
			)
		}
	}
	delayEnabled, delayMinMs, delayMaxMs := a.simResponseDelayState()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":                         true,
		"sim_available":              a.simChannel != nil,
		"sim_mode":                   a.simModeLabel(),
		"sim_response_delay_enabled": delayEnabled,
		"sim_response_delay_min_ms":  delayMinMs,
		"sim_response_delay_max_ms":  delayMaxMs,
	})
}

// handleAPICapabilities serves GET /api/capabilities?vehicle_id=...
func (a *demoApp) handleAPICapabilities(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "GET required", http.StatusMethodNotAllowed)
		return
	}
	scope, ok := a.authorizeRequest(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	vehicleID := strings.TrimSpace(r.URL.Query().Get("vehicle_id"))
	if vehicleID == "" {
		vehicleID = scope.VehicleID
	}
	if vehicleID == "" {
		vehicleID = a.cfg.DemoVehicleID
	}
	profile := a.catalog.Profile(vehicleID)
	caps := a.catalog.ListCapabilities(vehicleID)

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"vehicle_id":     profile.VehicleID,
		"model":          profile.Model,
		"manual_version": profile.ManualVersion,
		"capabilities":   caps,
	})
}

type activeCommandView struct {
	CommandID    string          `json:"command_id"`
	TaskID       string          `json:"task_id"`
	Device       string          `json:"device"`
	Tool         string          `json:"tool"`
	Params       map[string]any  `json:"params"`
	Status       contract.Status `json:"status"`
	DownstreamID string          `json:"downstream_id,omitempty"`
}

// handleAPIState serves GET /api/state?session_id=...&vehicle_id=...
func (a *demoApp) handleAPIState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "GET required", http.StatusMethodNotAllowed)
		return
	}
	scope, ok := a.authorizeRequest(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	now := time.Now().UTC()
	signals, _ := a.telemetry.ReadSignals(r.Context(), scope.VehicleID, demoSignalNames)
	pending, err := a.taskStore.ListPending(r.Context(), scope, now)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if pending == nil {
		pending = []contract.PendingCandidate{}
	}

	recentTasks, err := recentVehicleTasks(r.Context(), a.taskStore, scope, now)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	results, err := a.taskStore.ListVehicleResults(r.Context(), scope, now.Add(-contract.ResultRetention))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if results == nil {
		results = []contract.VehicleResultEvent{}
	}

	activeCommands := []activeCommandView{}
	if activeTasks, err := a.taskStore.ListTasks(r.Context(), scope, contract.ListTasksInput{
		Status: []contract.Status{contract.PendingDispatch, contract.Executing},
	}, now); err == nil {
		for _, t := range activeTasks.Tasks {
			if t.CommandID == "" {
				continue
			}
			cmd, err := a.taskStore.GetCommand(r.Context(), t.CommandID)
			if err != nil || cmd == nil {
				continue
			}
			params := cmd.Params
			if params == nil {
				params = map[string]any{}
			}
			activeCommands = append(activeCommands, activeCommandView{
				CommandID:    cmd.CommandID,
				TaskID:       cmd.TaskID,
				Device:       cmd.Device,
				Tool:         cmd.Tool,
				Params:       params,
				Status:       cmd.Status,
				DownstreamID: cmd.DownstreamID,
			})
		}
	}

	cursor, messages, processSteps := a.events.Snapshot(scope)
	scheduledPlans := []scheduler.Plan{}
	notifications := []contract.ProactiveNotification{}
	if a.scheduled != nil && a.scheduled.Store != nil {
		if list, listErr := a.scheduled.Store.List(r.Context(), scope); listErr == nil && list != nil {
			scheduledPlans = list
		}
		if list, listErr := a.scheduled.Store.ListActiveNotifications(r.Context(), scope, now); listErr == nil && list != nil {
			notifications = list
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"cursor":                  cursor,
		"scope":                   scope,
		"telemetry":               signals,
		"pending_tasks":           pending,
		"recent_tasks":            recentTasks,
		"active_commands":         activeCommands,
		"vehicle_results":         results,
		"scheduled_plans":         scheduledPlans,
		"proactive_notifications": notifications,
		"messages":                messages,
		"process_steps":           processSteps,
	})
}

// recentVehicleTasks keeps the panel's limit in user requests, not individual commands.
func recentVehicleTasks(ctx context.Context, store tasks.Store, scope contract.Scope, now time.Time) ([]contract.TaskResult, error) {
	const limit = 6
	recent := make([]contract.TaskResult, 0, limit)
	seen := make(map[string]bool)
	input := contract.ListTasksInput{Status: []contract.Status{
		contract.PendingReply, contract.PendingDispatch, contract.Executing, contract.Completed,
		contract.Expired, contract.Failed, contract.ResultUnknown,
	}}
	for {
		page, err := store.ListTasks(ctx, scope, input, now)
		if err != nil {
			return nil, err
		}
		for _, task := range page.Tasks {
			if seen[task.TaskID] {
				continue
			}
			batch, err := recentTaskBatch(ctx, store, scope, task)
			if err != nil {
				return nil, err
			}
			if len(batch) == 0 {
				recent = append(recent, task)
				seen[task.TaskID] = true
			} else {
				recent = append(recent, contract.TaskResult{
					TaskID: batch[0].TaskID, CreatedAt: batch[0].CreatedAt,
					Status: recentBatchStatus(batch), Commands: batch,
				})
				for _, action := range batch {
					seen[action.TaskID] = true
				}
			}
			if len(recent) == limit {
				return recent, nil
			}
		}
		if page.NextCursor == "" {
			return recent, nil
		}
		input.Cursor = page.NextCursor
	}
}

func recentTaskBatch(ctx context.Context, store tasks.Store, scope contract.Scope, task contract.TaskResult) ([]contract.TaskResult, error) {
	if task.CommandID == "" {
		return nil, nil
	}
	command, err := store.GetCommand(ctx, task.CommandID)
	if err != nil {
		return nil, err
	}
	if command.Scope != scope || command.TaskID != task.TaskID {
		return nil, fmt.Errorf("task %s has an unrelated vehicle command", task.TaskID)
	}
	progress, err := store.ReadTurnProgress(ctx, scope, command.RequestID)
	if errors.Is(err, contract.ErrTurnHasNoWrite) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(progress.BatchTaskIDs) < 2 || !slices.Contains(progress.BatchTaskIDs, task.TaskID) {
		return nil, nil
	}
	batch := make([]contract.TaskResult, 0, len(progress.BatchTaskIDs))
	for _, taskID := range progress.BatchTaskIDs {
		member, err := store.GetTask(ctx, scope, taskID)
		if err != nil {
			return nil, err
		}
		batch = append(batch, contract.TaskResult{
			TaskID: member.TaskID, CommandID: member.CommandID,
			Status: member.Status, Operation: &member.Operation, CreatedAt: &member.CreatedAt,
		})
	}
	return batch, nil
}

func recentBatchStatus(batch []contract.TaskResult) contract.Status {
	counts := make(map[contract.Status]int)
	for _, action := range batch {
		counts[action.Status]++
	}
	switch {
	case counts[contract.Completed] == len(batch):
		return contract.Completed
	case counts[contract.PendingDispatch] == len(batch):
		return contract.PendingDispatch
	case counts[contract.Executing]+counts[contract.PendingDispatch] > 0:
		return contract.Executing
	case counts[contract.Completed] > 0:
		return contract.Status("partially_completed")
	case counts[contract.ResultUnknown] > 0:
		return contract.ResultUnknown
	default:
		return contract.Failed
	}
}

// handleStatic serves GET / and GET /static/* from either -web-dir or embedded web/.
func (a *demoApp) handleStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	reqPath := path.Clean("/" + r.URL.Path)
	// Never fall through API/voice/debug prefixes to static files.
	if strings.HasPrefix(reqPath, "/api/") || strings.HasPrefix(reqPath, "/voice/") || strings.HasPrefix(reqPath, "/debug/") {
		http.NotFound(w, r)
		return
	}

	var relPath string
	switch {
	case reqPath == "/":
		relPath = "index.html"
	case strings.HasPrefix(reqPath, "/static/"):
		relPath = strings.TrimPrefix(reqPath, "/static/")
	default:
		relPath = strings.TrimPrefix(reqPath, "/")
	}

	if relPath == "" || relPath == ".gitkeep" || strings.HasPrefix(relPath, ".") || strings.Contains(relPath, "/.") {
		http.NotFound(w, r)
		return
	}

	wfs := a.webFS()
	info, err := fs.Stat(wfs, relPath)
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Cache-Control", "no-cache")
	http.ServeFileFS(w, r, wfs, relPath)
}
