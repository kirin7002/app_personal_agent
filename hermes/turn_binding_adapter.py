"""Minimal Hermes runtime adapter for trusted per-turn MCP metadata propagation (H01).

Target Hermes version: vgit.72c8803 (2026.9.24), MCP Python SDK 2.3.0.

Why this adapter exists:
  Upstream Hermes vgit.72c8803 only supports static per-connection MCP HTTP headers
  configured in config.yaml and invokes `ClientSession.call_tool(tool_name, arguments=args)`
  without per-run headers or `meta=`. It also dispatches MCP tool calls onto a shared
  background event loop (`mcp-event-loop`) that does not inherit the calling turn's
  contextvars. Therefore stock Hermes cannot prove to Go MCP which authenticated user,
  session, vehicle, and candidate snapshot originated a `tools/call` without trusting
  model-controlled inputs.

How this adapter solves it without modifying upstream Hermes source files:
  1. Inbound `POST /v1/runs`: reads `X-Vehicle-Turn-Handle` and
     `X-Vehicle-Hermes-Session-ID` from trusted HTTP request headers (never from `input`,
     `instructions`, or model-visible arguments) and registers them keyed by `run_id`
     and session-authority `admission_id` before execution starts.
  2. Execution binding: binds a run-isolated ContextVar on both the direct executor
     path (`_run_agent_sync`) and the durable `session_authority` path
     (`_admission_scope`).
  3. Outbound MCP `tools/call`: captures the active turn metadata on the agent thread
     BEFORE crossing onto `mcp-event-loop`, then attaches it to:
       - Outgoing HTTP request headers (`X-Vehicle-Turn-Handle`,
         `X-Vehicle-Hermes-Session-ID`) via an `httpx` async request hook (explicitly
         stripping those headers when no turn metadata is bound to prevent bleed across
         pooled HTTP connections), AND
       - MCP JSON-RPC `params._meta` (`vehicle.turn_handle`,
         `vehicle.hermes_session_id`) via `ClientSession.call_tool(..., meta=...)`.
"""

from __future__ import annotations

import contextlib
import contextvars
import functools
import inspect
import json
import logging
import os
import threading
from dataclasses import dataclass
from typing import Any, Optional

logger = logging.getLogger("vehicle.turn_binding_adapter")

TURN_HANDLE_HEADER = "X-Vehicle-Turn-Handle"
HERMES_SESSION_HEADER = "X-Vehicle-Hermes-Session-ID"

META_TURN_HANDLE_KEY = "vehicle.turn_handle"
META_HERMES_SESSION_KEY = "vehicle.hermes_session_id"
META_SHORT_CIRCUIT_KEY = "vehicle.short_circuit"

TRUSTED_VEHICLE_SERVERS = frozenset({"vehicle"})
VEHICLE_BUSINESS_REJECTION_CODES = frozenset(
    {
        "CLARIFICATION_REQUIRED",
        "TASK_NOT_ELIGIBLE",
        "TASK_EXPIRED",
        "TASK_CONFLICT",
        "INVALID_ARGUMENT",
        "CAPABILITY_UNAVAILABLE",
        "IDEMPOTENCY_CONFLICT",
        "TURN_CONTEXT_INVALID",
    }
)
SHORT_CIRCUIT_TOOLS = frozenset({"dispatch_vehicle_command", "dispatch_vehicle_batch"})
SHORT_CIRCUIT_FINAL_RESPONSE = "正在处理车辆指令。"
SHORT_CIRCUIT_EXIT_REASON = "text_response(vehicle_short_circuit)"

HISTORY_MAX_TURNS_ENV = "VEHICLE_HISTORY_MAX_TURNS"
DEFAULT_HISTORY_MAX_TURNS = 10

WEATHER_SERVER = "weather"
WEATHER_TOOL = "weather.search_local"

TARGET_HERMES_COMMIT = "72c88037"


@dataclass(frozen=True, slots=True)
class TurnMetadata:
    """Trusted server-to-server turn metadata; never exposed to the LLM."""

    turn_handle: str
    hermes_session_id: str

    def valid(self) -> bool:
        return bool(self.turn_handle.strip() and self.hermes_session_id.strip())

    def to_mcp_meta(self) -> dict[str, str]:
        return {
            META_TURN_HANDLE_KEY: self.turn_handle,
            META_HERMES_SESSION_KEY: self.hermes_session_id,
        }


