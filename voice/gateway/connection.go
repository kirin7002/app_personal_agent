package gateway

import (
	"context"
	"errors"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/kirin7002/app_personal_agent/contract"
)

type capture struct {
	clientID  string
	turnID    string
	requestID string
	sequence  uint64
	bytes     int
	started   time.Time
}

type job struct {
	ctx         context.Context
	cancel      context.CancelFunc
	kind        string
	capture     capture
	userText    string
	nativeReady bool
}

type jobEvent struct {
	job        *job
	transcript *contract.FinalTranscript
	routed     bool
	vehicle    bool
	reply      *contract.SpeechReply
	playbackID string
	pcm        []byte
	finished   bool
	err        error
}

type playback struct {
	id         string
	source     string
	turnID     string
	requestID  string
	taskID     string
	commandID  string
	generation uint64
	sequence   uint64
	audioBytes int
	started    time.Time
}

type connection struct {
	gateway    *Gateway
	receipts   contract.ResultPlaybackReceipts
	state      *sessionState
	ctx        context.Context
	cancel     context.CancelFunc
	socket     *websocket.Conn
	scope      contract.Scope
	media      contract.S2SSession
	generation uint64
	frames     chan contract.CarFrame
	work       chan jobEvent
	recording  *capture
	current    *job
	playing    *playback
	signalled  map[string]bool
	attempted  map[string]bool
	items      map[string]bool
}

func (c *connection) run() {
	defer func() {
		c.interrupt(false)
		if c.media != nil {
			_ = c.media.Close()
		}
	}()
	go c.read()
	if !c.connect() {
		return
	}
	c.refreshResults(true)
	pollInterval := c.gateway.ResultPollInterval
	if pollInterval <= 0 {
		pollInterval = 400 * time.Millisecond
	}
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case frame, ok := <-c.frames:
			if !ok {
				return
			}
			if err := c.onFrame(frame); err != nil && !c.recoverMedia(err) {
				return
			}
		case event := <-c.work:
			if event.job == c.current {
				c.onWork(event)
			}
		case <-tick.C:
			if c.recording == nil && c.current == nil {
				c.refreshResults(true)
			}
		}
	}
}

func (c *connection) read() {
	defer close(c.frames)
	for {
		var frame contract.CarFrame
		if err := wsjson.Read(c.ctx, c.socket, &frame); err != nil {
			return
		}
		select {
		case c.frames <- frame:
		case <-c.ctx.Done():
			return
		}
	}
}

func (c *connection) write(frame contract.CarFrame) bool {
	writeCtx, cancel := context.WithTimeout(c.ctx, 2*time.Second)
	defer cancel()
	if err := wsjson.Write(writeCtx, c.socket, frame); err != nil {
		c.cancel()
		return false
	}
	return true
}

func (c *connection) connect() bool {
	start := time.Now()
	media, err := c.gateway.Media.Connect(c.ctx)
	if err != nil {
		if c.gateway.Logger != nil {
			c.gateway.Logger.Warn("provider connection failed", "error", err)
		}
		c.write(contract.CarFrame{Type: contract.SessionError, Reason: "provider_unavailable"})
		c.cancel()
		return false
	}
	c.media = media
	c.items = make(map[string]bool)
	c.generation = c.gateway.nextGeneration.Add(1)
	input, output := contract.InputFormat(), contract.OutputFormat()
	c.gateway.timing("session.ready", start)
	return c.write(contract.CarFrame{Type: contract.SessionReady, SessionID: c.scope.SessionID, VehicleID: c.scope.VehicleID,
		ConnectionGeneration: c.generation, InputFormat: &input, OutputFormat: &output})
}

func (c *connection) recoverMedia(err error) bool {
	if c.gateway.Logger != nil {
		c.gateway.Logger.Warn("audio turn restarting", "error", err)
	}
	c.recording = nil
	if c.media != nil {
		_ = c.media.Close()
	}
	c.write(contract.CarFrame{Type: contract.SessionReconnecting, Reason: "recapture"})
	return c.connect()
}

