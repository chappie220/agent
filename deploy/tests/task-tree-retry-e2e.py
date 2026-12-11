#!/usr/bin/env python3
"""Exercise task retry and model fences over HTTP against a compiled agent."""
import argparse
import concurrent.futures
import http.client
import json
import pathlib
import runpy
import socket
import sqlite3
import subprocess
import tempfile
import threading
import time
from collections import Counter
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

helpers = runpy.run_path(str(pathlib.Path(__file__).resolve().parents[1] / "scripts" / "ci-e2e-harness.py"))
TERMINAL = {"completed", "failed", "cancelled"}


def run_case(binary, case):
    calls = Counter()
    lock = threading.Lock()
    old_sent, retry_sent, peer_sent = (threading.Event() for _ in range(3))
    release_old, release_retry, release_peer = (threading.Event() for _ in range(3))
    final_inputs = []

    class Model(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def do_POST(self):
            data = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            messages = data["messages"]
            system = messages[0]["content"]
            role = next((name for name in ("grandchild", "peer-child", "retry-child")
                         if "Parent Task ID:" in system and name in system.split("## Recorded Steps")[0]), "parent")
            with lock:
                calls[role] += 1
                turn = calls[role]
            tool_calls, content = [], ""

            def tool(name, **params):
                tool_calls.append({
                    "id": f"{role}-{turn}-{len(tool_calls)}",
                    "type": "function",
                    "function": {"name": name, "arguments": json.dumps(params)},
                })

            def reject():
                self.send_error(400, "first attempt rejected")
            if role == "parent":
                if turn == 1:
                    tool("spawn_subtask", goal="retry-child", max_steps=4)
                    if case not in {"stale", "restart"}:
                        tool("spawn_subtask", goal="peer-child", max_steps=5)
                else:
                    summaries = [m["content"] for m in messages if m.get("role") == "user"
                                 and m["content"].startswith("[Subtask results]\n")]
                    summary = summaries[-1] if summaries else ""
                    final_inputs.append(summary)
                    if case in {"stale", "restart"} and turn == 2:
                        old_sent.set()
                        release_old.wait(15)
                    status = "completed" if "status=completed" in summary else "failed"
                    content = "summary:" + status
            elif role == "peer-child":
                peer_sent.set()
                release_peer.wait(15)
                return reject()
            elif role == "grandchild":
                if turn == 1:
                    tool("verify_file", path="fixture.txt")
                else:
                    content = "verified grandchild"
            elif case == "nested" and turn == 1:
                tool("spawn_subtask", goal="grandchild", max_steps=2)
            elif turn == (2 if case == "nested" else 1):
                return reject()
            elif not any(m.get("role") == "tool" and "VERIFIED fixture.txt" in str(m.get("content", "")) for m in messages):
                retry_sent.set()
                release_retry.wait(15)
                tool("verify_file", path="fixture.txt")
            else:
                content = "verified child"

            message = {"content": content}
            if tool_calls:
                message["tool_calls"] = tool_calls
            body = json.dumps({
                "choices": [{"message": message, "finish_reason": "tool_calls" if tool_calls else "stop"}],
                "usage": {"prompt_tokens": 20, "completion_tokens": 10, "cost_usd": 0.03},
            }).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            try:
                self.wfile.write(body)
            except BrokenPipeError:
                pass

    server = ThreadingHTTPServer(("127.0.0.1", 0), Model)
    worker = threading.Thread(target=server.serve_forever, daemon=True)
    worker.start()
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        port = listener.getsockname()[1]
    base = f"http://127.0.0.1:{port}"
    pair = "tree-retry-test-pair"
    with tempfile.TemporaryDirectory(prefix="agent-tree-retry-") as temp:
        directory = pathlib.Path(temp)
        dbdir, ws = directory / "data", directory / "workspace"
        dbdir.mkdir()
        ws.mkdir()
        (ws / "fixture.txt").write_text("durable verification fixture\n")
        proc, log = helpers["start_app"](binary, port, server.server_port, dbdir, ws, pair,
                                          directory / "agent.log", {"NEW_AGENT_MAX_TURNS": "4"})
        try:
            helpers["wait_health"](base)
            token = None

            def req(method, path, payload=None, status=200, auth=None):
                code, raw = helpers["http_req"](base, method, path, payload, auth or token)
                assert code == status, (case, path, code, raw)
                return json.loads(raw)

            token = req("POST", "/api/auth/pair", {"pairing_code": pair})["token"]
            root = req("POST", "/api/tasks", {
                "session_id": f"tree-{case}", "goal": "Summarize the subordinate results", "mode": "conversation",
                "budget": {"max_steps": 20, "max_tool_calls": 40, "max_tokens": 300000, "max_cost_usd": 2},
            }, status=201)["task"]["id"]

            def detail(task):
                return req("GET", "/api/tasks/" + task)

            def eventually(find):
                for _ in range(300):
                    if result := find():
                        return result
                    time.sleep(0.04)
                raise AssertionError(f"{case}: did not observe required task state")

            def read_reservation(child):
                with sqlite3.connect(dbdir / "agent.db") as db:
                    return db.execute(
                        """SELECT rem_steps,rem_tool_calls,rem_tokens,rem_cost_usd FROM task_budget_entries
                           WHERE task_id=? AND entry_kind='child_reserve' AND settled=0""", (child,)
                    ).fetchone()

            child = eventually(lambda: next((task for task in detail(root)["subtasks"]
                                 if task["goal"] == "retry-child" and task["status"] == "failed"), None))["id"]
            assert (old_sent if case in {"stale", "restart"} else peer_sent).wait(10), case
            endpoint = f"/api/tasks/{child}/control"
            if case == "duplicate":
                conn = http.client.HTTPConnection("127.0.0.1", port, timeout=10)
                try:
                    conn.request("POST", endpoint, '{"action":"resume"}', {
                        "Authorization": f"Bearer {token}", "Content-Type": "application/json",
                    })
                    reply = conn.getresponse()
                    assert reply.status == 200
                    reply.close()  # The committed reply body is lost; clients retry below.
                finally:
                    conn.close()
            else:
                req("POST", endpoint, {"action": "resume"})
            assert retry_sent.wait(10), (case, dict(calls))
            reservation = read_reservation(child)
            snapshot = detail(child)["task"]
            reply_fences = []
            if case == "duplicate":
                # Separate pairing sessions and connections model phone, tablet and desktop.
                devices = [req("POST", "/api/auth/pair", {"pairing_code": pair})["token"] for _ in range(3)]
                with concurrent.futures.ThreadPoolExecutor(max_workers=20) as pool:
                    replies = list(pool.map(
                        lambda i: req("POST", endpoint, {"action": "resume"}, auth=devices[i % 3]), range(20)
                    ))
                reply_fences = [(r["task"]["revision"], r["task"].get("active_run_id")) for r in replies]

            if case == "restart":
                parent_waiting = detail(root)["task"]
                assert parent_waiting["status"] == "waiting" and child in parent_waiting["wakeup"]["ref_id"]
                req("POST", f"/api/tasks/{root}/control", {"action": "steer", "instruction": "Prefer current evidence"})
                assert detail(root)["task"]["status"] == "waiting"
                proc.terminate()
                proc.wait(timeout=8)
                log.close()
                release_old.set()
                proc, log = helpers["start_app"](binary, port, server.server_port, dbdir, ws, pair,
                                                  directory / "agent.log", {"NEW_AGENT_MAX_TURNS": "4"})
                helpers["wait_health"](base)
                assert detail(root)["task"]["status"] == "waiting"

            release_retry.set()
            child_final = helpers["wait_terminal"](base, token, child)
            release_old.set()
            release_peer.set()
            root_final = helpers["wait_terminal"](base, token, root)
            def charges(task):
                with sqlite3.connect(dbdir / "agent.db") as db:
                    return db.execute(
                        """SELECT sum(steps),sum(tool_calls),sum(tokens),round(sum(cost_usd),6)
                           FROM task_budget_entries WHERE task_id=? AND entry_kind!='child_reserve'""", (task,)
                    ).fetchone()
            with sqlite3.connect(dbdir / "agent.db") as db:
                final_answer = db.execute(
                    "SELECT content FROM messages WHERE task_id=? AND role='assistant' ORDER BY created_at DESC LIMIT 1",
                    (root,)
                ).fetchone()
            child_counts = child_final["task"]["usage"]
            return {
                "case": case, "requests": dict(calls), "reservation_at_retry": reservation,
                "child_status": child_final["task"]["status"], "parent_status": root_final["task"]["status"],
                "parent_answer": final_answer[0] if final_answer else None,
                "latest_parent_summary": final_inputs[-1] if final_inputs else "",
                "child_charges": charges(child),
                "grandchild_charges": charges(detail(child)["subtasks"][0]["id"]) if case == "nested" else None,
                "child_snapshot_steps": child_counts["steps"], "child_snapshot_cost": child_counts["cost_usd"],
                "child_runs": len(child_final["runs"]),
                "unfinished_child_runs": sum(r["status"] == "running" or not r.get("finished_at") for r in child_final["runs"]),
                "replies_kept_fence": all(fence == (snapshot["revision"], snapshot.get("active_run_id")) for fence in reply_fences),
                "root_reserved_steps": root_final["budget_ledger"]["reserved_steps"],
            }
        finally:
            release_old.set()
            release_retry.set()
            release_peer.set()
            proc.terminate()
            try:
                proc.wait(timeout=8)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()
            log.close()
            server.shutdown()
            server.server_close()


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", required=True)
    parser.add_argument("--output", required=True, type=pathlib.Path)
    parser.add_argument("--case", choices=("nested", "stale", "duplicate", "restart"), action="append")
    args = parser.parse_args()
    results = [run_case(str(pathlib.Path(args.binary).absolute()), case)
               for case in (args.case or ("nested", "stale", "duplicate", "restart"))]
    args.output.write_text(json.dumps(results, indent=2) + "\n")
    print(json.dumps(results, indent=2))
    for result in results:
        case = result["case"]
        if case == "nested":
            assert result["reservation_at_retry"][0] == 1 and result["child_charges"][0] == 2
            assert result["grandchild_charges"][0] == 2 and result["child_status"] == "failed"
        elif case in {"stale", "restart"}:
            assert result["parent_answer"] == "summary:completed" and "verified child" in result["latest_parent_summary"]
        elif case == "duplicate":
            assert result["replies_kept_fence"] and result["requests"]["retry-child"] == 3
            assert result["child_runs"] == 2 and result["child_snapshot_steps"] == 2 and result["child_snapshot_cost"] == 0.06
        assert result["unfinished_child_runs"] == 0 and result["root_reserved_steps"] == 0


if __name__ == "__main__":
    main()