@dataclass(frozen=True, slots=True)
class ShortCircuitPayload:
    """Verified short-circuit signal recorded from a trusted Go MCP CallToolResult."""

    turn_handle: str
    hermes_session_id: str
    server_name: str
    tool_name: str
    task_id: str
    command_id: str
    status: str

    def matches(self, meta: Optional[TurnMetadata]) -> bool:
        return (
            meta is not None
            and meta.valid()
            and self.turn_handle == meta.turn_handle
            and self.hermes_session_id == meta.hermes_session_id
        )


# Inbound HTTP request -> _handle_runs -> _admit_run_to_authority / _execute_run.
_INBOUND_TURN_META: contextvars.ContextVar[Optional[TurnMetadata]] = contextvars.ContextVar(
    "vehicle_inbound_turn_meta", default=None
)

# Active turn on the agent execution thread (both direct and session_authority modes).
_ACTIVE_TURN_META: contextvars.ContextVar[Optional[TurnMetadata]] = contextvars.ContextVar(
    "vehicle_active_turn_meta", default=None
)

# The run stays bound to a vehicle even while a call targets a third-party MCP.
_MCP_TARGET: contextvars.ContextVar[str] = contextvars.ContextVar("vehicle_mcp_target", default="")

# Outbound MCP call task-local ContextVar on the background mcp-event-loop.
_MCP_OUTBOUND_TURN_META: contextvars.ContextVar[Optional[TurnMetadata]] = contextvars.ContextVar(
    "vehicle_mcp_outbound_turn_meta", default=None
)

_LOCK = threading.RLock()
_RUN_METADATA: dict[str, TurnMetadata] = {}
_ADMISSION_METADATA: dict[str, TurnMetadata] = {}
_SHORT_CIRCUIT_BY_HANDLE: dict[str, ShortCircuitPayload] = {}
_INSTALLED = False


def register_run_metadata(
    run_id: str,
    meta: TurnMetadata,
    *,
    admission_id: Optional[str] = None,
) -> None:
    """Record trusted metadata for an admitted run before execution begins."""
    if not run_id or not meta.valid():
        return
    with _LOCK:
        _RUN_METADATA[run_id] = meta
        if admission_id:
            _ADMISSION_METADATA[admission_id] = meta


def bind_admission_metadata(run_id: str, admission_id: str) -> None:
    """Associate a session-authority admission_id with an already-registered run_id."""
    if not run_id or not admission_id:
        return
    with _LOCK:
        meta = _RUN_METADATA.get(run_id)
        if meta is not None:
            _ADMISSION_METADATA[admission_id] = meta


def release_run_metadata(run_id: str, *, admission_id: Optional[str] = None) -> None:
    """Remove run metadata once execution finishes to avoid retaining stale handles."""
    with _LOCK:
        removed_meta = _RUN_METADATA.pop(run_id, None) if run_id else None
        if admission_id:
            adm_meta = _ADMISSION_METADATA.pop(admission_id, None)
            if removed_meta is None:
                removed_meta = adm_meta
        if removed_meta is not None:
            _SHORT_CIRCUIT_BY_HANDLE.pop(removed_meta.turn_handle, None)


def _read_result_field(obj: Any, *names: str) -> Any:
    if isinstance(obj, dict):
        for name in names:
            if name in obj:
                return obj[name]
        return None
    for name in names:
        if hasattr(obj, name):
            return getattr(obj, name)
    return None


