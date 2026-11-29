# 通用定时器底座优化设计文档（Demo 优先，分阶段安全收口）

> **文档状态**：设计草案（基于 `main` 基线 `e90bad6`）  
> **实施策略**：**先做阶段 1（Demo 通用底座 + 允许执行全部任务）**，快速打通「定时提醒 / 定时播报 / 定时车控 / 条件定时」全场景闭环；**阶段 2（安全分级、只读隔离、车控预冻结、防提示词注入）**在表结构与接口上预留演进位，后续逐步收口，不阻塞当前 Demo 验证。

---

## 1. 背景与现状问题

### 1.1 当前调度器现状（`e90bad6`）

当前仓库已在 `vehicle/scheduler/` 与 `vehicle/mcp/scheduled.go` 中落地了「条件型定时车控」底座（支持 SQLite / MySQL 持久化、4 协程租约认领、`GracePeriod = 1m` 超窗保护、重启恢复等）。但其业务模型被写死为单一场景——**「未来某时刻 + 单城市气温低于阈值 + 单个车控动作」**：

| 维度 | 当前实现（`e90bad6`） | 导致的局限（以「一分钟后提醒我，我要泡个面」为例） |
| --- | --- | --- |
| **任务模型 (`Spec`)** | 强制包含 `Schedule` + `Condition(outdoor_temperature_c < value)` + `Action(vehicle/catalog)` 三要素（`vehicle/scheduler/types.go:60-64`） | 无法保存纯提醒、无条件定时车控、定时天气/新闻播报等通用任务 |
| **意图与时间解析** | `Intent()` 强制同时命中 `timeIntent && conditionIntent`；且 `timeIntent` 不支持「一分钟后 / 30 秒后 / 半小时后 / 倒计时 / 提醒我」（`vehicle/scheduler/service.go:39-85`） | 相对短时提醒在创建阶段直接被拒 |
| **到点执行方式** | 写死仅调 `weather.search_local` 采集气温 → Go 比大小 → `Tasks.DispatchCommand` 下发车控（`vehicle/scheduler/service.go:250-318`） | 无法让 Hermes 灵活理解并执行非车控任务或复合定时任务 |
| **主动触达与播报** | 仅有 `vehicle_command_outbox` → `vehicle_result_events` 回执通道（强绑定 `command_id`） | 定时任务产出纯文本提醒或播报时，缺少推向 Web Demo SSE 与 `voice/gateway` 主动朗读的通道 |

### 1.2 两阶段演进策略

在 Demo 阶段如果一开始就按生产安全标准把所有任务拆成多套硬编码 DSL 和独立审批链，开发周期长且场景受限。因此明确拆为两阶段：

```mermaid
flowchart LR
    S1["阶段 1（当前 Demo 优先）<br/>通用定时器底座 + 到点喂给 Hermes Run<br/>允许执行全部任务 + 主动语音/SSE 播报"]
    --> S2["阶段 2（后续安全收口）<br/>按风险分级执行 + 车控预冻结<br/>只读权限隔离 + 防提示词注入 + 纯提醒零 LLM"]
```

- **阶段 1（本设计核心交付）**：
  - 定时器只关心 **「什么时候触发（时间/周期）」** 和 **「到点要做什么（`task_text` 自然语言任务指令）」**。
  - 到点后由 Go 调度器拉起一次**会话隔离的 Hermes Run**，直接把 `task_text` 喂给 Hermes，**允许 Hermes 自主调用全部已注册能力**（纯提醒回复、联网搜索、实时天气、单步/批量车控、车况/车书查询等）。
  - 补齐**主动消息推送与语音播报通道**，打通「一分钟后提醒我，我要泡个面」在 Web Demo 与语音网关上的完整体验。
  - 仅保留 4 条极轻量的**防失控工程护栏**（禁递归套娃建定时器、禁背景挂起追问、兼容 `guard.go` 条件子句、宽限期与单次超时），不限制正常任务能力。
- **阶段 2（预留扩展，后续叠加）**：
  - 在不推翻阶段 1 底座和表结构的前提下，逐步引入 `exec_mode` 分级执行器、敏感车控拦截、车控动作预冻结、外网/车控隔离防提示词注入、纯提醒直推免 LLM 优化（详见 §4）。

---

## 2. 阶段 1 总体架构与端到端链路

### 2.1 整体架构图