func (c *connection) onFrame(frame contract.CarFrame) error {
	if frame.Type == contract.PlaybackAck {
		// Acknowledgments are accepted only after all frames have been sent.
		if c.playing == nil || c.playing.id != frame.PlaybackID {
			c.settlePlayback(frame.PlaybackID, frame.PlaybackGeneration)
		}
		return nil
	}
	if frame.ConnectionGeneration != c.generation || frame.VoiceTurnID == "" || len(frame.VoiceTurnID) > 128 {
		return nil
	}
	switch frame.Type {
	case contract.SpeechStarted:
		if c.state.used(frame.VoiceTurnID) || (c.recording != nil && c.recording.clientID == frame.VoiceTurnID) {
			return nil
		}
		wasRecording := c.recording != nil
		err := c.interrupt(true)
		if wasRecording || err != nil {
			return errors.New("incomplete audio interrupted")
		}
		turnID := digest(c.scope.UserID, c.scope.SessionID, c.scope.VehicleID, frame.VoiceTurnID)
		c.recording = &capture{clientID: frame.VoiceTurnID, turnID: turnID, requestID: "voice-" + turnID, started: time.Now()}
	case contract.AudioInput:
		recording := c.recording
		if recording == nil || recording.clientID != frame.VoiceTurnID || frame.Sequence <= recording.sequence {
			return nil
		}
		if frame.Sequence != recording.sequence+1 || len(frame.Audio) == 0 || len(frame.Audio)%2 != 0 ||
			len(frame.Audio) > 64<<10 || recording.bytes+len(frame.Audio) > 16000*2*30 {
			return errSequence
		}
		if recording.sequence == 0 {
			c.gateway.timing("audio.input", recording.started, "voice_turn_id", recording.turnID)
		}
		recording.sequence, recording.bytes = frame.Sequence, recording.bytes+len(frame.Audio)
		call, cancel := context.WithTimeout(c.ctx, 2*time.Second)
		defer cancel()
		return c.media.AppendAudio(call, frame.Audio)
	case contract.SpeechEnded:
		if c.recording == nil || c.recording.clientID != frame.VoiceTurnID || c.recording.sequence == 0 {
			return nil
		}
		recording := *c.recording
		c.recording = nil
		c.gateway.timing("speech.ended", recording.started, "voice_turn_id", recording.turnID)
		j := c.newJob("commit", recording)
		go c.commit(j, c.media)
	}
	return nil
}

func (c *connection) newJob(kind string, input capture) *job {
	ctx, cancel := context.WithCancel(c.ctx)
	j := &job{ctx: ctx, cancel: cancel, kind: kind, capture: input}
	c.current = j
	return j
}

func (c *connection) emit(j *job, event jobEvent) bool {
	event.job = j
	select {
	case c.work <- event:
		return true
	case <-j.ctx.Done():
		return false
	}
}

func (c *connection) commit(j *job, media contract.S2SSession) {
	ctx, cancel := context.WithTimeout(j.ctx, 12*time.Second)
	defer cancel()
	start := time.Now().UTC()
	final, err := media.Commit(ctx)
	end := time.Now().UTC()
	dur := end.Sub(start).Milliseconds()
	c.gateway.timing("transcript.final", start, "voice_turn_id", j.capture.turnID)
	if err != nil || final.InputItemID == "" || final.ProviderSessionID == "" || strings.TrimSpace(final.Text) == "" {
		if err == nil {
			err = errors.New("invalid final transcript")
		}
		if j.ctx.Err() == nil {
			c.gateway.emitEvent(GatewayEvent{
				Scope:        c.scope,
				TurnID:       j.capture.turnID,
				RequestID:    j.capture.requestID,
				Stage:        "voice.asr",
				Status:       "error",
				StartedAt:    start,
				FinishedAt:   &end,
				DurationMs:   &dur,
				DurationKind: "boundary_wait",
				AudioBytes:   j.capture.bytes,
				ErrorMessage: err.Error(),
			})
		}
		c.emit(j, jobEvent{finished: true, err: err})
		return
	}
	c.gateway.emitEvent(GatewayEvent{
		Scope:        c.scope,
		TurnID:       j.capture.turnID,
		RequestID:    j.capture.requestID,
		Stage:        "voice.asr",
		Status:       "done",
		StartedAt:    start,
		FinishedAt:   &end,
		DurationMs:   &dur,
		DurationKind: "boundary_wait",
		Transcript:   final.Text,
		AudioBytes:   j.capture.bytes,
	})
	c.emit(j, jobEvent{transcript: &final})
}