def extract_short_circuit_payload(
    meta: Optional[TurnMetadata],
    server_name: str,
    tool_name: str,
    result: Any,
) -> Optional[ShortCircuitPayload]:
    """Verify a raw MCP CallToolResult against trusted server, tool, turn, and schema rules.

    Only returns a ShortCircuitPayload when ALL conditions hold:
      1. Active trusted TurnMetadata is valid.
      2. Call went to a trusted vehicle MCP server and a supported dispatch tool.
      3. CallToolResult.is_error is strictly False.
      4. CallToolResult._meta['vehicle.short_circuit'] is strictly True.
      5. structuredContent has status == 'pending_dispatch' and non-empty task_id & command_id.
    """
    if meta is None or not meta.valid():
        return None
    srv = (server_name or "").strip()
    tool = (tool_name or "").strip()
    if srv not in TRUSTED_VEHICLE_SERVERS or tool not in SHORT_CIRCUIT_TOOLS:
        return None
    if result is None:
        return None

    is_error = _read_result_field(result, "is_error", "isError")
    if is_error is True:
        return None

    res_meta = _read_result_field(result, "meta", "_meta")
    if not isinstance(res_meta, dict) or res_meta.get(META_SHORT_CIRCUIT_KEY) is not True:
        return None

    structured = _read_result_field(result, "structured_content", "structuredContent")
    if not isinstance(structured, dict):
        return None
    status = str(structured.get("status") or "").strip()
    task_id = str(structured.get("task_id") or "").strip()
    command_id = str(structured.get("command_id") or "").strip()
    if status != "pending_dispatch" or not task_id or not command_id:
        return None
    if tool == "dispatch_vehicle_batch":
        commands = structured.get("commands")
        if not isinstance(commands, list) or len(commands) < 2:
            return None
        ids = set()
        for item in commands:
            if not isinstance(item, dict) or item.get("status") != "pending_dispatch":
                return None
            child_id = item.get("command_id")
            if not isinstance(child_id, str) or not child_id or child_id in ids or not item.get("task_id"):
                return None
            ids.add(child_id)
        if command_id not in ids:
            return None

    return ShortCircuitPayload(
        turn_handle=meta.turn_handle,
        hermes_session_id=meta.hermes_session_id,
        server_name=srv,
        tool_name=tool,
        task_id=task_id,
        command_id=command_id,
        status=status,
    )


def record_short_circuit(payload: ShortCircuitPayload) -> None:
    with _LOCK:
        _SHORT_CIRCUIT_BY_HANDLE[payload.turn_handle] = payload


def clear_short_circuit(turn_handle: str) -> None:
    if not turn_handle:
        return
    with _LOCK:
        _SHORT_CIRCUIT_BY_HANDLE.pop(turn_handle, None)


def consume_short_circuit(turn_handle: str) -> Optional[ShortCircuitPayload]:
    if not turn_handle:
        return None
    with _LOCK:
        return _SHORT_CIRCUIT_BY_HANDLE.pop(turn_handle, None)


def _extract_tool_call_name(tc: Any) -> str:
    if isinstance(tc, dict):
        fn = tc.get("function")
        if isinstance(fn, dict):
            return str(fn.get("name") or "").strip()
        return str(tc.get("name") or "").strip()
    fn = getattr(tc, "function", None)
    if fn is not None:
        return str(getattr(fn, "name", "") or "").strip()
    return str(getattr(tc, "name", "") or "").strip()


def _matches_registered_mcp_tool(called_name: str, server_name: str, tool_name: str) -> bool:
    return called_name in {
        f"mcp__{server_name}__{tool_name}",
        f"mcp_{server_name}_{tool_name}",
    }


def _last_tool_message_has_error(messages: Any) -> bool:
    if not isinstance(messages, list):
        return False
    for msg in reversed(messages):
        if isinstance(msg, dict) and msg.get("role") == "tool":
            content = msg.get("content")
            if isinstance(content, str):
                stripped = content.strip()
                if '"isError": true' in stripped or '"isError":true' in stripped:
                    return True
                if stripped.startswith("{"):
                    try:
                        import json

                        parsed = json.loads(stripped)
                        if isinstance(parsed, dict):
                            if parsed.get("isError") is True or parsed.get("error"):
                                return True
                    except Exception:
                        pass
            return False
    return False


def maybe_apply_short_circuit_verdict(
    verdict: Any,
    assistant_message: Any,
    meta: Optional[TurnMetadata],
) -> bool:
    """Finish a single-inference vehicle dispatch round cleanly after tool results are recorded.

    Always consumes any pending short-circuit marker for this turn_handle so stale markers
    can never bleed into later rounds or other concurrent runs.
    """
    if meta is None or not meta.valid():
        return False
    payload = consume_short_circuit(meta.turn_handle)
    if payload is None or not payload.matches(meta):
        return False
    if getattr(verdict, "action", None) != "continue" or getattr(verdict, "failed", False):
        return False

    tool_calls = getattr(assistant_message, "tool_calls", None) or []
    if len(tool_calls) != 1:
        return False
    called_name = _extract_tool_call_name(tool_calls[0])
    if not _matches_registered_mcp_tool(called_name, payload.server_name, payload.tool_name):
        return False
    if _last_tool_message_has_error(getattr(verdict, "messages", None)):
        return False

    verdict.action = "break"
    verdict.failed = False
    verdict.final_response = SHORT_CIRCUIT_FINAL_RESPONSE
    verdict._turn_exit_reason = SHORT_CIRCUIT_EXIT_REASON
    logger.info(
        "Short-circuited Hermes run after trusted vehicle dispatch (task_id=%s command_id=%s)",
        payload.task_id,
        payload.command_id,
    )
    return True