```mermaid
flowchart TD
    U["用户语音 / Web 文本<br/>例：一分钟后提醒我，我要泡个面"] --> TS["turns.Service<br/>实时对话轮次"]
    TS --> H1["Hermes Run（创建期）"]
    H1 -->|"MCP: create_scheduled_plan<br/>schedule + task_text"| MCP["Go MCP Server<br/>vehicle/mcp/scheduled.go"]
    MCP --> DB[("SQLite / MySQL<br/>scheduled_plans / scheduled_runs<br/>proactive_notifications")]
    MCP -->|"确定性确认文案"| TS

    subgraph Loop["Go 后台调度底座（复用现有 4 协程 + 租约认领）"]
        SCHED["scheduler.Service.Tick()<br/>到期认领 + GracePeriod 校验"]
    end

    DB <-->|"lease 认领 / 状态回写"| SCHED
    SCHED -->|"HandleScheduledTurn<br/>独立 HermesSessionID = timer-plan-run<br/>Input = task_text"| TS2["turns.Service<br/>定时触发专用入口"]
    TS2 --> H2["Hermes Run（执行期）<br/>开放全部已注册 MCP 工具"]

    H2 -->|"路径 A：触发车控写入<br/>dispatch_vehicle_command/batch"| OUTBOX["vehicle_command_outbox<br/>executor.Worker → vehicle_result_events"]
    H2 -->|"路径 B：产出文本提醒/查询播报<br/>无车控写入"| NOTIFY["持久化 proactive_notifications<br/>+ 写入 scheduled_runs.reply_text"]

    OUTBOX --> BUS["EventBus (Web Demo SSE)"]
    OUTBOX --> GW["voice/gateway<br/>空闲窗口 TTS/Qwen 朗读 + PlaybackAck"]
    NOTIFY --> BUS
    NOTIFY --> GW
```

### 2.2 关键设计取舍

1. **最大程度复用已有稳定底座**：
   - 继续使用现有 SQLite（WAL + `BEGIN IMMEDIATE`）/ MySQL（`FOR UPDATE SKIP LOCKED`）双兼容调度存储、4 协程轮询、租约恢复（`lease_token` / `lease_until`）与 `GracePeriod = 60s` 超窗保护。
   - 继续复用 `turns.Service` 的可信轮次绑定（`TurnHandle` + `HermesSessionID`）、`vehicle_capability_overview` 全景能力地图、BM25 预筛、事件观测（`OnEvent`）以及 `hermes/turn_binding_adapter.py` 单次推理短路机制。
2. **复用用户 `Scope`，隔离 `HermesSessionID`**：
   - 到点执行时保留原用户的 `contract.Scope{UserID, SessionID, VehicleID}`，从而让车控 Outbox、Web Demo SSE (`EventBus`) 与 `voice/gateway` 都能原样精准回推到原会话。
   - 同时为每次触发分配独立 Hermes 会话 `HermesSessionID = "timer-" + planID + "-" + runID`，避免定时任务被主对话历史干扰，也不污染主对话的近 10 轮窗口（`VEHICLE_HISTORY_MAX_TURNS=10`）。
3. **相对时间由 Go 服务端换算**：
   - 新增 `delay_seconds` 入参支持相对倒计时（「1 分钟后」「30 秒后」「半小时后」），由 Go 使用服务端可信时钟 `now.Add(delay)` 直接算出精确 `trigger_at`，彻底规避大模型做时间加减和时区换算的误差。

---

## 3. 阶段 1 详细设计（Demo 落地规范）

### 3.1 数据模型与表结构演进

现有 `vehicle/scheduler/schema.sql` 已经把任务配置放在 `scheduled_plans.spec_json` 中，非常适合平滑演进。

#### 3.1.1 通用任务 `Spec` 结构（`vehicle/scheduler/types.go`）

```go
type Schedule struct {
	Type         string    `json:"type"`                    // "once" | "daily" | "weekly"
	At           time.Time `json:"at"`                      // Go 归一化后的首次触发时刻（带时区）
	Timezone     string    `json:"timezone"`                // IANA 时区，默认 "Asia/Shanghai"
	DelaySeconds int       `json:"delay_seconds,omitempty"` // 创建期相对秒数（仅 once，服务端换算成 At）
}

type Spec struct {
	Kind     string   `json:"kind"`               // 阶段 1 固定 "prompt"（阶段 2 可扩展 "remind" | "readonly_agent" | "frozen_vehicle"）
	Schedule Schedule `json:"schedule"`
	TaskText string   `json:"task_text"`          // 到点后喂给 Hermes 的自然语言任务指令（必填，≤ 512 字符）
	Summary  string   `json:"summary,omitempty"`  // 简短展示摘要（如「泡面提醒」「关闭空调」）

	// 阶段 2 预留字段（阶段 1 留空，不启用）
	Condition *Condition `json:"condition,omitempty"`
	Action    *Action    `json:"action,omitempty"`
}
```

#### 3.1.2 `scheduled_runs` 扩展字段与新增主动通知表

