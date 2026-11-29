// Package scheduler owns durable vehicle plans and their individual executions.
package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"
	"time"
	_ "time/tzdata"
	"unicode"
	"unicode/utf8"

	"github.com/kirin7002/app_personal_agent/contract"
)

const (
	CreateTool = "create_scheduled_plan"
	ListTool   = "list_scheduled_plans"
	UpdateTool = "update_scheduled_plan"

	Active    = "active"
	Paused    = "paused"
	Cancelled = "cancelled"
	Finished  = "finished"

	Running           = "running"
	Missed            = "missed"
	ConditionNotMet   = "condition_not_met"
	ConditionUnknown  = "condition_unknown"
	VehicleOffline    = "vehicle_offline"
	ActionUnavailable = "action_unavailable"
	Enqueued          = "enqueued"

	GracePeriod = time.Minute
	leasePeriod = 45 * time.Second
)

var errLease = errors.New("scheduled execution lost its lease or plan authorization")

type Schedule struct {
	Type     string    `json:"type"`
	At       time.Time `json:"at"`
	Timezone string    `json:"timezone"`
}

type Condition struct {
	Metric   string  `json:"metric"`
	City     string  `json:"city"`
	Operator string  `json:"operator"`
	Value    float64 `json:"value"`
}

type Action struct {
	contract.Operation
	Params map[string]any `json:"params"`
}

type Spec struct {
	Schedule  Schedule  `json:"schedule"`
	Condition Condition `json:"condition"`
	Action    Action    `json:"action"`
}

type Plan struct {
	ID string `json:"plan_id"`
	Spec
	Status   string         `json:"status"`
	NextAt   *time.Time     `json:"next_at,omitempty"`
	Latest   *Execution     `json:"latest_execution,omitempty"`
	Scope    contract.Scope `json:"-"`
	revision int64
}

type Execution struct {
	ID          string       `json:"execution_id"`
	ScheduledAt time.Time    `json:"scheduled_at"`
	Status      string       `json:"status"`
	Weather     *Observation `json:"weather,omitempty"`
	CommandID   string       `json:"command_id,omitempty"`
}

type Observation struct {
	City         string    `json:"city"`
	TemperatureC float64   `json:"temperature_c"`
	ObservedAt   time.Time `json:"observed_at"`
}

type job struct {
	Execution
	plan          Plan
	lease         string
	weatherHandle string
}

func (j job) session() string   { return "scheduled-" + j.plan.ID + "-" + j.ID }
func (j job) requestID() string { return "scheduled-" + j.ID }

type TurnLock func(context.Context, *sql.Tx, time.Time) (contract.TurnContext, error)

// Validate checks the finite set of supported rules and the user's local time.
func (p *Spec) Validate(now time.Time) error {
	s := &p.Schedule
	if s.Type != "once" && s.Type != "daily" && s.Type != "weekly" {
		return Invalid("schedule type must be once, daily, or weekly")
	}
	loc, err := time.LoadLocation(s.Timezone)
	if err != nil || s.Timezone == "" || s.Timezone == "Local" {
		return Invalid("schedule requires an explicit IANA timezone")
	}
	_, actual := s.At.Zone()
	_, expected := s.At.In(loc).Zone()
	if !s.At.After(now) || s.At.Year() > 9999 || actual != expected {
		return Invalid("schedule requires a future time with an offset matching its timezone")
	}
	p.Condition.City = strings.TrimSpace(p.Condition.City)
	c := p.Condition
	if c.Metric != "outdoor_temperature_c" || c.Operator != "lt" ||
		math.IsNaN(c.Value) || c.Value < -90 || c.Value > 65 || !validCity(c.City) {
		return Invalid("condition requires a city and an outdoor temperature below a Celsius threshold")
	}
	if p.Action.Device == "" || p.Action.Tool == "" {
		return Invalid("vehicle action is required")
	}
	return nil
}

func validCity(city string) bool {
	return normalizeCity(city) != "" && utf8.RuneCountInString(city) <= 64 && strings.IndexFunc(city, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsSpace(r) && r != '-' && r != '\''
	}) == -1
}

// next returns the next nominal local slot after after. A late worker advances
// directly to the next future slot rather than replaying every missed day.
func (s Schedule) next(after time.Time) *time.Time {
	if s.At.After(after) {
		return &s.At
	}
	if s.Type == "once" {
		return nil
	}
	loc, _ := time.LoadLocation(s.Timezone)
	anchor, local := s.At.In(loc), after.In(loc)
	year, month, day := local.Date()
	// Use local noon to advance calendar dates even when the scheduled hour
	// falls in a daylight-saving gap.
	date := time.Date(year, month, day, 12, 0, 0, 0, loc)
	step := 1
	if s.Type == "weekly" {
		date = date.AddDate(0, 0, (int(anchor.Weekday())-int(date.Weekday())+7)%7)
		step = 7
	}
	for {
		year, month, day := date.Date()
		candidate := time.Date(year, month, day, anchor.Hour(), anchor.Minute(), anchor.Second(), anchor.Nanosecond(), loc)
		if candidate.After(after) && candidate.Hour() == anchor.Hour() && candidate.Minute() == anchor.Minute() {
			return &candidate
		}
		date = date.AddDate(0, 0, step)
	}
}

func Invalid(message string) error {
	return &contract.BusinessError{Code: contract.InvalidArgument, Message: message}
}
