# VC01–VC05 基础车控接入验收报告

- **日期**：2026-11-29
- **分支**：`docs-list-supported-vehicle`（基于 `4da7b5b feat: new control`）
- **参考文档**：[快速执行方案](../design/hermes-vehicle-control-integration-plan.md) · [基础车控接入任务卡](../design/hermes-vehicle-control-task-plan.md) · [MCP 工具 Schema](../mcp/MCP%20工具%20Schema.md) · [业务 MCP 工具清单](../mcp/业务%20MCP%20工具清单.md)
- **锁定 Hermes 运行时**：`vgit.72c8803`（commit `72c88037`），`mcp==2.3.0`，Python `3.14.9`（未修改任何上游 Hermes 源码）

---

## 1. 总览与验收结论

| 任务卡 | 目标摘要 | 核心交付位置 | 验收状态 |
| --- | --- | --- | --- |
| **VC01** 启用目录和检索 | 19 项基础车控目录接入服务启动与候选检索；车型过滤；明确别名快路径 + BM25；业务工具名去重与 Schema 预算裁剪；字段类型对齐业务 Schema | [catalog.go](../../vehicle/catalog/catalog.go)、[declarative.go](../../vehicle/catalog/declarative.go)、[bm25.go](../../vehicle/catalog/bm25.go)、[business_mcp.json](../../vehicle/catalog/specs/business_mcp.json)、[turns/service.go](../../vehicle/turns/service.go)、[cmd/server/main.go](../../cmd/server/main.go) | **PASS** |
| **VC02** 校验、登记和结束信号 | 复用可信轮次、校验、单轮单写与幂等；Go 侧确定性字段补全（`ac_ctrl.power` 依可信车况与业务规则补齐、`charger_unlock_ctrl.operate`）；仅新完整指令成功登记后返回 `_meta["vehicle.short_circuit"]=true` | [complete.go](../../vehicle/catalog/complete.go)、[guard.go](../../vehicle/mcp/guard.go)、[server.go](../../vehicle/mcp/server.go)、[vc02_test.go](../../vehicle/mcp/vc02_test.go) | **PASS** |
| **VC03** 业务下发和回执适配 | `BusinessMCPChannel` 复用 Streamable HTTP MCP 会话并按原工具名下发 19 项工具；支持生成后 HTTP 确认提交、状态查询、`/vehicle/receipt` 回调、`navi_ctrl` 可信 POI 校验与 `car_window_ctrl` 全车范围守卫 | [business_mcp.go](../../vehicle/executor/business_mcp.go)、[worker.go](../../vehicle/executor/worker.go)、[simulator.go](../../vehicle/executor/simulator.go)、[status.go](../../vehicle/catalog/status.go)、[vc03_business_mcp_test.go](../../vehicle/executor/vc03_business_mcp_test.go) | **PASS** |
| **VC04** Hermes 单次推理收尾 | `turn_binding_adapter.py` 校验可信 MCP 结果 `_meta["vehicle.short_circuit"]`、服务名、工具名、活跃轮次与 `structuredContent`，在工具结果落库与 SSE 事件发出后以正常终态结束 Run，不发第二次模型请求 | [turn_binding_adapter.py](../../hermes/turn_binding_adapter.py)、[test_turn_binding_adapter.py](../../hermes/test_turn_binding_adapter.py)、[config.vehicle.yaml.example](../../hermes/config.vehicle.yaml.example)、[vc04_hermes_test.go](../../integration/vc04_hermes_test.go) | **PASS** |
| **VC05** 播报和联合验收 | 下游确认受理后再播报「指令已下发。」；快终态在合并窗口内合并为单次结果播报；19 工具中文结果文案；全链路联合验收（模拟与真实模型/S2S 分列记录） | [gateway.go](../../voice/gateway/gateway.go)、[connection.go](../../voice/gateway/connection.go)、[vc05_test.go](../../voice/gateway/vc05_test.go)、[vc05_acceptance_test.go](../../integration/vc05_acceptance_test.go) | **PASS** |