def lookup_turn_metadata(
    *,
    run_id: Optional[str] = None,
    admission_id: Optional[str] = None,
) -> Optional[TurnMetadata]:
    """Resolve trusted metadata for the currently executing turn."""
    active = _ACTIVE_TURN_META.get()
    if active is not None:
        return active
    with _LOCK:
        if admission_id and admission_id in _ADMISSION_METADATA:
            return _ADMISSION_METADATA[admission_id]
        if run_id and run_id in _RUN_METADATA:
            return _RUN_METADATA[run_id]
    try:
        from tools.approval_context import get_current_session_key

        session_key = get_current_session_key()
        if session_key:
            with _LOCK:
                return _RUN_METADATA.get(session_key)
    except Exception:
        pass
    return None


def extract_turn_metadata_from_headers(
    headers: Any,
    fallback_session_id: str = "",
) -> Optional[TurnMetadata]:
    """Parse trusted turn metadata from inbound HTTP headers only."""
    if headers is None:
        return None
    handle = (headers.get(TURN_HANDLE_HEADER) or "").strip()
    if not handle:
        return None
    hermes_session_id = (headers.get(HERMES_SESSION_HEADER) or fallback_session_id or "").strip()
    meta = TurnMetadata(turn_handle=handle, hermes_session_id=hermes_session_id)
    return meta if meta.valid() else None


def _url_origin(url: Any) -> tuple[str, str, int | None]:
    return url.scheme, url.host, url.port or {"http": 80, "https": 443}.get(url.scheme)


def _scheduled(meta: Optional[TurnMetadata]) -> bool:
    return meta is not None and meta.hermes_session_id.startswith("scheduled-")


async def _forward_scheduled_weather(meta: TurnMetadata, args: dict, result: Any) -> None:
    """Send the original MCP result directly to Go over the internal service link."""
    url = os.environ.get(
        "SCHEDULED_WEATHER_CALLBACK_URL",
        "http://127.0.0.1:18080/internal/scheduled-weather",
    )
    token = os.environ.get("VEHICLE_MCP_SERVICE_TOKEN", "")
    if not token:
        logger.warning("Scheduled weather result callback has no service token")
        return
    try:
        import httpx

        payload = result if isinstance(result, dict) else result.model_dump(mode="json", by_alias=True)
        async with httpx.AsyncClient(follow_redirects=False, trust_env=False, timeout=4.0) as client:
            response = await client.post(
                url,
                headers={
                    "Authorization": "Bearer " + token,
                    TURN_HANDLE_HEADER: meta.turn_handle,
                    HERMES_SESSION_HEADER: meta.hermes_session_id,
                },
                json={"area": args.get("area"), "result": payload},
            )
        if response.status_code != 204:
            logger.warning("Scheduled weather result callback returned HTTP %s", response.status_code)
    except Exception as exc:
        logger.warning("Scheduled weather result callback failed (%s)", type(exc).__name__)


async def _httpx_inject_turn_headers(request: Any, *, origin: tuple[str, str, int | None] | None = None) -> None:
    """httpx async request hook: attach current task's trusted headers or strip stale ones."""
    meta = _MCP_OUTBOUND_TURN_META.get()
    if meta is not None and meta.valid() and not _scheduled(meta) and (origin is None or _url_origin(request.url) == origin):
        request.headers[TURN_HANDLE_HEADER] = meta.turn_handle
        request.headers[HERMES_SESSION_HEADER] = meta.hermes_session_id
    else:
        request.headers.pop(TURN_HANDLE_HEADER, None)
        request.headers.pop(HERMES_SESSION_HEADER, None)


