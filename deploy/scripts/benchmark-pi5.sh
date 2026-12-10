#!/bin/sh
# Raspberry Pi 5 (2GB ARM64) resource & performance benchmark harness for new-agent.
# Captures peak RSS (VmHWM / VmRSS), total wall time, per-task p50/p95/max latency,
# and workload breakdown using a prebuilt binary (no compilation performed).
#
# Default mode (--workload synthetic) uses a local stdlib Python OpenAI-compatible
# SSE mock server and requires NO live LLM credentials. Synthetic results measure
# local binary/SQLite/SSE/evidence-gate overhead only and do NOT represent real
# external LLM latency or production network behavior.
#
# UNTESTED ON PHYSICAL RASPBERRY PI 5 HARDWARE.

set -eu

BINARY="${NEW_AGENT_BINARY:-./dist/new-agent-linux-arm64}"
WORKLOAD="synthetic"
TASKS=10
CONCURRENCY=2
APP_PORT=18088
MOCK_PORT=18089
PROVIDER_URL=""
MODEL="bench-mock-model"
OUTPUT_JSON=""
DRY_RUN=0

usage() {
	cat <<'EOF'
Usage:
  benchmark-pi5.sh [options]

Options:
  --binary PATH         Path to prebuilt new-agent binary (default: ./dist/new-agent-linux-arm64)
  --workload MODE       synthetic (default, local mock SSE LLM, no API key) or live (real provider)
  --tasks N             Total tasks to submit (default: 10; split across conversation & execution)
  --concurrency N       MaxAgentTurns / worker concurrency (default: 2)
  --port PORT           Local HTTP port for new-agent (default: 18088)
  --mock-port PORT      Local HTTP port for synthetic SSE mock LLM (default: 18089)
  --provider-url URL    Required only for --workload live (OpenAI-compatible base URL)
  --model NAME          Model name (default: bench-mock-model; required for --workload live)
  --output FILE         Optional path to write JSON benchmark report
  --dry-run             Print planned benchmark configuration without running processes
  -h, --help            Show this help

Notes:
  - Runs a prebuilt ARM64 binary (e.g. GitHub Actions artifact new-agent-linux-arm64); does NOT compile.
  - Synthetic mode measures local runtime, SQLite WAL, SSE decoding, and completion-evidence overhead
    using a deterministic local mock LLM; it does NOT validate live LLM providers or external networks.
  - Live mode requires NEW_AGENT_API_KEY in the environment (never passed on CLI) and --provider-url.
EOF
}

while [ $# -gt 0 ]; do
	case "$1" in
		--binary)
			BINARY="$2"
			shift 2
			;;
		--workload)
			WORKLOAD="$2"
			shift 2
			;;
		--tasks)
			TASKS="$2"
			shift 2
			;;
		--concurrency)
			CONCURRENCY="$2"
			shift 2
			;;
		--port)
			APP_PORT="$2"
			shift 2
			;;
		--mock-port)
			MOCK_PORT="$2"
			shift 2
			;;
		--provider-url)
			PROVIDER_URL="$2"
			shift 2
			;;
		--model)
			MODEL="$2"
			shift 2
			;;
		--output)
			OUTPUT_JSON="$2"
			shift 2
			;;
		--dry-run)
			DRY_RUN=1
			shift
			;;
		-h|--help)
			usage
			exit 0
			;;
		*)
			echo "error: unknown option: $1" >&2
			usage >&2
			exit 2
			;;
	esac
done

case "$WORKLOAD" in
	synthetic|live) ;;
	*)
		echo "error: --workload must be 'synthetic' or 'live'" >&2
		exit 2
		;;
esac

positive_integer() {
	case "$1" in
		''|*[!0-9]*) return 1 ;;
	esac
	digits=$(printf '%s' "$1" | wc -c | tr -d ' ')
	[ "$digits" -le 9 ] && [ "$1" -gt 0 ]
}

valid_port() {
	case "$1" in
		''|*[!0-9]*) return 1 ;;
	esac
	digits=$(printf '%s' "$1" | wc -c | tr -d ' ')
	[ "$digits" -le 5 ] && [ "$1" -ge 1 ] && [ "$1" -le 65535 ]
}