func (c *connection) route(j *job, final contract.FinalTranscript) {
	start := time.Now().UTC()
	ctx, cancel := context.WithTimeout(j.ctx, 2*time.Second)
	defer cancel()
	pending, err := c.gateway.Pending.ListPending(ctx, c.scope, time.Now().UTC())
	vehicle := err != nil || !plainChat(final.Text, pending)
	end := time.Now().UTC()
	dur := end.Sub(start).Milliseconds()
	c.gateway.timing("route", start, "voice_turn_id", j.capture.turnID, "vehicle", vehicle)
	routeName := "native_s2s"
	if vehicle {
		routeName = "vehicle_hermes"
	}
	c.gateway.emitEvent(GatewayEvent{
		Scope:        c.scope,
		TurnID:       j.capture.turnID,
		RequestID:    j.capture.requestID,
		Stage:        "voice.route",
		Status:       "done",
		StartedAt:    start,
		FinishedAt:   &end,
		DurationMs:   &dur,
		DurationKind: "measured_local",
		Transcript:   final.Text,
		Route:        routeName,
		PendingCount: len(pending),
	})
	c.emit(j, jobEvent{routed: true, vehicle: vehicle, transcript: &final})
}

func plainChat(text string, pending []contract.PendingCandidate) bool {
	text = strings.Trim(strings.TrimSpace(text), "。！!？?，, ")
	switch text {
	case "你好", "嗨", "哈喽", "早上好", "下午好", "晚上好", "谢谢", "你是谁":
		return true
	case "讲个笑话", "给我讲个笑话", "讲个故事":
		return len(pending) == 0
	default:
		return false
	}
}

func (c *connection) vehicle(j *job, final contract.FinalTranscript) {
	turn := contract.VehicleTurn{Scope: c.scope, VoiceTurnID: j.capture.turnID, RequestID: j.capture.requestID, FinalTranscript: final}
	start := time.Now()
	reply, err := c.gateway.Turns.HandleVehicleTurn(j.ctx, turn)
	c.gateway.timing("hermes.done", start, "voice_turn_id", turn.VoiceTurnID, "request_id", turn.RequestID,
		"run_id", reply.RunID, "task_id", reply.TaskID, "command_id", reply.CommandID)
	if err != nil && j.ctx.Err() == nil {
		reply = contract.SpeechReply{VoiceTurnID: turn.VoiceTurnID, RequestID: turn.RequestID, Text: "这次未能处理，请再说一次。"}
	} else if err == nil && reply.CommandID != "" && (reply.Status == contract.PendingDispatch || reply.Status == contract.Executing) {
		c.awaitAcceptanceOrFastResult(j.ctx, &reply)
	}
	c.emit(j, jobEvent{reply: &reply})
}