---

## 2. VC01 · 启用目录和检索

### 关键实现
- **服务启动接入**：`cmd/server` 新增 `-catalog` / `CATALOG_MODE`（`demo` 默认保持现有 Demo 回归兼容，`basic` 启用 `catalog.NewBasicControlService`，`business` 启用全量业务目录）、`-catalog-file` / `CATALOG_FILE`、`-disabled-tools` / `VEHICLE_DISABLED_TOOLS`；`/healthz` 与 `/api/config` 返回 `catalog_mode` 与 `catalog_version`。
- **19 项 Schema 与业务对齐**：修复 `seat_heat_ctrl`（`left_front,right_front,left_rear,right_rear,left_third,right_third`）、`seat_vent_ctrl`（`left_front..right_rear`）、`sliding_door_ctrl`（`secondRowDriverSide,secondRowPassengerSide`）的逗号分隔字符串枚举校验（`csv_values`，保持 `"type": "string"`），补充 `ac_ctrl` 4 条动作子记录与 `navi_ctrl` 经纬度边界，明确 `car_window_ctrl` 仅支持全车 `open_pct`。
- **明确别名快路径 + BM25 + 合并与裁剪**：预计算规范化别名映射表，先执行 `matchUniqueAlias`（保留车型禁用过滤、防预约/多设备冲突和反例守卫），不明确语句回退 BM25；按业务工具名去重合并多动作记录，并按相关性差距与 Schema 字节预算（单句 `4096 B` / 复合句 `6144 B`）自适应控制候选数量。

### 验证命令与实测结果
```bash
go test -race -v ./vehicle/catalog -run 'TestVC01|TestBM25|TestBasic|TestBusiness'
go test -race -v ./cmd/server -run 'TestBasicControl'
```
- **固定样本召回（23 条覆盖全部 19 项基础车控，含 `ac_ctrl` 4 类子动作）**：
  - 召回准确率：**23/23（100.0%）**，全部 Top-1 命中且仅暴露 1 条精准候选（重复候选 0）。
  - 别名快路径命中：**23/23**；模糊语句（「把加热打开」）正确回退 BM25 返回 >=2 个加热候选且总 Schema 字节 <= 4096 B；闲聊语句返回空候选；禁用工具（`front_trunk_ctrl`、`sliding_door_ctrl`）零召回。
  - **500 次查询检索耗时**（19 工具基础目录）：**P50 = 100.58 µs**，**P95 = 165.04 µs**，**P99 = 248.71 µs**。
- **全量 31 工具回归门禁**：Recall = **41/41（100.00%）**，Top-1 = **32/32（100.00%）**，`deeplink_fp = 0`，500 次查询 P50 = 202.21 µs，P99 = 923.29 µs。
- **Demo 入口回归**：默认 `CATALOG_MODE=demo` 与全部既有测试（`cmd/server`、`integration`）全通过。

---

## 3. VC02 · 校验、登记和结束信号

### 关键实现
- **Go 侧服务端字段补齐（[complete.go](../../vehicle/catalog/complete.go)）**：
  - `ac_ctrl` 必填 `power` 省略时：
    - 存在主动调节参数（`wind_level`、`wind_level_tune`、`temperature`、`temperature_tune`、`mode`、`operate`、`circle`、`windshield_switch=on`、`premode=1..4`）：优先核对新鲜遥测 `hvac.power`，并依已核实业务规则补齐 `power="on"`。
    - 仅关闭子功能（`windshield_switch=off`、`premode=5..8`）：仅当 `hvac.power` 遥测新鲜时保留实际车况（`"on"`→`"on"`，`"off"`→`"off"`）；遥测过期或不可用时拒绝猜测，返回 `INVALID_ARGUMENT`。
    - 无任何空调参数时拒绝补齐 `power`。
  - `charger_unlock_ctrl` 单值必填字段 `operate` 省略时补齐 `"unlock"`。