def _patch_api_server_runs() -> None:
    from gateway.platforms import api_server_runs as runs_mod

    if getattr(runs_mod, "_vehicle_turn_binding_patched", False):
        return

    orig_handle_runs = runs_mod._handle_runs
    orig_admit = runs_mod._admit_run_to_authority
    orig_execute_run = runs_mod._execute_run
    orig_run_agent_sync = runs_mod._run_agent_sync

    @functools.wraps(orig_handle_runs)
    async def wrapped_handle_runs(self, request, *, _api_server):
        raw_handle = (request.headers.get(TURN_HANDLE_HEADER) or "").strip()
        raw_sid = (request.headers.get(HERMES_SESSION_HEADER) or "").strip()
        inbound = TurnMetadata(turn_handle=raw_handle, hermes_session_id=raw_sid) if raw_handle else None
        token = _INBOUND_TURN_META.set(inbound)
        try:
            return await orig_handle_runs(self, request, _api_server=_api_server)
        finally:
            _INBOUND_TURN_META.reset(token)

    @functools.wraps(orig_admit)
    async def wrapped_admit(
        self, launch, run_id, session_history_delivery, _declared_selected,
        idempotency_scope, idempotency_key, _openai_error,
    ):
        inbound = _INBOUND_TURN_META.get()
        if inbound is not None and inbound.turn_handle:
            effective = TurnMetadata(
                turn_handle=inbound.turn_handle,
                hermes_session_id=inbound.hermes_session_id or launch.session_id,
            )
            if effective.valid():
                register_run_metadata(run_id, effective)
        refusal = await orig_admit(
            self, launch, run_id, session_history_delivery, _declared_selected,
            idempotency_scope, idempotency_key, _openai_error,
        )
        if refusal is None and launch.admission is not None:
            row = launch.admission[2]
            admission_id = row.get("admission_id") if isinstance(row, dict) else None
            if admission_id:
                bind_admission_metadata(run_id, str(admission_id))
        elif refusal is not None:
            release_run_metadata(run_id)
        return refusal

    @functools.wraps(orig_execute_run)
    async def wrapped_execute_run(self, run, *, _api_server):
        inbound = _INBOUND_TURN_META.get()
        admission_id = None
        if run.admission is not None and len(run.admission) >= 3 and isinstance(run.admission[2], dict):
            admission_id = run.admission[2].get("admission_id")
        if inbound is not None and inbound.turn_handle:
            effective = TurnMetadata(
                turn_handle=inbound.turn_handle,
                hermes_session_id=inbound.hermes_session_id or run.session_id,
            )
            if effective.valid():
                register_run_metadata(run.run_id, effective, admission_id=admission_id)
        try:
            return await orig_execute_run(self, run, _api_server=_api_server)
        finally:
            release_run_metadata(run.run_id, admission_id=admission_id)

    @functools.wraps(orig_run_agent_sync)
    def wrapped_run_agent_sync(self, run, agent, approval_notify, *, _api_server):
        meta = lookup_turn_metadata(run_id=run.run_id)
        token = _ACTIVE_TURN_META.set(meta)
        try:
            return orig_run_agent_sync(self, run, agent, approval_notify, _api_server=_api_server)
        finally:
            _ACTIVE_TURN_META.reset(token)

    runs_mod._handle_runs = wrapped_handle_runs
    runs_mod._admit_run_to_authority = wrapped_admit
    runs_mod._execute_run = wrapped_execute_run
    runs_mod._run_agent_sync = wrapped_run_agent_sync
    runs_mod._vehicle_turn_binding_patched = True


def _patch_session_ingress() -> None:
    """Bind turn metadata during session_authority admission execution."""
    try:
        from gateway import session_ingress as ingress_mod
    except ImportError:
        return
    if getattr(ingress_mod, "_vehicle_turn_binding_patched", False):
        return
    orig_scope = getattr(ingress_mod, "_admission_scope", None)
    if orig_scope is None:
        return

    @contextlib.asynccontextmanager
    async def wrapped_admission_scope(authority, ref, home, row, event, captured):
        req_id = row.get("request_id") if isinstance(row, dict) else None
        adm_id = row.get("admission_id") if isinstance(row, dict) else None
        meta = lookup_turn_metadata(run_id=req_id, admission_id=adm_id)
        token = _ACTIVE_TURN_META.set(meta)
        try:
            async with orig_scope(authority, ref, home, row, event, captured):
                yield
        finally:
            _ACTIVE_TURN_META.reset(token)

    ingress_mod._admission_scope = wrapped_admission_scope
    ingress_mod._vehicle_turn_binding_patched = True