// awaitAcceptanceOrFastResult implements VC05 feedback coordination:
//   - Wait for downstream confirmation ("executing") before authoring "指令已下发。".
//   - If a trusted terminal result arrives immediately or within FastResultMergeWindow,
//     clear reply.Text so the connection merges into a single terminal result playback.
func (c *connection) awaitAcceptanceOrFastResult(ctx context.Context, reply *contract.SpeechReply) {
	if c.gateway.Commands == nil && c.gateway.FastResultMergeWindow <= 0 {
		return
	}
	acceptTimeout := c.gateway.AcceptWaitTimeout
	if acceptTimeout <= 0 && c.gateway.Commands != nil {
		acceptTimeout = 1500 * time.Millisecond
	}
	mergeWindow := c.gateway.FastResultMergeWindow

	start := time.Now()
	var acceptedAt time.Time
	if reply.Status == contract.Executing {
		acceptedAt = start
	}

	checkResult := func() (contract.Status, bool) {
		qCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		defer cancel()
		results, err := c.gateway.Results.ListVehicleResults(qCtx, c.scope, time.Now().UTC().Add(-contract.ResultRetention))
		if err != nil {
			return "", false
		}
		for _, res := range results {
			if res.Scope == c.scope && res.CommandID == reply.CommandID && res.Status.IsVehicleResult() {
				return res.Status, true
			}
		}
		return "", false
	}

	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()

	for {
		if status, done := checkResult(); done {
			reply.Status = status
			reply.Text = ""
			return
		}
		if c.gateway.Commands != nil && acceptedAt.IsZero() {
			qCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
			status, err := c.gateway.Commands.ReadCommandStatus(qCtx, reply.CommandID)
			cancel()
			if err == nil {
				if status.IsVehicleResult() {
					if resStatus, done := checkResult(); done {
						reply.Status = resStatus
						reply.Text = ""
						return
					}
				} else if status == contract.Executing {
					acceptedAt = time.Now()
					reply.Status = contract.Executing
					reply.Text = "指令已下发。"
				}
			}
		}

		now := time.Now()
		if !acceptedAt.IsZero() {
			if mergeWindow <= 0 || now.Sub(acceptedAt) >= mergeWindow {
				reply.Status = contract.Executing
				reply.Text = "指令已下发。"
				return
			}
		} else {
			waitCap := acceptTimeout
			if waitCap <= 0 {
				waitCap = mergeWindow
			}
			if waitCap <= 0 || now.Sub(start) >= waitCap {
				return
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (c *connection) native(j *job, media contract.S2SSession, itemID string) {
	createCtx, cancel := context.WithTimeout(j.ctx, 8*time.Second)
	response, err := media.CreateResponse(createCtx, itemID)
	cancel()
	if err != nil {
		c.emit(j, jobEvent{finished: true, err: err})
		return
	}
	if !c.emit(j, jobEvent{playbackID: "chat-" + j.capture.turnID}) {
		return
	}
	playCtx, stop := context.WithTimeout(j.ctx, 60*time.Second)
	defer stop()
	for {
		pcm, err := response.Next(playCtx)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}
			c.emit(j, jobEvent{finished: true, err: err})
			return
		}
		if !c.emit(j, jobEvent{pcm: pcm}) {
			return
		}
	}
}

func (c *connection) synthesize(j *job, text string, authoritative bool) {
	ctx, stop := context.WithTimeout(contract.WithUserUtterance(j.ctx, j.userText), 30*time.Second)
	defer stop()
	if authoritative {
		ctx = contract.WithAuthoritativeSpeech(ctx)
	}
	err := c.gateway.TTS.Synthesize(ctx, text, func(pcm []byte) error {
		if len(pcm) == 0 || len(pcm)%2 != 0 || len(pcm) > 64<<10 {
			return errors.New("TTS returned invalid PCM16")
		}
		if !c.emit(j, jobEvent{pcm: append([]byte(nil), pcm...)}) {
			return j.ctx.Err()
		}
		return nil
	})
	c.emit(j, jobEvent{finished: true, err: err})
}

func (c *connection) onWork(event jobEvent) {
	j := event.job
	switch {
	case event.routed:
		if event.vehicle {
			j.kind = "vehicle"
			go c.vehicle(j, *event.transcript)
		} else {
			j.kind = "native"
			go c.native(j, c.media, event.transcript.InputItemID)
		}
	case event.transcript != nil:
		item := digest(event.transcript.ProviderSessionID, event.transcript.InputItemID)
		if c.items[item] || !c.state.take(j.capture.clientID) {
			j.cancel()
			c.current = nil
			return
		}
		c.items[item] = true
		j.userText = event.transcript.Text
		j.kind = "route"
		go c.route(j, *event.transcript)
	case event.reply != nil:
		reply := *event.reply
		for _, result := range c.refreshResults(false) {
			if reply.CommandID != "" && result.CommandID == reply.CommandID && result.Status.IsVehicleResult() {
				reply.Status, reply.Text = result.Status, ""
			}
		}
		c.write(contract.CarFrame{Type: contract.SpeechReplyEvent, VoiceTurnID: j.capture.turnID, Reply: &reply})
		j.kind = "tts"
		if reply.Text == "" {
			c.onWork(jobEvent{job: j, finished: true})
			return
		}
		c.startPlaybackWithMeta("reply-"+j.capture.turnID, j.capture.turnID, j.capture.requestID, reply.TaskID, reply.CommandID)
		go c.synthesize(j, spokenTurnReply(reply), reply.Status != "")
	case event.playbackID != "":
		j.nativeReady = true
		c.startPlaybackWithMeta(event.playbackID, j.capture.turnID, j.capture.requestID, "", "")
	case event.pcm != nil:
		c.audio(event.pcm)
	case event.finished:
		j.cancel()
		c.current = nil
		reason := "completed"
		if event.err != nil || (c.playing != nil && c.playing.sequence == 0) {
			reason = "failed"
		}
		c.stopPlayback(reason)
		if event.err != nil && (j.kind == "commit" || j.kind == "native") {
			c.recoverMedia(event.err)
			return
		}
		c.refreshResults(true)
	}
}

func playbackSource(id string) string {
	switch {
	case strings.HasPrefix(id, "chat-"):
		return "native"
	case strings.HasPrefix(id, "reply-"):
		return "reply"
	case strings.HasPrefix(id, "result-"):
		return "result"
	case strings.HasPrefix(id, "notify-"):
		return "notify"
	default:
		return "unknown"
	}
}

func (c *connection) startPlaybackWithMeta(id, turnID, requestID, taskID, commandID string, members ...string) {
	if turnID == "" && requestID == "" && c.current != nil {
		turnID = c.current.capture.turnID
		requestID = c.current.capture.requestID
	}
	p := &playback{
		id:         id,
		source:     playbackSource(id),
		turnID:     turnID,
		requestID:  requestID,
		taskID:     taskID,
		commandID:  commandID,
		generation: c.gateway.nextPlayback.Add(1),
		started:    time.Now().UTC(),
	}
	c.playing = p
	c.state.issued(p.id, p.generation, members)
	c.gateway.emitEvent(GatewayEvent{
		Scope:          c.scope,
		TurnID:         p.turnID,
		RequestID:      p.requestID,
		TaskID:         p.taskID,
		CommandID:      p.commandID,
		Stage:          "voice.playback",
		Status:         "running",
		StartedAt:      p.started,
		DurationKind:   "boundary_wait",
		PlaybackID:     p.id,
		PlaybackSource: p.source,
	})
	c.write(contract.CarFrame{Type: contract.PlaybackStart, PlaybackID: p.id, PlaybackGeneration: p.generation})
}

func (c *connection) audio(pcm []byte) {
	if p := c.playing; p != nil {
		if p.sequence == 0 {
			c.gateway.timing("audio.output", p.started, "playback_id", p.id)
		}
		p.sequence++
		p.audioBytes += len(pcm)
		c.write(contract.CarFrame{Type: contract.AudioOutput, PlaybackID: p.id, PlaybackGeneration: p.generation, Sequence: p.sequence, Audio: pcm})
	}
}

func (c *connection) stopPlayback(reason string) {
	if p := c.playing; p != nil {
		c.playing = nil
		end := time.Now().UTC()
		dur := end.Sub(p.started).Milliseconds()
		status := "done"
		switch reason {
		case "completed":
			status = "done"
		case "interrupted":
			status = "interrupted"
		default:
			status = "error"
		}
		// Output format is 24 kHz mono PCM16LE (48,000 bytes/sec).
		audioDurMs := int64(p.audioBytes) * 1000 / (24000 * 2)
		c.gateway.emitEvent(GatewayEvent{
			Scope:           c.scope,
			TurnID:          p.turnID,
			RequestID:       p.requestID,
			TaskID:          p.taskID,
			CommandID:       p.commandID,
			Stage:           "voice.playback",
			Status:          status,
			StartedAt:       p.started,
			FinishedAt:      &end,
			DurationMs:      &dur,
			DurationKind:    "boundary_wait",
			AudioBytes:      p.audioBytes,
			PlaybackID:      p.id,
			PlaybackSource:  p.source,
			PlaybackReason:  reason,
			AudioDurationMs: audioDurMs,
		})
		c.write(contract.CarFrame{Type: contract.PlaybackStop, PlaybackID: p.id, PlaybackGeneration: p.generation, Reason: reason})
		if reason == "interrupted" {
			c.settlePlayback(p.id, p.generation)
		}
	}
}

func (c *connection) settlePlayback(id string, generation uint64) {
	if !c.state.canSettle(id, generation) {
		return
	}
	if c.receipts != nil && (strings.HasPrefix(id, "result-") || strings.HasPrefix(id, "notify-")) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), 2*time.Second)
		defer cancel()
		now := time.Now().UTC()
		ids := append([]string(nil), c.state.deliveryMembers(id)...)
		ids = append(ids, id)
		for _, receiptID := range ids {
			if err := c.receipts.SettleResultPlayback(ctx, c.scope, receiptID, now); err != nil {
				if c.gateway.Logger != nil {
					c.gateway.Logger.Warn("vehicle result playback receipt unavailable", "playback_id", id, "error", err)
				}
				return
			}
		}
	}
	c.state.settle(id, generation)
}