- **守卫与结束信号（[guard.go](../../vehicle/mcp/guard.go)、[server.go](../../vehicle/mcp/server.go)）**：
  - 服务端补齐字段仍受反向意图冲突检查（如原话「关闭空调」仍拦截 `power="on"`）。
  - 仅在 `dispatch_vehicle_command` 且新指令（`task_id == ""`）、写入成功（`isError == false`）、状态为 `pending_dispatch` 且 `task_id` 与 `command_id` 均非空时，在 MCP result 中附带 `_meta: {"vehicle.short_circuit": true}`。
  - 错误结果、错车型/禁用工具、参数无效、取消轮次、只读查询、否定句、`create_vehicle_task`、续办任务（`task_id != ""`）、读工具、以及 Outbox 写失败回滚均**不发送** `vehicle.short_circuit`。
  - 持久化成功后通过 `OnCommandEnqueued` 立即唤醒执行器 Worker，业务终态仍仅由下游回执/对账确认。

### 验证命令与实测结果
```bash
go test -race -v ./vehicle/mcp -run 'TestVC02'
```
- `TestVC02ServerCompletionOutboxAndShortCircuitSignal`：**PASS**（风量 3 档/相对调风量/除霜关闭在新鲜 on、新鲜 off、过期遥测三态下的补齐、1 条 Outbox + 稳定 `command_id`、同轮精确重放返回同 ID 且不重复触发入队钩子、同轮异参返回 `IDEMPOTENCY_CONFLICT` 且无短回路标记）。
- `TestVC02ShortCircuitNegativeAndBoundaryGuards`：**PASS**（禁用工具、越界参数、取消轮次、只读查询、否定句、`create_vehicle_task`、续办任务、读工具、Outbox 故障回滚 9 类边界全部拒绝或无短回路标记）。

---

## 4. VC03 · 业务下发和回执适配

### 关键实现
- **`BusinessMCPChannel`（[business_mcp.go](../../vehicle/executor/business_mcp.go)）**：
  - 复用持久 `*http.Client` 连接池与 Streamable HTTP MCP 会话（`initialize` → `Mcp-Session-Id` → `notifications/initialized`，会话失效自动重连 1 次），同时兼容 `application/json` 与 `text/event-stream` 响应。
  - 经 `Catalog.BuildDownstreamCall` 校验并按原业务工具名发起 `tools/call`，附带 `X-Command-Id` 与 `_meta`。
  - 支持生成控制指令后需二步 HTTP 确认的工具（检测 `ConfirmRequiredTools`、`requires_confirm`/`need_confirm`/`confirm_cmds`/`commands`/`status=confirm_required` 后 POST `ConfirmEndpointURL`；若下游要求确认但未配置确认端点则安全拒绝 `OutcomeRejected`）。
  - 严格状态映射：明确 `completed`/`succeeded`（且 `confirmed != false`）→ `OutcomeCompleted`；`accepted`/`dispatched`/`submitted`/`ok`/`success` → **仅** `OutcomeAccepted`（绝不提前判成功）；`isError: true` / 4xx / `failed` → `OutcomeRejected`；429/502/503 / `retryable: true` → `OutcomeRetryableError`；504 / 网络超时 / 歧义 → `OutcomeUncertain`。
  - 实现 `QueryCommand`（`GET QueryEndpointURL`）和鉴权异步回执入口 `BusinessReceiptHandler`（`POST /vehicle/receipt`，接入 `cmd/server`）。
  - **`navi_ctrl` 可信 POI 校验**：下发前强制经 `POIVerifier`（`MemoryPOIVerifier` 核验 `id`、`name`、`address` 与经纬度容差）校验，未配置校验器或来源不可信直接拒绝、0 次下游调用。
  - **`car_window_ctrl` 能力范围核验**：按真实业务 Schema 仅接受全车 `open_pct`（`0`/`2`/`5`/`10`），传入单窗 `position` 字段直接拒绝、0 次下游调用。