在 `vehicle/scheduler/schema.sql` 中平滑扩展 `scheduled_runs`，并新增 `proactive_notifications` 表（同时兼容 SQLite 与 MySQL）：

```sql
-- 1. scheduled_plans 保持主结构不变（spec_json 兼容通用 prompt 任务）
--    状态沿用：active / paused / cancelled / finished

-- 2. scheduled_runs 扩展记录 Hermes Run 结果（Demo 调试与 list_scheduled_plans 展示）
--    注意：weather_handle 改为可空（阶段 1 不再强制每条定时任务走天气回调）
CREATE TABLE IF NOT EXISTS scheduled_runs (
    id VARCHAR(64) NOT NULL PRIMARY KEY,
    plan_id VARCHAR(64) NOT NULL,
    plan_revision BIGINT NOT NULL,
    scheduled_at BIGINT NOT NULL,
    status VARCHAR(32) NOT NULL,         -- running / completed / enqueued / missed / failed / paused / cancelled
    lease_token VARCHAR(64),
    lease_until BIGINT,
    hermes_run_id VARCHAR(64),           -- 本次触发对应的 Hermes Run ID
    command_id VARCHAR(64),              -- 若 Hermes 触发了车控写操作，关联 vehicle_command_outbox
    notification_id VARCHAR(64),         -- 若 Hermes 返回文本提醒/播报，关联 proactive_notifications
    reply_text TEXT,                     -- 本次触发最终回复文本（用于列表查询与审计）
    error_message TEXT,                  -- 失败原因简述
    finished_at BIGINT,
    UNIQUE (plan_id, scheduled_at),
    UNIQUE (status, lease_until, id),
    FOREIGN KEY (plan_id) REFERENCES scheduled_plans(id)
);

-- 3. 新增主动通知表：承载定时提醒、定时查询播报等无 command_id 的主动触达消息
CREATE TABLE IF NOT EXISTS proactive_notifications (
    notification_id VARCHAR(64) NOT NULL PRIMARY KEY,
    scope_key CHAR(64) NOT NULL,
    user_id VARCHAR(128) NOT NULL,
    session_id VARCHAR(128) NOT NULL,
    vehicle_id VARCHAR(128) NOT NULL,
    source VARCHAR(32) NOT NULL,         -- "scheduler"（后续可扩展系统通知）
    plan_id VARCHAR(64) NOT NULL,
    run_id VARCHAR(64) NOT NULL,
    text TEXT NOT NULL,
    created_at BIGINT NOT NULL,
    expires_at BIGINT NOT NULL,          -- 超过有效期不再补播（Demo 默认 10 分钟）
    UNIQUE (plan_id, run_id)
);
CREATE INDEX IF NOT EXISTS proactive_notifications_scope_idx
    ON proactive_notifications (scope_key, created_at, notification_id);
```

> **迁移策略（Demo 阶段）**：对于本地 SQLite 开发库，如果检测到旧版 `scheduled_runs` 缺列（如无 `reply_text`），启动时通过兼容 DDL（或按版本重建仅用于 Demo 的 `scheduled_*` 表）平滑升级；`scheduled_plans` 表头无需变更。

---

### 3.2 MCP 工具契约简化（`vehicle/mcp/scheduled.go`）

继续沿用已注册的 3 个工具名（`create_scheduled_plan`、`list_scheduled_plans`、`update_scheduled_plan`），降低对现有提示词、前端和联调脚本的改动面，仅升级 `create_scheduled_plan` 的入参 Schema：

| 工具名 | 读写属性 | 阶段 1 入参 | 说明 |
| --- | --- | --- | --- |
| `create_scheduled_plan` | 写 | `schedule`（`type`, `delay_seconds` 或 `at`, `timezone`）、`task_text`、`summary`（可选） | 创建任意定时提醒或定时任务，**不再要求 `condition` 与 `action`** |
| `list_scheduled_plans` | 只读 | `{}` | 返回当前用户/车辆的定时列表、下次触发时间、`task_text` 及最近一次执行结果（含 `status`、`reply_text`、`command_id`） |
| `update_scheduled_plan` | 写 | `plan_id`、`operation`（`pause` / `resume` / `cancel`） | 沿用现有暂停、恢复、取消逻辑 |

#### `create_scheduled_plan` 校验规则（Demo 轻量版）

1. **时间校验与归一化**：
   - 若提供 `delay_seconds`：要求 `type == "once"` 且 `1 <= delay_seconds <= 7*24*3600`（最长 7 天），由 Go 计算 `schedule.At = now.Add(time.Duration(delay_seconds) * time.Second).In(loc)`；若未传 `timezone`，默认补 `Asia/Shanghai`。
   - 若提供 `at`：要求为未来合法 RFC3339 时刻（`at > now`），校验 `timezone` 合法（缺省默认 `Asia/Shanghai`）。
   - `delay_seconds` 与 `at` 必须且只能二选一（或同时提供时报错避免歧义）。