func (c *connection) interrupt(userStarted bool) error {
	j := c.current
	if j == nil {
		return nil
	}
	c.current = nil
	if userStarted {
		c.stopPlayback("interrupted")
	}
	j.cancel()
	switch j.kind {
	case "vehicle":
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), 3*time.Second)
		defer cancel()
		if err := c.gateway.Turns.CancelVehicleTurn(ctx, c.scope, j.capture.turnID); err != nil && c.gateway.Logger != nil {
			c.gateway.Logger.Warn("vehicle turn cancellation failed", "voice_turn_id", j.capture.turnID, "error", err)
		}
	case "native":
		if userStarted && j.nativeReady {
			ctx, stop := context.WithTimeout(c.ctx, time.Second)
			defer stop()
			return c.media.CancelResponse(ctx)
		}
		return errors.New("response creation interrupted before confirmation")
	case "commit":
		return errors.New("audio commit interrupted before final transcript")
	}
	return nil
}

func (c *connection) refreshResults(play bool) []contract.VehicleResultEvent {
	ctx, cancel := context.WithTimeout(c.ctx, 500*time.Millisecond)
	defer cancel()
	since := time.Now().UTC().Add(-contract.ResultRetention)
	results, err := c.gateway.Results.ListVehicleResults(ctx, c.scope, since)
	if err != nil {
		return nil
	}
	filtered := make([]contract.VehicleResultEvent, 0, len(results))
	for _, result := range results {
		if result.Scope == c.scope && result.EventID != "" && result.CommandID != "" && result.Status.IsVehicleResult() &&
			!result.OccurredAt.Before(since) {
			filtered = append(filtered, result)
		}
	}
	sort.SliceStable(filtered, func(i, j int) bool {
		return filtered[i].OccurredAt.Before(filtered[j].OccurredAt)
	})
	if !play {
		return filtered
	}
	var dispatchEvents []contract.VehicleResultEvent
	if reader, ok := c.gateway.Results.(contract.DispatchEventReader); ok {
		dispatched, readErr := reader.ListVehicleDispatchEvents(ctx, c.scope, since)
		if readErr == nil {
			for _, event := range dispatched {
				if event.Scope != c.scope || event.EventID == "" || event.CommandID == "" || !event.Status.IsDispatchEvent() {
					continue
				}
				dispatchEvents = append(dispatchEvents, event)
				if !c.signalled[event.EventID] {
					c.signalled[event.EventID] = true
					c.write(contract.CarFrame{Type: contract.VehicleDispatch, Result: &event})
				}
			}
		}
	}
	newest := make(map[string]string)
	for _, result := range filtered {
		newest[result.CommandID] = result.EventID
		if !c.signalled[result.EventID] {
			c.signalled[result.EventID] = true
			c.write(contract.CarFrame{Type: contract.VehicleResult, Result: &result})
		}
	}
	c.playBatchFeedback(ctx, since, dispatchEvents, filtered)
	for _, result := range filtered {
		id := "result-" + digest(c.scope.UserID, c.scope.SessionID, c.scope.VehicleID, result.EventID)
		if result.BatchSize > 1 || newest[result.CommandID] != result.EventID {
			continue
		}
		if c.startResultFeedback(ctx, since, id, result.RequestID, result.TaskID, result.CommandID, vehicleResultText(result)) {
			break
		}
	}
	c.playProactiveNotifications(ctx, since)
	return filtered
}