### 验证命令与 19 项工具逐项核验结果
```bash
go test -race -v ./vehicle/executor -run 'TestVC03'
go test -race -v ./cmd/server -run 'TestBusinessMCP'
```
- **MCP 会话复用**：19 次连续 `tools/call` 共触发 **1 次** `initialize`，全部携带复用 `Mcp-Session-Id: BIZ-SESSION-1`，JSON 与 SSE 交替响应解析全通过。
- **19 项基础车控 `tools/call` 核验表**（均经可控下游测试服务逐项校验名称与精确参数）：

| # | 原业务工具名 | 验证参数载荷 | 核验结果 |
| --- | --- | --- | --- |
| 1 | `ac_ctrl` | `{"power":"on","temperature":"24","wind_level":"3"}` | PASS |
| 2 | `seat_heat_ctrl` | `{"positionList":"left_front,right_front","power":"on","level":2}` | PASS |
| 3 | `seat_vent_ctrl` | `{"positionList":"left_front","power":"on","level":1}` | PASS |
| 4 | `row23_mode_ctrl` | `{"operate":"reset"}` | PASS |
| 5 | `car_lock_ctrl` | `{"operate":"lock"}` | PASS |
| 6 | `car_window_ctrl` | `{"open_pct":"0"}`（另验证传 `position` 被拒） | PASS |
| 7 | `sliding_door_ctrl` | `{"positionList":"secondRowDriverSide","operate":"100"}` | PASS |
| 8 | `front_trunk_ctrl` | `{"operate":"100"}` | PASS |
| 9 | `trunk_ctrl` | `{"operate":"true"}` | PASS |
| 10 | `sunroof_ctrl` | `{"operate":"10"}` | PASS |
| 11 | `sunshade_ctrl` | `{"operate":"0"}` | PASS |
| 12 | `steer_wheel_heat_ctrl` | `{"power":"on"}` | PASS |
| 13 | `mirror_heat_ctrl` | `{"power":"on"}` | PASS |
| 14 | `bat_heat_ctrl` | `{"operate":"ptcon"}` | PASS |
| 15 | `charge_start_stop_ctrl` | `{"operate":"start"}` | PASS |
| 16 | `charger_unlock_ctrl` | `{"operate":"unlock"}` | PASS |
| 17 | `healthy_charge_ctrl` | `{"operate":"on"}` | PASS |
| 18 | `horn_honk_ctrl` | `{"operate":"true"}` | PASS |
| 19 | `navi_ctrl` | `{"id":"B000A83M61","name":"北京首都国际机场T3航站楼","address":"北京市顺义区首都机场三号航站楼","longitude":"116.6143","latitude":"40.0801"}`（另验证伪造 POI 被拒） | PASS |

- **状态与故障验证**：明确受理（`"ok"` → 仅 `executing`，Webhook 回执后 `completed`）、二步 HTTP 确认（含未配置端点安全拒绝）、业务失败（`isError: true` → `failed`）、可重试错误（503 退避重试后 `completed`）、网关超时未确认（504 超出 `ConfirmTimeout` → `result_unknown`）全部通过。

### 真实环境验证范围与仍待确认协议
- **本次实际验证范围**：
  - 本地可控 Streamable HTTP 业务 MCP 测试服务（19 项工具完整协议对齐）、HTTP 二步确认测试端点、状态查询测试端点与 `/vehicle/receipt` 鉴权回调；
  - 真实环境未连接车企内网 `car_ctrl_base_sse` 与实车 TSP/车端链路（本次无内网实车与业务 MCP 环境访问权限）。