2. **任务文本校验**：
   - `task_text` 去除首尾空白后必填，长度限制 `1..512` 字符。
   - `summary` 可选，缺省截取 `task_text` 前 40 字符作为摘要。
3. **意图校验放宽**：
   - 放开原 `Intent()` 必须含条件词的限制；扩展 `timeIntent` 正则覆盖相对时间与提醒表达（`秒后|分钟后|分后|小时后|半小时后|一刻钟后|倒计时|提醒我|叫我|闹钟|定时|稍后`），只要命中时间/提醒意图即可创建。
4. **确认文案（`CreateReply`）**：
   - 由 Go 侧基于持久化后的记录生成确定性确认回复，例如：
     - 相对短时一次性任务：`定时任务已设置，将在 15:02（1 分钟后）执行：泡面提醒。`
     - 周期/绝对时间任务：`定时任务已设置，将在 5 月 1 日 08:00（每天）执行：杭州低于 20 度开空调。`

---

### 3.3 到点触发与 Hermes Run 编排

#### 3.3.1 租约与宽限期参数调整

现有 `leasePeriod = 45s` 是为单次天气查询（25s 超时）设计的。阶段 1 到点后 Hermes 可能需要先联网查天气再调车控工具，建议调整为：

- `GracePeriod = 60 * time.Second`（保持不变：超过计划时间 60 秒才被认领则标记 `missed`，绝不误补跑过期任务）
- `leasePeriod = 75 * time.Second`（略大于单次 Hermes Run 超时上限，避免长推理过程中租约过期被其他协程重复抢占）
- 单次定时 Hermes Run 超时：`45 * time.Second`

#### 3.3.2 `turns.Service` 增加定时触发专用入口

在 `vehicle/turns/service.go` 中新增 `HandleScheduledTurn`（与 `HandleVehicleTurn` 共享核心 `register` / `run` / `reply` 流水线，仅通过内部选项控制以下 4 处差异）：

| 维度 | 实时对话（`HandleVehicleTurn`） | 定时触发（`HandleScheduledTurn`） |
| --- | --- | --- |
| `Scope` | 用户当前 `{UserID, SessionID, VehicleID}` | 定时计划保存的原 `{UserID, SessionID, VehicleID}` |
| `VoiceTurnID` / `RequestID` | `voice-<id>` / `text-<id>` | `timer-<run_id>` / `timer-<run_id>` |
| `FinalTranscript` | ASR 转写或用户输入 | `{ProviderSessionID: "scheduler", InputItemID: run_id, Text: job.Spec.TaskText}` |
| `HermesSessionID` | `vehicle-<scopeKey>`（共享近 10 轮历史） | `timer-<plan_id>-<run_id>`（**完全隔离的新会话**） |
| 注入 `pending_tasks` | 注入最近 3 条未过期待办 | **不注入（空列表）**，避免误续办实时对话中的未完成追问 |
| `Instructions` 附加头 | 实时语音车控规则 | 附加定时执行声明（见下文），仍携带 `vehicle_capability_overview`、BM25 `candidate_tools` 及全部已注册 MCP 工具 |

定时触发附加到 `Instructions` 顶部的引导语示例：

```text
[定时任务自动触发] 当前已到达用户预先设定的执行时间（本地时间：2026-05-01 08:00 Asia/Shanghai）。
请直接执行下方任务指令，并调用所需工具（如车控、天气、联网搜索等）；如仅需提醒或播报，请直接输出简短、自然的中文口语播报内容。
硬约束：
1. 本次为后台自动触发，禁止向用户反问或发起缺参追问。
2. 禁止再次创建新的定时任务。
3. 若任务包含条件且条件不满足，不要执行车控动作，简短口语说明结果即可。
```

#### 3.3.3 `scheduler.Service.Tick()` 阶段 1 执行主流程