func (c *connection) playProactiveNotifications(ctx context.Context, since time.Time) {
	if c.gateway.Notifications == nil || c.current != nil || c.recording != nil || c.playing != nil {
		return
	}
	notifications, err := c.gateway.Notifications.ListActiveNotifications(ctx, c.scope, time.Now().UTC())
	if err != nil {
		return
	}
	for _, notif := range notifications {
		if notif.Scope != c.scope || notif.NotificationID == "" || strings.TrimSpace(notif.Text) == "" {
			continue
		}
		id := "notify-" + digest(c.scope.UserID, c.scope.SessionID, c.scope.VehicleID, notif.NotificationID)
		reqID := ""
		if notif.RunID != "" {
			reqID = "timer-" + notif.RunID
		}
		if c.startResultFeedback(ctx, since, id, reqID, "", "", notif.Text) {
			break
		}
	}
}

func spokenTurnReply(reply contract.SpeechReply) string {
	switch reply.Status {
	case contract.PendingDispatch, contract.Executing:
		return "正在处理，稍等一下。"
	case contract.Expired:
		return "那条任务过期了，再说一遍吧。"
	default:
		return reply.Text
	}
}

func vehicleResultText(result contract.VehicleResultEvent) string {
	switch result.Status {
	case contract.Completed:
		if result.Device == "hvac" && (result.Tool == "set_power" || result.Tool == "ac_ctrl") && len(result.Params) == 1 {
			switch result.Params["power"] {
			case "on":
				return "空调打开了。"
			case "off":
				return "空调关好了。"
			}
		}
		switch result.Tool {
		case "close":
			if result.Device == "window" {
				return "车窗关好了。"
			}
		case "open":
			if result.Device == "window" {
				return "车窗打开了。"
			}
		case "set_climate", "set_temperature", "ac_ctrl":
			return "空调调好了。"
		case "car_window_ctrl":
			return "车窗已调整完成。"
		case "seat_heat_ctrl":
			return "座椅加热已设置完成。"
		case "seat_vent_ctrl":
			return "座椅通风已设置完成。"
		case "row23_mode_ctrl":
			return "后排座椅模式已调整完成。"
		case "car_lock_ctrl":
			return "车锁已操作完成。"
		case "sliding_door_ctrl":
			return "侧滑门已操作完成。"
		case "front_trunk_ctrl":
			return "前备箱已操作完成。"
		case "trunk_ctrl":
			return "后备箱已操作完成。"
		case "sunroof_ctrl":
			return "天窗已调整完成。"
		case "sunshade_ctrl":
			return "遮阳帘已调整完成。"
		case "steer_wheel_heat_ctrl":
			return "方向盘加热已设置完成。"
		case "mirror_heat_ctrl":
			return "后视镜加热已设置完成。"
		case "bat_heat_ctrl":
			return "电池加热已设置完成。"
		case "charge_start_stop_ctrl":
			return "充电状态已切换完成。"
		case "charger_unlock_ctrl":
			return "充电枪已解锁。"
		case "healthy_charge_ctrl":
			return "健康充电设置已完成。"
		case "horn_honk_ctrl":
			return "鸣笛寻车已执行完成。"
		case "navi_ctrl":
			return "导航已下发到车机。"
		}
		if result.Device == "hvac" && result.Tool == "set_power" {
			return "空调开关已调整。"
		}
		return "已经办好了。"
	case contract.Failed:
		return "这次没操作成功。"
	default:
		return "车上还没确认结果。"
	}
}
