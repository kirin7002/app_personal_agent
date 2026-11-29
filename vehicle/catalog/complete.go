package catalog

import (
	"context"
	"strings"
	"time"

	"github.com/kirin7002/app_personal_agent/contract"
)

// ServerCompletion records fields deterministically filled by Go on the server side
// using trusted vehicle telemetry and verified business rules.
type ServerCompletion struct {
	Params          map[string]any
	CompletedFields map[string]string // field name -> reason ("telemetry" | "business_rule" | "fixed_enum")
}

// CompleteServerFields clones params and fills verified server-side required fields
// (such as ac_ctrl.power when adjusting wind/temperature/mode/sub-features, or
// charger_unlock_ctrl's single-value operate field) without modifying user-supplied fields.
func (s *Service) CompleteServerFields(
	ctx context.Context,
	scope contract.Scope,
	op contract.Operation,
	params map[string]any,
	now time.Time,
) (ServerCompletion, error) {
	cloned := make(map[string]any, len(params)+1)
	for k, v := range params {
		cloned[k] = v
	}
	res := ServerCompletion{
		Params:          cloned,
		CompletedFields: make(map[string]string),
	}
	if !scope.Valid() {
		return res, nil
	}
	spec, _, err := s.LookupOperation(scope.VehicleID, op)
	if err != nil {
		// Leave unknown/disabled operations untouched so downstream validation returns
		// the canonical CAPABILITY_UNAVAILABLE error.
		return res, nil
	}

	toolName := spec.DownstreamTool
	if toolName == "" {
		toolName = spec.Operation.Tool
	}

	switch toolName {
	case "ac_ctrl":
		s.completeACPower(ctx, scope.VehicleID, spec, &res, now)
	case "charger_unlock_ctrl":
		if isEmptyParam(res.Params["operate"]) {
			res.Params["operate"] = "unlock"
			res.CompletedFields["operate"] = "fixed_enum"
		}
	}
	return res, nil
}

func (s *Service) completeACPower(
	ctx context.Context,
	vehicleID string,
	spec OperationSpec,
	res *ServerCompletion,
	now time.Time,
) {
	hasRequiredPower := false
	for _, f := range spec.Fields {
		if f.Name == "power" && f.Required {
			hasRequiredPower = true
			break
		}
	}
	if !hasRequiredPower || !isEmptyParam(res.Params["power"]) {
		return
	}

	hasActiveAdjust := false
	hasSubfeatureOffOnly := false

	for _, key := range []string{"temperature", "temperature_tune", "wind_level", "wind_level_tune", "mode", "operate", "circle"} {
		if !isEmptyParam(res.Params[key]) {
			hasActiveAdjust = true
			break
		}
	}
	if ws := strings.TrimSpace(stringParam(res.Params["windshield_switch"])); ws != "" {
		switch strings.ToLower(ws) {
		case "on":
			hasActiveAdjust = true
		case "off":
			hasSubfeatureOffOnly = true
		}
	}
	if pm := strings.TrimSpace(stringParam(res.Params["premode"])); pm != "" {
		switch pm {
		case "1", "2", "3", "4":
			hasActiveAdjust = true
		case "5", "6", "7", "8":
			hasSubfeatureOffOnly = true
		}
	}

	if !hasActiveAdjust && !hasSubfeatureOffOnly {
		// User provided no AC adjustment or sub-feature parameter; do not invent power.
		return
	}

	freshPower, hasFreshPower := s.readFreshACPower(ctx, vehicleID, now)
	if hasActiveAdjust {
		// Active AC adjustments (wind level, temperature, mode, circle, defrost-on, etc.)
		// require AC power to be "on". Confirm from fresh telemetry when available,
		// otherwise apply the verified business rule.
		res.Params["power"] = "on"
		if hasFreshPower && freshPower == "on" {
			res.CompletedFields["power"] = "telemetry"
		} else {
			res.CompletedFields["power"] = "business_rule"
		}
		return
	}

	// Disable-only sub-features (e.g., windshield_switch="off" or premode="5".."8"):
	// preserve the actual trusted AC power state when telemetry is fresh so we never
	// accidentally power AC on or shut AC down. If telemetry is unavailable/stale,
	// leave power unset so validation refuses to guess.
	if hasFreshPower && (freshPower == "on" || freshPower == "off") {
		res.Params["power"] = freshPower
		res.CompletedFields["power"] = "telemetry"
	}
}

func (s *Service) readFreshACPower(ctx context.Context, vehicleID string, now time.Time) (string, bool) {
	if s.telemetry == nil {
		return "", false
	}
	signals, err := s.readClassifiedSignals(ctx, vehicleID, []string{"hvac.power"}, now)
	if err != nil || len(signals) == 0 {
		return "", false
	}
	sig := signals[0]
	if sig.Availability != AvailabilityFresh {
		return "", false
	}
	val := strings.ToLower(strings.TrimSpace(stringParam(sig.Value)))
	if val == "on" || val == "off" {
		return val, true
	}
	return "", false
}

func isEmptyParam(v any) bool {
	if v == nil {
		return true
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s) == ""
	}
	return false
}

func stringParam(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}
