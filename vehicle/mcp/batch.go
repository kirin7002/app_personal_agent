package mcp

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/kirin7002/app_personal_agent/contract"
	"github.com/kirin7002/app_personal_agent/vehicle/catalog"
	"github.com/kirin7002/app_personal_agent/vehicle/scheduler"
	"github.com/kirin7002/app_personal_agent/vehicle/tasks"
)

func batchCoverageError() *contract.BusinessError {
	return &contract.BusinessError{
		Code:    contract.ClarificationRequired,
		Message: "本轮有多个明确车控动作，请一次提交所有独立动作，或请用户确认要执行的动作",
	}
}

func (s *Server) matchedActionClauses(ctx context.Context, turn contract.TurnContext) map[contract.Operation]string {
	clauses := catalog.RecallClauses(turn.FinalTranscript.Text)
	if len(clauses) < 2 {
		return nil
	}
	matched := make(map[contract.Operation]string, len(clauses))
	for _, clause := range clauses {
		if isReadOnlyQuery(clause) || clauseHasNegation(clause) || hasGlobalCancel(clause) {
			continue
		}
		candidates, _, err := s.cfg.Catalog.FindCapabilitiesWithTrace(ctx, turn.Scope, clause)
		if err != nil || len(candidates) != 1 || candidates[0].MCPTool != contract.DispatchVehicleCommand {
			continue
		}
		op := candidates[0].Operation
		spec, _, err := s.cfg.Catalog.LookupOperation(turn.Scope.VehicleID, op)
		if err == nil && hasExplicitActionForSpec(spec, clause) {
			matched[op] = strings.TrimSpace(matched[op] + " " + clause)
		}
	}
	return matched
}

func (s *Server) callBatchTool(ctx context.Context, meta contract.TurnMetadata, args map[string]any, now time.Time) map[string]any {
	var input contract.DispatchBatchInput
	if err := decodeStrictArgs(args, &input); err != nil {
		return errorResult(err)
	}
	turn, err := s.cfg.Turns.ResolveTurn(ctx, meta, now)
	if err != nil {
		return errorResult(err)
	}
	fingerprint := tasks.BatchFingerprint(input.Commands)
	_, progressErr := s.cfg.Tasks.ReadTurnProgress(ctx, turn.Scope, turn.RequestID)
	newWrite := errors.Is(progressErr, contract.ErrTurnHasNoWrite)
	if progressErr != nil && !newWrite {
		return errorResult(progressErr)
	}
	if newWrite {
		if len(input.Commands) < 2 {
			return errorResult(batchCoverageError())
		}
		guardTurn := turn
		if scheduler.IsTimerTurn(turn) {
			guardTurn = scheduler.ActionClauseTurn(turn)
		}
		raw := guardTurn.FinalTranscript.Text
		if hasGlobalCancel(raw) {
			return errorResult(batchCoverageError())
		}
		if containsAny(raw, []string{"之后再", "以后再", "完成后", "成功后"}) ||
			(strings.Contains(raw, "先") && containsAny(raw, []string{"再", "然后"})) ||
			(strings.Contains(raw, "等") && strings.Contains(raw, "再")) {
			return errorResult(&contract.BusinessError{Code: contract.ClarificationRequired, Message: "这组动作有先后要求，请逐项提交"})
		}
		clauses := s.matchedActionClauses(ctx, guardTurn)
		submitted := make(map[contract.Operation]bool, len(input.Commands))
		for i, command := range input.Commands {
			spec, _, err := s.cfg.Catalog.LookupOperation(turn.Scope.VehicleID, command.Operation)
			if err != nil {
				return errorResult(err)
			}
			if spec.MCPTool != contract.DispatchVehicleCommand || command.TaskID != "" {
				return errorResult(&contract.BusinessError{Code: contract.InvalidArgument, Message: "批量车控只接受新的控制指令"})
			}
			completed, err := s.cfg.Catalog.CompleteServerFields(ctx, turn.Scope, command.Operation, command.Params, now)
			if err != nil {
				return errorResult(err)
			}
			command.Params = completed.Params
			validationTurn := guardTurn
			if clause := clauses[command.Operation]; clause != "" {
				// Preserve the existing negative-intent check on the full utterance.
				if _, err := evaluateNegation(raw, spec); err != nil {
					return errorResult(err)
				}
				validationTurn.FinalTranscript.Text = clause
			}
			if err := evaluateWriteIntentWithCompleted(ctx, s.cfg.Catalog, s.cfg.Tasks, validationTurn, command, true, completed.CompletedFields); err != nil {
				return errorResult(err)
			}
			submitted[command.Operation] = true
			input.Commands[i] = command
		}
		for op := range clauses {
			if !submitted[op] {
				return errorResult(batchCoverageError())
			}
		}
	}
	result, err := s.cfg.Tasks.DispatchBatch(ctx, tasks.BatchWriteRequest{
		TaskWriteRequest: s.writeRequest(turn, meta, now),
		Commands:         input.Commands,
		Fingerprint:      fingerprint,
	})
	if err != nil {
		return errorResult(err)
	}
	if newWrite && s.cfg.OnCommandEnqueued != nil {
		for _, item := range result.Commands {
			s.cfg.OnCommandEnqueued(item.CommandID)
		}
	}
	return successResultWithMeta(result, map[string]any{MetaShortCircuitKey: true})
}
