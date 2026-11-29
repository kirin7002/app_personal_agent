# app_personal_agent

基于 **Go 语音/车控服务 + Hermes 运行时 + 百炼 Qwen Realtime** 的车端个人 Agent（当前处于 Demo 阶段，默认使用内置 SQLite 与模拟车辆通道）。

完整架构、契约、H01–H09 验证报告与优化路线图见 [doc/README.md](./doc/README.md)。

---

## 快速启动 Demo

### 1. 一键启动（Go 服务 + Hermes）

需提前准备好百炼 `DASHSCOPE_API_KEY` 以及 H01 锁定的 Hermes 运行时（`vgit.72c8803` / `mcp==2.3.0`）：

```bash
export DASHSCOPE_API_KEY="<your-dashscope-api-key>"
export HERMES_PYTHON="/path/to/hermes-venv/bin/python"
export HERMES_AGENT_DIR="/path/to/hermes-agent"

./scripts/start-demo.sh
```

脚本会自动：
1. 编译并启动 [cmd/server](./cmd/server)（默认监听 `127.0.0.1:8080` 对外网关、`127.0.0.1:18080` 内部 MCP，使用 `./data/vehicle-demo.sqlite`）；
2. 通过 [hermes/gateway_launcher.py](./hermes/gateway_launcher.py) 拉起隔离配置的 Hermes Gateway（端口 `8642`）；
3. 启动内置 `ExpiryWorker` 与 `executor.Worker`（默认 `SIM_MODE=auto_complete`，模拟车辆自动执行并返回完成回执）。

Hermes 同时接入百炼联网搜索 `WebSearch` 和天气 `market-cmgjmcp00074931`，使用 `DASHSCOPE_API_KEY` 鉴权。在车控页面可以问「联网搜索阿里云百炼 MCP 官方文档」或「查一下杭州现在的天气」。天气工具查询指定地点的实时天气，预报走联网搜索。 [百炼 MCP 外部调用](https://docs.bailian.console.aliyun.com/zh/model-studio/mcp-external-calls)

条件定时车控支持一次、每天、每周的计划。可说「明早八点，杭州低于二十度就开空调」，然后用「查一下我的定时任务」查看计划及最近一次执行。计划和执行记录保存在当前数据库。识别侧连接原车控 MCP，到点由 Go 启动独立 Hermes Run 查实时天气。模拟车辆通道可用于测试创建、触发、车控与回执。

通过 `scripts/start-demo.sh` 启动会自动配置内部天气回传地址。手动运行 Hermes 时需要设置 `VEHICLE_MCP_SERVICE_TOKEN` 和 `SCHEDULED_WEATHER_CALLBACK_URL`，后者指向 Go 内部监听的 `/internal/scheduled-weather`。日程只采用天气工具返回的带地点、温度和观测时间的实况。真实车控通道需要提供可信的车辆在线状态后才能执行定时车控。MySQL 使用限制 DDL 权限的运行账户时，先应用 [定时任务表](vehicle/scheduler/schema.sql)。

### 2. 文字接口体验（两轮关窗）

```bash
# 第一轮：缺参进入 pending_reply 并返回追问
curl -N -X POST http://127.0.0.1:8080/voice/utterances \
  -H 'Authorization: Bearer demo-token' \
  -H 'Content-Type: application/json' \
  -d '{"session_id":"car-test","vehicle_id":"sim-car","request_id":"demo-1","text":"把车窗关一下"}'

# 第二轮：补全位置并触发模拟车控下发与回执
curl -N -X POST http://127.0.0.1:8080/voice/utterances \
  -H 'Authorization: Bearer demo-token' \
  -H 'Content-Type: application/json' \
  -d '{"session_id":"car-test","vehicle_id":"sim-car","request_id":"demo-2","text":"左后窗"}'

# 查看模拟车况与结果事件
curl -s 'http://127.0.0.1:8080/debug/state?session_id=car-test&vehicle_id=sim-car' \
  -H 'Authorization: Bearer demo-token'
```

> 若希望手动演示两阶段回执，可在启动时设置 `SIM_MODE=accepted_only`，下发后通过 `POST /debug/receipt`（`{"command_id":"...","status":"completed"}`）注入车辆完成回执。

### 3. 语音接口体验（`car-sim` 模拟车端）

```bash
# 生成测试普通话 16 kHz PCM 样本（macOS）
./scripts/car-audio-samples.sh /tmp/car-samples

# 两轮语音关窗并等待车辆执行完成播报（24 kHz PCM 保存在 /tmp/car-out）
CAR_SIM_TOKEN=demo-token go run ./cmd/car-sim \
  -url ws://127.0.0.1:8080/voice/audio \
  -wait-result \
  -out /tmp/car-out \
  /tmp/car-samples/close-window.pcm \
  /tmp/car-samples/rear-left.pcm
```

---

## 常用配置项（`cmd/server`）

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `LISTEN_ADDR` | `127.0.0.1:8080` | 对外网关地址（`/voice/audio`、`/voice/utterances`、`/healthz`、`/debug/*`） |
| `MCP_LISTEN_ADDR` | `127.0.0.1:18080` | 内部 MCP 地址（`POST /mcp`） |
| `SQLITE_PATH` | `data/vehicle-demo.sqlite` | SQLite 文件路径（`MYSQL_DSN` 为空时使用） |
| `MYSQL_DSN` | 空 | 可选 MySQL DSN，设置后替代 SQLite |
| `HERMES_BASE_URL` | `http://127.0.0.1:8642` | Hermes Runs API 地址 |
| `HERMES_API_KEY` | 必填 | Hermes Runs API Bearer Key（也兼容 `API_SERVER_KEY`） |
| `VEHICLE_MCP_SERVICE_TOKEN` | 必填 | Go MCP 服务间鉴权 Token |
| `DEMO_AUTH_TOKEN` | `demo-token` | Demo 端调用 `/voice/*` 与 `/debug/*` 的 Bearer Token |
| `DASHSCOPE_API_KEY` | 可选 | 配置后启用 `/voice/audio`（未配置时仅启用文字接口） |
| `CATALOG_MODE` | `basic` | 车控能力目录：`basic`（默认 19 项基础车控，含全车 `car_window_ctrl`）/ `demo`（6 项单窗演示）/ `business`（全量 31 项） |
| `SIM_MODE` | `auto_complete` | 模拟车辆模式：`auto_complete` / `accepted_only` / `retryable_once` / `rejected` |
| `TTS_MODE` | `auto`（脚本默认 `qwen`） | 播报 TTS：`qwen`（固定 Qwen 音色）/ `auto` / `say` / `tone` |
| `DASHSCOPE_VOICE` | `longanlingxin_v3.1` | 固定的 Qwen Realtime 播报音色 |

## 运行测试

```bash
go test -race ./... -count=1
go vet ./...
```
