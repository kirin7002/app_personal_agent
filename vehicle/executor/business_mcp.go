package executor

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kirin7002/app_personal_agent/contract"
	"github.com/kirin7002/app_personal_agent/vehicle/catalog"
)

// TrustedPOI represents a navigation target verified by an authoritative POI source
// (for example, Amap HTTP POI search) rather than unverified LLM-generated coordinates.
type TrustedPOI struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	Address   string  `json:"address"`
	Longitude float64 `json:"longitude"`
	Latitude  float64 `json:"latitude"`
	Source    string  `json:"source"`
}

// POIVerifier verifies that navi_ctrl arguments (id, name, address, longitude, latitude)
// come from a trusted POI source rather than fabricated LLM parameters.
type POIVerifier interface {
	VerifyPOI(ctx context.Context, poiID, name, address string, longitude, latitude float64) (TrustedPOI, error)
}

// MemoryPOIVerifier is a thread-safe in-memory trusted POI registry for tests and
// session-scoped POI verification after upstream Amap HTTP lookup.
type MemoryPOIVerifier struct {
	mu        sync.RWMutex
	entries   []TrustedPOI
	Tolerance float64 // coordinate tolerance in degrees; defaults to 0.002 (~220m)
}

func NewMemoryPOIVerifier(initial ...TrustedPOI) *MemoryPOIVerifier {
	v := &MemoryPOIVerifier{
		entries:   make([]TrustedPOI, 0, len(initial)),
		Tolerance: 0.002,
	}
	for _, item := range initial {
		v.Register(item)
	}
	return v
}

func (m *MemoryPOIVerifier) Register(poi TrustedPOI) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if strings.TrimSpace(poi.Source) == "" {
		poi.Source = "trusted_poi"
	}
	m.entries = append(m.entries, poi)
}

