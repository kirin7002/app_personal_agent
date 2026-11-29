// Package qwen adapts the Bailian Audio Realtime push-to-talk protocol.
package qwen

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/kirin7002/app_personal_agent/contract"
)

const (
	Model        = "qwen-audio-3.1-realtime-flash"
	DefaultVoice = "longanlingxin_v3.1"

	DefaultChatInstructions = "你是车里的语音助手，像同车的人说话。声线自然，停顿随句意走。\n" +
		"先答用户刚刚问的事，通常一句，必要时两句。问到一个数字就说数字和单位。有多个结果时，先说结论和对用户有影响的一两项。用户主动追问时再展开。\n" +
		"用日常短句，不逐条念清单、过程、代码或 ID。可以随语境简短回应，但不要每轮先说好的，也别强行寒暄、表演不耐烦或重复口头禅。\n" +
		"车辆状态有依据才说，执行未确认时不能说已经办好。"

	DefaultReadAloudInstructions = "你在车里把信息用自然中文说给用户听。声音柔和、有停顿，像面对面说话。\n" +
		"默认先说用户关心的结论，必要时带一句提醒。用一段连贯口语输出，不要分段换行，控制在一到两句短话，只提相关设备、必要数字或下一步。细项留在页面，省略过程、技术字段、ID、JSON 和长清单。\n" +
		"保留决定含义的条件和不确定性，不能把受理中、失败或待确认说成已完成，也不要编造信息。\n" +
		"如果本轮标为业务播报原句，按原句自然发声即可。用停顿和轻重传递语气，不要加开场套话或自行补充。"
)

var dnsLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

type Config struct {
	APIKey                string
	WorkspaceID           string
	Region                string
	Model                 string
	Voice                 string
	Instructions          string
	ReadAloudInstructions string
	Timeout               time.Duration
	OnStage               func(string, time.Duration)
}

type Factory struct {
	config  Config
	url     string
	options *websocket.DialOptions
}

func New(config Config) (*Factory, error) {
	if config.APIKey == "" {
		return nil, errors.New("DASHSCOPE_API_KEY is required")
	}
	if config.Region == "" {
		config.Region = "cn-beijing"
	}
	if !dnsLabel.MatchString(config.Region) {
		return nil, errors.New("invalid DashScope region")
	}
	if config.Model == "" {
		config.Model = Model
	}
	host := ""
	if config.WorkspaceID != "" {
		if !dnsLabel.MatchString(config.WorkspaceID) {
			return nil, errors.New("invalid DashScope workspace ID")
		}
		host = config.WorkspaceID + "." + config.Region + ".maas.aliyuncs.com"
	} else {
		switch config.Region {
		case "cn-beijing":
			host = "dashscope.aliyuncs.com"
		case "ap-southeast-1":
			host = "dashscope-intl.aliyuncs.com"
		default:
			return nil, errors.New("DASHSCOPE_WORKSPACE_ID is required for this region")
		}
	}
	endpoint := url.URL{
		Scheme:   "wss",
		Host:     host,
		Path:     "/api-ws/v1/realtime",
		RawQuery: url.Values{"model": {config.Model}}.Encode(),
	}
	return &Factory{config: config, url: endpoint.String()}, nil
}

// ProtocolError reports a failing protocol stage and excludes response bodies and credentials.
type ProtocolError struct {
	Stage      string
	HTTPStatus int
	CloseCode  websocket.StatusCode
	EventID    string
	Code       string
	cause      error
}

func (e *ProtocolError) Error() string {
	msg := "qwen realtime " + e.Stage
	if e.HTTPStatus != 0 {
		msg += fmt.Sprintf(" HTTP %d", e.HTTPStatus)
	}
	if e.CloseCode > 0 {
		msg += fmt.Sprintf(" close %d", e.CloseCode)
	}
	if e.EventID != "" {
		msg += " event=" + e.EventID
	}
	if e.Code != "" {
		msg += " code=" + e.Code
	}
	if errors.Is(e.cause, context.DeadlineExceeded) || errors.Is(e.cause, context.Canceled) {
		msg += ": " + e.cause.Error()
	}
	return msg
}

func (e *ProtocolError) Unwrap() error { return e.cause }