```go
// 伪代码示意：vehicle/scheduler/service.go
1. claim(ctx, now) 原子认领到期任务（沿用现有 SQLite/MySQL 租约机制）；若已超 GracePeriod 直接标 missed 返回。
2. 幂等恢复检查：
   - 若该 requestID ("timer-" + j.ID) 在 Tasks 中已有 CommandID → 唤醒 worker 并完成为 enqueued；
   - 若 proactive_notifications 中已有 (plan_id, run_id) → 直接完成为 completed。
3. 再次核验 plan.Status == Active（若已被用户取消/暂停，直接收口）。
4. 调用 turns.Service.HandleScheduledTurn(runCtx, ScheduledTurnRequest{
       Scope:           j.plan.Scope,
       PlanID:          j.plan.ID,
       RunID:           j.ID,
       TaskText:        j.plan.Spec.TaskText,
       ScheduledAt:     j.ScheduledAt,
       Timezone:        j.plan.Spec.Schedule.Timezone,
   })
5. 按返回结果分流：
   - 分支 A（reply.CommandID != "" 或 reply.BatchSize > 0）：
     车控指令已由 MCP 写入 vehicle_command_outbox 并通知 executor.Worker。
     将 scheduled_runs 标记为 enqueued（记录 hermes_run_id、command_id、reply_text）。
     若同时有辅助文本（通常短路回复已由车控回执闭环覆盖），不重复发通知。
   - 分支 B（reply.CommandID == "" 且 strings.TrimSpace(reply.Text) != ""）：
     写入 proactive_notifications（expires_at = now + 10m），
     回调 OnNotification(notif) 推送至 Web Demo EventBus，
     将 scheduled_runs 标记为 completed（记录 hermes_run_id、notification_id、reply_text）。
   - 分支 C（执行异常 / Hermes 失败）：
     将 scheduled_runs 标记为 failed（记录 error_message），Demo 阶段不无限重试。
```

> **提示**：对于 `cmd/server/main.go` 中现有的 `worker.BeforeSend = scheduled.BeforeSend`，阶段 1 需同步识别 `timer-` 前缀（或保留对 `scheduled-` 与 `timer-` 双前缀兼容），在指令真正发往车辆前继续做「是否被取消/是否超宽限期」兜底校验。

---

### 3.4 Demo 阶段的 4 条最小防失控护栏

虽然阶段 1 明确「允许执行所有任务」，但以下 4 条最小工程护栏必须一并落地，它们**不会限制任何业务场景**，但能避免 Demo 现场出现死循环、误拦截或状态污染：

1. **禁止定时任务递归创建定时任务**：
   - 在 `vehicle/mcp/scheduled.go` 的 `create_scheduled_plan` 入口检测：若 `strings.HasPrefix(turn.RequestID, "timer-")`，直接返回 `InvalidArgument("scheduled runs cannot create new timers")`，彻底防止定时任务套娃死循环。
2. **禁止定时任务创建 `pending_reply` 追问挂起**：
   - 在 `vehicle/mcp/server.go` 的 `create_vehicle_task` 入口检测：若 `strings.HasPrefix(turn.RequestID, "timer-")`，返回明确业务错误（如 `"定时任务为后台触发，无法发起追问，请直接播报说明缺少的参数"`），引导 Hermes 直接产出语音说明，而不是在数据库留下幽灵待办。
3. **`vehicle/mcp/guard.go` 条件子句兼容（关键避坑点）**：
   - 当前 `guard.go:20-26` 将 `"查一下"`、`"查查"` 列为 `readOnlyQueryMarkers`，且 `verifyUtteranceAlignment` 会从整句抽取裸数字。若定时任务文本为 `"查一下杭州气温，低于 20 度就打开空调"`，直接进 `evaluateWriteIntent` 会被 `"查一下"` 误判为只读查询，或把阈值 `20` 误判成空调设定温度。
   - **处理方式**：当 `strings.HasPrefix(turn.RequestID, "timer-")` 且文本包含条件分隔词（`"那么"` / `"就"` / `"则"`）时，进入 `evaluateWriteIntent` 前自动切取条件分隔词之后的动作子句（复用现 `vehicle/mcp/scheduled.go:42-47` 已验证的逻辑），确保「查天气 + 条件开空调」在阶段 1 畅通无阻。
4. **超时与超窗不补发**：
   - 保留 `GracePeriod = 60s` 与 45s Run 超时。若服务宕机 10 分钟后重启，到点早已过期的泡面提醒或定时关空调标记为 `missed`，不突然补播/补控。

---

### 3.5 主动结果触达与语音播报闭环

这是打通「一分钟后提醒我，我要泡个面」体验的核心缺口。阶段 1 同时打通 **Web Demo 前端** 与 **车端语音网关** 两条触达路径：

#### 3.5.1 Web Demo SSE 实时推送（`cmd/server/events.go`）

1. **执行过程透明可见**：
   - `turnChannel(turn)` 新增识别 `turn.FinalTranscript.ProviderSessionID == "scheduler"` → 返回 `channel = "scheduler"`。
   - 由于 `HandleScheduledTurn` 复用 `turns.Service` 且携带原 `Scope`，其 `catalog.recall`、`hermes.run`、`mcp.tool`、`turn.reply` 步骤会自动通过 `EventBus.HandleTurnEvent` / `HandleHermesStreamEvent` / `HandleMCPToolEvent` 推到当前浏览器的 SSE 流，右侧执行链路面板无需大改即可实时看到「定时触发」的完整工具调用过程。