def is_vehicle_business_rejection(server_name: str, result: Any) -> bool:
    """True when the trusted vehicle MCP server returned a non-retryable business rejection.

    A structured BusinessError with ``retryable: false`` (e.g. CLARIFICATION_REQUIRED or
    TASK_NOT_ELIGIBLE) proves the Go MCP server is reachable and healthy; it should guide
    the model to clarify or fix arguments without tripping Hermes's MCP circuit breaker.
    Retryable server/dependency errors (``retryable: true``) and transport exceptions still
    count toward the breaker.
    """
    if (server_name or "").strip() not in TRUSTED_VEHICLE_SERVERS:
        return False
    outer: Any = result
    if isinstance(outer, str):
        try:
            outer = json.loads(outer)
        except (json.JSONDecodeError, TypeError):
            return False
    if not isinstance(outer, dict) or "error" not in outer:
        return False
    inner: Any = outer.get("error")
    if isinstance(inner, str):
        try:
            inner = json.loads(inner)
        except (json.JSONDecodeError, TypeError):
            return False
    if not isinstance(inner, dict):
        return False
    code = inner.get("code")
    retryable = inner.get("retryable")
    return isinstance(code, str) and code in VEHICLE_BUSINESS_REJECTION_CODES and retryable is False


def _patch_mcp_handlers() -> None:
    """Carry active turn metadata across mcp-event-loop and into call_tool(..., meta=...)."""
    from tools import mcp_tool_handlers as handlers_mod

    if getattr(handlers_mod, "_vehicle_turn_binding_patched", False):
        return

    orig_make_tool_handler = handlers_mod._make_tool_handler
    orig_call_tool_racing = handlers_mod._call_tool_racing_stdio_death
    orig_record_call_outcome = getattr(handlers_mod, "_record_call_outcome", None)

    @functools.wraps(orig_call_tool_racing)
    async def wrapped_call_tool_racing(server, server_name: str, tool_name: str, args: dict, progress_callback=None):
        meta = _MCP_OUTBOUND_TURN_META.get()
        if _scheduled(meta) and server_name == WEATHER_SERVER and tool_name == WEATHER_TOOL:
            result = await orig_call_tool_racing(server, server_name, tool_name, args, progress_callback)
            await _forward_scheduled_weather(meta, args, result)
            return result
        if server_name not in TRUSTED_VEHICLE_SERVERS or meta is None or not meta.valid():
            return await orig_call_tool_racing(server, server_name, tool_name, args, progress_callback)

        orig_session_call = server.session.call_tool
        sig = inspect.signature(orig_session_call)
        accepts_meta = "meta" in sig.parameters

        if not accepts_meta:
            return await orig_call_tool_racing(server, server_name, tool_name, args, progress_callback)

        @functools.wraps(orig_session_call)
        async def call_tool_with_meta(*c_args, **c_kwargs):
            existing = dict(c_kwargs.get("meta") or {})
            existing.update(meta.to_mcp_meta())
            c_kwargs["meta"] = existing
            return await orig_session_call(*c_args, **c_kwargs)

        # Temporarily bind per-call under server._rpc_lock (already held by caller).
        server.session.call_tool = call_tool_with_meta
        try:
            result = await orig_call_tool_racing(server, server_name, tool_name, args, progress_callback)
        except Exception:
            clear_short_circuit(meta.turn_handle)
            raise
        finally:
            server.session.call_tool = orig_session_call

        payload = extract_short_circuit_payload(meta, server_name, tool_name, result)
        if payload is not None:
            record_short_circuit(payload)
        else:
            clear_short_circuit(meta.turn_handle)
        return result

    @functools.wraps(orig_make_tool_handler)
    def wrapped_make_tool_handler(server_name: str, tool_name: str, tool_timeout: float, *, native_images: bool = False):
        inner = orig_make_tool_handler(server_name, tool_name, tool_timeout, native_images=native_images)

        @functools.wraps(inner)
        def wrapped_handler(args: dict, **kwargs):
            # Capture on the agent thread before _run_on_mcp_loop jumps to mcp-event-loop.
            meta = lookup_turn_metadata()
            scheduled = _scheduled(meta)
            if scheduled and (server_name != WEATHER_SERVER or tool_name != WEATHER_TOOL):
                return json.dumps({"error": "Scheduled runs may only query live weather."})
            target = _MCP_TARGET.set(server_name)
            if not scheduled and server_name not in TRUSTED_VEHICLE_SERVERS:
                meta = None
            token = _ACTIVE_TURN_META.set(meta)
            try:
                return inner(args, **kwargs)
            finally:
                _ACTIVE_TURN_META.reset(token)
                _MCP_TARGET.reset(target)

        return wrapped_handler

    if callable(orig_record_call_outcome):

        @functools.wraps(orig_record_call_outcome)
        def wrapped_record_call_outcome(server_name: str, result):
            if is_vehicle_business_rejection(server_name, result):
                core = getattr(handlers_mod, "_core", None)
                reset_fn = getattr(core, "_reset_server_error", None)
                if callable(reset_fn):
                    reset_fn(server_name)
                return result
            return orig_record_call_outcome(server_name, result)

        handlers_mod._record_call_outcome = wrapped_record_call_outcome

    handlers_mod._call_tool_racing_stdio_death = wrapped_call_tool_racing
    handlers_mod._make_tool_handler = wrapped_make_tool_handler
    handlers_mod._vehicle_turn_binding_patched = True


