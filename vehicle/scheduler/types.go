// Package scheduler owns durable scheduled timers/plans and their individual executions.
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

	KindPrompt      = "prompt"
	KindConditional = "conditional"

	TimerPrefix = "timer-"

	Active    = "active"
	Paused    = "paused"
	Cancelled = "cancelled"
	Finished  = "finished"

	Running           = "running"
	Completed         = "completed"
	Failed            = "failed"
	Missed            = "missed"
	ConditionNotMet   = "condition_not_met"
	ConditionUnknown  = "condition_unknown"
	VehicleOffline    = "vehicle_offline"
	ActionUnavailable = "action_unavailable"
	Enqueued          = "enqueued"

	DefaultTimezone  = "Asia/Shanghai"
	GracePeriod      = time.Minute
	leasePeriod      = 90 * time.Second
	runTimeout       = 60 * time.Second
	NotificationTTL  = 10 * time.Minute
	MaxDelaySeconds  = 7 * 24 * 3600
	MaxTaskTextRunes = 512
)

var errLease = errors.New("scheduled execution lost its lease or plan authorization")

// IsTimerRequestID reports whether requestID belongs to a background timer execution.
func IsTimerRequestID(requestID string) bool {
	return strings.HasPrefix(requestID, TimerPrefix)
}

// IsTimerTurn reports whether turn was initiated by the background timer scheduler.
func IsTimerTurn(turn contract.TurnContext) bool {
	return IsTimerRequestID(turn.RequestID) || turn.FinalTranscript.ProviderSessionID == "scheduler"
}

// ActionClauseTurn returns a copy of turn whose transcript is narrowed to the
// positive action consequence when a scheduled task_text uses conditional phrasing
// (e.g. "查询杭州实时气温，如果低于20度就打开空调；否则简短说明无需开空调").
func ActionClauseTurn(turn contract.TurnContext) contract.TurnContext {
	text := strings.TrimSpace(turn.FinalTranscript.Text)
	if text == "" {
		return turn
	}
	for _, marker := range []string{"那么", "就", "则", " then "} {
		if _, after, ok := strings.Cut(text, marker); ok {
			text = after
			break
		}
	}
	for _, tail := range []string{"否则", "不然", "反之", "如果不", "若不", " otherwise ", " else "} {
		if before, _, ok := strings.Cut(text, tail); ok {
			text = before
			break
		}
	}
	text = strings.Trim(strings.TrimSpace(text), "，。；;,：:")
	if text != "" {
		turn.FinalTranscript.Text = text
	}
	return turn
}

type Schedule struct {
	Type         string    `json:"type"`
	At           time.Time `json:"at,omitempty"`
	Timezone     string    `json:"timezone,omitempty"`
	DelaySeconds int       `json:"delay_seconds,omitempty"`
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
	Kind      string     `json:"kind,omitempty"`
	Schedule  Schedule   `json:"schedule"`
	TaskText  string     `json:"task_text,omitempty"`
	Summary   string     `json:"summary,omitempty"`
	Condition *Condition `json:"condition,omitempty"`
	Action    *Action    `json:"action,omitempty"`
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

func (p Plan) DisplayLabel() string {
	if s := strings.TrimSpace(p.Summary); s != "" {
		return s
	}
	if t := strings.TrimSpace(p.TaskText); t != "" {
		return truncateRunes(t, 40)
	}
	if p.Condition != nil && p.Condition.City != "" {
		return p.Condition.City + "条件定时任务"
	}
	return "定时任务"
}

type Execution struct {
	ID             string       `json:"execution_id"`
	ScheduledAt    time.Time    `json:"scheduled_at"`
	Status         string       `json:"status"`
	HermesRunID    string       `json:"hermes_run_id,omitempty"`
	CommandID      string       `json:"command_id,omitempty"`
	NotificationID string       `json:"notification_id,omitempty"`
	ReplyText      string       `json:"reply_text,omitempty"`
	ErrorMessage   string       `json:"error_message,omitempty"`
	FinishedAt     *time.Time   `json:"finished_at,omitempty"`
	Weather        *Observation `json:"weather,omitempty"`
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

func (j job) isLegacyConditional() bool {
	return j.plan.Spec.effectiveKind() == KindConditional
}

func (j job) session() string {
	if j.isLegacyConditional() {
		return "scheduled-" + j.plan.ID + "-" + j.ID
	}
	return TimerPrefix + j.plan.ID + "-" + j.ID
}

func (j job) requestID() string {
	if j.isLegacyConditional() {
		return "scheduled-" + j.ID
	}
	return TimerPrefix + j.ID
}

type TurnLock func(context.Context, *sql.Tx, time.Time) (contract.TurnContext, error)

func (p Spec) effectiveKind() string {
	if p.Kind != "" {
		return p.Kind
	}
	if strings.TrimSpace(p.TaskText) == "" && p.Condition != nil && p.Action != nil {
		return KindConditional
	}
	return KindPrompt
}

// Validate normalizes and checks either a generic prompt timer (Phase 1) or a
// legacy conditional vehicle spec.
func (p *Spec) Validate(now time.Time) error {
	s := &p.Schedule
	if s.Type != "once" && s.Type != "daily" && s.Type != "weekly" {
		return Invalid("schedule type must be once, daily, or weekly")
	}
	s.Timezone = strings.TrimSpace(s.Timezone)
	if s.Timezone == "" {
		s.Timezone = DefaultTimezone
	}
	loc, err := time.LoadLocation(s.Timezone)
	if err != nil || s.Timezone == "Local" {
		return Invalid("schedule requires an explicit IANA timezone such as Asia/Shanghai")
	}
	if s.DelaySeconds < 0 {
		return Invalid("schedule.delay_seconds must be a positive integer")
	}
	if s.DelaySeconds > 0 {
		if s.Type != "once" {
			return Invalid("schedule.delay_seconds is only supported when schedule.type is once")
		}
		if s.DelaySeconds > MaxDelaySeconds {
			return Invalid("schedule.delay_seconds cannot exceed 7 days")
		}
		if !s.At.IsZero() {
			return Invalid("provide either schedule.delay_seconds or schedule.at, not both")
		}
		s.At = now.Add(time.Duration(s.DelaySeconds) * time.Second).In(loc)
	} else {
		if s.At.IsZero() {
			return Invalid("schedule requires either delay_seconds or at")
		}
		_, actual := s.At.Zone()
		_, expected := s.At.In(loc).Zone()
		if !s.At.After(now) || s.At.Year() > 9999 || actual != expected {
			return Invalid("schedule.at requires a future RFC3339 time with an offset matching schedule.timezone")
		}
	}

	kind := p.effectiveKind()
	p.Kind = kind
	switch kind {
	case KindPrompt:
		p.TaskText = strings.TrimSpace(p.TaskText)
		if p.TaskText == "" {
			return Invalid("task_text is required")
		}
		if utf8.RuneCountInString(p.TaskText) > MaxTaskTextRunes {
			return Invalid("task_text is too long")
		}
		p.Summary = strings.TrimSpace(p.Summary)
		if p.Summary == "" {
			p.Summary = truncateRunes(p.TaskText, 40)
		}
		return nil
	case KindConditional:
		if p.Condition == nil || p.Action == nil {
			return Invalid("conditional plan requires both condition and action")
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
	default:
		return Invalid("unsupported scheduled plan kind")
	}
}

func truncateRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	return string(runes[:max])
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
	loc, err := time.LoadLocation(s.Timezone)
	if err != nil {
		loc = time.UTC
	}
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