2. **对话流自动弹出提醒气泡**：
   - 当分支 B 持久化 `proactive_notifications` 后，触发 `EventBus.PublishProactiveNotification(notif)`，发布：
     - `message.upsert`：`message_id = "notify:" + notif.ID`，`role = "assistant"`，`channel = "scheduler"`，`text = notif.Text`（浏览器聊天区立刻展示提醒消息，刷新页面时由 `GET /api/state` 也能恢复）。
     - `timer.triggered`（可选轻量状态事件）：通知前端刷新定时器状态列表。

#### 3.5.2 语音网关主动播报（`voice/gateway/connection.go`）

直接复用 `voice/gateway` 现有的**空闲窗口播报 + 持久化回执防重播**机制，改动极小：

1. **定义只读通知读取接口（`contract/`）**：
   ```go
   type ProactiveNotification struct {
       NotificationID string
       Scope          contract.Scope
       PlanID         string
       RunID          string
       Text           string
       CreatedAt      time.Time
       ExpiresAt      time.Time
   }

   type NotificationReader interface {
       ListActiveNotifications(ctx context.Context, scope contract.Scope, now time.Time) ([]ProactiveNotification, error)
   }
   ```
2. **复用 `refreshResults(true)` 空闲调度窗口**：
   - 在 `voice/gateway/connection.go` 的 `refreshResults(true)` 中（已在 `recording == nil && current == nil && playing == nil` 才触发，绝不抢用户说话或打断当前播报）：
     - 先处理车辆结果事件（`result-*`）；
     - 若当前没有启动车控结果播报，则调用 `c.gateway.Notifications.ListActiveNotifications(ctx, c.scope, now)`，按 `CreatedAt` 升序遍历；
     - 为每条通知生成确定性 `playbackID = "notify-" + digest(scope..., notif.NotificationID)`；
     - 检查 `vehicle_playback_receipts`（沿用现有 `c.receipts.IsResultPlaybackSettled` 或同表查询）与内存 `c.state` 是否已播报确认；
     - 未播报则调用现有 `c.startPlaybackWithMeta(playbackID, ...)` + `c.synthesize(j, notif.Text, true)`（复用 Qwen S2S 音色 / 本机 TTS 朗读），并将 `playbackSource("notify-...")` 标记为 `"notify"`。
3. **持久化防重播**：
   - 在 `settlePlayback`（`voice/gateway/connection.go:642`）将持久化条件从 `strings.HasPrefix(id, "result-")` 扩展为 `strings.HasPrefix(id, "result-") || strings.HasPrefix(id, "notify-")`，复写现有 `vehicle_playback_receipts` 表。
   - 如此一来：正常播完收到 `PlaybackAck` 或被用户插话打断后，都会落盘回执，断线重连后**绝不重复播报同一条泡面提醒**；若触发时语音暂时断连，只要在 `expires_at`（10 分钟）内重连，也会自动补播一次。

---

### 3.6 系统提示词更新（`hermes/prompts/vehicle_system_prompt.md`）

将当前第 12–16 行的 `## 条件定时车控` 升级为 `## 定时提醒与定时任务`：

```markdown
## 定时提醒与定时任务

- 当用户要求在未来某个时间提醒某事、定时播报信息、定时执行车控或满足条件时执行车控，均调用 `mcp__vehicle__create_scheduled_plan`。
  - **相对时间**（如「一分钟后」「30 秒后」「半小时后」）：设置 `schedule.type="once"`，直接填写 `schedule.delay_seconds`（整数秒），由服务端按当前时钟精确换算，不要自行推算 `at`。
  - **绝对或周期时间**（如「明早 8 点」「每天晚上 10 点」「每周一早上 7 点半」）：依据服务提供的 UTC 参考时刻换算为 `Asia/Shanghai` 时区的 RFC3339 局部时间填入 `schedule.at`，并设置 `type` 为 `once`/`daily`/`weekly`。
- `task_text` 必须写成**到点后可直接执行的清晰、自包含中文指令**，去掉「一分钟后」「明早 8 点」等触发时间前缀：
  - 例 1：「一分钟后提醒我，我要泡个面」→ `delay_seconds: 60`, `task_text: "提醒用户：一分钟时间到了，你的泡面可以吃了"`, `summary: "泡面提醒"`
  - 例 2：「2 分钟后把空调关了」→ `delay_seconds: 120`, `task_text: "关闭空调"`, `summary: "关闭空调"`
  - 例 3：「明早 8 点，杭州低于 20 度就开空调」→ `at: "<明早08:00+08:00>"`, `task_text: "查询杭州实时气温，如果低于20摄氏度就打开空调；如果不低于20摄氏度，简要告知当前气温无需开空调"`, `summary: "杭州低于20度开空调"`
- 创建阶段只保存任务，绝不立即执行定时动作；调用工具成功后直接确认设置成功。
- 查定时列表与执行结果调用 `mcp__vehicle__list_scheduled_plans`；暂停、恢复、取消时先查列表定位唯一 `plan_id`，再调用 `mcp__vehicle__update_scheduled_plan`。
```

