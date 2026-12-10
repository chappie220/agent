package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/local/new-agent/internal/config"
	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/store"
	"github.com/local/new-agent/internal/tools"
)

func TestResponsesAPIMultiRoundChainingStatelessRecoveryAndCompaction(t *testing.T) {
	writeResponsesSSE := func(w http.ResponseWriter, respObj map[string]any, deltaText string) {
		w.Header().Set("Content-Type", "text/event-stream")
		if deltaText != "" {
			_, _ = fmt.Fprintf(w, "event: response.output_text.delta\ndata: %s\n\n", mustJSON(map[string]any{
				"type":  "response.output_text.delta",
				"delta": deltaText,
			}))
		}
		_, _ = fmt.Fprintf(w, "event: response.completed\ndata: %s\n\n", mustJSON(map[string]any{
			"type":     "response.completed",
			"response": respObj,
		}))
	}

	t.Run("stateful_previous_response_id_chaining_and_recovery_fallback_without_reasoning_leak", func(t *testing.T) {
		var mu sync.Mutex
		var reqs []map[string]any
		turn := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/responses" {
				t.Errorf("unexpected path %q", r.URL.Path)
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			reqs = append(reqs, body)
			turn++
			cur := turn
			mu.Unlock()

			switch cur {
			case 1:
				// Turn 1: return internal reasoning item + function_call(file_write).
				writeResponsesSSE(w, map[string]any{
					"id":     "resp_turn_1",
					"status": "completed",
					"output": []map[string]any{
						{
							"id":                "rs_internal_1",
							"type":              "reasoning",
							"encrypted_content": "ENC_REASONING_SECRET_DO_NOT_SHOW_USER",
							"summary":           []map[string]any{{"type": "summary_text", "text": "INTERNAL_THOUGHT_SECRET"}},
						},
						{
							"id":        "fc_1",
							"type":      "function_call",
							"call_id":   "call_write_1",
							"name":      "file_write",
							"arguments": `{"path":"report.txt","content":"PASS\n"}`,
						},
					},
					"usage": map[string]any{"input_tokens": 20, "output_tokens": 12, "total_tokens": 32},
				}, "")
			case 2:
				// Turn 2: expect stateful previous_response_id="resp_turn_1" + function_call_output.
				// Return another tool call (verify_file).
				writeResponsesSSE(w, map[string]any{
					"id":     "resp_turn_2",
					"status": "completed",
					"output": []map[string]any{
						{
							"id":                "rs_internal_2",
							"type":              "reasoning",
							"encrypted_content": "ENC_REASONING_TURN_2",
						},
						{
							"id":        "fc_2",
							"type":      "function_call",
							"call_id":   "call_verify_2",
							"name":      "verify_file",
							"arguments": `{"path":"report.txt","contains":"PASS","criterion":"report.txt contains PASS"}`,
						},
					},
					"usage": map[string]any{"input_tokens": 25, "output_tokens": 14, "total_tokens": 39},
				}, "")
			case 3:
				// Turn 3: simulate expired previous_response_id to verify automatic recovery fallback!
				if body["previous_response_id"] == "resp_turn_2" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusNotFound)
					_, _ = fmt.Fprint(w, `{"error":{"message":"previous_response_id not found or expired"}}`)
					return
				}
				t.Errorf("expected turn 3 to attempt previous_response_id=resp_turn_2 first")
			default:
				// Turn 4 (recovery replay): must replay exact reasoning + function_call + function_call_output items!
				writeResponsesSSE(w, map[string]any{
					"id":     "resp_turn_4_recovered",
					"status": "completed",
					"output": []map[string]any{
						{
							"id":                "rs_internal_4",
							"type":              "reasoning",
							"encrypted_content": "ENC_REASONING_FINAL",
						},
						{
							"id":   "msg_final",
							"type": "message",
							"role": "assistant",
							"content": []map[string]any{
								{"type": "output_text", "text": "Completed report.txt verification."},
							},
						},
					},
					"usage": map[string]any{"input_tokens": 30, "output_tokens": 8, "total_tokens": 38},
				}, "Completed report.txt verification.")
			}
		}))
		defer srv.Close()

		dir := t.TempDir()
		wsDir := filepath.Join(dir, "workspace")
		st, err := store.Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		defer st.Close()
		tr, err := tools.NewRunner(st, wsDir, 1)
		if err != nil {
			t.Fatalf("new runner: %v", err)
		}

		rt := New(config.Config{
			AppName:         "resp-chain-agent",
			WorkspaceDir:    wsDir,
			MaxAgentTurns:   1,
			MaxHeavyTools:   1,
			DefaultProvider: "openai",
			DefaultProtocol: "responses",
			DefaultBaseURL:  srv.URL + "/v1",
			DefaultModel:    "gpt-6-luna",
			DefaultAPIKey:   "sk-resp-test",
		}, st, tr)
		if err := rt.Start(context.Background()); err != nil {
			t.Fatalf("start runtime: %v", err)
		}
		defer rt.Stop()

		task, _, err := rt.SubmitGoal(context.Background(), SubmitGoalInput{
			SessionID:          "resp-stateful",
			Mode:               domain.TaskModeExecution,
			Goal:               "Write and verify report.txt with PASS",
			AcceptanceCriteria: "report.txt contains PASS",
		})
		if err != nil {
			t.Fatalf("submit goal: %v", err)
		}
		final := waitForTaskTerminal(t, st, task.ID, 5*time.Second)
		if final.Status != domain.TaskCompleted {
			t.Fatalf("expected completed via Responses chaining + recovery, got %s (%s)", final.Status, final.ErrorReason)
		}

		mu.Lock()
		gotReqs := append([]map[string]any(nil), reqs...)
		mu.Unlock()
		if len(gotReqs) != 4 {
			t.Fatalf("expected 4 Responses calls (turn1, turn2 chained, turn3 expired, turn4 recovered), got %d", len(gotReqs))
		}
		if gotReqs[1]["previous_response_id"] != "resp_turn_1" {
			t.Fatalf("expected turn 2 previous_response_id=resp_turn_1, got %#v", gotReqs[1]["previous_response_id"])
		}
		if _, hasPrev := gotReqs[3]["previous_response_id"]; hasPrev {
			t.Fatalf("recovery turn 4 must NOT send expired previous_response_id: %#v", gotReqs[3])
		}
		replayJSON := mustJSON(gotReqs[3]["input"])
		for _, want := range []string{"ENC_REASONING_SECRET_DO_NOT_SHOW_USER", "call_write_1", "call_verify_2", "function_call_output"} {
			if !strings.Contains(replayJSON, want) {
				t.Fatalf("recovery replay missing %q in input: %s", want, replayJSON)
			}
		}

		// Verify internal reasoning NEVER leaked into user-visible messages or steps!
		msgs, _ := st.ListMessagesByTask(context.Background(), task.ID, 50)
		for _, m := range msgs {
			if strings.Contains(m.Content, "ENC_REASONING") || strings.Contains(m.Content, "INTERNAL_THOUGHT_SECRET") {
				t.Fatalf("internal reasoning leaked into user-visible message: %+v", m)
			}
		}
		steps, _ := st.ListSteps(context.Background(), task.ID)
		for _, s := range steps {
			if strings.Contains(s.Summary, "ENC_REASONING") || strings.Contains(s.Summary, "INTERNAL_THOUGHT_SECRET") {
				t.Fatalf("internal reasoning leaked into step summary: %+v", s)
			}
		}
	})

	t.Run("stateless_mode_and_compaction_preserve_encrypted_reasoning_without_exposing_to_user", func(t *testing.T) {
		var mu sync.Mutex
		var compactCalls int
		var respReqs []map[string]any

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)

			if r.URL.Path == "/v1/responses/compact" {
				mu.Lock()
				compactCalls++
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "cmp_1",
					"output": []map[string]any{
						{
							"id":                "cmp_item_1",
							"type":              "compaction",
							"encrypted_content": "OPAQUE_COMPACTED_CONTEXT_BLOB",
						},
						{
							"type":    "function_call_output",
							"call_id": "call_stateless_1",
							"output":  "VERIFIED report.txt",
						},
					},
				})
				return
			}

			mu.Lock()
			respReqs = append(respReqs, body)
			callNum := len(respReqs)
			mu.Unlock()

			switch callNum {
			case 1:
				writeResponsesSSE(w, map[string]any{
					"id":     "resp_sl_1",
					"status": "completed",
					"output": []map[string]any{
						{
							"id":                "rs_sl_1",
							"type":              "reasoning",
							"encrypted_content": "STATELESS_ENC_REASONING_" + strings.Repeat("X", 200),
						},
						{
							"id":        "fc_sl_1",
							"type":      "function_call",
							"call_id":   "call_stateless_1",
							"name":      "file_write",
							"arguments": `{"path":"report.txt","content":"PASS\n"}`,
						},
					},
					"usage": map[string]any{"input_tokens": 20, "output_tokens": 10, "total_tokens": 30},
				}, "")
			case 2:
				writeResponsesSSE(w, map[string]any{
					"id":     "resp_sl_2",
					"status": "completed",
					"output": []map[string]any{
						{
							"id":        "fc_sl_2",
							"type":      "function_call",
							"call_id":   "call_stateless_2",
							"name":      "verify_file",
							"arguments": `{"path":"report.txt","contains":"PASS","criterion":"report.txt contains PASS"}`,
						},
					},
					"usage": map[string]any{"input_tokens": 18, "output_tokens": 10, "total_tokens": 28},
				}, "")
			default:
				writeResponsesSSE(w, map[string]any{
					"id":     "resp_sl_3",
					"status": "completed",
					"output": []map[string]any{
						{
							"id":   "msg_sl_3",
							"type": "message",
							"role": "assistant",
							"content": []map[string]any{
								{"type": "output_text", "text": "Stateless and compacted run succeeded."},
							},
						},
					},
					"usage": map[string]any{"input_tokens": 15, "output_tokens": 8, "total_tokens": 23},
				}, "Stateless and compacted run succeeded.")
			}
		}))
		defer srv.Close()

		dir := t.TempDir()
		wsDir := filepath.Join(dir, "workspace")
		st, err := store.Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		defer st.Close()
		tr, err := tools.NewRunner(st, wsDir, 1)
		if err != nil {
			t.Fatalf("new runner: %v", err)
		}

		rt := New(config.Config{
			AppName:                   "resp-stateless-agent",
			WorkspaceDir:              wsDir,
			MaxAgentTurns:             1,
			MaxHeavyTools:             1,
			DefaultProvider:           "openai",
			DefaultProtocol:           "responses",
			DefaultBaseURL:            srv.URL + "/v1",
			DefaultModel:              "gpt-6-luna",
			DefaultAPIKey:             "sk-resp-stateless",
			ResponsesStateless:        true,
			ResponsesCompactThreshold: 40, // low threshold to trigger /responses/compact deterministically
		}, st, tr)
		if err := rt.Start(context.Background()); err != nil {
			t.Fatalf("start runtime: %v", err)
		}
		defer rt.Stop()

		task, _, err := rt.SubmitGoal(context.Background(), SubmitGoalInput{
			SessionID:          "resp-stateless",
			Mode:               domain.TaskModeExecution,
			Goal:               "Write and verify report.txt with PASS",
			AcceptanceCriteria: "report.txt contains PASS",
		})
		if err != nil {
			t.Fatalf("submit goal: %v", err)
		}
		final := waitForTaskTerminal(t, st, task.ID, 5*time.Second)
		if final.Status != domain.TaskCompleted {
			t.Fatalf("expected stateless+compaction completion, got %s (%s)", final.Status, final.ErrorReason)
		}

		mu.Lock()
		gotCompact := compactCalls
		gotReqs := append([]map[string]any(nil), respReqs...)
		mu.Unlock()

		if gotCompact == 0 {
			t.Fatalf("expected /v1/responses/compact to be invoked when threshold exceeded")
		}
		for i, req := range gotReqs {
			if req["store"] != false {
				t.Fatalf("stateless request %d must send store=false, got %#v", i, req["store"])
			}
			if _, hasPrev := req["previous_response_id"]; hasPrev {
				t.Fatalf("stateless request %d must never send previous_response_id", i)
			}
			incJSON := mustJSON(req["include"])
			if !strings.Contains(incJSON, "reasoning.encrypted_content") {
				t.Fatalf("stateless request %d missing include reasoning.encrypted_content: %s", i, incJSON)
			}
			cmJSON := mustJSON(req["context_management"])
			if !strings.Contains(cmJSON, `"type":"compaction"`) {
				t.Fatalf("request %d missing context_management compaction setting: %s", i, cmJSON)
			}
		}
		if !strings.Contains(mustJSON(gotReqs[1]["input"]), "OPAQUE_COMPACTED_CONTEXT_BLOB") {
			t.Fatalf("expected compacted opaque item forwarded into turn 2 input, got: %s", mustJSON(gotReqs[1]["input"]))
		}

		// User-visible messages must NEVER contain encrypted reasoning or compaction blobs.
		msgs, _ := st.ListMessagesByTask(context.Background(), task.ID, 50)
		for _, m := range msgs {
			if strings.Contains(m.Content, "STATELESS_ENC_REASONING") || strings.Contains(m.Content, "OPAQUE_COMPACTED_CONTEXT_BLOB") {
				t.Fatalf("opaque reasoning/compaction blob leaked to user message: %+v", m)
			}
		}
	})

	t.Run("corrupt_continuation_state_fails_closed_before_provider_request", func(t *testing.T) {
		var mu sync.Mutex
		var calls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			calls++
			mu.Unlock()
			writeResponsesSSE(w, map[string]any{
				"id":     "resp_should_not_run",
				"status": "completed",
				"output": []map[string]any{
					{"id": "msg_1", "type": "message", "role": "assistant", "content": []map[string]any{{"type": "output_text", "text": "unexpected"}}},
				},
			}, "unexpected")
		}))
		defer srv.Close()

		dir := t.TempDir()
		wsDir := filepath.Join(dir, "workspace")
		st, err := store.Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		defer st.Close()
		tr, err := tools.NewRunner(st, wsDir, 1)
		if err != nil {
			t.Fatalf("new runner: %v", err)
		}

		// Create queued conversation task first (before starting runtime), then inject corrupt task_provider_state JSON.
		task, _, err := st.CreateTask(context.Background(), store.CreateTaskInput{
			SessionID: "resp-corrupt",
			Mode:      domain.TaskModeConversation,
			Goal:      "Continue after corrupt state",
		})
		if err != nil {
			t.Fatalf("create task: %v", err)
		}
		if _, err := st.DB().Exec(`
			INSERT INTO task_provider_state(task_id, run_id, protocol, previous_response_id, stateless, state_items_json, updated_at)
			VALUES (?, 'run_old', 'responses', 'resp_old', 0, '{corrupt-not-json-array', datetime('now'))`, task.ID); err != nil {
			t.Fatalf("inject corrupt task_provider_state: %v", err)
		}
		if _, _, err := st.GetTaskProviderState(context.Background(), task.ID); err == nil {
			t.Fatal("expected GetTaskProviderState to reject corrupt state_items_json")
		}

		rt := New(config.Config{
			AppName:         "resp-corrupt-agent",
			WorkspaceDir:    wsDir,
			MaxAgentTurns:   1,
			MaxHeavyTools:   1,
			DefaultProvider: "openai",
			DefaultProtocol: "responses",
			DefaultBaseURL:  srv.URL + "/v1",
			DefaultModel:    "gpt-6-luna",
			DefaultAPIKey:   "sk-resp-corrupt",
		}, st, tr)
		if err := rt.Start(context.Background()); err != nil {
			t.Fatalf("start runtime: %v", err)
		}
		defer rt.Stop()
		rt.Enqueue(task.ID)

		final := waitForTaskTerminal(t, st, task.ID, 5*time.Second)
		if final.Status != domain.TaskFailed || !strings.Contains(final.ErrorReason, "corrupt task_provider_state") {
			t.Fatalf("expected fail-closed on corrupt provider state, got status=%s reason=%q", final.Status, final.ErrorReason)
		}
		mu.Lock()
		gotCalls := calls
		mu.Unlock()
		if gotCalls != 0 {
			t.Fatalf("expected 0 provider HTTP calls when continuation state is corrupt, got %d", gotCalls)
		}
	})

	t.Run("provider_state_write_failure_fails_closed_before_completion_or_next_turn", func(t *testing.T) {
		var mu sync.Mutex
		var calls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			calls++
			mu.Unlock()
			writeResponsesSSE(w, map[string]any{
				"id":     "resp_write_fail_1",
				"status": "completed",
				"output": []map[string]any{
					{"id": "rs_hidden", "type": "reasoning", "encrypted_content": "OPAQUE_REASONING_HIDDEN"},
					{"id": "msg_done", "type": "message", "role": "assistant", "content": []map[string]any{{"type": "output_text", "text": "Should not complete without persisted state"}}},
				},
				"usage": map[string]any{"input_tokens": 10, "output_tokens": 5, "total_tokens": 15},
			}, "Should not complete without persisted state")
		}))
		defer srv.Close()

		dir := t.TempDir()
		wsDir := filepath.Join(dir, "workspace")
		st, err := store.Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		defer st.Close()
		tr, err := tools.NewRunner(st, wsDir, 1)
		if err != nil {
			t.Fatalf("new runner: %v", err)
		}
		if _, err := st.DB().Exec(`CREATE TRIGGER fail_prov_state_write BEFORE INSERT ON task_provider_state BEGIN SELECT RAISE(ABORT, 'simulated provider_state db write failure'); END;`); err != nil {
			t.Fatalf("install write-failure trigger: %v", err)
		}

		rt := New(config.Config{
			AppName:         "resp-writefail-agent",
			WorkspaceDir:    wsDir,
			MaxAgentTurns:   1,
			MaxHeavyTools:   1,
			DefaultProvider: "openai",
			DefaultProtocol: "responses",
			DefaultBaseURL:  srv.URL + "/v1",
			DefaultModel:    "gpt-6-luna",
			DefaultAPIKey:   "sk-resp-writefail",
		}, st, tr)
		if err := rt.Start(context.Background()); err != nil {
			t.Fatalf("start runtime: %v", err)
		}
		defer rt.Stop()

		task, _, err := rt.SubmitGoal(context.Background(), SubmitGoalInput{
			SessionID: "resp-writefail",
			Mode:      domain.TaskModeConversation,
			Goal:      "Test provider state persistence error",
		})
		if err != nil {
			t.Fatalf("submit goal: %v", err)
		}
		final := waitForTaskTerminal(t, st, task.ID, 5*time.Second)
		if final.Status != domain.TaskFailed || !strings.Contains(final.ErrorReason, "simulated provider_state db write failure") {
			t.Fatalf("expected fail-closed when SaveTaskProviderState fails, got status=%s reason=%q", final.Status, final.ErrorReason)
		}
		mu.Lock()
		gotCalls := calls
		mu.Unlock()
		if gotCalls != 1 {
			t.Fatalf("expected exactly 1 provider call before failing closed on persistence error, got %d", gotCalls)
		}
	})
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