type event struct {
	Type       string          `json:"type"`
	EventID    string          `json:"event_id"`
	ItemID     string          `json:"item_id"`
	ResponseID string          `json:"response_id"`
	Transcript string          `json:"transcript"`
	Delta      json.RawMessage `json:"delta"`
	Session    struct {
		ID    string `json:"id"`
		Voice string `json:"voice"`
	} `json:"session"`
	Response struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	} `json:"response"`
	Error struct {
		Code string `json:"code"`
	} `json:"error"`
}

func (e event) failure(stage string) error {
	return &ProtocolError{Stage: stage, EventID: e.EventID, Code: e.Error.Code}
}

func connectionError(stage string, err error) error {
	return &ProtocolError{Stage: stage, CloseCode: websocket.CloseStatus(err), cause: err}
}

func waitEvent(ctx context.Context, conn *websocket.Conn, want string) (event, error) {
	for {
		var current event
		if err := wsjson.Read(ctx, conn, &current); err != nil {
			return event{}, connectionError(want, err)
		}
		if current.Type == "error" {
			return event{}, current.failure(want)
		}
		if current.Type == want {
			return current, nil
		}
	}
}

func (f *Factory) Voice() string {
	if strings.TrimSpace(f.config.Voice) != "" {
		return strings.TrimSpace(f.config.Voice)
	}
	return DefaultVoice
}

func (f *Factory) Connect(ctx context.Context) (contract.S2SSession, error) {
	conn, sessionID, err := f.connect(ctx, strings.TrimSpace(f.config.Instructions))
	if err != nil {
		return nil, err
	}
	session := &session{conn: conn, id: sessionID, done: make(chan struct{})}
	go session.read()
	return session, nil
}

func (f *Factory) connect(ctx context.Context, instructions string) (*websocket.Conn, string, error) {
	timeout := f.config.Timeout
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var options websocket.DialOptions
	if f.options != nil {
		options = *f.options
	}
	options.HTTPHeader = http.Header{
		"Authorization": {"Bearer " + f.config.APIKey},
	}
	// A WebSocket redirect must never forward the service credential to another endpoint.
	client := http.DefaultClient
	if options.HTTPClient != nil {
		client = options.HTTPClient
	}
	copyClient := *client
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	options.HTTPClient = &copyClient
	started := time.Now()
	conn, response, err := websocket.Dial(ctx, f.url, &options)
	if err != nil {
		result := &ProtocolError{Stage: "handshake", cause: err}
		if response != nil {
			result.HTTPStatus = response.StatusCode
		}
		return nil, "", result
	}
	f.stage("handshake", started)
	conn.SetReadLimit(1 << 20)
	created, err := waitEvent(ctx, conn, "session.created")
	if err != nil {
		conn.CloseNow()
		return nil, "", err
	}
	if strings.TrimSpace(created.Session.ID) == "" {
		conn.CloseNow()
		return nil, "", &ProtocolError{Stage: "session.created", Code: "missing_session_id"}
	}
	f.stage("session.created", started)
	voice := f.Voice()
	config := map[string]any{
		"modalities": []string{"text", "audio"}, "voice": voice,
		"input_audio_format": "pcm", "output_audio_format": "pcm",
		"input_audio_transcription": map[string]any{
			"language": "zh",
			"corpus": map[string]any{"vocabulary": map[string]int{
				"左前窗": 5, "右前窗": 5, "左后窗": 5, "右后窗": 5,
			}},
		},
		"turn_detection": nil,
	}
	if instructions != "" {
		config["instructions"] = instructions
	}
	if err := wsjson.Write(ctx, conn, map[string]any{"type": "session.update", "session": config}); err != nil {
		conn.CloseNow()
		return nil, "", connectionError("session.update", err)
	}
	updated, err := waitEvent(ctx, conn, "session.updated")
	if err != nil {
		conn.CloseNow()
		return nil, "", err
	}
	if updated.Session.ID != "" && updated.Session.ID != created.Session.ID {
		conn.CloseNow()
		return nil, "", &ProtocolError{Stage: "session.updated", Code: "mismatched_session_id"}
	}
	if updated.Session.Voice != "" && updated.Session.Voice != voice {
		conn.CloseNow()
		return nil, "", &ProtocolError{Stage: "session.updated", Code: "mismatched_voice"}
	}
	f.stage("session.updated", started)
	return conn, created.Session.ID, nil
}

func (f *Factory) stage(stage string, start time.Time) {
	if f.config.OnStage != nil {
		f.config.OnStage(stage, time.Since(start))
	}
}

var _ contract.S2SFactory = (*Factory)(nil)