---

### 3.7 端到端 Demo 演示链路走查

| 场景 | 用户原话 | 创建期工具调用 | 到点后 Hermes Run 行为 | 结果触达方式 |
| --- | --- | --- | --- | --- |
| **用例 1：纯提醒** | 「一分钟后提醒我，我要泡个面」 | `create_scheduled_plan(once, delay_seconds=60, task_text="提醒用户：一分钟时间到了，你的泡面可以吃了")` | 不调用车控/搜索工具，直接输出自然口语：「一分钟时间到了，你的泡面可以吃了，小心烫哦。」 | 分支 B → `proactive_notifications` → Web Demo SSE 弹气泡 + `voice/gateway` 主动朗读 |
| **用例 2：无条件定时车控** | 「2 分钟后把空调关了」 | `create_scheduled_plan(once, delay_seconds=120, task_text="关闭空调")` | 命中 `hvac.set_power`（或 `ac_ctrl`），调用 `dispatch_vehicle_command(power=off)` 并触发单次推理短路 | 分支 A → `vehicle_command_outbox` → 模拟/真实车控回执 → `vehicle_result_events` → SSE + 语音播报「空调关好了。」 |
| **用例 3：条件查天气联动车控** | 「明早 8 点，杭州低于 20 度就开空调」 | `create_scheduled_plan(once, at="...T08:00:00+08:00", task_text="查询杭州实时气温，如果低于20摄氏度就打开空调...")` | 先调 `mcp__weather__weather_search_local(area="杭州")`：<br>• 若 `< 20°C` → 调 `dispatch_vehicle_command` 开空调（走分支 A）<br>• 若 `≥ 20°C` → 不控车，输出「杭州现在 24 度，不低于 20 度，就不帮你开空调了」（走分支 B） | 分支 A 走车控回执闭环；分支 B 走主动语音/SSE 播报 |
| **用例 4：定时信息播报** | 「1 分钟后帮我查一下今天杭州天气并播报」 | `create_scheduled_plan(once, delay_seconds=60, task_text="查询今天杭州天气并用简短口语播报")` | 调 `mcp__weather__weather_search_local` → 总结成简短口语天气播报 | 分支 B → `proactive_notifications` → SSE + 主动语音朗读 |

---

### 3.8 阶段 1 代码改动清单与验收标准

#### 预计涉及文件（改动收敛在现有模块内）

1. `contract/`：新增 `ProactiveNotification` 结构与 `NotificationReader` 接口。
2. `vehicle/scheduler/schema.sql`、`types.go`、`store.go`、`service.go`：
   - 演进 `Spec`（支持 `kind="prompt"`、`delay_seconds`、`task_text`、`summary`）；
   - 扩展 `scheduled_runs` 并新增 `proactive_notifications` 存取方法；
   - `Tick()` 改为调用 `turns.Service.HandleScheduledTurn`，按分支 A/B 收口并回调 `OnNotification`；
   - 放宽 `Intent()` 以支持相对短时与纯提醒；更新 `CreateReply()` 确认文案。
3. `vehicle/turns/service.go`：新增 `HandleScheduledTurn`（隔离 `HermesSessionID`、跳过 `pending_tasks` 注入、附加定时触发说明、`channel="scheduler"`）。
4. `vehicle/mcp/scheduled.go`、`vehicle/mcp/server.go`、`vehicle/mcp/guard.go`：
   - 简化 `create_scheduled_plan` Schema；
   - 增加「禁递归创建定时器」「禁定时任务创 `pending_reply`」「条件子句动作段提取」3 处轻量护栏。
5. `voice/gateway/gateway.go`、`voice/gateway/connection.go`：接入 `Notifications NotificationReader`，在空闲窗口播报 `notify-*` 并落盘 `vehicle_playback_receipts`。
6. `cmd/server/main.go`、`cmd/server/events.go`、`cmd/server/web_api.go`：注入 `turnService` 与 `OnNotification`、`EventBus` 推送 `message.upsert`，并在 `GET /api/state` 透出最近定时提醒。
7. `hermes/prompts/vehicle_system_prompt.md`：更新定时任务提示词规则。