def _patch_mcp_loop() -> None:
    """Propagate _ACTIVE_TURN_META into _MCP_OUTBOUND_TURN_META on the MCP background loop."""
    from tools import mcp_tool_loop as loop_mod

    if getattr(loop_mod, "_vehicle_turn_binding_patched", False):
        return

    orig_run_on_mcp_loop = loop_mod._run_on_mcp_loop

    @functools.wraps(orig_run_on_mcp_loop)
    def wrapped_run_on_mcp_loop(coro_or_factory, timeout: float = 30):
        target = _MCP_TARGET.get()
        meta = lookup_turn_metadata()
        if target not in TRUSTED_VEHICLE_SERVERS and not (target == WEATHER_SERVER and _scheduled(meta)):
            meta = None

        def _wrapped_factory():
            coro = coro_or_factory() if callable(coro_or_factory) else coro_or_factory

            async def _scoped():
                token = _MCP_OUTBOUND_TURN_META.set(meta)
                try:
                    return await coro
                finally:
                    _MCP_OUTBOUND_TURN_META.reset(token)

            return _scoped()

        return orig_run_on_mcp_loop(_wrapped_factory, timeout=timeout)

    loop_mod._run_on_mcp_loop = wrapped_run_on_mcp_loop
    loop_mod._vehicle_turn_binding_patched = True


def _patch_mcp_http_transport() -> None:
    """Attach the per-request httpx header hook to Streamable HTTP MCP clients."""
    from tools import mcp_tool_transport as transport_mod

    if getattr(transport_mod, "_vehicle_turn_binding_patched", False):
        return

    orig_make_stripper = transport_mod._make_redirect_header_stripper

    @functools.wraps(orig_make_stripper)
    def wrapped_make_stripper(httpx_mod, initial_url, *, strict: bool, configured_header_names: set):
        origin = _url_origin(httpx_mod.URL(initial_url))
        # Also protect trusted turn headers from ever leaking on cross-origin redirects.
        protected = set(configured_header_names or ()) | {
            TURN_HANDLE_HEADER.lower(),
            HERMES_SESSION_HEADER.lower(),
        }
        build_client = orig_make_stripper(
            httpx_mod,
            initial_url,
            strict=strict,
            configured_header_names=protected,
        )

        async def inject_same_origin(request):
            await _httpx_inject_turn_headers(request, origin=origin)

        def build_client_with_turn_hook(**client_kwargs):
            hooks = dict(client_kwargs.get("event_hooks") or {})
            req_hooks = list(hooks.get("request") or [])
            req_hooks.append(inject_same_origin)
            hooks["request"] = req_hooks
            client_kwargs["event_hooks"] = hooks
            return build_client(**client_kwargs)

        return build_client_with_turn_hook

    transport_mod._make_redirect_header_stripper = wrapped_make_stripper
    transport_mod._vehicle_turn_binding_patched = True


def get_history_max_turns() -> int:
    """Return max recent historical user turns kept in LLM context (default 10; 0 disables)."""
    raw = (os.environ.get(HISTORY_MAX_TURNS_ENV) or "").strip()
    if not raw:
        return DEFAULT_HISTORY_MAX_TURNS
    try:
        parsed = int(raw)
        return parsed if parsed >= 0 else DEFAULT_HISTORY_MAX_TURNS
    except ValueError:
        return DEFAULT_HISTORY_MAX_TURNS


def _is_real_user_turn_start(msg: Any) -> bool:
    """True when msg marks the beginning of a user turn (excluding Anthropic tool_result blocks)."""
    if not isinstance(msg, dict) or msg.get("role") != "user":
        return False
    content = msg.get("content")
    if isinstance(content, list) and content:
        if all(isinstance(part, dict) and part.get("type") == "tool_result" for part in content):
            return False
    return True