- **上线实车联调前仍待业务侧确认的协议项**：
  1. **车控确认提交 HTTP 协议**：`confirm_ctrl_cmds_tool` 对应的目标环境确认提交 URL、鉴权头、请求体字段名（如 `confirm_cmds` / 签名字段）与返回码语义。
  2. **异步车端回执 / 结果查询协议**：下游实际采用 Webhook 回调（对应 `/vehicle/receipt` 的签名/鉴权与字段）还是轮询查询接口（对应 `QueryEndpointURL` 的查询键与终态枚举），以及 `downstream_id` 与 `command_id` 的幂等键规范。
  3. **高德 POI 可信来源接入**：`navi_ctrl` 生产环境由 Go 侧直接接入高德 HTTP POI 搜索 API 并将结果写入会话级 `POIVerifier`，待确认目标环境高德 API Key 归属与坐标系约定（GCJ-02）。
  4. **车型单窗 vs 全车车窗能力差异**：当前 `car_window_ctrl` 实测业务 Schema 仅支持全车 `open_pct`，若后续特定车型开放单窗控制，需另行对齐新增字段或工具 Schema，不得在现有全车能力下伪造单窗语义。

---

## 5. VC04 · Hermes 单次推理收尾

### 关键实现
- **非侵入式适配层（[turn_binding_adapter.py](../../hermes/turn_binding_adapter.py)）**：
  - 在 `wrapped_call_tool_racing` 中校验原始 MCP `CallToolResult`：`server_name == "vehicle"`、`tool_name == "dispatch_vehicle_command"`、活跃 `TurnMetadata` 合法、`is_error is False`、`meta["vehicle.short_circuit"] is True`、`structured_content` 含 `status == "pending_dispatch"` 且 `task_id`/`command_id` 均非空，方按 `turn_handle` 登记一次性 `ShortCircuitPayload`。
  - 新增 `_patch_turn_tool_round()` 同时修补 `agent.turn_tool_round.run_tool_round` 与 `agent.conversation_loop.run_tool_round`（保留 `@functools.wraps` 签名供 `_PHASE_PARAMS` 反射）。在原 `run_tool_round` 正常完成工具执行、发射 `tool.started` / `tool.completed` SSE 并持久化 `role="tool"` 后，仅当本轮单工具调用、结果无错误且匹配当前 `turn_handle` + `hermes_session_id` 时，置 `verdict.action = "break"`、`verdict.failed = False`、`verdict.final_response = "正在处理车辆指令。"`、`verdict._turn_exit_reason = "text_response(vehicle_short_circuit)"`，使 `finalize_turn` 正常落库收尾并发射 `run.completed`，跳过第二次 LLM 推理。
- **真实运行时发现与配置加固**：在真实锁定版 Hermes `72c88037` 多轮测试中捕获到默认启用的后台 `auxiliary.title_generation` 会向模型端额外发送会话标题请求。已在 [config.vehicle.yaml.example](../../hermes/config.vehicle.yaml.example)、[start-demo.sh](../../scripts/start-demo.sh) 与测试配置中显式关闭 `auxiliary.title_generation`（`enabled: false`、`model_upgrade_enabled: false`），消除隐蔽二次模型调用。

### 验证结果（可计数模型测试服务 vs 真实百炼模型分列）

#### A. 单元测试 + 真实锁定版 Hermes `72c88037` + 可计数模型测试服务（模拟模型）
```bash
/Users/kirin/Documents/ChatGPT/personal_agent/.runtime/hermes-home/installs/b59ccf3b57118ba2/environments/caa4495d4a1446e8821e88cb9961e91b/venv/bin/python -m unittest -v hermes.test_turn_binding_adapter
VC04_REQUIRE_REAL_HERMES=1 go test -race -v ./integration -run 'TestVC04RealHermesSingleInferenceErrorsAndConcurrency' -count=1
```
- Python 适配层单测：**5/5 OK**（并发隔离、错误/伪造 `_meta`/非车控服务/多工具调用拦截、单次消费）。
- 真实 Hermes `72c88037` 运行时验证（`2.82s`）：

