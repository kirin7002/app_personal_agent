package mcp

import (
	"context"
	"math"
	"time"

	"github.com/kirin7002/app_personal_agent/contract"
	"github.com/kirin7002/app_personal_agent/vehicle/scheduler"
)

type createScheduledArgs struct {
	Schedule struct {
		Type         string    `json:"type"`
		At           time.Time `json:"at,omitempty"`
		Timezone     string    `json:"timezone,omitempty"`
		DelaySeconds float64   `json:"delay_seconds,omitempty"`
	} `json:"schedule"`
	TaskText string `json:"task_text"`
	Summary  string `json:"summary,omitempty"`
}

func (s *Server) callScheduledTool(ctx context.Context, name string, meta contract.TurnMetadata, args map[string]any, now time.Time) map[string]any {
	if s.cfg.Scheduler == nil {
		return errorResult(&contract.BusinessError{Code: contract.CapabilityUnavailable, Message: "scheduled plans are unavailable"})
	}
	turn, err := s.cfg.Turns.ResolveTurn(ctx, meta, now)
	if err != nil {
		return errorResult(err)
	}
	svc := s.cfg.Scheduler
	switch name {
	case scheduler.CreateTool:
		if scheduler.IsTimerTurn(turn) {
			return errorResult(scheduler.Invalid("scheduled timer runs cannot create new timers"))
		}
		var input createScheduledArgs
		if err := decodeStrictArgs(args, &input); err != nil {
			return errorResult(err)
		}
		if math.IsNaN(input.Schedule.DelaySeconds) || math.IsInf(input.Schedule.DelaySeconds, 0) ||
			input.Schedule.DelaySeconds < 0 || math.Trunc(input.Schedule.DelaySeconds) != input.Schedule.DelaySeconds ||
			input.Schedule.DelaySeconds > float64(scheduler.MaxDelaySeconds) {
			return errorResult(scheduler.Invalid("schedule.delay_seconds must be a whole number of seconds up to 7 days"))
		}
		spec := scheduler.Spec{
			Kind: scheduler.KindPrompt,
			Schedule: scheduler.Schedule{
				Type:         input.Schedule.Type,
				At:           input.Schedule.At,
				Timezone:     input.Schedule.Timezone,
				DelaySeconds: int(input.Schedule.DelaySeconds),
			},
			TaskText: input.TaskText,
			Summary:  input.Summary,
		}
		plan, err := svc.Create(ctx, turn, spec, now, scheduler.TurnLock(s.writeRequest(turn, meta, now).TxLock))
		if err != nil {
			return errorResult(err)
		}
		return successResult(plan)
	case scheduler.ListTool:
		var input struct{}
		if err := decodeStrictArgs(args, &input); err != nil {
			return errorResult(err)
		}
		plans, err := svc.Store.List(ctx, turn.Scope)
		if err != nil {
			return errorResult(err)
		}
		return successResult(map[string]any{"plans": plans})
	default:
		var input struct {
			ID        string `json:"plan_id"`
			Operation string `json:"operation"`
		}
		if err := decodeStrictArgs(args, &input); err != nil {
			return errorResult(err)
		}
		if !scheduler.AllowsUpdate(turn.FinalTranscript.Text, input.Operation) {
			return errorResult(scheduler.Invalid("the current request does not authorize this plan change"))
		}
		plan, err := svc.Store.Update(ctx, turn, input.ID, input.Operation, now, scheduler.TurnLock(s.writeRequest(turn, meta, now).TxLock))
		if err != nil {
			return errorResult(err)
		}
		return successResult(plan)
	}
}

func scheduledToolDefinitions() []map[string]any {
	field := func(kind, description string) map[string]any {
		return map[string]any{"type": kind, "description": description}
	}
	enum := func(values ...string) map[string]any { return map[string]any{"type": "string", "enum": values} }
	object := func(properties map[string]any, required ...string) map[string]any {
		schema := map[string]any{"type": "object", "additionalProperties": false, "properties": properties}
		if len(required) > 0 {
			schema["required"] = required
		}
		return schema
	}
	createSchema := object(map[string]any{
		"schedule": object(map[string]any{
			"type":          enum("once", "daily", "weekly"),
			"delay_seconds": map[string]any{"type": "integer", "minimum": 1, "description": "Relative delay in seconds from now for one-time timers (e.g. 60 for 1 minute later). Prefer this over 'at' for relative times like '1分钟后'."},
			"at":            field("string", "First future occurrence as an RFC3339 local timestamp with offset (e.g. 2026-05-01T08:00:00+08:00). Required when delay_seconds is omitted."),
			"timezone":      field("string", "IANA timezone such as Asia/Shanghai (defaults to Asia/Shanghai)."),
		}, "type"),
		"task_text": field("string", "Self-contained Chinese task instruction to run in Hermes when due, without trigger time prefix (e.g. '提醒用户：一分钟时间到了，你的泡面可以吃了', '关闭空调', or '查询杭州实时气温，低于20摄氏度就打开空调')."),
		"summary":   field("string", "Optional short human-readable label for confirmation and listing (e.g. '泡面提醒', '关闭空调')."),
	}, "schedule", "task_text")
	return []map[string]any{
		{"name": scheduler.CreateTool, "description": "Create a generic scheduled timer, reminder, or future task (supports pure reminders, timed info/weather broadcasts, timed vehicle controls, and conditional tasks). When due, the saved task_text runs in an isolated Hermes turn.", "inputSchema": createSchema, "annotations": map[string]bool{"readOnlyHint": false}},
		{"name": scheduler.ListTool, "description": "List scheduled timers/plans and their latest execution outcomes for this user and vehicle.", "inputSchema": object(map[string]any{}), "annotations": map[string]bool{"readOnlyHint": true}},
		{"name": scheduler.UpdateTool, "description": "Pause, resume, or cancel a selected scheduled timer/plan on explicit user request.", "inputSchema": object(map[string]any{
			"plan_id": field("string", "ID obtained from the scheduled plan list."), "operation": enum("pause", "resume", "cancel"),
		}, "plan_id", "operation"), "annotations": map[string]bool{"readOnlyHint": false}},
	}
}