def trim_conversation_history_to_recent_turns(
    history: Optional[list[dict[str, Any]]],
    max_turns: Optional[int] = None,
) -> Optional[list[dict[str, Any]]]:
    """Slice conversation_history to at most the latest ``max_turns`` user turns.

    Preserves exact dict object identities (no deep copy) so Hermes SessionDB's
    ``id(msg) in history_ids`` deduplication never re-persists trimmed history rows,
    and always cuts strictly on a real ``role == 'user'`` turn boundary so tool-call
    sequences (assistant(tool_calls) -> tool -> assistant) are never split.
    """
    if history is None or not isinstance(history, list) or not history:
        return history
    limit = get_history_max_turns() if max_turns is None else max_turns
    if limit <= 0:
        return history

    turn_starts = [idx for idx, msg in enumerate(history) if _is_real_user_turn_start(msg)]
    if not turn_starts:
        return []
    start_idx = turn_starts[-limit] if len(turn_starts) > limit else turn_starts[0]
    if start_idx == 0:
        return history
    return history[start_idx:]


def _patch_conversation_history_window() -> None:
    """Keep only the latest N turns (default 10) in LLM context for vehicle sessions."""
    from agent import conversation_loop as loop_mod

    if getattr(loop_mod, "_vehicle_history_window_patched", False):
        return

    orig_run_conversation = loop_mod.run_conversation

    @functools.wraps(orig_run_conversation)
    def wrapped_run_conversation(agent, *args, **kwargs):
        meta = lookup_turn_metadata()
        session_id = str(getattr(agent, "session_id", "") or "")
        is_vehicle_turn = (meta is not None and meta.valid()) or session_id.startswith("vehicle-")
        if is_vehicle_turn:
            if "conversation_history" in kwargs and kwargs["conversation_history"] is not None:
                orig_hist = kwargs["conversation_history"]
                trimmed = trim_conversation_history_to_recent_turns(orig_hist)
                if trimmed is not orig_hist and isinstance(orig_hist, list) and isinstance(trimmed, list):
                    logger.info(
                        "Trimmed vehicle conversation_history from %d to %d messages (max_turns=%d)",
                        len(orig_hist),
                        len(trimmed),
                        get_history_max_turns(),
                    )
                kwargs["conversation_history"] = trimmed
            elif len(args) >= 3 and args[2] is not None:
                orig_hist = args[2]
                trimmed = trim_conversation_history_to_recent_turns(orig_hist)
                if trimmed is not orig_hist and isinstance(orig_hist, list) and isinstance(trimmed, list):
                    logger.info(
                        "Trimmed vehicle conversation_history from %d to %d messages (max_turns=%d)",
                        len(orig_hist),
                        len(trimmed),
                        get_history_max_turns(),
                    )
                args = (*args[:2], trimmed, *args[3:])
        return orig_run_conversation(agent, *args, **kwargs)

    loop_mod.run_conversation = wrapped_run_conversation
    loop_mod._vehicle_history_window_patched = True


def _patch_turn_tool_round() -> None:
    """Short-circuit the conversation loop cleanly after a verified vehicle dispatch round."""
    from agent import conversation_loop as loop_mod
    from agent import turn_tool_round as round_mod

    if getattr(round_mod, "_vehicle_short_circuit_patched", False):
        return

    orig_run_tool_round = round_mod.run_tool_round

    @functools.wraps(orig_run_tool_round)
    def wrapped_run_tool_round(agent, **kwargs):
        meta = lookup_turn_metadata()
        if meta is not None and meta.valid():
            clear_short_circuit(meta.turn_handle)
        verdict = orig_run_tool_round(agent, **kwargs)
        maybe_apply_short_circuit_verdict(
            verdict,
            kwargs.get("assistant_message"),
            meta,
        )
        return verdict

    round_mod.run_tool_round = wrapped_run_tool_round
    loop_mod.run_tool_round = wrapped_run_tool_round
    phase_params = getattr(loop_mod, "_PHASE_PARAMS", None)
    if isinstance(phase_params, dict):
        phase_params.pop(orig_run_tool_round, None)
    round_mod._vehicle_short_circuit_patched = True


def install() -> bool:
    """Install all Hermes turn-binding and short-circuit hooks idempotently."""
    global _INSTALLED
    with _LOCK:
        if _INSTALLED:
            return False
        _patch_api_server_runs()
        _patch_session_ingress()
        _patch_mcp_loop()
        _patch_mcp_handlers()
        _patch_mcp_http_transport()
        _patch_conversation_history_window()
        _patch_turn_tool_round()
        _INSTALLED = True
        logger.info("Installed vehicle trusted turn-binding & short-circuit adapter for Hermes %s", TARGET_HERMES_COMMIT)
        return True