| 场景 | 语句 / 路径 | 模型请求数 | MCP 工具调用 | Run 状态与 SSE 事件 | 结果 |
| --- | --- | ---: | --- | --- | --- |
| 单条完整指令 + VC02 补全 | 「把空调风量调到3档」→ `ac_ctrl`（Go 补全 `power="on"`） | **1** | 1 次 `dispatch_vehicle_command`（`short_circuit=true`） | `completed`，SSE `[tool.started, tool.completed, run.completed]` | **PASS** |
| MCP 错误结果 | 禁用天窗车辆「打开天窗」→ `CAPABILITY_UNAVAILABLE` | **2** | 1 次 `dispatch_vehicle_command`（`isError=true`） | `completed`，未提前结束，模型返回错误说明 | **PASS** |
| 并发 Run A（短回路） | 「把车窗全部关上」→ `car_window_ctrl` | **1** | 1 次 `dispatch_vehicle_command`（`short_circuit=true`） | `completed`，`pending_dispatch` | **PASS** |
| 并发 Run B（非短回路） | 「打开座椅加热」→ `create_vehicle_task` | **2** | 1 次 `create_vehicle_task`（`short_circuit=false`） | `completed`，`pending_reply`，未被 Run A 提前结束 | **PASS** |

#### B. 真实百炼模型联调（单列：真实 Hermes `72c88037` + 真实 `deepseek-v4.1-flash-1017` 经本地计数反代）
```bash
VC04_LIVE_MODEL=1 go test -race -v ./integration -run 'TestVC04LiveBailianModelSingleInference' -count=1
```
- **语句**：「把车窗全部关上」
- **上游百炼 `/v1/messages` 请求数**：**1 次**
- **Go MCP 调用**：1 次 `window.car_window_ctrl`（`params: {"open_pct": "0"}`）
- **Run 耗时**：**3.33 s**
- **SSE 事件序列**：`[tool.started, tool.completed, run.completed]`
- **关联 ID**：`run_id=run_ff7c2529e90f4edeb41efc54854fe13e`，`task_id=T101`，`command_id=C88`

---

## 6. VC05 · 播报和联合验收

### 关键实现
- **受理后播报与快终态合并（[gateway.go](../../voice/gateway/gateway.go)、[connection.go](../../voice/gateway/connection.go)）**：
  - `Gateway` 新增可选 `Commands CommandStatusReader`、`AcceptWaitTimeout`、`FastResultMergeWindow`、`ResultPollInterval`（并在 [cmd/server/main.go](../../cmd/server/main.go) 接线）。
  - 指令登记后等待下游确认 `executing` 再由 Go 组织「指令已下发。」交由 S2S 播报；若可信终态在受理时或 `FastResultMergeWindow` 内快速到达，则清空中间受理文案并合并为**单次**终态结果播报。
  - `vehicleResultText` 与 `executor.FeedbackText` 均补全 19 项基础车控的中文结果反馈文案。

### 验证结果（模拟车辆/模型 vs 真实模型与真实 Qwen S2S 分列）

#### A. 全链路模拟车辆 + 真实锁定版 Hermes `72c88037` + SQLite + 可计数模型/TTS（6 项场景全覆盖）
```bash
go test -race -v ./voice/gateway -run TestVC05
VC04_REQUIRE_REAL_HERMES=1 go test -race -v ./integration -run 'TestVC05JointEndToEndAcceptance' -count=1
```
同会话连续 5 轮完整指令合计 **5 次模型请求（1.00 次/轮）**、**9 次 S2S 播报**，全部通过：

