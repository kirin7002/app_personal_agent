"""Unit tests for hermes.turn_binding_adapter (H01)."""

from __future__ import annotations

import asyncio
import json
import sys
import unittest
from types import ModuleType, SimpleNamespace
from unittest.mock import AsyncMock, patch

from hermes import turn_binding_adapter as adapter


class TurnBindingAdapterTests(unittest.IsolatedAsyncioTestCase):
    def tearDown(self) -> None:
        with adapter._LOCK:
            adapter._RUN_METADATA.clear()
            adapter._ADMISSION_METADATA.clear()
            adapter._SHORT_CIRCUIT_BY_HANDLE.clear()

    async def test_concurrent_httpx_hook_isolation_and_strip(self) -> None:
        async def run_one(handle: str, session_id: str, delay: float) -> tuple[str | None, str | None]:
            token = adapter._MCP_OUTBOUND_TURN_META.set(
                adapter.TurnMetadata(turn_handle=handle, hermes_session_id=session_id)
            )
            try:
                await asyncio.sleep(delay)
                req = SimpleNamespace(headers={"Authorization": "Bearer svc-token"})
                await adapter._httpx_inject_turn_headers(req)
                return (
                    req.headers.get(adapter.TURN_HANDLE_HEADER),
                    req.headers.get(adapter.HERMES_SESSION_HEADER),
                )
            finally:
                adapter._MCP_OUTBOUND_TURN_META.reset(token)

        res_a, res_b = await asyncio.gather(
            run_one("TH-USER-A", "hermes-S1-VCL1", 0.02),
            run_one("TH-USER-B", "hermes-S2-VCL2", 0.005),
        )
        self.assertEqual(res_a, ("TH-USER-A", "hermes-S1-VCL1"))
        self.assertEqual(res_b, ("TH-USER-B", "hermes-S2-VCL2"))

        # Stale headers on a pooled request must be stripped when no turn metadata is active.
        stale_req = SimpleNamespace(
            headers={
                "Authorization": "Bearer svc-token",
                adapter.TURN_HANDLE_HEADER: "TH-STALE",
                adapter.HERMES_SESSION_HEADER: "S-STALE",
            }
        )
        await adapter._httpx_inject_turn_headers(stale_req)
        self.assertNotIn(adapter.TURN_HANDLE_HEADER, stale_req.headers)
        self.assertNotIn(adapter.HERMES_SESSION_HEADER, stale_req.headers)
        self.assertEqual(stale_req.headers["Authorization"], "Bearer svc-token")

    async def test_third_party_mcp_loop_does_not_inherit_vehicle_metadata(self) -> None:
        tools = ModuleType("tools")
        loop = ModuleType("tools.mcp_tool_loop")
        loop._run_on_mcp_loop = lambda factory, timeout=30: factory()
        tools.mcp_tool_loop = loop

        async def forwarded_metadata():
            return adapter._MCP_OUTBOUND_TURN_META.get()

        with patch.dict(sys.modules, {"tools": tools, "tools.mcp_tool_loop": loop}):
            adapter._patch_mcp_loop()
            meta = adapter.TurnMetadata("TH-LOCAL", "SESSION-LOCAL")
            binding = adapter._ACTIVE_TURN_META.set(meta)
            try:
                for server, expected in [("vehicle", meta), ("web_search", None), ("weather", None)]:
                    target = adapter._MCP_TARGET.set(server)
                    try:
                        self.assertEqual(await loop._run_on_mcp_loop(forwarded_metadata), expected)
                    finally:
                        adapter._MCP_TARGET.reset(target)
            finally:
                adapter._ACTIVE_TURN_META.reset(binding)

    async def test_scheduled_weather_forwards_raw_result_without_leaking_headers(self) -> None:
        tools = ModuleType("tools")
        handlers = ModuleType("tools.mcp_tool_handlers")
        loop = ModuleType("tools.mcp_tool_loop")
        result = {"structuredContent": {"city": "杭州", "temperature_c": 18}}
        original = AsyncMock(return_value=result)
        handlers._call_tool_racing_stdio_death = original
        handlers._make_tool_handler = lambda *args, **kwargs: lambda request, **opts: "dispatched"
        loop._run_on_mcp_loop = lambda factory, timeout=30: factory()
        tools.mcp_tool_handlers = handlers
        tools.mcp_tool_loop = loop
        modules = {
            "tools": tools,
            "tools.mcp_tool_handlers": handlers,
            "tools.mcp_tool_loop": loop,
        }
        with patch.dict(sys.modules, modules), patch.object(adapter, "_forward_scheduled_weather", new_callable=AsyncMock) as forward:
            adapter._patch_mcp_handlers()
            adapter._patch_mcp_loop()
            meta = adapter.TurnMetadata("TH-SCHEDULED", "scheduled-plan-run")
            inbound = adapter._ACTIVE_TURN_META.set(meta)
            target = adapter._MCP_TARGET.set("weather")
            try:
                async def lookup():
                    request = SimpleNamespace(headers={})
                    await adapter._httpx_inject_turn_headers(request)
                    self.assertEqual(request.headers, {})
                    return await handlers._call_tool_racing_stdio_death(
                        None, "weather", "weather.search_local", {"area": "杭州"}
                    )

                self.assertEqual(await loop._run_on_mcp_loop(lookup), result)
                forward.assert_awaited_once_with(meta, {"area": "杭州"}, result)
                blocked = handlers._make_tool_handler("vehicle", "dispatch_vehicle_command", 10)
                self.assertIn("may only query live weather", blocked({}))
            finally:
                adapter._MCP_TARGET.reset(target)
                adapter._ACTIVE_TURN_META.reset(inbound)

    async def test_redirect_does_not_reintroduce_vehicle_headers(self) -> None:
        token = adapter._MCP_OUTBOUND_TURN_META.set(adapter.TurnMetadata("TH-LOCAL", "SESSION-LOCAL"))
        try:
            req = SimpleNamespace(
                url=SimpleNamespace(scheme="https", host="dashscope.aliyuncs.com", port=None),
                headers={adapter.TURN_HANDLE_HEADER: "stale", adapter.HERMES_SESSION_HEADER: "stale"},
            )
            await adapter._httpx_inject_turn_headers(req, origin=("http", "127.0.0.1", 18080))
            self.assertNotIn(adapter.TURN_HANDLE_HEADER, req.headers)
            self.assertNotIn(adapter.HERMES_SESSION_HEADER, req.headers)
        finally:
            adapter._MCP_OUTBOUND_TURN_META.reset(token)

    def test_register_lookup_and_release_by_run_and_admission(self) -> None:
        meta = adapter.TurnMetadata(turn_handle="TH-101", hermes_session_id="S1-VCL1")
        adapter.register_run_metadata("run_abc", meta)
        adapter.bind_admission_metadata("run_abc", "adm_xyz")

        self.assertEqual(adapter.lookup_turn_metadata(run_id="run_abc"), meta)
        self.assertEqual(adapter.lookup_turn_metadata(admission_id="adm_xyz"), meta)

        adapter.release_run_metadata("run_abc", admission_id="adm_xyz")
        self.assertIsNone(adapter.lookup_turn_metadata(run_id="run_abc"))
        self.assertIsNone(adapter.lookup_turn_metadata(admission_id="adm_xyz"))

    def test_extract_headers_requires_non_empty_handle_and_session(self) -> None:
        self.assertIsNone(adapter.extract_turn_metadata_from_headers({}))
        self.assertIsNone(
            adapter.extract_turn_metadata_from_headers({adapter.TURN_HANDLE_HEADER: "TH-1"})
        )
        parsed = adapter.extract_turn_metadata_from_headers(
            {adapter.TURN_HANDLE_HEADER: "TH-1"},
            fallback_session_id="S1",
        )
        self.assertEqual(
            parsed,
            adapter.TurnMetadata(turn_handle="TH-1", hermes_session_id="S1"),
        )
        self.assertEqual(
            parsed.to_mcp_meta(),
            {
                adapter.META_TURN_HANDLE_KEY: "TH-1",
                adapter.META_HERMES_SESSION_KEY: "S1",
            },
        )

    def test_short_circuit_extraction_verifies_trusted_server_tool_and_payload(self) -> None:
        meta = adapter.TurnMetadata(turn_handle="TH-SC-1", hermes_session_id="S-SC-1")
        valid_result = SimpleNamespace(
            is_error=False,
            meta={adapter.META_SHORT_CIRCUIT_KEY: True},
            structured_content={
                "status": "pending_dispatch",
                "task_id": "T101",
                "command_id": "C88",
            },
        )
        payload = adapter.extract_short_circuit_payload(
            meta, "vehicle", "dispatch_vehicle_command", valid_result
        )
        self.assertIsNotNone(payload)
        assert payload is not None
        self.assertEqual(payload.task_id, "T101")
        self.assertEqual(payload.command_id, "C88")
        self.assertTrue(payload.matches(meta))

        # Untrusted MCP server name MUST NOT arm short-circuit.
        self.assertIsNone(
            adapter.extract_short_circuit_payload(
                meta, "other_server", "dispatch_vehicle_command", valid_result
            )
        )
        # Non-dispatch tools MUST NOT arm short-circuit even if _meta is set.
        self.assertIsNone(
            adapter.extract_short_circuit_payload(
                meta, "vehicle", "create_vehicle_task", valid_result
            )
        )
        # is_error=True MUST NOT arm short-circuit even if _meta is set.
        err_result = SimpleNamespace(
            is_error=True,
            meta={adapter.META_SHORT_CIRCUIT_KEY: True},
            structured_content={"status": "pending_dispatch", "task_id": "T1", "command_id": "C1"},
        )
        self.assertIsNone(
            adapter.extract_short_circuit_payload(
                meta, "vehicle", "dispatch_vehicle_command", err_result
            )
        )
        # Truthy string "true" instead of boolean True MUST NOT arm short-circuit.
        bad_meta_result = SimpleNamespace(
            is_error=False,
            meta={adapter.META_SHORT_CIRCUIT_KEY: "true"},
            structured_content={"status": "pending_dispatch", "task_id": "T1", "command_id": "C1"},
        )
        self.assertIsNone(
            adapter.extract_short_circuit_payload(
                meta, "vehicle", "dispatch_vehicle_command", bad_meta_result
            )
        )
        # Non-pending_dispatch status or missing command_id MUST NOT arm short-circuit.
        bad_status_result = SimpleNamespace(
            is_error=False,
            meta={adapter.META_SHORT_CIRCUIT_KEY: True},
            structured_content={"status": "pending_reply", "task_id": "T1", "command_id": ""},
        )
        self.assertIsNone(
            adapter.extract_short_circuit_payload(
                meta, "vehicle", "dispatch_vehicle_command", bad_status_result
            )
        )

    def test_short_circuit_verdict_single_tool_isolation_and_guards(self) -> None:
        meta_a = adapter.TurnMetadata(turn_handle="TH-RUN-A", hermes_session_id="S-A")
        meta_b = adapter.TurnMetadata(turn_handle="TH-RUN-B", hermes_session_id="S-B")

        def make_tc(name: str) -> SimpleNamespace:
            return SimpleNamespace(function=SimpleNamespace(name=name))

        def make_verdict(tool_content: str = '{"status":"pending_dispatch","task_id":"T1","command_id":"C1"}') -> SimpleNamespace:
            return SimpleNamespace(
                action="continue",
                failed=False,
                final_response=None,
                _turn_exit_reason="",
                messages=[{"role": "tool", "content": tool_content}],
            )

        payload_a = adapter.ShortCircuitPayload(
            turn_handle="TH-RUN-A",
            hermes_session_id="S-A",
            server_name="vehicle",
            tool_name="dispatch_vehicle_command",
            task_id="T101",
            command_id="C88",
            status="pending_dispatch",
        )
        adapter.record_short_circuit(payload_a)

        # Concurrent Run B MUST NOT consume or be affected by Run A's short-circuit marker!
        verdict_b = make_verdict()
        applied_b = adapter.maybe_apply_short_circuit_verdict(
            verdict_b,
            SimpleNamespace(tool_calls=[make_tc("mcp__vehicle__dispatch_vehicle_command")]),
            meta_b,
        )
        self.assertFalse(applied_b)
        self.assertEqual(verdict_b.action, "continue")

        # Run A consumes its own marker cleanly and breaks the loop with normal exit reason.
        verdict_a = make_verdict()
        applied_a = adapter.maybe_apply_short_circuit_verdict(
            verdict_a,
            SimpleNamespace(tool_calls=[make_tc("mcp__vehicle__dispatch_vehicle_command")]),
            meta_a,
        )
        self.assertTrue(applied_a)
        self.assertEqual(verdict_a.action, "break")
        self.assertFalse(verdict_a.failed)
        self.assertEqual(verdict_a.final_response, adapter.SHORT_CIRCUIT_FINAL_RESPONSE)
        self.assertEqual(verdict_a._turn_exit_reason, adapter.SHORT_CIRCUIT_EXIT_REASON)

        # Consuming a second time on Run A returns False (strictly single-use).
        verdict_a2 = make_verdict()
        self.assertFalse(
            adapter.maybe_apply_short_circuit_verdict(
                verdict_a2,
                SimpleNamespace(tool_calls=[make_tc("mcp__vehicle__dispatch_vehicle_command")]),
                meta_a,
            )
        )

        # Multi-tool round MUST NOT short-circuit even if marker was recorded.
        adapter.record_short_circuit(payload_a)
        verdict_multi = make_verdict()
        self.assertFalse(
            adapter.maybe_apply_short_circuit_verdict(
                verdict_multi,
                SimpleNamespace(
                    tool_calls=[
                        make_tc("mcp__vehicle__dispatch_vehicle_command"),
                        make_tc("mcp__vehicle__get_vehicle_status"),
                    ]
                ),
                meta_a,
            )
        )
        self.assertEqual(verdict_multi.action, "continue")

        # Error tool message content MUST NOT short-circuit.
        adapter.record_short_circuit(payload_a)
        verdict_err = make_verdict('{"error": "tool timeout"}')
        self.assertFalse(
            adapter.maybe_apply_short_circuit_verdict(
                verdict_err,
                SimpleNamespace(tool_calls=[make_tc("mcp__vehicle__dispatch_vehicle_command")]),
                meta_a,
            )
        )
        self.assertEqual(verdict_err.action, "continue")

    def test_trim_conversation_history_to_recent_10_turns_preserves_tool_groups_and_identity(self) -> None:
        # Build 15 turns mixing plain turns and tool-calling turns (user -> assistant(tool) -> tool -> assistant).
        history: list[dict] = []
        for i in range(1, 16):
            history.append({"role": "user", "content": f"第{i}轮指令"})
            if i % 2 == 0:
                history.append({"role": "assistant", "content": "", "tool_calls": [{"id": f"tc_{i}"}]})
                history.append({"role": "tool", "tool_call_id": f"tc_{i}", "content": '{"status":"pending_dispatch"}'})
                history.append({"role": "assistant", "content": "正在处理车辆指令。"})
            else:
                history.append({"role": "assistant", "content": f"第{i}轮回复"})

        trimmed = adapter.trim_conversation_history_to_recent_turns(history, max_turns=10)
        assert trimmed is not None
        # Must start cleanly on Turn 6 (turns 6..15 = exactly 10 turns).
        self.assertEqual(trimmed[0]["role"], "user")
        self.assertEqual(trimmed[0]["content"], "第6轮指令")
        self.assertEqual(trimmed[-1]["content"], "第15轮回复")
        user_turns = [m["content"] for m in trimmed if m.get("role") == "user"]
        self.assertEqual(user_turns, [f"第{i}轮指令" for i in range(6, 16)])

        # Exact object identity preserved so Hermes SessionDB dedup does not re-persist kept rows.
        self.assertIs(trimmed[0], history[history.index(trimmed[0])])
        self.assertIs(trimmed[-1], history[-1])

        # <=10 turns returns exact same list untouched.
        short = history[:6]
        self.assertIs(adapter.trim_conversation_history_to_recent_turns(short, max_turns=10), short)

        # Leading orphaned tool/assistant messages are stripped even when turn count <= max_turns.
        orphaned = [{"role": "tool", "content": "orphan"}, {"role": "user", "content": "u1"}, {"role": "assistant", "content": "a1"}]
        cleaned = adapter.trim_conversation_history_to_recent_turns(orphaned, max_turns=10)
        self.assertEqual(cleaned, orphaned[1:])

        # max_turns=0 disables trimming.
        self.assertIs(adapter.trim_conversation_history_to_recent_turns(history, max_turns=0), history)

    def test_vehicle_business_rejections_do_not_trip_hermes_circuit_breaker(self) -> None:
        counts: dict[str, int] = {"vehicle": 2}
        bumped: list[tuple[str, bool]] = []

        def fake_bump(server: str, *, application: bool = False) -> None:
            counts[server] = counts.get(server, 0) + 1
            bumped.append((server, application))

        def fake_reset(server: str) -> None:
            counts[server] = 0

        def fake_record(server: str, result: str) -> str:
            parsed = json.loads(result)
            if isinstance(parsed, dict) and "error" in parsed:
                fake_bump(server, application=True)
            else:
                fake_reset(server)
            return result

        tools = ModuleType("tools")
        handlers = ModuleType("tools.mcp_tool_handlers")
        handlers._call_tool_racing_stdio_death = AsyncMock()
        handlers._make_tool_handler = lambda *args, **kwargs: lambda request, **opts: "ok"
        handlers._record_call_outcome = fake_record
        handlers._core = SimpleNamespace(_bump_server_error=fake_bump, _reset_server_error=fake_reset)
        tools.mcp_tool_handlers = handlers

        with patch.dict(sys.modules, {"tools": tools, "tools.mcp_tool_handlers": handlers}):
            adapter._patch_mcp_handlers()

            # Non-retryable vehicle business rejections must NOT bump the breaker and reset prior count.
            for code in ("CLARIFICATION_REQUIRED", "TASK_NOT_ELIGIBLE", "TASK_EXPIRED", "INVALID_ARGUMENT", "CAPABILITY_UNAVAILABLE"):
                payload = json.dumps(
                    {"error": json.dumps({"code": code, "message": "need clarification", "retryable": False})}
                )
                returned = handlers._record_call_outcome("vehicle", payload)
                self.assertEqual(returned, payload)
                self.assertEqual(counts.get("vehicle", 0), 0, f"code={code} should not trip breaker")
            self.assertEqual(bumped, [])

            # Retryable vehicle server/dependency errors MUST still count toward the breaker.
            retryable_payload = json.dumps(
                {"error": json.dumps({"code": "CAPABILITY_UNAVAILABLE", "message": "db down", "retryable": True})}
            )
            handlers._record_call_outcome("vehicle", retryable_payload)
            self.assertEqual(counts["vehicle"], 1)

            # Unstructured vehicle errors MUST still count toward the breaker.
            handlers._record_call_outcome("vehicle", json.dumps({"error": "unexpected internal failure"}))
            self.assertEqual(counts["vehicle"], 2)

            # Third-party MCP servers MUST remain governed by the normal breaker even with matching JSON.
            third_party_payload = json.dumps(
                {"error": json.dumps({"code": "CLARIFICATION_REQUIRED", "message": "x", "retryable": False})}
            )
            handlers._record_call_outcome("weather", third_party_payload)
            self.assertEqual(counts["weather"], 1)


if __name__ == "__main__":
    unittest.main()
