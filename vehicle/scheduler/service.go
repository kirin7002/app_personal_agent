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

// TurnExecutor executes a due generic prompt timer inside an isolated Hermes Run.
type TurnExecutor interface {
	HandleScheduledTurn(ctx context.Context, req contract.ScheduledTurnRequest) (contract.SpeechReply, error)
}

// TriggerEvent describes a due timer starting execution (used for UI observability).
type TriggerEvent struct {
	Scope       contract.Scope
	PlanID      string
	RunID       string
	Summary     string
	TaskText    string
	ScheduledAt time.Time
}

type Service struct {
	Store     *Store
	Turns     TurnExecutor
	Runs      Runner
	Tasks     tasks.Store
	Validator tasks.ParamValidator
	// VehicleState returns current authorization and whether a trusted dispatch channel is available.
	VehicleState   func(context.Context, contract.Scope) (bound, online bool)
	OnTrigger      func(TriggerEvent)
	OnNotification func(contract.ProactiveNotification)
	OnCommand      func(string)
	OnError        func(error)
	Now            func() time.Time
}

const expiredDispatchReason = "scheduled trigger window passed"

var (
	// Explicit relative offset ("一分钟后", "30秒后", "半小时后", "两小时之后", "in 5 minutes").
	relativeTimeIntent = regexp.MustCompile(`(?:[0-9０-９零一二两三四五六七八九十百半]+|一刻钟?)\s*(?:秒钟?|分钟?|小时|个小时)(?:之?后|以后|后)|\bin\s+[0-9]+\s*(?:s|sec|secs|second|seconds|m|min|mins|minute|minutes|h|hr|hrs|hour|hours)\b`)

	// Explicit future date/recurring/clock time while avoiding false positives on "调高一点" / "今天太热".
	clockOrFutureIntent = regexp.MustCompile(`明早|明晨|明晚|明天|后天|今晚|每[天日周]|星期[一二三四五六日天]|周[一二三四五六日天]|工作日|(?:(?:[0-9０-９]{1,2}|十[一二]?|[二两三四五六七八九])点(?:钟|半|[0-9０-９一二三四五六七八九十两]+分?)?)|(?:(?:早上|明早|明晚|今晚|今早|凌晨|上午|下午|晚上|夜里|半夜)\s*一点(?:钟|半|[0-9０-９一二三四五六七八九十两]+分?)?)|(?:一点(?:钟|半|[0-9０-９一二三四五六七八九十两]+分))|\b[0-2]?[0-9]:[0-5][0-9]\b|\btomorrow\b|\bat\s+[0-9]|\bevery\s+(?:day|week)\b`)

	// Reminder / timer keywords allowed for creating timers.
	reminderIntent = regexp.MustCompile(`提醒我|提醒一下|叫我|闹钟|倒计时|定时|预约|稍后提醒|\bremind\s+me\b|\btimer\b|\balarm\b|\bschedule\b`)

	// Legacy conditional helpers retained for backwards compatibility.
	conditionIntent   = regexp.MustCompile(`如果|低于|高于|小于|大于|不足|不到|超过|以下|以上|不满|比.{1,12}低|满足|\bif\b|\bbelow\b|\bunder\b`)
	compoundCondition = regexp.MustCompile(`并且|而且|以及|或者|或是|且|&&|\|\||\band\b|\bor\b`)
	thresholdPattern  = regexp.MustCompile(`(?:低于|小于|不足|不到|不满|below|under)\s*((?:零下|负|-)?[0-9０-９零一二两三四五六七八九十点.]+)`)
)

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

// Intent reports whether text expresses an explicit future timer, reminder, or schedule request.
func Intent(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return false
	}
	return relativeTimeIntent.MatchString(lower) || clockOrFutureIntent.MatchString(lower) || reminderIntent.MatchString(lower)
}

