package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kirin7002/app_personal_agent/contract"
	"github.com/kirin7002/app_personal_agent/vehicle/runs"
	"github.com/kirin7002/app_personal_agent/vehicle/tasks"
)

type Runner interface {
	Start(context.Context, runs.StartRequest, contract.TurnMetadata, string) (runs.Run, error)
	Wait(context.Context, string) (runs.Run, error)
}

type Service struct {
	Store     *Store
	Runs      Runner
	Tasks     tasks.Store
	Validator tasks.ParamValidator
	// VehicleState returns current authorization and whether a trusted dispatch channel is available.
	VehicleState func(context.Context, contract.Scope) (bound, online bool)
	OnCommand    func(string)
	OnError      func(error)
	Now          func() time.Time
}

const expiredDispatchReason = "scheduled trigger window passed"

var timeIntent = regexp.MustCompile(`明早|明晨|明晚|明天|后天|今天|今晚|每[天日周]|星期|周[一二三四五六日天]|工作日|定时|预约|[0-9０-９一二三四五六七八九十两]+[点时]|[0-9]+:[0-9]{2}|tomorrow|at [0-9]|every (day|week)`)
var conditionIntent = regexp.MustCompile(`如果|低于|高于|小于|大于|不足|不到|超过|以下|以上|不满|比.{1,12}低|满足|\bif\b|\bbelow\b|\bunder\b`)

var compoundCondition = regexp.MustCompile(`并且|而且|以及|或者|或是|且|&&|\|\||\band\b|\bor\b`)

var thresholdPattern = regexp.MustCompile(`(?:低于|小于|不足|不到|不满|below|under)\s*((?:零下|负|-)?[0-9０-９零一二两三四五六七八九十点.]+)`)

func matchThreshold(text string, value float64) bool {
	matches := thresholdPattern.FindAllStringSubmatch(strings.ToLower(text), -1)
	if len(matches) != 1 {
		return false
	}
	number := strings.NewReplacer("零下", "-", "负", "-", "点", ".", "两", "二").Replace(matches[0][1])
	number = strings.Map(func(r rune) rune {
		if r >= '０' && r <= '９' {
			return r - '０' + '0'
		}
		return r
	}, number)
	negative := strings.HasPrefix(number, "-")
	number = strings.TrimPrefix(number, "-")
	digits := strings.NewReplacer("零", "0", "一", "1", "二", "2", "三", "3", "四", "4", "五", "5", "六", "6", "七", "7", "八", "8", "九", "9")
	integer, suffix, hasFraction := strings.Cut(number, ".")
	if tens, units, ok := strings.Cut(integer, "十"); ok {
		if tens == "" {
			tens = "一"
		}
		if units == "" {
			units = "零"
		}
		integer = tens + units
	}
	normalized := digits.Replace(integer)
	if hasFraction {
		normalized += "." + digits.Replace(suffix)
	}
	parsed, err := strconv.ParseFloat(normalized, 64)
	if negative {
		parsed = -parsed
	}
	return err == nil && parsed == value
}

func Intent(text string) bool {
	text = strings.ToLower(text)
	return timeIntent.MatchString(text) && conditionIntent.MatchString(text)
}

