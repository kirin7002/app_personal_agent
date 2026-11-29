package catalog

import (
	"context"
	"encoding/json"
	"sort"
	"testing"
	"time"

	"github.com/kirin7002/app_personal_agent/contract"
)

func TestVC01BasicControl19ToolsSchemaAlignmentAndFiltering(t *testing.T) {
	ctx := context.Background()
	svc, err := NewServiceForMode("basic", nil)
	if err != nil {
		t.Fatalf("NewServiceForMode(basic): %v", err)
	}

	caps := svc.ListCapabilities("VCL_BASIC_19")
	if len(caps) != 19 {
		t.Fatalf("expected exactly 19 basic control tools, got %d", len(caps))
	}

	wantSet := make(map[string]bool, 19)
	for _, name := range BasicControlTools() {
		wantSet[name] = true
	}

	byTool := make(map[string]CapabilityInfo, len(caps))
	for _, c := range caps {
		if !wantSet[c.Tool] {
			t.Fatalf("unexpected non-basic tool exposed: %s.%s", c.Device, c.Tool)
		}
		if c.MCPTool != contract.DispatchVehicleCommand || c.DownstreamTool != c.Tool {
			t.Fatalf("tool %s mapping mismatch: mcp=%s downstream=%s", c.Tool, c.MCPTool, c.DownstreamTool)
		}
		var schema map[string]any
		if err := json.Unmarshal(c.ParamsSchema, &schema); err != nil {
			t.Fatalf("tool %s invalid JSON schema: %v", c.Tool, err)
		}
		if schema["additionalProperties"] != false {
			t.Fatalf("tool %s schema must set additionalProperties=false", c.Tool)
		}
		byTool[c.Tool] = c
	}

	// Spot-check business field types against doc/mcp/MCP 工具 Schema.md.
	assertPropType := func(tool, field, wantType string) {
		t.Helper()
		var schema struct {
			Properties map[string]struct {
				Type        string `json:"type"`
				Description string `json:"description"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(byTool[tool].ParamsSchema, &schema); err != nil {
			t.Fatal(err)
		}
		prop, ok := schema.Properties[field]
		if !ok {
			t.Fatalf("tool %s missing field %q", tool, field)
		}
		if prop.Type != wantType {
			t.Fatalf("tool %s.%s type=%q want %q", tool, field, prop.Type, wantType)
		}
		if prop.Description == "" {
			t.Fatalf("tool %s.%s missing schema description", tool, field)
		}
	}
	assertPropType("ac_ctrl", "power", "string")
	assertPropType("ac_ctrl", "temperature", "string")
	assertPropType("ac_ctrl", "wind_level", "string")
	assertPropType("seat_heat_ctrl", "level", "integer")
	assertPropType("seat_heat_ctrl", "positionList", "string")
	assertPropType("seat_vent_ctrl", "level", "integer")
	assertPropType("sliding_door_ctrl", "positionList", "string")
	assertPropType("car_window_ctrl", "open_pct", "string")
	assertPropType("navi_ctrl", "longitude", "string")
	assertPropType("navi_ctrl", "latitude", "string")

	// Vehicle capability disable filtering: disabled tool must NEVER be recalled or validated.
	svc.SetVehicleProfile(VehicleProfile{
		VehicleID:     "VCL_NO_SLIDING",
		MinTempC:      16,
		MaxTempC:      32,
		DisabledTools: map[string]bool{"sliding_door_ctrl": true, "front_trunk_ctrl": true},
	})
	scope := contract.Scope{UserID: "U1", SessionID: "S1", VehicleID: "VCL_NO_SLIDING"}
	if len(svc.ListCapabilities("VCL_NO_SLIDING")) != 17 {
		t.Fatalf("expected 17 capabilities after disabling 2 tools, got %d", len(svc.ListCapabilities("VCL_NO_SLIDING")))
	}
	recalled, err := svc.FindCapabilities(ctx, scope, "打开右侧滑门")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range recalled {
		if c.Tool == "sliding_door_ctrl" {
			t.Fatalf("disabled tool sliding_door_ctrl must not be recalled: %+v", recalled)
		}
	}
	recalledFrunk, err := svc.FindCapabilities(ctx, scope, "打开前备箱")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range recalledFrunk {
		if c.Tool == "front_trunk_ctrl" {
			t.Fatalf("disabled tool front_trunk_ctrl must not be recalled: %+v", recalledFrunk)
		}
	}
}

func TestVC01BasicControlRecallAccuracyAliasFastPathAndLatency(t *testing.T) {
	ctx := context.Background()
	svc, err := NewBasicControlService(nil)
	if err != nil {
		t.Fatal(err)
	}
	scope := contract.Scope{UserID: "U1", SessionID: "S1", VehicleID: "VCL_VC01"}

	samples := []struct {
		utterance string
		wantTool  string
		maxCands  int
	}{
		{"打开空调调到24度", "ac_ctrl", 1},
		{"把空调风量调大一档", "ac_ctrl", 1},
		{"打开风挡除霜", "ac_ctrl", 1},
		{"开启内循环", "ac_ctrl", 1},
		{"打开主驾座椅加热2档", "seat_heat_ctrl", 1},
		{"把副驾座椅通风调到3档", "seat_vent_ctrl", 1},
		{"把后排座椅复位", "row23_mode_ctrl", 1},
		{"帮我锁车", "car_lock_ctrl", 1},
		{"关窗", "car_window_ctrl", 1},
		{"把车窗全关上", "car_window_ctrl", 1},
		{"打开右侧电滑门", "sliding_door_ctrl", 1},
		{"打开前备箱", "front_trunk_ctrl", 1},
		{"把电动尾门打开", "trunk_ctrl", 1},
		{"天窗起翘透气", "sunroof_ctrl", 1},
		{"把遮阳帘拉上", "sunshade_ctrl", 1},
		{"打开方向盘加热", "steer_wheel_heat_ctrl", 1},
		{"把倒车镜加热打开", "mirror_heat_ctrl", 1},
		{"开启电池预热", "bat_heat_ctrl", 1},
		{"开始充电", "charge_start_stop_ctrl", 1},
		{"帮我把充电枪解锁", "charger_unlock_ctrl", 1},
		{"打开健康充电模式", "healthy_charge_ctrl", 1},
		{"按喇叭找车", "horn_honk_ctrl", 1},
		{"导航去杭州西湖", "navi_ctrl", 1},
	}

	aliasHits := 0
	bm25Hits := 0
	hits := 0
	for _, s := range samples {
		caps, trace, err := svc.FindCapabilitiesWithTrace(ctx, scope, s.utterance)
		if err != nil {
			t.Fatalf("FindCapabilitiesWithTrace(%q): %v", s.utterance, err)
		}
		if len(caps) == 0 || caps[0].Tool != s.wantTool {
			t.Fatalf("sample %q: want top-1 %q, got %v (trace=%+v)", s.utterance, s.wantTool, capToolNames(caps), trace)
		}
		if s.maxCands > 0 && len(caps) > s.maxCands {
			t.Fatalf("sample %q: expected at most %d candidate(s) for clear match, got %d (%v)", s.utterance, s.maxCands, len(caps), capToolNames(caps))
		}
		// Deduplication invariant: each business tool appears at most once.
		seen := make(map[string]bool, len(caps))
		for _, c := range caps {
			if seen[c.Tool] {
				t.Fatalf("duplicate candidate tool %q for %q", c.Tool, s.utterance)
			}
			seen[c.Tool] = true
		}
		hits++
		if trace.MatchSource == "alias_exact" || trace.MatchSource == "alias_clear" {
			aliasHits++
		} else if trace.MatchSource == "bm25" {
			bm25Hits++
		}
	}

	// Ambiguous utterance ("把加热打开") should fall back to BM25 and return multiple close heat candidates within budget.
	ambCaps, ambTrace, err := svc.FindCapabilitiesWithTrace(ctx, scope, "把加热打开")
	if err != nil {
		t.Fatal(err)
	}
	if ambTrace.MatchSource != "bm25" || len(ambCaps) < 2 || ambTrace.TotalSchemaLen > maxSingleClauseSchemaBytes {
		t.Fatalf("expected ambiguous utterance to use BM25 with >=2 candidates within schema budget, got caps=%v trace=%+v", capToolNames(ambCaps), ambTrace)
	}

	// Unrelated chitchat and generic capability-overview questions return empty candidate_tools
	// (overview questions are answered directly from vehicle_capability_overview).
	for _, q := range []string{"今天天气真不错给我讲个笑话", "你现在支持哪些功能？", "你具有什么车控功能"} {
		emptyCaps, emptyTrace, err := svc.FindCapabilitiesWithTrace(ctx, scope, q)
		if err != nil {
			t.Fatal(err)
		}
		if len(emptyCaps) != 0 || emptyTrace.MatchSource != "empty" {
			t.Fatalf("expected empty recall for %q, got %v trace=%+v", q, capToolNames(emptyCaps), emptyTrace)
		}
	}

	// Measure P50/P95/P99 latency across 500 fixed-sample queries on the 19-tool basic catalog.
	const iterations = 500
	durations := make([]time.Duration, 0, iterations)
	for i := range iterations {
		q := samples[i%len(samples)].utterance
		start := time.Now()
		_, err := svc.FindCapabilities(ctx, scope, q)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		durations = append(durations, elapsed)
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	p50 := durations[len(durations)/2]
	p95 := durations[int(float64(len(durations))*0.95)]
	p99 := durations[int(float64(len(durations))*0.99)]
	t.Logf("VC01 19-tool recall: accuracy=%d/%d (100%%) alias_fastpath=%d bm25=%d | n=%d P50=%v P95=%v P99=%v",
		hits, len(samples), aliasHits, bm25Hits, iterations, p50, p95, p99)
	if p95 > 1*time.Millisecond {
		t.Fatalf("VC01 P95 latency too high: %v", p95)
	}
}
