package gateway

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/kirin7002/app_personal_agent/contract"
)

type batchFeedback struct {
	size     int
	dispatch map[string]contract.VehicleResultEvent
	results  map[string]contract.VehicleResultEvent
}

func (c *connection) playBatchFeedback(ctx context.Context, since time.Time, dispatch, results []contract.VehicleResultEvent) {
	if c.current != nil || c.recording != nil {
		return
	}
	batches := make(map[string]*batchFeedback)
	var order []string
	add := func(events []contract.VehicleResultEvent, dispatchStage bool) {
		for _, event := range events {
			if event.BatchSize < 2 {
				continue
			}
			batch := batches[event.RequestID]
			if batch == nil {
				batch = &batchFeedback{
					size: event.BatchSize, dispatch: make(map[string]contract.VehicleResultEvent),
					results: make(map[string]contract.VehicleResultEvent),
				}
				batches[event.RequestID] = batch
				order = append(order, event.RequestID)
			}
			if dispatchStage {
				batch.dispatch[event.CommandID] = event
			} else {
				batch.results[event.CommandID] = event
			}
		}
	}
	add(dispatch, true)
	add(results, false)
	for _, requestID := range order {
		batch := batches[requestID]
		pending, members, oldest := c.pendingDispatchFeedback(ctx, since, batch.dispatch)
		if len(batch.results) == batch.size {
			id, text := c.batchPlayback(requestID, "result", batch.results, batch.dispatch)
			if c.startResultFeedback(ctx, since, id, requestID, "", "", text, members...) {
				return
			}
			continue
		}
		covered := len(batch.dispatch)
		for commandID := range batch.results {
			if _, ok := batch.dispatch[commandID]; !ok {
				covered++
			}
		}
		mergeWindow := c.gateway.FastResultMergeWindow
		if mergeWindow <= 0 {
			mergeWindow = 150 * time.Millisecond
		}
		if len(pending) > 0 && (covered >= batch.size || time.Since(oldest) >= mergeWindow) {
			id, text := c.batchPlayback(requestID, "dispatch", pending, nil)
			if c.startResultFeedback(ctx, since, id, requestID, "", "", text, members...) {
				return
			}
		}
	}
}

func (c *connection) pendingDispatchFeedback(ctx context.Context, since time.Time, events map[string]contract.VehicleResultEvent) (map[string]contract.VehicleResultEvent, []string, time.Time) {
	pending := make(map[string]contract.VehicleResultEvent, len(events))
	members := make([]string, 0, len(events))
	var oldest time.Time
	for commandID, event := range events {
		id := "result-dispatch-" + digest(c.scope.UserID, c.scope.SessionID, c.scope.VehicleID, event.EventID)
		if c.attempted[id] || c.state.wasSettled(id) {
			continue
		}
		if c.receipts != nil {
			settled, err := c.receipts.ResultPlaybackSettled(ctx, c.scope, id, since)
			if err != nil || settled {
				continue
			}
		}
		pending[commandID] = event
		members = append(members, id)
		if oldest.IsZero() || event.OccurredAt.Before(oldest) {
			oldest = event.OccurredAt
		}
	}
	return pending, members, oldest
}

func (c *connection) batchPlayback(requestID, stage string, events, dispatch map[string]contract.VehicleResultEvent) (string, string) {
	order := make([]string, 0, len(events))
	for commandID := range events {
		order = append(order, commandID)
	}
	slices.Sort(order)
	ids := make([]string, 0, len(order))
	phrases := make([]string, 0, len(order))
	for _, commandID := range order {
		event := events[commandID]
		ids = append(ids, event.EventID)
		phrases = append(phrases, batchEventText(event, dispatch[commandID].Status))
	}
	prefix := []string{c.scope.UserID, c.scope.SessionID, c.scope.VehicleID, requestID, stage}
	return "result-batch-" + digest(append(prefix, ids...)...), strings.Join(phrases, "，") + "。"
}

var batchActionLabels = map[string]string{
	"car_window_ctrl": "调整车窗", "ac_ctrl": "调整空调", "set_power": "调整空调开关",
	"set_temperature": "调整空调温度", "set_climate": "调整空调",
	"seat_heat_ctrl": "设置座椅加热", "seat_vent_ctrl": "设置座椅通风", "row23_mode_ctrl": "调整后排座椅",
	"car_lock_ctrl": "控制车锁", "sliding_door_ctrl": "控制侧滑门",
	"front_trunk_ctrl": "控制前备箱", "trunk_ctrl": "控制后备箱",
	"sunroof_ctrl": "调整天窗", "sunshade_ctrl": "调整遮阳帘",
	"steer_wheel_heat_ctrl": "设置方向盘加热", "mirror_heat_ctrl": "设置后视镜加热",
	"bat_heat_ctrl": "设置电池加热", "charge_start_stop_ctrl": "切换充电状态",
	"charger_unlock_ctrl": "解锁充电枪", "healthy_charge_ctrl": "设置健康充电",
	"horn_honk_ctrl": "鸣笛寻车", "navi_ctrl": "下发导航",
}

func batchEventText(event contract.VehicleResultEvent, dispatchStatus contract.Status) string {
	action := batchActionLabels[event.Tool]
	switch {
	case event.Tool == "car_window_ctrl" && event.Params["open_pct"] == "0", event.Tool == "close" && event.Device == "window":
		action = "关闭车窗"
	case event.Tool == "open" && event.Device == "window":
		action = "打开车窗"
	case (event.Tool == "ac_ctrl" || event.Tool == "set_power") && event.Params["power"] == "off":
		action = "关闭空调"
	case (event.Tool == "ac_ctrl" || event.Tool == "set_power") && event.Params["power"] == "on" && len(event.Params) == 1:
		action = "打开空调"
	}
	if action == "" {
		action = "车控"
	}
	switch {
	case event.Status == contract.DispatchAccepted:
		return action + "指令已下发"
	case event.Status == contract.DispatchRejected || dispatchStatus == contract.DispatchRejected:
		return action + "指令未能下发"
	case event.Status == contract.ResultUnknown:
		return action + "的结果暂未确认"
	case event.Status == contract.Failed:
		return "没能" + action
	case action == "关闭车窗":
		return "车窗已关闭"
	case action == "关闭空调":
		return "空调已关闭"
	case action == "打开车窗":
		return "车窗已打开"
	case action == "打开空调":
		return "空调已打开"
	default:
		return strings.TrimSuffix(vehicleResultText(event), "。")
	}
}

func (c *connection) startResultFeedback(ctx context.Context, since time.Time, id, requestID, taskID, commandID, text string, members ...string) bool {
	if c.attempted[id] || c.state.wasSettled(id) || c.current != nil || c.recording != nil {
		return false
	}
	if c.receipts != nil {
		settled, err := c.receipts.ResultPlaybackSettled(ctx, c.scope, id, since)
		if err != nil || settled {
			return false
		}
	}
	c.attempted[id] = true
	for _, member := range members {
		c.attempted[member] = true
	}
	c.startPlaybackWithMeta(id, "", requestID, taskID, commandID, members...)
	j := c.newJob("result", capture{requestID: requestID})
	go c.synthesize(j, text, true)
	return true
}