func AllowsUpdate(text, action string) bool {
	text = strings.ToLower(text)
	words := map[string][]string{
		"pause":  {"暂停", "先停", "pause"},
		"resume": {"恢复", "重新启用", "继续", "resume"},
		"cancel": {"取消", "撤销", "删除", "不用了", "cancel", "delete"},
	}
	for _, word := range words[action] {
		if strings.Contains(text, "别"+word) || strings.Contains(text, "不要"+word) ||
			strings.Contains(text, "怎么"+word) || strings.Contains(text, "如何"+word) {
			return false
		}
	}
	for _, word := range words[action] {
		if strings.Contains(text, word) {
			return true
		}
	}
	return false
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) Create(ctx context.Context, turn contract.TurnContext, spec Spec, now time.Time, lock TurnLock) (Plan, error) {
	if !Intent(turn.FinalTranscript.Text) {
		return Plan{}, Invalid("the current request must explicitly ask for a conditional schedule")
	}
	validationTime := now
	// Preserve replay semantics even if the original time elapsed before retry.
	if existing, err := s.Store.Created(ctx, turn); err == nil {
		validationTime = existing.Schedule.At.Add(-time.Millisecond)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return Plan{}, err
	}
	if err := spec.Validate(validationTime); err != nil {
		return Plan{}, err
	}
	transcript := strings.ToLower(turn.FinalTranscript.Text)
	conditionText := transcript
	for _, marker := range []string{"那么", "就", "则", " then "} {
		if before, _, found := strings.Cut(conditionText, marker); found {
			conditionText = before
			break
		}
	}
	if compoundCondition.MatchString(conditionText) ||
		!strings.Contains(conditionText, normalizeCity(spec.Condition.City)) || !matchThreshold(conditionText, spec.Condition.Value) {
		return Plan{}, Invalid("the city and lower temperature threshold must match the current request")
	}
	if spec.Schedule.At.UnixMilli() <= validationTime.UnixMilli() {
		return Plan{}, Invalid("schedule time has elapsed")
	}

	bound, _ := s.VehicleState(ctx, turn.Scope)
	if !bound {
		return Plan{}, Invalid("vehicle is no longer bound to the current user")
	}
	val, err := s.Validator.ValidateTaskParams(turn.Scope.VehicleID, spec.Action.Operation, spec.Action.Params, true)
	if err != nil {
		return Plan{}, err
	}
	spec.Action.Params = val.Normalized
	return s.Store.Create(ctx, turn, spec, now, lock)
}

func (s *Service) CreateReply(ctx context.Context, turn contract.TurnContext) (string, error) {
	plan, err := s.Store.Created(ctx, turn)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	loc, _ := time.LoadLocation(plan.Schedule.Timezone)
	action := "按约定执行"
	if plan.Action.Device == "hvac" && len(plan.Action.Params) == 1 {
		switch plan.Action.Params["power"] {
		case "on":
			action = "帮你开空调"
		case "off":
			action = "帮你关空调"
		}
	}
	return fmt.Sprintf("定时计划已设置。%s查%s的气温，低于%g度就%s。",
		plan.Schedule.At.In(loc).Format("1月2日15:04"), plan.Condition.City, plan.Condition.Value, action), nil
}

func (s *Service) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { s.poll(ctx) })
	}
	wg.Wait()
}

