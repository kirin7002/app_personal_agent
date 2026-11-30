package executor

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/kirin7002/app_personal_agent/contract"
	"github.com/kirin7002/app_personal_agent/vehicle/catalog"
)

type SimMode string

const (
	SimAutoComplete       SimMode = "auto_complete"
	SimAcceptedOnly       SimMode = "accepted_only"
	SimRetryableOnce      SimMode = "retryable_once"
	SimRejected           SimMode = "rejected"
	SimUncertainExecuted  SimMode = "uncertain_executed"
	SimUncertainDropped   SimMode = "uncertain_dropped"
)

const (
	DefaultSimResponseDelayMin = 1 * time.Second
	DefaultSimResponseDelayMax = 3 * time.Second
)

// SimulatedChannel is a deterministic vehicle channel supporting window/HVAC
// actuation, telemetry updates, optional asynchronous response delay, and fault
// injection for H05/H07/Demo verification.
type SimulatedChannel struct {
	Caps                  ChannelCapabilities
	Mode                  SimMode
	Telemetry             *catalog.MemoryTelemetry
	UpdateTelemetryOnSend bool
	Now                   func() time.Time
	// OnAsyncReceipt is invoked when a delayed simulated command finishes
	// actuation asynchronously (e.g. 1-3s random response delay toggle enabled).
	OnAsyncReceipt func(VehicleReceipt)

	mu                   sync.Mutex
	sentCounts           map[string]int
	downstreamByID       map[string]string
	statusByCmd          map[string]VehicleReceipt
	failOnceDone         map[string]bool
	seq                  int
	responseDelayEnabled bool
	responseDelayMin     time.Duration
	responseDelayMax     time.Duration
	delaySampler         func(min, max time.Duration) time.Duration
	closed               bool
	pendingTimers        map[*time.Timer]struct{}
}

func NewSimulatedChannel(tel *catalog.MemoryTelemetry) *SimulatedChannel {
	return &SimulatedChannel{
		Caps: ChannelCapabilities{
			SupportsIdempotency:      true,
			SupportsStatusQuery:      true,
			SupportsTelemetryConfirm: true,
			RetryWindow:              2 * time.Minute,
			ConfirmTimeout:           30 * time.Second,
			ReconcileWindow:          5 * time.Minute,
		},
		Mode:                  SimAutoComplete,
		Telemetry:             tel,
		UpdateTelemetryOnSend: true,
		sentCounts:            make(map[string]int),
		downstreamByID:        make(map[string]string),
		statusByCmd:           make(map[string]VehicleReceipt),
		failOnceDone:          make(map[string]bool),
		responseDelayMin:      DefaultSimResponseDelayMin,
		responseDelayMax:      DefaultSimResponseDelayMax,
		pendingTimers:         make(map[*time.Timer]struct{}),
	}
}

// SetResponseDelay configures whether simulated auto-complete responses arrive
// asynchronously after a random delay in [minDelay, maxDelay].
func (s *SimulatedChannel) SetResponseDelay(enabled bool, minDelay, maxDelay time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if minDelay <= 0 && maxDelay <= 0 {
		minDelay = DefaultSimResponseDelayMin
		maxDelay = DefaultSimResponseDelayMax
	}
	if minDelay < 0 {
		minDelay = 0
	}
	if maxDelay < minDelay {
		maxDelay = minDelay
	}
	s.responseDelayEnabled = enabled
	s.responseDelayMin = minDelay
	s.responseDelayMax = maxDelay
}

// ResponseDelayConfig reports the active simulated vehicle response delay settings.
func (s *SimulatedChannel) ResponseDelayConfig() (enabled bool, minDelay, maxDelay time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	minDelay, maxDelay = s.responseDelayMin, s.responseDelayMax
	if minDelay <= 0 && maxDelay <= 0 {
		minDelay, maxDelay = DefaultSimResponseDelayMin, DefaultSimResponseDelayMax
	}
	return s.responseDelayEnabled, minDelay, maxDelay
}

// Close cancels any in-flight simulated response timers cleanly.
func (s *SimulatedChannel) Close() {
	s.mu.Lock()
	s.closed = true
	timers := make([]*time.Timer, 0, len(s.pendingTimers))
	for t := range s.pendingTimers {
		timers = append(timers, t)
	}
	clear(s.pendingTimers)
	s.mu.Unlock()
	for _, t := range timers {
		t.Stop()
	}
}