#### Demo 验收清单

- [ ] **相对短时纯提醒**：说/输入「一分钟后提醒我，我要泡个面」，创建返回精确确认时刻；约 60s 后 Web Demo 聊天流自动弹出提醒消息，若语音连接在线则自动朗读且不重播。
- [ ] **无条件定时车控**：输入「10 秒后把空调打开」（测试可用短秒数），到点自动入队 Outbox、模拟车端完成执行并更新遥测与语音回执。
- [ ] **条件定时联动**：输入「15 秒后查杭州天气，低于 20 度就开空调」，验证条件满足时下发车控、条件不满足时仅主动播报当前气温且不控车。
- [ ] **列表与生命周期管理**：「查看我的定时任务」「取消那个泡面提醒」能正确查询与取消，已取消任务到点不触发。
- [ ] **防失控验证**：定时器触发期间无法递归新建定时器；服务停机超过 60s 再重启，过期任务标记 `missed` 不误触发；语音断线重连后已播报提醒不重复播报。
- [ ] **双存储与回归测试**：`go test -race ./... -count=1` 全绿，SQLite 与 MySQL Schema 兼容。

---

## 4. 阶段 2 规划：后续生产安全与成本收口（Roadmap）

> 本节内容**不在当前 Demo 阶段实现**，但阶段 1 的 `Spec.Kind`、预留字段与表结构已为其留好升级位，后续可逐项平滑叠加，无需推翻底座。

### 4.1 风险分级执行器（按 `Spec.Kind` 路由）

阶段 1 将所有定时任务统一交由全权限 Hermes Run 执行；进入准生产阶段后，拆分为 3 条分级执行路径：

| `Spec.Kind` | 典型场景 | 阶段 2 执行方式 | 核心收益 |
| --- | --- | --- | --- |
| `remind` | 「一分钟后提醒我泡面」「每天 9 点提醒吃药」 | **零 LLM 直推**：Go 调度器到点直接把创建时保存的提醒文案写入 `proactive_notifications` 并播报 | 0 Token 成本、毫秒级触达、100% 确定性不跑偏 |
| `readonly_agent` | 「明早 8 点播报杭州天气和头条新闻」 | **只读 Hermes Run**：到点启动隔离 Run，但 Go MCP 对该 Run 禁用全部车控写工具（`dispatch_*` / `create_vehicle_task` 全部拒绝） | 既保留大模型整理总结能力，又彻底阻断外网内容诱导控车 |
| `frozen_vehicle` | 「10 分钟后关空调」「明早 8 点杭州低于 20 度开空调」 | **创建期预冻结 + Go 权威执行**：创建时通过 `catalog` + `guard.go` 冻结 `Action(device, tool, params)`；到点若需查外部条件，采用可信回调采集（复用现 `weather.go` 思路）并由 Go 侧硬判定后再调 `Tasks.DispatchCommand` | 杜绝模型到点临场幻觉改动作/改参数，彻底免疫外网提示词注入 |

### 4.2 生产级安全限制清单（后续逐步补齐）

1. **抗外网提示词注入（Prompt Injection 隔离）**：
   - 阶段 1 中联网/天气结果与车控写工具共存于同一个定时 Hermes Run，理论上面临恶意网页内容诱导误控车的风险；
   - 阶段 2 通过「`readonly_agent` 禁写」与「`frozen_vehicle` 数据采集/动作下发解耦」彻底切断注入链路。
2. **敏感车控定时拦截**：
   - 恢复 `operation.Guard.SensitiveConfirm` 校验，禁止门锁解锁（`car_lock_ctrl`）、前后备箱开启、充电枪解锁等高安全等级操作被后台无人值守定时执行。
3. **车控授权与车辆状态强校验**：
   - 定时车控执行前二次校验用户-车辆绑定关系（解绑即自动 `pauseUnbound`）与车辆在线状态，离线明确记 `vehicle_offline` 并给用户发失败提醒，而非静默丢弃。
4. **防滥用配额与风控**：
   - 单 `Scope` 活跃定时器数量上限（如 20 条）；
   - 周期任务最小间隔限制与连续失败自动熔断暂停；
   - 完善 `scheduled_runs` 审计日志留存与定时清理任务（TTL 清理过期通知与历史运行记录）。
5. **调度唤醒优化（可选）**：
   - 阶段 1 沿用 1s 轮询即可满足 Demo 体验（误差 ≤ 1s）；阶段 2 可在单机/多副本下引入事件唤醒或时间轮预取，进一步降低空转 SQLite/MySQL 读 QPS。