if ! positive_integer "$TASKS"; then
	echo "error: --tasks must be a positive integer" >&2
	exit 2
fi
if ! positive_integer "$CONCURRENCY"; then
	echo "error: --concurrency must be a positive integer" >&2
	exit 2
fi
if ! valid_port "$APP_PORT"; then
	echo "error: --port must be an integer from 1 to 65535" >&2
	exit 2
fi
if ! valid_port "$MOCK_PORT"; then
	echo "error: --mock-port must be an integer from 1 to 65535" >&2
	exit 2
fi
if [ "$WORKLOAD" = "synthetic" ] && [ "$APP_PORT" -eq "$MOCK_PORT" ]; then
	echo "error: --port and --mock-port must differ for synthetic workload" >&2
	exit 2
fi

if [ "$WORKLOAD" = "live" ]; then
	if [ -z "$PROVIDER_URL" ]; then
		echo "error: --workload live requires --provider-url" >&2
		exit 2
	fi
	if [ -z "$(printenv NEW_AGENT_API_KEY 2>/dev/null || true)" ]; then
		echo "error: --workload live requires NEW_AGENT_API_KEY in environment" >&2
		exit 2
	fi
	if [ -z "$MODEL" ]; then
		echo "error: --workload live requires a non-empty --model" >&2
		exit 2
	fi
fi

if [ "$DRY_RUN" -eq 1 ]; then
	cat <<EOF