// BlocksImmediateDispatch reports whether a live user utterance requests a future
// scheduled execution and should be saved as a timer instead of dispatched immediately.
func BlocksImmediateDispatch(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return false
	}
	return relativeTimeIntent.MatchString(lower) || clockOrFutureIntent.MatchString(lower)
}

func AllowsUpdate(text, action string) bool {
	text = strings.ToLower(text)
	words := map[string][]string{
		"pause":  {"暂停", "先停", "pause"},
		"resume": {"恢复", "重新启用", "继续", "resume"},
		"cancel": {"取消", "撤销", "删除", "不用了", "关掉", "关闭", "cancel", "delete"},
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
	if IsTimerTurn(turn) {
		return Plan{}, Invalid("scheduled timer runs cannot create new timers")
	}
	if !Intent(turn.FinalTranscript.Text) {
		return Plan{}, Invalid("the current request must explicitly ask for a timer, reminder, or future schedule")
	}

	validationTime := now
	// Preserve replay semantics even if time advanced between retries of the same turn.
	if existing, err := s.Store.Created(ctx, turn); err == nil {
		if spec.Schedule.DelaySeconds > 0 && spec.Schedule.At.IsZero() &&
			existing.Spec.Schedule.DelaySeconds == spec.Schedule.DelaySeconds &&
			existing.Spec.Schedule.Type == spec.Schedule.Type {
			validationTime = existing.Spec.Schedule.At.Add(-time.Duration(spec.Schedule.DelaySeconds) * time.Second)
		} else if !existing.Spec.Schedule.At.IsZero() {
			validationTime = existing.Spec.Schedule.At.Add(-time.Millisecond)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return Plan{}, err
	}

	if err := spec.Validate(validationTime); err != nil {
		return Plan{}, err
	}

	if spec.effectiveKind() == KindConditional {
		if !conditionIntent.MatchString(strings.ToLower(turn.FinalTranscript.Text)) {
			return Plan{}, Invalid("the current request must explicitly ask for a conditional schedule")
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
		if s.VehicleState != nil {
			bound, _ := s.VehicleState(ctx, turn.Scope)
			if !bound {
				return Plan{}, Invalid("vehicle is no longer bound to the current user")
			}
		}
		if s.Validator != nil {
			val, err := s.Validator.ValidateTaskParams(turn.Scope.VehicleID, spec.Action.Operation, spec.Action.Params, true)
			if err != nil {
				return Plan{}, err
			}
			spec.Action.Params = val.Normalized
		}
	}

	if spec.Schedule.At.UnixMilli() <= validationTime.UnixMilli() {
		return Plan{}, Invalid("schedule time has elapsed")
	}

	return s.Store.Create(ctx, turn, spec, now, lock)
}

func formatDelayLabel(seconds int) string {
	switch {
	case seconds%3600 == 0:
		return fmt.Sprintf("%d小时后", seconds/3600)
	case seconds%60 == 0:
		return fmt.Sprintf("%d分钟后", seconds/60)
	case seconds > 60:
		return fmt.Sprintf("%d分%d秒后", seconds/60, seconds%60)
	default:
		return fmt.Sprintf("%d秒后", seconds)
	}
}

var weekdayLabels = map[time.Weekday]string{
	time.Sunday:    "周日",
	time.Monday:    "周一",
	time.Tuesday:   "周二",
	time.Wednesday: "周三",
	time.Thursday:  "周四",
	time.Friday:    "周五",
	time.Saturday:  "周六",
}

func (s *Service) CreateReply(ctx context.Context, turn contract.TurnContext) (string, error) {
	if IsTimerTurn(turn) {
		return "", nil
	}
	plan, err := s.Store.Created(ctx, turn)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	loc, err := time.LoadLocation(plan.Schedule.Timezone)
	if err != nil {
		loc = time.UTC
	}
	localAt := plan.Schedule.At.In(loc)

	if plan.Spec.effectiveKind() == KindConditional && plan.Condition != nil && plan.Action != nil {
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
			localAt.Format("1月2日15:04"), plan.Condition.City, plan.Condition.Value, action), nil
	}

	label := plan.DisplayLabel()
	switch plan.Schedule.Type {
	case "daily":
		return fmt.Sprintf("定时任务已设置，将每天%s执行：%s。", localAt.Format("15:04"), label), nil
	case "weekly":
		return fmt.Sprintf("定时任务已设置，将每%s%s执行：%s。", weekdayLabels[localAt.Weekday()], localAt.Format("15:04"), label), nil
	default:
		if plan.Schedule.DelaySeconds > 0 {
			return fmt.Sprintf("定时任务已设置，将在%s（%s）执行：%s。", localAt.Format("15:04:05"), formatDelayLabel(plan.Schedule.DelaySeconds), label), nil
		}
		return fmt.Sprintf("定时任务已设置，将在%s执行：%s。", localAt.Format("1月2日15:04"), label), nil
	}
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
	finish := func(out runOutcome) (bool, error) {
		err := s.Store.complete(ctx, *j, out, s.now())
		if errors.Is(err, errLease) {
			err = nil
		}
		return true, err
	}
	if j.Status == Missed {
		return true, nil
	}

	// Recover an already-committed command or notification before running again.
	if s.Tasks != nil {
		progress, err := s.Tasks.ReadTurnProgress(ctx, j.plan.Scope, j.requestID())
		if err == nil && (progress.CommandID != "" || progress.BatchSize > 0) {
			if progress.CommandID != "" && s.OnCommand != nil {
				s.OnCommand(progress.CommandID)
			}
			return finish(runOutcome{status: Enqueued, commandID: progress.CommandID})
		}
		if err != nil && !errors.Is(err, contract.ErrTurnHasNoWrite) {
			return true, err
		}
	}
	if notif, err := s.Store.NotificationByRun(ctx, j.plan.ID, j.ID); err == nil {
		return finish(runOutcome{status: Completed, notificationID: notif.NotificationID, replyText: notif.Text})
	} else if !errors.Is(err, sql.ErrNoRows) {
		return true, err
	}

	if j.plan.Status != Active {
		return finish(runOutcome{status: Cancelled})
	}
	if !now.Before(j.ScheduledAt.Add(GracePeriod)) {
		return finish(runOutcome{status: Missed})
	}

	if j.isLegacyConditional() {
		return s.tickLegacyConditional(ctx, *j, finish)
	}
	return s.tickPromptTimer(ctx, *j, finish)
}

func (s *Service) tickPromptTimer(ctx context.Context, j job, finish func(runOutcome) (bool, error)) (bool, error) {
	if s.Turns == nil {
		return finish(runOutcome{status: Failed, errorMessage: "scheduled turn executor is not configured"})
	}
	if s.OnTrigger != nil {
		s.OnTrigger(TriggerEvent{
			Scope:       j.plan.Scope,
			PlanID:      j.plan.ID,
			RunID:       j.ID,
			Summary:     j.plan.DisplayLabel(),
			TaskText:    j.plan.TaskText,
			ScheduledAt: j.ScheduledAt,
		})
	}

	runCtx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()

	reply, err := s.Turns.HandleScheduledTurn(runCtx, contract.ScheduledTurnRequest{
		Scope:       j.plan.Scope,
		PlanID:      j.plan.ID,
		RunID:       j.ID,
		TaskText:    j.plan.TaskText,
		ScheduledAt: j.ScheduledAt,
		Timezone:    j.plan.Schedule.Timezone,
	})
	if err != nil {
		// Check whether a vehicle command already persisted before returning an error.
		if s.Tasks != nil {
			if progress, progErr := s.Tasks.ReadTurnProgress(ctx, j.plan.Scope, j.requestID()); progErr == nil && (progress.CommandID != "" || progress.BatchSize > 0) {
				if progress.CommandID != "" && s.OnCommand != nil {
					s.OnCommand(progress.CommandID)
				}
				return finish(runOutcome{status: Enqueued, hermesRunID: reply.RunID, commandID: progress.CommandID})
			}
		}
		if ctx.Err() != nil {
			return true, ctx.Err()
		}
		return finish(runOutcome{status: Failed, hermesRunID: reply.RunID, errorMessage: err.Error()})
	}

	if reply.CommandID != "" || reply.BatchSize > 0 {
		if reply.CommandID != "" && s.OnCommand != nil {
			s.OnCommand(reply.CommandID)
		}
		return finish(runOutcome{
			status:      Enqueued,
			hermesRunID: reply.RunID,
			commandID:   reply.CommandID,
			replyText:   strings.TrimSpace(reply.Text),
		})
	}

	text := strings.TrimSpace(reply.Text)
	if text == "" {
		text = "定时任务时间到了：" + j.plan.DisplayLabel() + "。"
	}
	notif, created, err := s.Store.SaveNotification(ctx, j.plan.Scope, j.plan.ID, j.ID, text, s.now())
	if err != nil {
		return true, err
	}
	if created && s.OnNotification != nil {
		s.OnNotification(notif)
	}
	return finish(runOutcome{
		status:         Completed,
		hermesRunID:    reply.RunID,
		notificationID: notif.NotificationID,
		replyText:      text,
	})
}

func (s *Service) tickLegacyConditional(ctx context.Context, j job, finish func(runOutcome) (bool, error)) (bool, error) {
	bound, online := true, true
	if s.VehicleState != nil {
		bound, online = s.VehicleState(ctx, j.plan.Scope)
	}
	if !bound {
		if err := s.Store.pauseUnbound(ctx, j); err != nil {
			return true, err
		}
		return finish(runOutcome{status: Paused})
	}

	observation, err := s.Store.observation(ctx, j)
	if err != nil {
		return true, err
	}
	if observation == nil {
		if err := s.checkWeather(ctx, j); err != nil && ctx.Err() != nil {
			return true, ctx.Err()
		}
		observation, err = s.Store.observation(ctx, j)
		if err != nil {
			return true, err
		}
	}
	if observation == nil || !observation.freshFor(j.ScheduledAt, s.now()) {
		return finish(runOutcome{status: ConditionUnknown})
	}
	if observation.TemperatureC >= j.plan.Condition.Value {
		return finish(runOutcome{status: ConditionNotMet})
	}

	if s.VehicleState != nil {
		bound, online = s.VehicleState(ctx, j.plan.Scope)
	}
	if !bound {
		if err := s.Store.pauseUnbound(ctx, j); err != nil {
			return true, err
		}
		return finish(runOutcome{status: Paused})
	}
	if !online {
		return finish(runOutcome{status: VehicleOffline})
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
			if err := s.Store.authorized(ctx, tx, j, actual); err != nil {
				return turn, err
			}
			if !s.now().Before(j.ScheduledAt.Add(GracePeriod)) {
				return turn, context.DeadlineExceeded
			}
			return turn, nil
		},
	})
	if errors.Is(err, errLease) {
		return finish(runOutcome{status: Cancelled})
	}
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return finish(runOutcome{status: Missed})
	}
	if err != nil {
		var businessErr *contract.BusinessError
		if errors.As(err, &businessErr) {
			return finish(runOutcome{status: ActionUnavailable})
		}
		return true, err
	}
	if s.OnCommand != nil {
		s.OnCommand(res.CommandID)
	}
	return finish(runOutcome{status: Enqueued, commandID: res.CommandID})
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
	id, scheduled := strings.CutPrefix(cmd.RequestID, TimerPrefix)
	if !scheduled {
		id, scheduled = strings.CutPrefix(cmd.RequestID, "scheduled-")
	}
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
	if s.VehicleState != nil {
		bound, online := s.VehicleState(ctx, cmd.Scope)
		if !bound || !online {
			return "scheduled vehicle unavailable before dispatch", nil
		}
	}
	return "", nil
}