func (s *Service) poll(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		if _, err := s.Tick(ctx); err != nil && ctx.Err() == nil && s.OnError != nil {
			s.OnError(err)
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// Tick advances one occurrence. Claims are durable and can be recovered by another instance.
func (s *Service) Tick(ctx context.Context) (bool, error) {
	now := s.now()
	j, err := s.Store.claim(ctx, now)
	if err != nil || j == nil {
		return false, err
	}
	finish := func(status, command string) (bool, error) {
		err := s.Store.complete(ctx, *j, status, command, s.now())
		if errors.Is(err, errLease) {
			err = nil
		}
		return true, err
	}
	if j.Status == Missed {
		return true, nil
	}

	// The existing task store writes the request and command together. Recover
	// that link before evaluating deadlines, authorization or weather again.
	progress, err := s.Tasks.ReadTurnProgress(ctx, j.plan.Scope, j.requestID())
	if err == nil && progress.CommandID != "" {
		if s.OnCommand != nil {
			s.OnCommand(progress.CommandID)
		}
		return finish(Enqueued, progress.CommandID)
	}
	if err != nil && !errors.Is(err, contract.ErrTurnHasNoWrite) {
		return true, err
	}

	bound, online := s.VehicleState(ctx, j.plan.Scope)
	if !bound {
		if err := s.Store.pauseUnbound(ctx, *j); err != nil {
			return true, err
		}
		return finish(Paused, "")
	}
	if j.plan.Status != Active {
		return finish(Cancelled, "")
	}
	if !now.Before(j.ScheduledAt.Add(GracePeriod)) {
		return finish(Missed, "")
	}

	observation, err := s.Store.observation(ctx, *j)
	if err != nil {
		return true, err
	}
	if observation == nil {
		if err := s.checkWeather(ctx, *j); err != nil && ctx.Err() != nil {
			return true, ctx.Err()
		}
		observation, err = s.Store.observation(ctx, *j)
		if err != nil {
			return true, err
		}
	}
	if observation == nil || !observation.freshFor(j.ScheduledAt, s.now()) {
		return finish(ConditionUnknown, "")
	}
	if observation.TemperatureC >= j.plan.Condition.Value {
		return finish(ConditionNotMet, "")
	}

	bound, online = s.VehicleState(ctx, j.plan.Scope)
	if !bound {
		if err := s.Store.pauseUnbound(ctx, *j); err != nil {
			return true, err
		}
		return finish(Paused, "")
	}
	if !online {
		return finish(VehicleOffline, "")
	}

	turn := contract.TurnContext{VehicleTurn: contract.VehicleTurn{
		Scope: j.plan.Scope, RequestID: j.requestID(), VoiceTurnID: j.requestID(),
	}}
	res, err := s.Tasks.DispatchCommand(ctx, tasks.TaskWriteRequest{
		Turn:     turn,
		Mutation: contract.TaskMutation{Operation: j.plan.Action.Operation, Params: j.plan.Action.Params},
		Now:      s.now(),
		TxLock: func(ctx context.Context, tx *sql.Tx, _ time.Time) (contract.TurnContext, error) {
			actual := s.now()
			if !actual.Before(j.ScheduledAt.Add(GracePeriod)) {
				return turn, context.DeadlineExceeded
			}
			if err := s.Store.authorized(ctx, tx, *j, actual); err != nil {
				return turn, err
			}
			if !s.now().Before(j.ScheduledAt.Add(GracePeriod)) {
				return turn, context.DeadlineExceeded
			}
			return turn, nil
		},
	})
	if errors.Is(err, errLease) {
		return finish(Cancelled, "")
	}
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return finish(Missed, "")
	}
	if err != nil {
		var businessErr *contract.BusinessError
		if errors.As(err, &businessErr) {
			return finish(ActionUnavailable, "")
		}
		return true, err
	}
	if s.OnCommand != nil {
		s.OnCommand(res.CommandID)
	}
	return finish(Enqueued, res.CommandID)
}

func (s *Service) checkWeather(ctx context.Context, j job) error {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	city, _ := json.Marshal(j.plan.Condition.City)
	start := runs.StartRequest{
		SessionID:    j.session(),
		Input:        "查这一城市的实时室外气温：" + string(city),
		Instructions: "这是独立定时轮次。仅调用 weather MCP 的 weather.search_local，area 使用输入中的城市。不要追问、搜索或调用任何车控工具。工具结果由服务端采集，答复只需确认查询已结束。",
	}
	run, err := s.Runs.Start(ctx, start, contract.TurnMetadata{TurnHandle: j.weatherHandle, HermesSessionID: j.session()}, j.requestID())
	if err != nil {
		return err
	}
	_, err = s.Runs.Wait(ctx, run.ID)
	return err
}

// BeforeSend prevents a queued schedule from being actuated after a restart,
// revocation, or loss of the vehicle channel. Existing in-flight commands still
// go through the executor's receipt reconciliation.
func (s *Service) BeforeSend(ctx context.Context, cmd contract.VehicleCommand, now time.Time) (string, error) {
	id, scheduled := strings.CutPrefix(cmd.RequestID, "scheduled-")
	if !scheduled {
		return "", nil
	}
	var scheduledAt, runRevision, planRevision int64
	var planStatus string
	err := s.Store.db.QueryRowContext(ctx, `SELECT r.scheduled_at, r.plan_revision, p.revision, p.status
		FROM scheduled_runs r JOIN scheduled_plans p ON r.plan_id = p.id
		WHERE r.id = ? AND p.owner_key = ?`, id, ownerKey(cmd.Scope)).
		Scan(&scheduledAt, &runRevision, &planRevision, &planStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !now.Before(time.UnixMilli(scheduledAt).Add(GracePeriod)) {
		return expiredDispatchReason, nil
	}
	if runRevision != planRevision || (planStatus != Active && planStatus != Finished) {
		return "scheduled plan changed before dispatch", nil
	}
	bound, online := s.VehicleState(ctx, cmd.Scope)
	if !bound || !online {
		return "scheduled vehicle unavailable before dispatch", nil
	}
	return "", nil
}