func (s *SimulatedChannel) sampleResponseDelayLocked() time.Duration {
	minDelay, maxDelay := s.responseDelayMin, s.responseDelayMax
	if minDelay <= 0 && maxDelay <= 0 {
		minDelay, maxDelay = DefaultSimResponseDelayMin, DefaultSimResponseDelayMax
	}
	if maxDelay < minDelay {
		maxDelay = minDelay
	}
	if s.delaySampler != nil {
		return s.delaySampler(minDelay, maxDelay)
	}
	if maxDelay == minDelay {
		return minDelay
	}
	span := int64(maxDelay - minDelay)
	return minDelay + time.Duration(rand.Int64N(span+1))
}

func (s *SimulatedChannel) scheduleDelayedCompletionLocked(cmd contract.VehicleCommand, downstreamID string, delay time.Duration) {
	if s.closed {
		return
	}
	if s.pendingTimers == nil {
		s.pendingTimers = make(map[*time.Timer]struct{})
	}
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		s.mu.Lock()
		delete(s.pendingTimers, timer)
		if s.closed {
			s.mu.Unlock()
			return
		}
		if existing, ok := s.statusByCmd[cmd.CommandID]; ok && existing.Status != ReceiptAccepted {
			s.mu.Unlock()
			return
		}
		doneAt := s.now()
		s.applyTelemetryLocked(cmd, doneAt)
		rec := VehicleReceipt{
			CommandID:    cmd.CommandID,
			DownstreamID: downstreamID,
			Status:       ReceiptCompleted,
			OccurredAt:   doneAt,
		}
		s.statusByCmd[cmd.CommandID] = rec
		cb := s.OnAsyncReceipt
		s.mu.Unlock()
		if cb != nil {
			cb(rec)
		}
	})
	s.pendingTimers[timer] = struct{}{}
}

func (s *SimulatedChannel) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *SimulatedChannel) Capabilities() ChannelCapabilities {
	return s.Caps
}

func (s *SimulatedChannel) SendCount(commandID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sentCounts[commandID]
}

func (s *SimulatedChannel) SendCommand(_ context.Context, cmd contract.VehicleCommand) (SendResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.sentCounts[cmd.CommandID]++
	now := s.now()

	downstreamID, ok := s.downstreamByID[cmd.CommandID]
	if !ok {
		s.seq++
		downstreamID = fmt.Sprintf("VEH-%04d", s.seq)
		s.downstreamByID[cmd.CommandID] = downstreamID
	}

	switch s.Mode {
	case SimRejected:
		s.statusByCmd[cmd.CommandID] = VehicleReceipt{
			CommandID: cmd.CommandID, DownstreamID: downstreamID,
			Status: ReceiptFailed, Reason: "vehicle rejected command", OccurredAt: now,
		}
		return SendResponse{Kind: OutcomeRejected, DownstreamID: downstreamID, Reason: "vehicle rejected command"}, nil

	case SimRetryableOnce:
		if !s.failOnceDone[cmd.CommandID] {
			s.failOnceDone[cmd.CommandID] = true
			return SendResponse{Kind: OutcomeRetryableError, DownstreamID: downstreamID, Reason: "transient gateway timeout"}, nil
		}
		if s.responseDelayEnabled {
			s.statusByCmd[cmd.CommandID] = VehicleReceipt{
				CommandID: cmd.CommandID, DownstreamID: downstreamID,
				Status: ReceiptAccepted, OccurredAt: now,
			}
			s.scheduleDelayedCompletionLocked(cmd, downstreamID, s.sampleResponseDelayLocked())
			return SendResponse{Kind: OutcomeAccepted, DownstreamID: downstreamID}, nil
		}
		s.applyTelemetryLocked(cmd, now)
		s.statusByCmd[cmd.CommandID] = VehicleReceipt{
			CommandID: cmd.CommandID, DownstreamID: downstreamID,
			Status: ReceiptCompleted, OccurredAt: now,
		}
		return SendResponse{Kind: OutcomeCompleted, DownstreamID: downstreamID}, nil

	case SimAcceptedOnly:
		s.statusByCmd[cmd.CommandID] = VehicleReceipt{
			CommandID: cmd.CommandID, DownstreamID: downstreamID,
			Status: ReceiptAccepted, OccurredAt: now,
		}
		return SendResponse{Kind: OutcomeAccepted, DownstreamID: downstreamID}, nil

	case SimUncertainExecuted:
		// Downstream actually executed the command, but the network response timed out.
		s.applyTelemetryLocked(cmd, now)
		s.statusByCmd[cmd.CommandID] = VehicleReceipt{
			CommandID: cmd.CommandID, DownstreamID: downstreamID,
			Status: ReceiptCompleted, OccurredAt: now,
		}
		return SendResponse{Kind: OutcomeUncertain, DownstreamID: downstreamID, Reason: "ambiguous transport timeout"}, nil

	case SimUncertainDropped:
		// Downstream never produced a terminal status.
		return SendResponse{Kind: OutcomeUncertain, DownstreamID: downstreamID, Reason: "ambiguous transport timeout"}, nil

	default: // SimAutoComplete
		if s.responseDelayEnabled {
			s.statusByCmd[cmd.CommandID] = VehicleReceipt{
				CommandID: cmd.CommandID, DownstreamID: downstreamID,
				Status: ReceiptAccepted, OccurredAt: now,
			}
			s.scheduleDelayedCompletionLocked(cmd, downstreamID, s.sampleResponseDelayLocked())
			return SendResponse{Kind: OutcomeAccepted, DownstreamID: downstreamID}, nil
		}
		s.applyTelemetryLocked(cmd, now)
		s.statusByCmd[cmd.CommandID] = VehicleReceipt{
			CommandID: cmd.CommandID, DownstreamID: downstreamID,
			Status: ReceiptCompleted, OccurredAt: now,
		}
		return SendResponse{Kind: OutcomeCompleted, DownstreamID: downstreamID}, nil
	}
}

