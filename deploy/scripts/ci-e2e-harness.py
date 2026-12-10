#!/usr/bin/env python3
"""Real-process CI E2E harness for new-agent against a deterministic local mock LLM.

Verifies (using local mock/fixture endpoints only — NOT live OpenAI/Telegram/public sites):
  1. Startup log secret hygiene (pairing code never printed) & pairing/auth enforcement
  2. Strict server-side file verification (negative notes.txt claim rejected; positive report.txt PASS accepted)
  3. Multi-turn conversation session history continuity
  4. Graceful SIGTERM restart with SQLite persistence
  5. Malformed/truncated provider SSE stream fail-closed handling
  6. exec_cmd output-limit termination & task cancellation
"""
import argparse
import json
import os
import pathlib
import re
import signal
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


class DeterministicMockHandler(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        return

    def _send_sse_chunks(self, chunks, terminate_done=True):
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-cache")
        self.end_headers()
        for obj in chunks:
            self.wfile.write(f"data: {json.dumps(obj)}\n\n".encode("utf-8"))
            self.wfile.flush()
        if terminate_done:
            self.wfile.write(b"data: [DONE]\n\n")
            self.wfile.flush()

    def _send_responses_sse(self, resp_obj, delta_text=""):
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-cache")
        self.end_headers()
        if delta_text:
            self.wfile.write(f"event: response.output_text.delta\ndata: {json.dumps({'type': 'response.output_text.delta', 'delta': delta_text})}\n\n".encode("utf-8"))
            self.wfile.flush()
        self.wfile.write(f"event: response.completed\ndata: {json.dumps({'type': 'response.completed', 'response': resp_obj})}\n\n".encode("utf-8"))
        self.wfile.flush()

    def do_POST(self):
        length = int(self.headers.get("Content-Length", "0"))
        raw = self.rfile.read(length)
        body = json.loads(raw.decode("utf-8"))

        if self.path == "/v1/responses":
            prev_id = body.get("previous_response_id") or ""
            if not prev_id:
                self._send_responses_sse({
                    "id": "resp_e2e_1",
                    "status": "completed",
                    "output": [
                        {"id": "rs_e2e_1", "type": "reasoning", "encrypted_content": "INTERNAL_E2E_REASONING_HIDDEN"},
                        {
                            "id": "fc_e2e_1",
                            "type": "function_call",
                            "call_id": "call_resp_write",
                            "name": "file_write",
                            "arguments": json.dumps({"path": "resp_out.txt", "content": "RESPONSES_OK\n"}),
                        },
                    ],
                    "usage": {"input_tokens": 25, "output_tokens": 12, "total_tokens": 37},
                })
            elif prev_id == "resp_e2e_1":
                self._send_responses_sse({
                    "id": "resp_e2e_2",
                    "status": "completed",
                    "output": [
                        {"id": "rs_e2e_2", "type": "reasoning", "encrypted_content": "INTERNAL_E2E_REASONING_HIDDEN_2"},
                        {
                            "id": "fc_e2e_2",
                            "type": "function_call",
                            "call_id": "call_resp_verify",
                            "name": "verify_file",
                            "arguments": json.dumps({
                                "path": "resp_out.txt",
                                "contains": "RESPONSES_OK",
                                "criterion": "resp_out.txt contains RESPONSES_OK",
                            }),
                        },
                    ],
                    "usage": {"input_tokens": 30, "output_tokens": 14, "total_tokens": 44},
                })
            else:
                self._send_responses_sse({
                    "id": "resp_e2e_3",
                    "status": "completed",
                    "output": [
                        {
                            "id": "msg_e2e_3",
                            "type": "message",
                            "role": "assistant",
                            "content": [{"type": "output_text", "text": "Responses API multi-turn verified."}],
                        }
                    ],
                    "usage": {"input_tokens": 32, "output_tokens": 8, "total_tokens": 40},
                }, delta_text="Responses API multi-turn verified.")
            return

        msgs = body.get("messages") or []
        sys_prompt = msgs[0].get("content", "") if msgs else ""
        user_texts = [m.get("content", "") for m in msgs if m.get("role") == "user"]
        tool_msgs = [m for m in msgs if m.get("role") == "tool"]
        joined = sys_prompt + "\n" + "\n".join(user_texts)

        if "E2E_MALFORMED_STREAM" in joined:
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            self.wfile.write(b'data: {"choices":[{"delta":{"content":"partial"}}]}\n\n')
            self.wfile.write(b'data: {"broken_json":\n\n')
            self.wfile.flush()
            return

        if "E2E_NEG_NOTES_CLAIM" in joined:
            if len(tool_msgs) == 0:
                args = json.dumps({
                    "path": "notes.txt",
                    "contains": "x",
                    "criterion": "report.txt contains PASS",
                })
                self._send_sse_chunks([
                    {"choices": [{"delta": {"tool_calls": [{"index": 0, "id": "call_neg_1", "function": {"name": "verify_file", "arguments": args}}]}}]},
                    {"choices": [{"delta": {}, "finish_reason": "tool_calls"}], "usage": {"prompt_tokens": 30, "completion_tokens": 12, "total_tokens": 42}},
                ])
            else:
                self._send_sse_chunks([
                    {"choices": [{"delta": {"content": "Claiming completion using notes.txt."}}]},
                    {"choices": [{"delta": {}, "finish_reason": "stop"}], "usage": {"prompt_tokens": 40, "completion_tokens": 10, "total_tokens": 50}},
                ])
            return

        if "E2E_POS_REPORT_PASS" in joined:
            if len(tool_msgs) == 0:
                args = json.dumps({"path": "report.txt", "content": "PASS\n"})
                self._send_sse_chunks([
                    {"choices": [{"delta": {"tool_calls": [{"index": 0, "id": "call_pos_w", "function": {"name": "file_write", "arguments": args}}]}}]},
                    {"choices": [{"delta": {}, "finish_reason": "tool_calls"}], "usage": {"prompt_tokens": 30, "completion_tokens": 12, "total_tokens": 42}},
                ])
            elif len(tool_msgs) == 1:
                args = json.dumps({"path": "report.txt", "contains": "PASS", "criterion": "report.txt contains PASS"})
                self._send_sse_chunks([
                    {"choices": [{"delta": {"tool_calls": [{"index": 0, "id": "call_pos_v", "function": {"name": "verify_file", "arguments": args}}]}}]},
                    {"choices": [{"delta": {}, "finish_reason": "tool_calls"}], "usage": {"prompt_tokens": 45, "completion_tokens": 14, "total_tokens": 59}},
                ])
            else:
                self._send_sse_chunks([
                    {"choices": [{"delta": {"content": "Verified report.txt contains PASS."}}]},
                    {"choices": [{"delta": {}, "finish_reason": "stop"}], "usage": {"prompt_tokens": 55, "completion_tokens": 8, "total_tokens": 63}},
                ])
            return

        if "E2E_CONV_TURN2" in joined:
            if "Orion-9" in "\n".join(user_texts):
                reply = "Your codename is Orion-9."
            else:
                reply = "Codename missing from history."
            self._send_sse_chunks([
                {"choices": [{"delta": {"content": reply}}]},
                {"choices": [{"delta": {}, "finish_reason": "stop"}], "usage": {"prompt_tokens": 35, "completion_tokens": 8, "total_tokens": 43}},
            ])
            return

        if "E2E_CONV_TURN1" in joined:
            self._send_sse_chunks([
                {"choices": [{"delta": {"content": "Noted codename Orion-9."}}]},
                {"choices": [{"delta": {}, "finish_reason": "stop"}], "usage": {"prompt_tokens": 25, "completion_tokens": 6, "total_tokens": 31}},
            ])
            return

        if "E2E_EXEC_OVERLIMIT" in joined:
            if len(tool_msgs) == 0:
                args = json.dumps({"command": "sh", "args": ["-c", "head -c 524288 /dev/zero | tr '\\0' 'A'"]})
                self._send_sse_chunks([
                    {"choices": [{"delta": {"tool_calls": [{"index": 0, "id": "call_over_1", "function": {"name": "exec_cmd", "arguments": args}}]}}]},
                    {"choices": [{"delta": {}, "finish_reason": "tool_calls"}], "usage": {"prompt_tokens": 30, "completion_tokens": 12, "total_tokens": 42}},
                ])
            else:
                self._send_sse_chunks([
                    {"choices": [{"delta": {"content": "Command exceeded output limit."}}]},
                    {"choices": [{"delta": {}, "finish_reason": "stop"}], "usage": {"prompt_tokens": 45, "completion_tokens": 8, "total_tokens": 53}},
                ])
            return

        if "E2E_CANCEL_SLOW" in joined:
            if len(tool_msgs) == 0:
                args = json.dumps({"command": "sh", "args": ["-c", "sleep 25"]})
                self._send_sse_chunks([
                    {"choices": [{"delta": {"tool_calls": [{"index": 0, "id": "call_slow_1", "function": {"name": "exec_cmd", "arguments": args}}]}}]},
                    {"choices": [{"delta": {}, "finish_reason": "tool_calls"}], "usage": {"prompt_tokens": 30, "completion_tokens": 12, "total_tokens": 42}},
                ])
            else:
                self._send_sse_chunks([
                    {"choices": [{"delta": {"content": "Done."}}]},
                    {"choices": [{"delta": {}, "finish_reason": "stop"}], "usage": {"prompt_tokens": 35, "completion_tokens": 4, "total_tokens": 39}},
                ])
            return

        self._send_sse_chunks([
            {"choices": [{"delta": {"content": "Default mock response."}}]},
            {"choices": [{"delta": {}, "finish_reason": "stop"}], "usage": {"prompt_tokens": 20, "completion_tokens": 5, "total_tokens": 25}},
        ])


def http_req(base_url, method, path, payload=None, token=None, timeout=15):
    data = json.dumps(payload).encode("utf-8") if payload is not None else None
    headers = {}
    if data is not None:
        headers["Content-Type"] = "application/json"
    if token:
        headers["Authorization"] = f"Bearer {token}"
    req = urllib.request.Request(base_url + path, data=data, headers=headers, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read().decode("utf-8", "replace")
            return resp.status, raw
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode("utf-8", "replace")


def wait_health(base_url, timeout=15.0):
    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            code, raw = http_req(base_url, "GET", "/api/health", timeout=2)
            if code == 200 and json.loads(raw).get("ok"):
                return
        except Exception:
            pass
        time.sleep(0.1)
    raise RuntimeError("new-agent failed to become healthy")


def wait_terminal(base_url, token, task_id, timeout=20.0):
    deadline = time.time() + timeout
    while time.time() < deadline:
        code, raw = http_req(base_url, "GET", f"/api/tasks/{task_id}", token=token)
        assert code == 200, f"GET task failed: {code} {raw}"
        detail = json.loads(raw)
        if detail["task"]["status"] in ("completed", "failed", "cancelled"):
            return detail
        time.sleep(0.05)
    raise RuntimeError(f"task {task_id} did not reach terminal state within {timeout}s")


def start_app(binary, app_port, mock_port, data_dir, ws_dir, pair_code, log_path, extra_env=None):
    env = {
        "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
        "HOME": str(data_dir),
        "NEW_AGENT_ADDR": f"127.0.0.1:{app_port}",
        "NEW_AGENT_DATA_DIR": str(data_dir),
        "NEW_AGENT_WORKSPACE_DIR": str(ws_dir),
        "NEW_AGENT_PAIRING_CODE": pair_code,
        "NEW_AGENT_BASE_URL": f"http://127.0.0.1:{mock_port}/v1",
        "NEW_AGENT_MODEL": "ci-mock-model",
        "NEW_AGENT_MAX_TURNS": "2",
        "NEW_AGENT_MAX_HEAVY_TOOLS": "1",
        "NEW_AGENT_TOOL_REVIEW_MODE": "full_access",
    }
    if extra_env:
        env.update(extra_env)
    log_f = open(log_path, "ab")
    proc = subprocess.Popen([binary], env=env, stdout=log_f, stderr=subprocess.STDOUT)
    return proc, log_f


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--binary", required=True)
    ap.add_argument("--output-dir", required=True)
    ap.add_argument("--app-port", type=int, default=18188)
    ap.add_argument("--mock-port", type=int, default=18189)
    args = ap.parse_args()

    out_dir = pathlib.Path(args.output_dir)
    out_dir.mkdir(parents=True, exist_ok=True)
    pair_code = "ci-e2e-pair-secret-01"
    base_url = f"http://127.0.0.1:{args.app_port}"

    mock_srv = ThreadingHTTPServer(("127.0.0.1", args.mock_port), DeterministicMockHandler)
    mock_thread = threading.Thread(target=mock_srv.serve_forever, daemon=True)
    mock_thread.start()

    results = {"mode": "local_mock_ci_e2e", "checks": {}}
    proc = None
    log_f = None

    try:
        with tempfile.TemporaryDirectory(prefix="new-agent-ci-e2e-") as tmp:
            data_dir = pathlib.Path(tmp) / "data"
            ws_dir = pathlib.Path(tmp) / "workspace"
            data_dir.mkdir()
            ws_dir.mkdir()
            (ws_dir / "notes.txt").write_text("x\n", encoding="utf-8")
            raw_log = pathlib.Path(tmp) / "app.raw.log"

            proc, log_f = start_app(args.binary, args.app_port, args.mock_port, data_dir, ws_dir, pair_code, raw_log)
            wait_health(base_url)

            # 1. Auth enforcement + startup log secret hygiene.
            code_unauth, _ = http_req(base_url, "GET", "/api/snapshot")
            assert code_unauth == 401, f"expected 401 unauth, got {code_unauth}"
            code_pair, raw_pair = http_req(base_url, "POST", "/api/auth/pair", {"pairing_code": pair_code})
            assert code_pair == 200, f"pair failed: {code_pair} {raw_pair}"
            token = json.loads(raw_pair)["token"]
            log_text = raw_log.read_text(encoding="utf-8", errors="replace")
            assert pair_code not in log_text, "pairing code leaked into startup logs!"
            # Verify env-locked provider fields expose locked_fields and reject edits with 409.
            code_prov, raw_prov = http_req(base_url, "GET", "/api/settings/provider", token=token)
            assert code_prov == 200, f"GET provider failed: {code_prov} {raw_prov}"
            prov_obj = json.loads(raw_prov)["provider"]
            assert "base_url" in (prov_obj.get("locked_fields") or []) and "model" in (prov_obj.get("locked_fields") or []), f"expected env-locked fields: {prov_obj}"
            code_lock, _ = http_req(base_url, "PUT", "/api/settings/provider", {"base_url": prov_obj["base_url"], "model": "other-model"}, token=token)
            assert code_lock == 409, f"expected 409 on env-locked model update, got {code_lock}"
            results["checks"]["auth_log_hygiene_and_env_locks"] = "passed"

            # 2a. Negative file verification: notes.txt cannot satisfy "report.txt contains PASS".
            code, raw = http_req(base_url, "POST", "/api/tasks", {
                "session_id": "ci-exec",
                "mode": "execution",
                "goal": "E2E_NEG_NOTES_CLAIM",
                "acceptance_criteria": "report.txt contains PASS",
                "budget": {"max_steps": 3, "max_tool_calls": 4, "max_tokens": 20000, "max_cost_usd": 1.0},
            }, token=token)
            assert code == 201, f"create neg task: {code} {raw}"
            neg_id = json.loads(raw)["task"]["id"]
            neg_det = wait_terminal(base_url, token, neg_id)
            assert neg_det["task"]["status"] == "failed", f"negative claim must fail, got {neg_det['task']}"
            assert len(neg_det.get("evidence") or []) == 0, f"negative claim must record 0 evidence: {neg_det}"
            results["checks"]["negative_file_verification"] = "passed"

            # 2b. Positive file verification: report.txt contains PASS.
            code, raw = http_req(base_url, "POST", "/api/tasks", {
                "session_id": "ci-exec",
                "mode": "execution",
                "goal": "E2E_POS_REPORT_PASS",
                "acceptance_criteria": "report.txt contains PASS",
            }, token=token)
            assert code == 201, f"create pos task: {code} {raw}"
            pos_id = json.loads(raw)["task"]["id"]
            pos_det = wait_terminal(base_url, token, pos_id)
            assert pos_det["task"]["status"] == "completed", f"positive task failed: {pos_det['task']}"
            assert len(pos_det.get("evidence") or []) == 1, f"expected 1 evidence row: {pos_det}"
            art_id = pos_det["evidence"][0]["artifact_id"]
            acode, abody = http_req(base_url, "GET", f"/api/artifacts/{art_id}/content", token=token)
            assert acode == 200 and "PASS" in abody, f"artifact download mismatch: {acode} {abody}"
            results["checks"]["positive_file_verification"] = "passed"

            # 3. Multi-turn conversation continuity.
            _, r1 = http_req(base_url, "POST", "/api/tasks", {
                "session_id": "ci-conv",
                "mode": "conversation",
                "goal": "E2E_CONV_TURN1 My codename is Orion-9",
            }, token=token)
            t1_det = wait_terminal(base_url, token, json.loads(r1)["task"]["id"])
            assert t1_det["task"]["status"] == "completed"
            _, r2 = http_req(base_url, "POST", "/api/tasks", {
                "session_id": "ci-conv",
                "mode": "conversation",
                "goal": "E2E_CONV_TURN2 What is my codename?",
            }, token=token)
            t2_id = json.loads(r2)["task"]["id"]
            t2_det = wait_terminal(base_url, token, t2_id)
            assert t2_det["task"]["status"] == "completed"
            _, snap_raw = http_req(base_url, "GET", "/api/snapshot?session_id=ci-conv", token=token)
            assert "Your codename is Orion-9." in snap_raw, f"multi-turn history missing: {snap_raw}"
            results["checks"]["multi_turn_conversation"] = "passed"

            # 4. Graceful restart with SQLite persistence.
            proc.send_signal(signal.SIGTERM)
            proc.wait(timeout=10)
            log_f.close()
            proc = None
            log_f = None

            proc, log_f = start_app(args.binary, args.app_port, args.mock_port, data_dir, ws_dir, pair_code, raw_log)
            wait_health(base_url)
            _, raw_pair2 = http_req(base_url, "POST", "/api/auth/pair", {"pairing_code": pair_code})
            token = json.loads(raw_pair2)["token"]
            code_p, raw_p = http_req(base_url, "GET", f"/api/tasks/{pos_id}", token=token)
            assert code_p == 200 and json.loads(raw_p)["task"]["status"] == "completed"
            assert len(json.loads(raw_p).get("evidence") or []) == 1
            results["checks"]["graceful_restart_sqlite_persistence"] = "passed"

            # 5. Malformed/truncated stream fails closed.
            _, r_mal = http_req(base_url, "POST", "/api/tasks", {
                "session_id": "ci-err",
                "mode": "conversation",
                "goal": "E2E_MALFORMED_STREAM",
            }, token=token)
            mal_det = wait_terminal(base_url, token, json.loads(r_mal)["task"]["id"])
            assert mal_det["task"]["status"] == "failed", f"malformed stream must fail: {mal_det['task']}"
            results["checks"]["malformed_truncated_stream_rejected"] = "passed"

            # 6a. exec_cmd output-limit termination.
            _, r_ov = http_req(base_url, "POST", "/api/tasks", {
                "session_id": "ci-exec-bounds",
                "mode": "execution",
                "goal": "E2E_EXEC_OVERLIMIT",
                "budget": {"max_steps": 3, "max_tool_calls": 3, "max_tokens": 20000, "max_cost_usd": 1.0},
            }, token=token)
            ov_det = wait_terminal(base_url, token, json.loads(r_ov)["task"]["id"])
            invs = ov_det.get("invocations") or []
            assert any("output limit exceeded" in (inv.get("error") or "") for inv in invs), f"expected output limit error in invocations: {invs}"
            results["checks"]["exec_output_limit_enforced"] = "passed"

            # 6b. Task cancellation while exec_cmd is running.
            _, r_can = http_req(base_url, "POST", "/api/tasks", {
                "session_id": "ci-cancel",
                "mode": "execution",
                "goal": "E2E_CANCEL_SLOW",
            }, token=token)
            can_id = json.loads(r_can)["task"]["id"]
            time.sleep(0.4)
            c_code, c_raw = http_req(base_url, "POST", f"/api/tasks/{can_id}/control", {"action": "cancel"}, token=token)
            assert c_code == 200, f"cancel failed: {c_code} {c_raw}"
            can_det = wait_terminal(base_url, token, can_id, timeout=10.0)
            assert can_det["task"]["status"] == "cancelled", f"expected cancelled, got {can_det['task']}"
            results["checks"]["task_cancellation"] = "passed"

            # 7. Multi-turn Responses API real-process check (previous_response_id chaining + no reasoning leak).
            proc.send_signal(signal.SIGTERM)
            proc.wait(timeout=10)
            log_f.close()
            proc = None
            log_f = None

            resp_data = pathlib.Path(tmp) / "resp-data"
            resp_ws = pathlib.Path(tmp) / "resp-ws"
            resp_data.mkdir()
            resp_ws.mkdir()
            proc, log_f = start_app(
                args.binary,
                args.app_port,
                args.mock_port,
                resp_data,
                resp_ws,
                pair_code,
                raw_log,
                extra_env={
                    "NEW_AGENT_PROVIDER": "openai",
                    "NEW_AGENT_PROVIDER_PROTOCOL": "responses",
                    "NEW_AGENT_MODEL": "gpt-6-luna",
                },
            )
            wait_health(base_url)
            _, raw_pair_r = http_req(base_url, "POST", "/api/auth/pair", {"pairing_code": pair_code})
            token_r = json.loads(raw_pair_r)["token"]
            code_rt, raw_rt = http_req(base_url, "POST", "/api/tasks", {
                "session_id": "ci-responses",
                "mode": "execution",
                "goal": "Write and verify resp_out.txt via Responses API",
                "acceptance_criteria": "resp_out.txt contains RESPONSES_OK",
            }, token=token_r)
            assert code_rt == 201, f"create responses task: {code_rt} {raw_rt}"
            rt_det = wait_terminal(base_url, token_r, json.loads(raw_rt)["task"]["id"])
            assert rt_det["task"]["status"] == "completed", f"responses multi-turn task failed: {rt_det['task']}"
            _, snap_r = http_req(base_url, "GET", "/api/snapshot?session_id=ci-responses", token=token_r)
            assert "INTERNAL_E2E_REASONING_HIDDEN" not in snap_r, "internal reasoning leaked into snapshot!"
            assert "Responses API multi-turn verified." in snap_r, f"missing final Responses reply: {snap_r}"
            results["checks"]["responses_api_multi_turn_chaining"] = "passed"

            # Sanitize logs before writing artifact.
            final_logs = raw_log.read_text(encoding="utf-8", errors="replace")
            final_logs = re.sub(re.escape(pair_code), "[REDACTED]", final_logs)
            final_logs = re.sub(r"Bearer\s+[A-Za-z0-9._-]+", "Bearer [REDACTED]", final_logs)
            (out_dir / "e2e-app-sanitized.log").write_text(final_logs, encoding="utf-8")
            (out_dir / "e2e-summary.json").write_text(json.dumps(results, indent=2) + "\n", encoding="utf-8")
            print(json.dumps(results, indent=2))
    finally:
        if proc is not None:
            proc.terminate()
            try:
                proc.wait(timeout=5)
            except Exception:
                proc.kill()
        if log_f is not None:
            log_f.close()
        mock_srv.shutdown()


if __name__ == "__main__":
    main()