| 场景 | 语句 / 故障注入 | Hermes 模型请求 | S2S 播报次数与文案 | 分段耗时 | 关键关联 ID（节选） | 结果 |
| --- | --- | ---: | --- | --- | --- | --- |
| **S1 延迟回执成功** | 「把空调风量调到3档」→ 下游受理 → Webhook 延迟 `completed` | **1** | **2 次**：「指令已下发。」→「空调已调整完成。」 | `recall=1ms`，`hermes=620ms`，`dispatch=1ms`，`first_audio=751ms` | `run_a394a256…` / `T1217AD1F…` / `CA97A2AD…` / `DOWN-CA97A2AD…` / `CA97A2AD…:completed` | **PASS** |
| **S2 快终态合并** | 「把车窗全部关上」→ 下游立即返回 `completed` | **1** | **1 次**（合并）：「车窗已调整完成。」 | `first_audio=292ms` | `run_243aeb69…` / `TE5C5D58…` / `C702A59D…` / `C702A59D…:completed` | **PASS** |
| **S3 下游失败回执** | 「帮我锁车」→ 受理后 Webhook `failed (door ajar)` | **1** | **2 次**：「指令已下发。」→「车辆未能执行这条指令。」 | — | `C79655C0…` / `C79655C0…:failed` | **PASS** |
| **S4 超时未确认** | 「打开天窗」→ 受理后无回执超出 `ConfirmTimeout` | **1** | **2 次**：「指令已下发。」→「车辆执行结果暂未确认。」 | — | `C0C46C0D…` / `C0C46C0D…:result_unknown` | **PASS** |
| **S5 重复回执幂等** | 对 S1 `command_id` 重复投递 2 次 `completed` Webhook | **0** | **0 次新增播报**（事件与播报均幂等去重） | — | `CA97A2AD…` | **PASS** |
| **S6 断线重连与持久化回执** | 「打开后备箱」受理后断开 WS → 离线期间收到 `completed` → 重连 #1 补推播报并 `PlaybackAck` → 重连 #2 验证不复播 | **1** | **2 次**（受理 1 + 重连补播 1，重连 #2 **0 次**） | — | `CBB33962…` / `CBB33962…:completed` / `result-855a2c15…` | **PASS** |

#### B. 真实百炼模型 + 真实 Qwen Realtime S2S 朗读 + 模拟车控下游（单列）
```bash
VC05_LIVE=1 go test -race -v ./integration -run 'TestVC05LiveBailianAndQwenS2S' -count=1
```
- **环境说明**：真实锁定版 Hermes `72c88037` + 真实百炼 `deepseek-v4.1-flash-1017` + 真实 Qwen Realtime S2S（`SpeakWithStyle` 实时生成 24kHz PCM16 音频）+ 本地可控模拟业务 MCP 下游（非实车）。
- **实测指标**（语句：「把车窗全部关上」）：
  - 百炼 LLM 请求数：**1 次**
  - Qwen S2S 播报次数：**1 次**（快终态合并），Go 权威文案：`"车窗已调整完成。"`，产出真实 24kHz PCM16 音频 **76,800 字节（1.60 s）**
  - 分段耗时：`recall = 0 ms`，`hermes = 4,157 ms`，`qwen_s2s_first_byte = 1,141 ms`，`e2e_first_audio = 5,314 ms`，`e2e_total = 5,512 ms`
  - 关联 ID：`voice_turn_id=51f48134…` / `request_id=voice-51f48134…` / `run_id=run_de0b5ccf08d94deeb71b6a863afc28c5` / `task_id=T53123069002DA4DE` / `command_id=C1DD8412CC5786602` / `event_id=C1DD8412CC5786602:completed` / `playback_id=result-ccb9f5e3…`

---

## 7. 全量回归验证记录

```bash
go test -race ./... -count=1
go vet ./...
git diff --check
/Users/kirin/Documents/ChatGPT/personal_agent/.runtime/hermes-home/installs/b59ccf3b57118ba2/environments/caa4495d4a1446e8821e88cb9961e91b/venv/bin/python -m unittest -v hermes.test_turn_binding_adapter
```
- 全仓库 13 个 Go 测试包（含 `cmd/car-sim`、`cmd/h01probe`、`cmd/server`、`contract`、`integration`、`realtime/qwen`、`vehicle/catalog`、`vehicle/executor`、`vehicle/mcp`、`vehicle/runs`、`vehicle/tasks`、`vehicle/turns`、`voice/gateway`）在 `-race -count=1` 下**全部 PASS**。
- `go vet ./...` 与 `git diff --check` **零告警、零空白格式问题**。
- Hermes 适配层 Python 单测 **5/5 OK**。
