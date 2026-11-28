package catalog

import (
	"encoding/json"
	"fmt"

	"github.com/kirin7002/app_personal_agent/contract"
)

// BasicControlTools lists the tools registered by the business remote-control agent.
func BasicControlTools() []string {
	return []string{
		"ac_ctrl", "seat_heat_ctrl", "seat_vent_ctrl", "row23_mode_ctrl", "car_lock_ctrl",
		"car_window_ctrl", "sliding_door_ctrl", "front_trunk_ctrl", "trunk_ctrl",
		"sunroof_ctrl", "sunshade_ctrl", "steer_wheel_heat_ctrl", "mirror_heat_ctrl",
		"bat_heat_ctrl", "charge_start_stop_ctrl", "charger_unlock_ctrl", "healthy_charge_ctrl",
		"horn_honk_ctrl", "navi_ctrl",
	}
}

// NewBasicControlService loads only the basic control tools from the business catalog.
func NewBasicControlService(telemetry TelemetryProvider) (*Service, error) {
	bundle, _, err := ParseCatalogJSON(businessMCPCatalogJSON)
	if err != nil {
		return nil, err
	}
	byName := make(map[string]OperationConfig, len(bundle.Operations))
	for _, op := range bundle.Operations {
		byName[op.Tool] = op
	}
	basic := CatalogBundle{Version: bundle.Version + "-basic"}
	for _, name := range BasicControlTools() {
		op, ok := byName[name]
		if !ok || op.MCPTool != contract.DispatchVehicleCommand || op.DownstreamTool != name {
			return nil, fmt.Errorf("invalid basic control tool %q", name)
		}
		basic.Operations = append(basic.Operations, op)
	}
	raw, err := json.Marshal(basic)
	if err != nil {
		return nil, err
	}
	s := NewService(telemetry)
	if err := s.LoadCatalogJSON(raw); err != nil {
		return nil, err
	}
	return s, nil
}