func (s *SimulatedChannel) QueryCommand(_ context.Context, commandID, downstreamID string) (VehicleReceipt, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec, ok := s.statusByCmd[commandID]; ok {
		return rec, true, nil
	}
	if downstreamID != "" {
		for _, rec := range s.statusByCmd {
			if rec.DownstreamID == downstreamID {
				return rec, true, nil
			}
		}
	}
	return VehicleReceipt{}, false, nil
}

// RecordManualReceipt updates the simulated channel's tracked receipt status so
// any pending delayed timer does not overwrite a manually injected debug outcome.
func (s *SimulatedChannel) RecordManualReceipt(commandID string, status ReceiptStatus, reason string, occurredAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.statusByCmd[commandID]
	rec.CommandID = commandID
	rec.Status = status
	rec.Reason = reason
	rec.OccurredAt = occurredAt
	s.statusByCmd[commandID] = rec
}

// ApplyTelemetry simulates the vehicle finishing actuation and reporting fresh telemetry.
func (s *SimulatedChannel) ApplyTelemetry(cmd contract.VehicleCommand, sampledAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applyTelemetryLocked(cmd, sampledAt)
}

func (s *SimulatedChannel) applyTelemetryLocked(cmd contract.VehicleCommand, sampledAt time.Time) {
	if !s.UpdateTelemetryOnSend || s.Telemetry == nil {
		return
	}
	switch cmd.Operation {
	case contract.Operation{Device: "window", Tool: "close"}:
		if pos, ok := cmd.Params["position"].(string); ok && pos != "" {
			s.Telemetry.Set(cmd.Scope.VehicleID, "window."+pos, "closed", sampledAt)
		}
	case contract.Operation{Device: "window", Tool: "open"}:
		if pos, ok := cmd.Params["position"].(string); ok && pos != "" {
			s.Telemetry.Set(cmd.Scope.VehicleID, "window."+pos, "open", sampledAt)
		}
	case contract.Operation{Device: "hvac", Tool: "set_power"}, contract.Operation{Device: "hvac", Tool: "set_climate"}:
		if power, ok := cmd.Params["power"].(string); ok && power != "" {
			s.Telemetry.Set(cmd.Scope.VehicleID, "hvac.power", power, sampledAt)
		}
		if temp, ok := cmd.Params["temperature_c"]; ok && temp != nil {
			s.Telemetry.Set(cmd.Scope.VehicleID, "hvac.temperature_c", temp, sampledAt)
		}
	case contract.Operation{Device: "hvac", Tool: "set_temperature"}:
		s.Telemetry.Set(cmd.Scope.VehicleID, "hvac.power", "on", sampledAt)
		if temp, ok := cmd.Params["temperature_c"]; ok && temp != nil {
			s.Telemetry.Set(cmd.Scope.VehicleID, "hvac.temperature_c", temp, sampledAt)
		}
	case contract.Operation{Device: "hvac", Tool: "ac_ctrl"}:
		if power, ok := cmd.Params["power"].(string); ok && power != "" {
			s.Telemetry.Set(cmd.Scope.VehicleID, "hvac.power", power, sampledAt)
		}
		if temp, ok := cmd.Params["temperature"]; ok && temp != nil {
			s.Telemetry.Set(cmd.Scope.VehicleID, "hvac.temperature_c", temp, sampledAt)
		}
		if wind, ok := cmd.Params["wind_level"]; ok && wind != nil {
			s.Telemetry.Set(cmd.Scope.VehicleID, "hvac.wind_level", wind, sampledAt)
		}
	case contract.Operation{Device: "window", Tool: "car_window_ctrl"}:
		if pct, ok := cmd.Params["open_pct"].(string); ok && pct != "" {
			s.Telemetry.Set(cmd.Scope.VehicleID, "window.open_pct", pct, sampledAt)
			winState := "open"
			if pct == "0" {
				winState = "closed"
			}
			for _, pos := range catalog.WindowPositions {
				s.Telemetry.Set(cmd.Scope.VehicleID, "window."+pos, winState, sampledAt)
			}
		}
	case contract.Operation{Device: "lock", Tool: "car_lock_ctrl"}:
		if op, ok := cmd.Params["operate"].(string); ok && op != "" {
			s.Telemetry.Set(cmd.Scope.VehicleID, "lock.state", op, sampledAt)
		}
	case contract.Operation{Device: "sunroof", Tool: "sunroof_ctrl"}:
		if op, ok := cmd.Params["operate"].(string); ok && op != "" {
			s.Telemetry.Set(cmd.Scope.VehicleID, "sunroof.state", op, sampledAt)
		}
	case contract.Operation{Device: "sunshade", Tool: "sunshade_ctrl"}:
		if op, ok := cmd.Params["operate"].(string); ok && op != "" {
			s.Telemetry.Set(cmd.Scope.VehicleID, "sunshade.state", op, sampledAt)
		}
	case contract.Operation{Device: "trunk", Tool: "trunk_ctrl"}:
		if op, ok := cmd.Params["operate"].(string); ok && op != "" {
			s.Telemetry.Set(cmd.Scope.VehicleID, "trunk.state", op, sampledAt)
		}
	case contract.Operation{Device: "trunk", Tool: "front_trunk_ctrl"}:
		if op, ok := cmd.Params["operate"].(string); ok && op != "" {
			s.Telemetry.Set(cmd.Scope.VehicleID, "front_trunk.state", op, sampledAt)
		}
	case contract.Operation{Device: "battery", Tool: "bat_heat_ctrl"}:
		if op, ok := cmd.Params["operate"].(string); ok && op != "" {
			s.Telemetry.Set(cmd.Scope.VehicleID, "battery.heat", op, sampledAt)
		}
	case contract.Operation{Device: "charging", Tool: "charge_start_stop_ctrl"}:
		if op, ok := cmd.Params["operate"].(string); ok && op != "" {
			s.Telemetry.Set(cmd.Scope.VehicleID, "charging.state", op, sampledAt)
		}
	case contract.Operation{Device: "charging", Tool: "healthy_charge_ctrl"}:
		if op, ok := cmd.Params["operate"].(string); ok && op != "" {
			s.Telemetry.Set(cmd.Scope.VehicleID, "charging.healthy", op, sampledAt)
		}
	case contract.Operation{Device: "steering_wheel", Tool: "steer_wheel_heat_ctrl"}:
		if p, ok := cmd.Params["power"].(string); ok && p != "" {
			s.Telemetry.Set(cmd.Scope.VehicleID, "steering_wheel.heat", p, sampledAt)
		}
	case contract.Operation{Device: "mirror", Tool: "mirror_heat_ctrl"}:
		if p, ok := cmd.Params["power"].(string); ok && p != "" {
			s.Telemetry.Set(cmd.Scope.VehicleID, "mirror.heat", p, sampledAt)
		}
	}
}