[dry-run] new-agent Raspberry Pi 5 (2GB ARM64) benchmark plan
  binary:       $BINARY
  workload:     $WORKLOAD ($( [ "$WORKLOAD" = "synthetic" ] && echo "SYNTHETIC_MOCK_LLM - no live credentials" || echo "LIVE_PROVIDER_TARGET" ))
  tasks:        $TASKS (mixed conversation + execution with verify_file criteria)
  concurrency:  $CONCURRENCY
  app_addr:     127.0.0.1:$APP_PORT
  mock_addr:    127.0.0.1:$MOCK_PORT (synthetic only)
  provider_url: ${PROVIDER_URL:-http://127.0.0.1:$MOCK_PORT/v1}
  model:        $MODEL
  output_json:  ${OUTPUT_JSON:-stdout only}
EOF
	exit 0
fi

if [ ! -x "$BINARY" ]; then
	echo "error: prebuilt binary not found or not executable: $BINARY" >&2
	echo "hint: download new-agent-linux-arm64 from GitHub Actions artifacts and chmod +x it" >&2
	exit 1
fi

if ! command -v python3 >/dev/null 2>&1; then
	echo "error: python3 is required for the benchmark harness and mock SSE server" >&2
	exit 1
fi

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/new-agent-bench.XXXXXX")"
APP_PID=""
MOCK_PID=""

cleanup() {
	if [ -n "$APP_PID" ]; then
		kill "$APP_PID" 2>/dev/null || true
		wait "$APP_PID" 2>/dev/null || true
	fi
	if [ -n "$MOCK_PID" ]; then
		kill "$MOCK_PID" 2>/dev/null || true
		wait "$MOCK_PID" 2>/dev/null || true
	fi
	rm -rf "$TMP_DIR"
}
trap cleanup EXIT INT TERM

mkdir -p "$TMP_DIR/data" "$TMP_DIR/workspace"

BASE_URL="$PROVIDER_URL"
if [ "$WORKLOAD" = "synthetic" ]; then
	BASE_URL="http://127.0.0.1:${MOCK_PORT}/v1"
	cat > "$TMP_DIR/mock_llm.py" <<'PYEOF'
import json
import re
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

PORT = int(sys.argv[1])


class MockHandler(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        return

    def do_POST(self):
        length = int(self.headers.get("Content-Length", "0"))
        raw = self.rfile.read(length)
        try:
            body = json.loads(raw.decode("utf-8"))
        except Exception:
            self.send_response(400)
            self.end_headers()
            return

        msgs = body.get("messages") or []
        sys_prompt = msgs[0].get("content", "") if msgs else ""
        is_conv = "mode conversation" in sys_prompt
        tool_msgs = [m for m in msgs if m.get("role") == "tool"]

        task_id = "bench"
        m_id = re.search(r"Task ID:\s*([A-Za-z0-9_-]+)", sys_prompt)
        if m_id:
            task_id = m_id.group(1)

        criterion = ""
        m_crit = re.search(r"1\.\s+\[(?:UNSATISFIED|EVIDENCE_RECORDED)\]\s+(.+)", sys_prompt)
        if m_crit:
            criterion = m_crit.group(1).strip()

        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-cache")
        self.end_headers()

        def send_chunk(obj):
            line = f"data: {json.dumps(obj)}\n\n".encode("utf-8")
            self.wfile.write(line)
            self.wfile.flush()

        if is_conv:
            send_chunk({"choices": [{"delta": {"role": "assistant", "content": "Synthetic benchmark "}}]})
            send_chunk({"choices": [{"delta": {"content": f"reply for {task_id}."}}]})
            send_chunk({
                "choices": [{"delta": {}, "finish_reason": "stop"}],
                "usage": {"prompt_tokens": 40, "completion_tokens": 12, "total_tokens": 52},
            })
        elif len(tool_msgs) == 0:
            target_file = f"{task_id}.txt"
            target_text = f"benchmark deliverable for {task_id}"
            m_rule = re.match(r"^(\S+)\s+contains\s+(.+)$", criterion)
            if m_rule:
                target_file = m_rule.group(1).strip()
                target_text = m_rule.group(2).strip()
            args = json.dumps({"path": target_file, "content": f"{target_text}\n"})
            send_chunk({
                "choices": [{
                    "delta": {
                        "tool_calls": [{
                            "index": 0,
                            "id": f"call_w_{task_id}",
                            "function": {"name": "file_write", "arguments": args},
                        }]
                    }
                }]
            })
            send_chunk({
                "choices": [{"delta": {}, "finish_reason": "tool_calls"}],
                "usage": {"prompt_tokens": 50, "completion_tokens": 18, "total_tokens": 68},
            })
        elif len(tool_msgs) == 1:
            target_file = f"{task_id}.txt"
            target_text = f"benchmark deliverable for {task_id}"
            m_rule = re.match(r"^(\S+)\s+contains\s+(.+)$", criterion)
            if m_rule:
                target_file = m_rule.group(1).strip()
                target_text = m_rule.group(2).strip()
            v_args = {"path": target_file, "contains": target_text}
            if criterion:
                v_args["criterion"] = criterion
            send_chunk({
                "choices": [{
                    "delta": {
                        "tool_calls": [{
                            "index": 0,
                            "id": f"call_v_{task_id}",
                            "function": {"name": "verify_file", "arguments": json.dumps(v_args)},
                        }]
                    }
                }]
            })
            send_chunk({
                "choices": [{"delta": {}, "finish_reason": "tool_calls"}],
                "usage": {"prompt_tokens": 65, "completion_tokens": 16, "total_tokens": 81},
            })
        else:
            send_chunk({"choices": [{"delta": {"role": "assistant", "content": f"Verified {task_id}.txt."}}]})
            send_chunk({
                "choices": [{"delta": {}, "finish_reason": "stop"}],
                "usage": {"prompt_tokens": 75, "completion_tokens": 10, "total_tokens": 85},
            })

        self.wfile.write(b"data: [DONE]\n\n")
        self.wfile.flush()


if __name__ == "__main__":
    srv = ThreadingHTTPServer(("127.0.0.1", PORT), MockHandler)
    srv.serve_forever()
PYEOF
	python3 "$TMP_DIR/mock_llm.py" "$MOCK_PORT" >/dev/null 2>&1 &
	MOCK_PID="$!"
fi

PAIR_CODE="bench-pair-code-01"
NEW_AGENT_ADDR="127.0.0.1:${APP_PORT}" \
NEW_AGENT_DATA_DIR="${TMP_DIR}/data" \
NEW_AGENT_WORKSPACE_DIR="${TMP_DIR}/workspace" \
NEW_AGENT_PAIRING_CODE="${PAIR_CODE}" \
NEW_AGENT_BASE_URL="${BASE_URL}" \
NEW_AGENT_MODEL="${MODEL}" \
NEW_AGENT_MAX_TURNS="${CONCURRENCY}" \
NEW_AGENT_MAX_HEAVY_TOOLS="1" \
NEW_AGENT_TOOL_REVIEW_MODE="review" \
"$BINARY" >"${TMP_DIR}/new-agent.log" 2>&1 &
APP_PID="$!"

python3 - "$APP_PID" "$APP_PORT" "$PAIR_CODE" "$WORKLOAD" "$TASKS" "$CONCURRENCY" "$OUTPUT_JSON" <<'PYEOF'
import concurrent.futures
import json
import os
import platform
import statistics
import sys
import threading
import time
import urllib.request

app_pid = int(sys.argv[1])
app_port = int(sys.argv[2])
pair_code = sys.argv[3]
workload = sys.argv[4]
total_tasks = int(sys.argv[5])
concurrency = int(sys.argv[6])
output_json = sys.argv[7]

base_url = f"http://127.0.0.1:{app_port}"


def read_proc_rss_kib(pid):
    rss = 0
    hwm = 0
    try:
        with open(f"/proc/{pid}/status", "r", encoding="utf-8") as f:
            for line in f:
                if line.startswith("VmRSS:"):
                    rss = int(line.split()[1])
                elif line.startswith("VmHWM:"):
                    hwm = int(line.split()[1])
    except Exception:
        pass
    return rss, hwm


def read_host_mem_mib():
    try:
        with open("/proc/meminfo", "r", encoding="utf-8") as f:
            for line in f:
                if line.startswith("MemTotal:"):
                    return round(int(line.split()[1]) / 1024.0, 1)
    except Exception:
        pass
    return None


def http_json(method, path, payload=None, token=None, timeout=15):
    data = json.dumps(payload).encode("utf-8") if payload is not None else None
    headers = {}
    if data is not None:
        headers["Content-Type"] = "application/json"
    if token:
        headers["Authorization"] = f"Bearer {token}"
    req = urllib.request.Request(base_url + path, data=data, headers=headers, method=method)
    t0 = time.perf_counter()
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        raw = resp.read().decode("utf-8")
        elapsed_ms = (time.perf_counter() - t0) * 1000.0
        return resp.status, json.loads(raw), elapsed_ms


# Wait for /api/health
health_ms = None
deadline = time.time() + 15.0
while time.time() < deadline:
    try:
        code, body, ms = http_json("GET", "/api/health", timeout=2)
        if code == 200 and body.get("ok"):
            health_ms = ms
            break
    except Exception:
        time.sleep(0.1)

if health_ms is None:
    print("error: new-agent failed to become healthy within 15s", file=sys.stderr)
    sys.exit(1)

init_rss_kib, init_hwm_kib = read_proc_rss_kib(app_pid)
_, pair_body, pair_ms = http_json("POST", "/api/auth/pair", {"pairing_code": pair_code})
token = pair_body["token"]
_, _, snap_ms = http_json("GET", "/api/snapshot?session_id=bench", token=token)

sampled_max_rss_kib = init_rss_kib
stop_sampling = threading.Event()


def sampler():
    global sampled_max_rss_kib
    while not stop_sampling.is_set():
        rss, _ = read_proc_rss_kib(app_pid)
        if rss > sampled_max_rss_kib:
            sampled_max_rss_kib = rss
        stop_sampling.wait(0.05)


sampler_thread = threading.Thread(target=sampler, daemon=True)
sampler_thread.start()


def run_one_task(idx):
    is_exec = (idx % 2 == 1)
    mode = "execution" if is_exec else "conversation"
    payload = {
        "session_id": f"bench-{idx % max(1, concurrency)}",
        "mode": mode,
        "goal": f"Benchmark task #{idx} ({mode})",
        "idempotency_key": f"bench-task-{idx}",
    }
    if is_exec:
        payload["acceptance_criteria"] = f"bench_{idx}.txt contains benchmark deliverable #{idx}"

    t_start = time.perf_counter()
    _, created, _ = http_json("POST", "/api/tasks", payload, token=token, timeout=20)
    task_id = created["task"]["id"]

    status = created["task"]["status"]
    while status not in ("completed", "failed", "cancelled"):
        time.sleep(0.03)
        _, detail, _ = http_json("GET", f"/api/tasks/{task_id}", token=token, timeout=20)
        status = detail["task"]["status"]
        if (time.perf_counter() - t_start) > 120.0:
            status = "timeout"
            break
    elapsed_ms = (time.perf_counter() - t_start) * 1000.0
    return {"index": idx, "mode": mode, "status": status, "latency_ms": elapsed_ms}


wall_start = time.perf_counter()
results = []
with concurrent.futures.ThreadPoolExecutor(max_workers=max(1, concurrency)) as pool:
    futs = [pool.submit(run_one_task, i) for i in range(total_tasks)]
    for f in concurrent.futures.as_completed(futs):
        results.append(f.result())
wall_sec = time.perf_counter() - wall_start

stop_sampling.set()
sampler_thread.join(timeout=2.0)
final_rss_kib, peak_hwm_kib = read_proc_rss_kib(app_pid)
peak_rss_kib = max(peak_hwm_kib, sampled_max_rss_kib, final_rss_kib)

latencies = sorted(r["latency_ms"] for r in results)


def pct(vals, p):
    if not vals:
        return 0.0
    k = min(len(vals) - 1, max(0, int(round((p / 100.0) * (len(vals) - 1)))))
    return round(vals[k], 2)


completed = sum(1 for r in results if r["status"] == "completed")
failed = sum(1 for r in results if r["status"] != "completed")
conv_count = sum(1 for r in results if r["mode"] == "conversation")
exec_count = sum(1 for r in results if r["mode"] == "execution")

report = {
    "workload_kind": "synthetic_mock_llm" if workload == "synthetic" else "live_provider_target",
    "synthetic_disclaimer": (
        "Measures local new-agent runtime, SQLite WAL, SSE decoding, and completion-evidence overhead against a local mock LLM; does not represent live LLM latency or external network behavior."
        if workload == "synthetic"
        else "Measures end-to-end runtime with a configured live provider endpoint."
    ),
    "host": {
        "machine": platform.machine(),
        "system": platform.system(),
        "release": platform.release(),
        "cpu_count": os.cpu_count(),
        "mem_total_mib": read_host_mem_mib(),
    },
    "workload": {
        "total_tasks": total_tasks,
        "conversation_tasks": conv_count,
        "execution_tasks": exec_count,
        "concurrency": concurrency,
        "completed": completed,
        "failed": failed,
    },
    "timing": {
        "health_ms": round(health_ms, 2),
        "pair_ms": round(pair_ms, 2),
        "snapshot_ms": round(snap_ms, 2),
        "wall_seconds": round(wall_sec, 3),
        "throughput_tasks_per_sec": round(total_tasks / wall_sec, 2) if wall_sec > 0 else 0.0,
        "task_latency_ms": {
            "min": round(min(latencies), 2) if latencies else 0.0,
            "p50": pct(latencies, 50),
            "p95": pct(latencies, 95),
            "max": round(max(latencies), 2) if latencies else 0.0,
            "mean": round(statistics.mean(latencies), 2) if latencies else 0.0,
        },
    },
    "memory": {
        "initial_rss_mib": round(init_rss_kib / 1024.0, 2),
        "final_rss_mib": round(final_rss_kib / 1024.0, 2),
        "peak_rss_mib": round(peak_rss_kib / 1024.0, 2),
        "peak_vmhwm_kib": peak_hwm_kib,
    },
}

text = json.dumps(report, indent=2)
print(text)
if output_json:
    with open(output_json, "w", encoding="utf-8") as f:
        f.write(text + "\n")

if failed > 0:
    sys.exit(1)
PYEOF