func (m *MemoryPOIVerifier) VerifyPOI(_ context.Context, poiID, name, address string, longitude, latitude float64) (TrustedPOI, error) {
	id := strings.TrimSpace(poiID)
	name = strings.TrimSpace(name)
	address = strings.TrimSpace(address)
	if id == "" || name == "" || address == "" {
		return TrustedPOI{}, errors.New("navi_ctrl requires non-empty id, name, and address from a trusted POI source")
	}
	if longitude < -180 || longitude > 180 || latitude < -90 || latitude > 90 {
		return TrustedPOI{}, fmt.Errorf("coordinates out of range: (%v, %v)", longitude, latitude)
	}
	tol := m.Tolerance
	if tol <= 0 {
		tol = 0.002
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, entry := range m.entries {
		if strings.EqualFold(strings.TrimSpace(entry.ID), id) &&
			strings.EqualFold(strings.TrimSpace(entry.Name), name) &&
			math.Abs(entry.Longitude-longitude) <= tol &&
			math.Abs(entry.Latitude-latitude) <= tol {
			return entry, nil
		}
	}
	return TrustedPOI{}, fmt.Errorf("POI id=%q name=%q (%v, %v) not found in trusted POI source", id, name, longitude, latitude)
}

// BusinessMCPConfig configures BusinessMCPChannel to invoke downstream business
// vehicle control MCP tools over Streamable HTTP with optional HTTP confirmation
// and status query endpoints.
type BusinessMCPConfig struct {
	EndpointURL          string
	BearerToken          string
	ConfirmEndpointURL   string
	ConfirmBearerToken   string
	ConfirmRequiredTools map[string]bool
	QueryEndpointURL     string
	QueryBearerToken     string
	DeviceKey            string
	DeviceKeyForVehicle  func(vehicleID string) string
	Catalog              *catalog.Service
	POIVerifier          POIVerifier
	HTTPClient           *http.Client
	Capabilities         *ChannelCapabilities
}

// BusinessMCPChannel implements VehicleChannel over Streamable HTTP MCP,
// reusing persistent HTTP connections and MCP session IDs, calling the exact
// original business tool names, supporting two-step HTTP confirmation, and
// mapping downstream statuses strictly without over-claiming completion.
type BusinessMCPChannel struct {
	cfg     BusinessMCPConfig
	client  *http.Client
	caps    ChannelCapabilities
	rpcSeq  atomic.Uint64

	sessionMu   sync.Mutex
	initialized bool
	sessionID   string
}

func NewBusinessMCPChannel(cfg BusinessMCPConfig) (*BusinessMCPChannel, error) {
	if strings.TrimSpace(cfg.EndpointURL) == "" {
		return nil, errors.New("business MCP EndpointURL is required")
	}
	if cfg.Catalog == nil {
		return nil, errors.New("business MCP Catalog is required")
	}
	client := cfg.HTTPClient
	if client == nil {
		transport := &http.Transport{
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 32,
			IdleConnTimeout:     90 * time.Second,
		}
		client = &http.Client{
			Transport: transport,
			Timeout:   10 * time.Second,
		}
	}
	caps := ChannelCapabilities{
		SupportsIdempotency:      true,
		SupportsStatusQuery:      strings.TrimSpace(cfg.QueryEndpointURL) != "",
		SupportsTelemetryConfirm: false,
		RetryWindow:              2 * time.Minute,
		ConfirmTimeout:           30 * time.Second,
		ReconcileWindow:          5 * time.Minute,
	}
	if cfg.Capabilities != nil {
		caps = *cfg.Capabilities
	}
	return &BusinessMCPChannel{
		cfg:    cfg,
		client: client,
		caps:   caps,
	}, nil
}

func (c *BusinessMCPChannel) Capabilities() ChannelCapabilities {
	return c.caps
}

// SessionID returns the current cached MCP session ID (for diagnostics and tests).
func (c *BusinessMCPChannel) SessionID() string {
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	return c.sessionID
}

func (c *BusinessMCPChannel) deviceKeyFor(vehicleID string) string {
	if c.cfg.DeviceKeyForVehicle != nil {
		if key := strings.TrimSpace(c.cfg.DeviceKeyForVehicle(vehicleID)); key != "" {
			return key
		}
	}
	return strings.TrimSpace(c.cfg.DeviceKey)
}

func (c *BusinessMCPChannel) SendCommand(ctx context.Context, cmd contract.VehicleCommand) (SendResponse, error) {
	call, err := c.cfg.Catalog.BuildDownstreamCall(cmd.Scope, cmd.Operation, cmd.Params, c.deviceKeyFor(cmd.Scope.VehicleID))
	if err != nil {
		return SendResponse{
			Kind:   OutcomeRejected,
			Reason: "downstream payload validation failed: " + err.Error(),
		}, nil
	}

	// Trusted POI source verification for navi_ctrl before leaving Go.
	if call.Tool == "navi_ctrl" {
		if err := c.verifyNavigationPOI(ctx, call.Arguments); err != nil {
			return SendResponse{
				Kind:   OutcomeRejected,
				Reason: err.Error(),
			}, nil
		}
	}

	if err := c.ensureInitialized(ctx); err != nil {
		return classifyTransportError(err), nil
	}

	resMap, httpStatus, retrySession, err := c.callMCPTool(ctx, cmd, call)
	if retrySession {
		// Session expired on downstream MCP server; re-initialize once and retry.
		c.resetSession()
		if initErr := c.ensureInitialized(ctx); initErr != nil {
			return classifyTransportError(initErr), nil
		}
		resMap, httpStatus, _, err = c.callMCPTool(ctx, cmd, call)
	}
	if err != nil {
		return classifyTransportError(err), nil
	}
	if httpStatus >= 400 {
		return classifyHTTPError(httpStatus, extractStringField(resMap, "error", "message", "reason")), nil
	}

	parsed := extractMCPToolPayload(resMap)
	downstreamID := extractStringField(parsed, "downstream_id", "order_id", "task_id", "trace_id", "request_id", "id")

	// Check MCP-level error flag first.
	if isErr, _ := resMap["isError"].(bool); isErr {
		reason := extractStringField(parsed, "message", "reason", "error", "msg")
		if reason == "" {
			reason = "downstream MCP tool returned isError=true"
		}
		if isRetryablePayload(parsed) {
			return SendResponse{Kind: OutcomeRetryableError, DownstreamID: downstreamID, Reason: reason}, nil
		}
		return SendResponse{Kind: OutcomeRejected, DownstreamID: downstreamID, Reason: reason}, nil
	}

	// Check whether this tool generated control commands requiring a second HTTP confirmation step.
	if c.requiresHTTPConfirm(call.Tool, parsed) {
		return c.submitHTTPConfirm(ctx, cmd, call, downstreamID, parsed)
	}

	return mapBusinessPayloadToSendResponse(parsed, downstreamID), nil
}

func (c *BusinessMCPChannel) verifyNavigationPOI(ctx context.Context, args map[string]any) error {
	if c.cfg.POIVerifier == nil {
		return errors.New("navi_ctrl rejected: trusted POI verifier is not configured")
	}
	poiID, _ := args["id"].(string)
	name, _ := args["name"].(string)
	address, _ := args["address"].(string)
	lon, okLon := parseFlexibleFloat(args["longitude"])
	lat, okLat := parseFlexibleFloat(args["latitude"])
	if strings.TrimSpace(poiID) == "" || strings.TrimSpace(name) == "" || strings.TrimSpace(address) == "" || !okLon || !okLat {
		return errors.New("navi_ctrl rejected: id, name, address, longitude, and latitude are required")
	}
	if _, err := c.cfg.POIVerifier.VerifyPOI(ctx, poiID, name, address, lon, lat); err != nil {
		return fmt.Errorf("navi_ctrl rejected: %w", err)
	}
	return nil
}

func (c *BusinessMCPChannel) requiresHTTPConfirm(toolName string, parsed map[string]any) bool {
	if c.cfg.ConfirmRequiredTools != nil && c.cfg.ConfirmRequiredTools[toolName] {
		return true
	}
	if b, ok := parsed["requires_confirm"].(bool); ok && b {
		return true
	}
	if b, ok := parsed["need_confirm"].(bool); ok && b {
		return true
	}
	status := strings.ToLower(strings.TrimSpace(extractStringField(parsed, "status", "state", "action")))
	if status == "confirm_required" || status == "generated" || status == "pending_confirm" {
		return true
	}
	if cmds, ok := parsed["confirm_cmds"].([]any); ok && len(cmds) > 0 {
		return true
	}
	if cmds, ok := parsed["commands"].([]any); ok && len(cmds) > 0 {
		return true
	}
	return false
}

func (c *BusinessMCPChannel) submitHTTPConfirm(
	ctx context.Context,
	cmd contract.VehicleCommand,
	call catalog.DownstreamMCPCall,
	downstreamID string,
	generated map[string]any,
) (SendResponse, error) {
	confirmURL := strings.TrimSpace(c.cfg.ConfirmEndpointURL)
	if confirmURL == "" {
		return SendResponse{
			Kind:         OutcomeRejected,
			DownstreamID: downstreamID,
			Reason:       fmt.Sprintf("tool %s requires HTTP confirmation, but confirm endpoint is not configured", call.Tool),
		}, nil
	}

	payload := map[string]any{
		"command_id":        cmd.CommandID,
		"task_id":           cmd.TaskID,
		"request_id":        cmd.RequestID,
		"vehicle_id":        cmd.Scope.VehicleID,
		"tool":              call.Tool,
		"downstream_id":     downstreamID,
		"generated_payload": generated,
	}
	if cmds, ok := generated["confirm_cmds"]; ok {
		payload["confirm_cmds"] = cmds
	} else if cmds, ok := generated["commands"]; ok {
		payload["commands"] = cmds
	}

	rawBody, err := json.Marshal(payload)
	if err != nil {
		return SendResponse{Kind: OutcomeRejected, DownstreamID: downstreamID, Reason: "marshal confirm request: " + err.Error()}, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, confirmURL, bytes.NewReader(rawBody))
	if err != nil {
		return SendResponse{Kind: OutcomeRejected, DownstreamID: downstreamID, Reason: "build confirm request: " + err.Error()}, nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Command-Id", cmd.CommandID)
	token := strings.TrimSpace(c.cfg.ConfirmBearerToken)
	if token == "" {
		token = strings.TrimSpace(c.cfg.BearerToken)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return classifyTransportError(err), nil
	}
	defer resp.Body.Close()

	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if readErr != nil {
		return SendResponse{Kind: OutcomeUncertain, DownstreamID: downstreamID, Reason: "read confirm response: " + readErr.Error()}, nil
	}

	var parsed map[string]any
	_ = json.Unmarshal(respBody, &parsed)
	if parsed == nil {
		parsed = map[string]any{}
	}
	if confirmDownstreamID := extractStringField(parsed, "downstream_id", "order_id", "task_id", "id"); confirmDownstreamID != "" {
		downstreamID = confirmDownstreamID
	}
	if resp.StatusCode >= 400 {
		reason := extractStringField(parsed, "message", "reason", "error")
		if reason == "" {
			reason = strings.TrimSpace(string(respBody))
		}
		out := classifyHTTPError(resp.StatusCode, reason)
		out.DownstreamID = downstreamID
		return out, nil
	}
	return mapBusinessPayloadToSendResponse(parsed, downstreamID), nil
}

func (c *BusinessMCPChannel) QueryCommand(ctx context.Context, commandID, downstreamID string) (VehicleReceipt, bool, error) {
	queryBase := strings.TrimSpace(c.cfg.QueryEndpointURL)
	if queryBase == "" {
		return VehicleReceipt{}, false, nil
	}
	u, err := url.Parse(queryBase)
	if err != nil {
		return VehicleReceipt{}, false, err
	}
	q := u.Query()
	if strings.TrimSpace(commandID) != "" {
		q.Set("command_id", strings.TrimSpace(commandID))
	}
	if strings.TrimSpace(downstreamID) != "" {
		q.Set("downstream_id", strings.TrimSpace(downstreamID))
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return VehicleReceipt{}, false, err
	}
	req.Header.Set("Accept", "application/json")
	token := strings.TrimSpace(c.cfg.QueryBearerToken)
	if token == "" {
		token = strings.TrimSpace(c.cfg.BearerToken)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return VehicleReceipt{}, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return VehicleReceipt{}, false, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return VehicleReceipt{}, false, err
	}
	if resp.StatusCode >= 400 {
		return VehicleReceipt{}, false, fmt.Errorf("query command HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var raw struct {
		CommandID    string `json:"command_id"`
		DownstreamID string `json:"downstream_id"`
		Status       string `json:"status"`
		Reason       string `json:"reason"`
		OccurredAt   string `json:"occurred_at"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return VehicleReceipt{}, false, fmt.Errorf("decode query response: %w", err)
	}
	status, ok := parseReceiptStatus(raw.Status)
	if !ok {
		return VehicleReceipt{}, false, nil
	}
	occurred := time.Now().UTC()
	if ts := strings.TrimSpace(raw.OccurredAt); ts != "" {
		if parsedTS, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			occurred = parsedTS.UTC()
		}
	}
	cid := strings.TrimSpace(raw.CommandID)
	if cid == "" {
		cid = commandID
	}
	did := strings.TrimSpace(raw.DownstreamID)
	if did == "" {
		did = downstreamID
	}
	return VehicleReceipt{
		CommandID:    cid,
		DownstreamID: did,
		Status:       status,
		Reason:       raw.Reason,
		OccurredAt:   occurred,
	}, true, nil
}

func (c *BusinessMCPChannel) ensureInitialized(ctx context.Context) error {
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	if c.initialized {
		return nil
	}

	initReq := map[string]any{
		"jsonrpc": "2.0",
		"id":      c.rpcSeq.Add(1),
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-11-25",
			"capabilities":    map[string]any{},
			"clientInfo": map[string]any{
				"name":    "abalone-vehicle-executor",
				"version": "1.0.0",
			},
		},
	}
	_, status, sid, err := c.doJSONRPC(ctx, initReq, "", "")
	if err != nil {
		return err
	}
	if status >= 400 {
		return fmt.Errorf("MCP initialize HTTP %d", status)
	}
	c.sessionID = sid
	c.initialized = true

	// Send best-effort notifications/initialized per Streamable HTTP MCP spec.
	notif := map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	}
	_, _, _, _ = c.doJSONRPC(ctx, notif, sid, "")
	return nil
}

func (c *BusinessMCPChannel) resetSession() {
	c.sessionMu.Lock()
	defer c.sessionMu.Unlock()
	c.initialized = false
	c.sessionID = ""
}

func (c *BusinessMCPChannel) callMCPTool(
	ctx context.Context,
	cmd contract.VehicleCommand,
	call catalog.DownstreamMCPCall,
) (map[string]any, int, bool, error) {
	sid := c.SessionID()
	rpcReq := map[string]any{
		"jsonrpc": "2.0",
		"id":      c.rpcSeq.Add(1),
		"method":  "tools/call",
		"params": map[string]any{
			"name":      call.Tool,
			"arguments": call.Arguments,
			"_meta": map[string]any{
				"command_id": cmd.CommandID,
				"task_id":    cmd.TaskID,
				"request_id": cmd.RequestID,
			},
		},
	}
	rpcResp, status, newSID, err := c.doJSONRPC(ctx, rpcReq, sid, cmd.CommandID)
	if err != nil {
		return nil, status, false, err
	}
	if status == http.StatusNotFound && sid != "" {
		return nil, status, true, nil
	}
	if newSID != "" && newSID != sid {
		c.sessionMu.Lock()
		c.sessionID = newSID
		c.sessionMu.Unlock()
	}
	if status >= 400 {
		return rpcResp, status, false, nil
	}
	if rpcErr, ok := rpcResp["error"].(map[string]any); ok && rpcErr != nil {
		msg := extractStringField(rpcErr, "message")
		if strings.Contains(strings.ToLower(msg), "session") && sid != "" {
			return nil, status, true, nil
		}
		return map[string]any{
			"isError": true,
			"structuredContent": map[string]any{
				"error":   msg,
				"code":    rpcErr["code"],
				"message": msg,
			},
		}, status, false, nil
	}
	resultMap, _ := rpcResp["result"].(map[string]any)
	if resultMap == nil {
		resultMap = map[string]any{}
	}
	return resultMap, status, false, nil
}

func (c *BusinessMCPChannel) doJSONRPC(
	ctx context.Context,
	payload map[string]any,
	sessionID string,
	commandID string,
) (map[string]any, int, string, error) {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.EndpointURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	if strings.TrimSpace(c.cfg.BearerToken) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(c.cfg.BearerToken))
	}
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	if commandID != "" {
		req.Header.Set("X-Command-Id", commandID)
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, 0, "", err
	}
	defer resp.Body.Close()

	newSID := strings.TrimSpace(resp.Header.Get("Mcp-Session-Id"))
	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		return map[string]any{}, resp.StatusCode, newSID, nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, resp.StatusCode, newSID, err
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/event-stream") {
		parsed, parseErr := parseFirstSSEJSON(raw)
		if parseErr != nil {
			return nil, resp.StatusCode, newSID, parseErr
		}
		return parsed, resp.StatusCode, newSID, nil
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, resp.StatusCode, newSID, nil
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]any{"message": strings.TrimSpace(string(raw))}, resp.StatusCode, newSID, nil
	}
	return out, resp.StatusCode, newSID, nil
}

func parseFirstSSEJSON(raw []byte) (map[string]any, error) {
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	var last map[string]any
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(data), &obj); err == nil {
			last = obj
			if _, hasResult := obj["result"]; hasResult {
				return obj, nil
			}
			if _, hasErr := obj["error"]; hasErr {
				return obj, nil
			}
		}
	}
	if last != nil {
		return last, nil
	}
	return nil, errors.New("empty SSE JSON-RPC response")
}

func extractMCPToolPayload(res map[string]any) map[string]any {
	if sc, ok := res["structuredContent"].(map[string]any); ok && len(sc) > 0 {
		return sc
	}
	if content, ok := res["content"].([]any); ok {
		for _, item := range content {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if txt, ok := m["text"].(string); ok && strings.TrimSpace(txt) != "" {
				var parsed map[string]any
				if err := json.Unmarshal([]byte(txt), &parsed); err == nil && parsed != nil {
					return parsed
				}
				return map[string]any{"message": strings.TrimSpace(txt)}
			}
		}
	}
	return res
}

func mapBusinessPayloadToSendResponse(parsed map[string]any, downstreamID string) SendResponse {
	status := strings.ToLower(strings.TrimSpace(extractStringField(parsed, "status", "state", "execution_status", "result")))
	reason := extractStringField(parsed, "reason", "message", "error", "msg")

	switch status {
	case "completed", "succeeded", "executed", "vehicle_confirmed":
		if confirmed, ok := parsed["confirmed"].(bool); ok && !confirmed {
			return SendResponse{Kind: OutcomeAccepted, DownstreamID: downstreamID, Reason: reason}
		}
		return SendResponse{Kind: OutcomeCompleted, DownstreamID: downstreamID, Reason: reason}
	case "accepted", "dispatched", "submitted", "queued", "executing", "in_progress", "pending", "ok", "success":
		return SendResponse{Kind: OutcomeAccepted, DownstreamID: downstreamID, Reason: reason}
	case "failed", "rejected", "error", "denied", "invalid", "unsupported":
		if isRetryablePayload(parsed) {
			return SendResponse{Kind: OutcomeRetryableError, DownstreamID: downstreamID, Reason: reason}
		}
		if reason == "" {
			reason = "downstream rejected command"
		}
		return SendResponse{Kind: OutcomeRejected, DownstreamID: downstreamID, Reason: reason}
	case "retryable", "retryable_error", "busy", "rate_limited", "temporarily_unavailable":
		if reason == "" {
			reason = "downstream temporarily unavailable"
		}
		return SendResponse{Kind: OutcomeRetryableError, DownstreamID: downstreamID, Reason: reason}
	case "uncertain", "unknown", "timeout", "result_unknown":
		if reason == "" {
			reason = "downstream execution outcome uncertain"
		}
		return SendResponse{Kind: OutcomeUncertain, DownstreamID: downstreamID, Reason: reason}
	default:
		// Safe default on 200 OK without explicit failure: treat as accepted only,
		// never claiming physical vehicle completion until receipt/query confirms it.
		return SendResponse{Kind: OutcomeAccepted, DownstreamID: downstreamID, Reason: reason}
	}
}

func isRetryablePayload(parsed map[string]any) bool {
	if b, ok := parsed["retryable"].(bool); ok && b {
		return true
	}
	code := strings.ToUpper(strings.TrimSpace(extractStringField(parsed, "code", "error_code")))
	switch code {
	case "BUSY", "RATE_LIMITED", "TEMPORARILY_UNAVAILABLE", "RETRYABLE", "TOO_MANY_REQUESTS":
		return true
	}
	return false
}

func classifyTransportError(err error) SendResponse {
	return SendResponse{
		Kind:   OutcomeUncertain,
		Reason: "downstream transport error: " + err.Error(),
	}
}

func classifyHTTPError(statusCode int, reason string) SendResponse {
	if reason == "" {
		reason = fmt.Sprintf("downstream HTTP %d", statusCode)
	}
	switch {
	case statusCode == http.StatusTooManyRequests || statusCode == http.StatusServiceUnavailable || statusCode == http.StatusBadGateway:
		return SendResponse{Kind: OutcomeRetryableError, Reason: reason}
	case statusCode == http.StatusGatewayTimeout || statusCode == http.StatusRequestTimeout:
		return SendResponse{Kind: OutcomeUncertain, Reason: reason}
	case statusCode >= 400 && statusCode < 500:
		return SendResponse{Kind: OutcomeRejected, Reason: reason}
	default:
		return SendResponse{Kind: OutcomeUncertain, Reason: reason}
	}
}

func extractStringField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			switch s := v.(type) {
			case string:
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func parseFlexibleFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return f, err == nil
	default:
		return 0, false
	}
}

func parseReceiptStatus(raw string) (ReceiptStatus, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "accepted", "executing", "dispatched", "submitted", "pending", "in_progress":
		return ReceiptAccepted, true
	case "completed", "succeeded", "executed", "vehicle_confirmed":
		return ReceiptCompleted, true
	case "failed", "rejected", "error", "denied":
		return ReceiptFailed, true
	default:
		return "", false
	}
}

// BusinessReceiptHandler exposes an authenticated HTTP webhook endpoint for
// downstream vehicle execution receipts and forwards them into Worker.HandleReceipt.
func BusinessReceiptHandler(worker *Worker, authToken string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "POST required", http.StatusMethodNotAllowed)
			return
		}
		if strings.TrimSpace(authToken) != "" {
			scheme, tok, ok := strings.Cut(r.Header.Get("Authorization"), " ")
			if !ok || !strings.EqualFold(scheme, "Bearer") ||
				subtle.ConstantTimeCompare([]byte(strings.TrimSpace(tok)), []byte(strings.TrimSpace(authToken))) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		var req struct {
			CommandID    string `json:"command_id"`
			DownstreamID string `json:"downstream_id"`
			Status       string `json:"status"`
			Reason       string `json:"reason"`
			OccurredAt   string `json:"occurred_at"`
		}
		dec := json.NewDecoder(io.LimitReader(r.Body, 32<<10))
		if err := dec.Decode(&req); err != nil {
			http.Error(w, "invalid receipt JSON", http.StatusBadRequest)
			return
		}
		status, ok := parseReceiptStatus(req.Status)
		if !ok {
			http.Error(w, "invalid receipt status", http.StatusBadRequest)
			return
		}
		occurred := time.Now().UTC()
		if ts := strings.TrimSpace(req.OccurredAt); ts != "" {
			if parsedTS, err := time.Parse(time.RFC3339Nano, ts); err == nil {
				occurred = parsedTS.UTC()
			}
		}
		if err := worker.HandleReceipt(r.Context(), VehicleReceipt{
			CommandID:    strings.TrimSpace(req.CommandID),
			DownstreamID: strings.TrimSpace(req.DownstreamID),
			Status:       status,
			Reason:       strings.TrimSpace(req.Reason),
			OccurredAt:   occurred,
		}); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":            true,
			"command_id":    strings.TrimSpace(req.CommandID),
			"downstream_id": strings.TrimSpace(req.DownstreamID),
			"status":        status,
		})
	})
}

var _ VehicleChannel = (*BusinessMCPChannel)(nil)
