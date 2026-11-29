package mcp

import (
	"context"
	"strings"
	"time"

	"github.com/kirin7002/app_personal_agent/contract"
	"github.com/kirin7002/app_personal_agent/vehicle/scheduler"
)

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
		var spec scheduler.Spec
		if err := decodeStrictArgs(args, &spec); err != nil {
			return errorResult(err)
		}
		condition, _ := args["condition"].(map[string]any)
		if condition["value"] == nil {
			return errorResult(scheduler.Invalid("temperature threshold is required"))
		}
		operation, _, err := s.cfg.Catalog.LookupOperation(turn.Scope.VehicleID, spec.Action.Operation)
		if err != nil {
			return errorResult(err)
		}
		if operation.Guard != nil && operation.Guard.SensitiveConfirm {
			return errorResult(scheduler.Invalid("this action requires interactive confirmation and cannot be scheduled"))
		}
		actionTurn := turn
		text := strings.TrimSpace(turn.FinalTranscript.Text)
		// The condition is not an action parameter. Reuse the vehicle intent guard
		// for the explicit consequence of the condition.
		for _, marker := range []string{"那么", "就", "则"} {
			if _, action, ok := strings.Cut(text, marker); ok {
				text = action
				break
			}
		}
		actionTurn.FinalTranscript.Text = text
		if err := evaluateWriteIntent(ctx, s.cfg.Catalog, s.cfg.Tasks, actionTurn, contract.TaskMutation{
			Operation: spec.Action.Operation, Params: spec.Action.Params,
		}, true); err != nil {
			return errorResult(err)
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
			"type":     enum("once", "daily", "weekly"),
			"at":       field("string", "First future occurrence as an RFC3339 local timestamp with offset."),
			"timezone": field("string", "IANA timezone such as Asia/Shanghai."),
		}, "type", "at", "timezone"),
		"condition": object(map[string]any{
			"metric":   enum("outdoor_temperature_c"),
			"city":     field("string", "City named by the user."),
			"operator": enum("lt"),
			"value":    field("number", "Outdoor temperature threshold in Celsius."),
		}, "metric", "city", "operator", "value"),
		"action": object(map[string]any{
			"device": field("string", "Vehicle device from the capability catalog."),
			"tool":   field("string", "Vehicle action from the capability catalog."),
			"params": field("object", "Parameters for the catalog action."),
		}, "device", "tool", "params"),
	}, "schedule", "condition", "action")
	return []map[string]any{
		{"name": scheduler.CreateTool, "description": "Save a user-requested conditional vehicle action to run in the future.", "inputSchema": createSchema, "annotations": map[string]bool{"readOnlyHint": false}},
		{"name": scheduler.ListTool, "description": "List scheduled plans and their latest outcomes for this user and vehicle.", "inputSchema": object(map[string]any{}), "annotations": map[string]bool{"readOnlyHint": true}},
		{"name": scheduler.UpdateTool, "description": "Pause, resume, or cancel a selected scheduled plan on explicit user request.", "inputSchema": object(map[string]any{
			"plan_id": field("string", "ID obtained from the scheduled plan list."), "operation": enum("pause", "resume", "cancel"),
		}, "plan_id", "operation"), "annotations": map[string]bool{"readOnlyHint": false}},
	}
}
