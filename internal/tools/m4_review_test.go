package tools

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/local/new-agent/internal/domain"
	"github.com/local/new-agent/internal/provider"
	"github.com/local/new-agent/internal/review"
	"github.com/local/new-agent/internal/store"
)

type spyTool struct {
	name      string
	heavy     bool
	calls     atomic.Int32
	mu        sync.Mutex
	lastArgs  string
	lastTC    ToolContext
	resultOut string
}

func (s *spyTool) IsHeavy() bool { return s.heavy }
func (s *spyTool) Definition() provider.ToolDef {
	return provider.ToolDef{Name: s.name, Description: "spy tool"}
}
func (s *spyTool) Execute(_ context.Context, tc ToolContext, argsJSON string) (ToolResult, error) {
	s.calls.Add(1)
	s.mu.Lock()
	s.lastArgs = argsJSON
	s.lastTC = tc
	s.mu.Unlock()
	out := s.resultOut
	if out == "" {
		out = "executed:" + s.name
	}
	return ToolResult{Output: out, Heavy: s.heavy}, nil
}

type fakeReviewer struct {
	mu       sync.Mutex
	calls    int
	seenReqs []review.ReviewRequest
	fn       func(ctx context.Context, req review.ReviewRequest) (review.ReviewDecision, error)
}

func (f *fakeReviewer) Review(ctx context.Context, req review.ReviewRequest) (review.ReviewDecision, error) {
	f.mu.Lock()
	f.calls++
	f.seenReqs = append(f.seenReqs, req)
	fn := f.fn
	f.mu.Unlock()
	return fn(ctx, req)
}

func (f *fakeReviewer) CallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeReviewer) LastRequest() review.ReviewRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.seenReqs) == 0 {
		return review.ReviewRequest{}
	}
	return f.seenReqs[len(f.seenReqs)-1]
}

func setupReviewRunnerTest(t *testing.T) (*store.Store, *Runner, *StoreApprovalService, *spyTool, *spyTool, domain.Task, domain.Run) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	tr, err := NewRunner(st, filepath.Join(dir, "ws"), 2)
	if err != nil {
		t.Fatalf("new runner: %v", err)
	}

	execSpy := &spyTool{name: "exec_cmd", heavy: true, resultOut: "exec-ok"}
	browserSpy := &spyTool{name: "browser_interact", heavy: true, resultOut: "browser-ok"}
	tr.Register(execSpy)
	tr.Register(browserSpy)

	approvals := NewStoreApprovalService(st)
	tr.SetApprovalService(approvals)

	ctx := context.Background()
	task, _, err := st.CreateTask(ctx, store.CreateTaskInput{
		SessionID:   "m4-sess",
		Title:       "Deploy Check",
		Goal:        "Verify workspace files and check status page",
		Constraints: "Read-only unless user approves",
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	run, _, err := st.StartRun(ctx, task.ID, task.Revision)
	if err != nil {
		t.Fatalf("start run: %v", err)
	}
	return st, tr, approvals, execSpy, browserSpy, task, run
}

func waitForPendingApproval(t *testing.T, st *store.Store, taskID string, timeout time.Duration) domain.ToolApproval {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		list, err := st.ListToolApprovals(context.Background(), store.ToolApprovalFilter{
			Status: string(domain.ToolApprovalPending),
			TaskID: taskID,
		})
		if err == nil && len(list) > 0 {
			return list[0]
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for pending approval for task %s", taskID)
	return domain.ToolApproval{}
}

func TestM4Threshold60AutoAllowsAndPassesTaskContext(t *testing.T) {
	_, tr, _, execSpy, browserSpy, task, run := setupReviewRunnerTest(t)

	rev := &fakeReviewer{
		fn: func(_ context.Context, req review.ReviewRequest) (review.ReviewDecision, error) {
			return review.ReviewDecision{
				RiskScore:  60, // exact threshold <= 60 auto-allows
				Reason:     "Exact threshold 60 auto-allow for " + req.ToolName,
				Model:      review.SupportedDecisionModel,
				ReviewedAt: time.Now().UTC(),
			}, nil
		},
	}
	tr.SetReviewer(rev)

	tc := ToolContext{
		SessionID:       task.SessionID,
		TaskID:          task.ID,
		RunID:           run.ID,
		TaskTitle:       task.Title,
		TaskGoal:        task.Goal,
		TaskConstraints: task.Constraints,
	}

	// Both exec_cmd and browser_interact are intercepted and allowed at score == 60.
	execArgs := `{"command":"ls","args":["-la"]}`
	inv, res, err := tr.Run(context.Background(), tc, "act-allow-60-exec", "exec_cmd", execArgs)
	if err != nil || inv.Status != domain.InvocationSucceeded || res.Output != "exec-ok" {
		t.Fatalf("expected exec_cmd at score 60 to run, got inv=%+v res=%+v err=%v", inv, res, err)
	}
	if execSpy.calls.Load() != 1 || execSpy.lastArgs != execArgs {
		t.Fatalf("expected exact exec_cmd args executed once, calls=%d args=%q", execSpy.calls.Load(), execSpy.lastArgs)
	}
	seen := rev.LastRequest()
	if seen.TaskTitle != task.Title || seen.TaskGoal != task.Goal || seen.TaskConstraints != task.Constraints || seen.ToolName != "exec_cmd" {
		t.Fatalf("task context did not reach reviewer: %+v", seen)
	}

	browserArgs := `{"url":"https://example.com","screenshot":false}`
	invB, resB, err := tr.Run(context.Background(), tc, "act-allow-60-browser", "browser_interact", browserArgs)
	if err != nil || invB.Status != domain.InvocationSucceeded || resB.Output != "browser-ok" {
		t.Fatalf("expected browser_interact at score 60 to run, got inv=%+v res=%+v err=%v", invB, resB, err)
	}
	if browserSpy.calls.Load() != 1 || browserSpy.lastArgs != browserArgs {
		t.Fatalf("expected exact browser_interact args executed once, calls=%d args=%q", browserSpy.calls.Load(), browserSpy.lastArgs)
	}
	if rev.CallCount() != 2 {
		t.Fatalf("expected 2 review calls (exec_cmd + browser_interact), got %d", rev.CallCount())
	}

	// ActionID idempotency: retrying an already-succeeded ActionID returns cached result without re-reviewing or re-executing.
	invReplay, resReplay, err := tr.Run(context.Background(), tc, "act-allow-60-exec", "exec_cmd", execArgs)
	if err != nil || invReplay.Status != domain.InvocationSucceeded || resReplay.Output != "exec-ok" {
		t.Fatalf("expected cached replay result, got inv=%+v res=%+v err=%v", invReplay, resReplay, err)
	}
	if execSpy.calls.Load() != 1 || rev.CallCount() != 2 {
		t.Fatalf("replay must not re-execute or re-review: execCalls=%d reviewCalls=%d", execSpy.calls.Load(), rev.CallCount())
	}
}

func TestM4UnaffectedToolProceedsWithoutReview(t *testing.T) {
	_, tr, _, _, _, task, run := setupReviewRunnerTest(t)
	// Reviewer is intentionally nil (fail-closed for gated tools).
	tr.SetReviewer(nil)

	tc := ToolContext{
		SessionID: task.SessionID,
		TaskID:    task.ID,
		RunID:     run.ID,
		TaskTitle: task.Title,
		TaskGoal:  task.Goal,
	}
	inv, res, err := tr.Run(context.Background(), tc, "act-file-write-1", "file_write", `{"path":"note.txt","content":"hello"}`)
	if err != nil || inv.Status != domain.InvocationSucceeded || !strings.Contains(res.Output, "wrote 5 bytes") {
		t.Fatalf("unaffected tool file_write should succeed without reviewer, got inv=%+v res=%+v err=%v", inv, res, err)
	}
}

func TestM4Score61AsksUserAndApproveExecutesOnceWithoutSecondReview(t *testing.T) {
	st, tr, approvals, execSpy, _, task, run := setupReviewRunnerTest(t)
	approvals.SetTimeout(5 * time.Second)

	rev := &fakeReviewer{
		fn: func(_ context.Context, _ review.ReviewRequest) (review.ReviewDecision, error) {
			return review.ReviewDecision{
				RiskScore:  61, // exact boundary > 60 prompts user
				Reason:     "Command modifies workspace files; requires human approval.",
				Model:      review.SupportedDecisionModel,
				ReviewedAt: time.Now().UTC(),
			}, nil
		},
	}
	tr.SetReviewer(rev)

	tc := ToolContext{
		SessionID: task.SessionID,
		TaskID:    task.ID,
		RunID:     run.ID,
		TaskTitle: task.Title,
		TaskGoal:  task.Goal,
	}
	exactArgs := `{"command":"rm","args":["-f","tmp.txt"]}`

	doneCh := make(chan error, 1)
	var gotInv domain.ToolInvocation
	var gotRes ToolResult
	go func() {
		var err error
		gotInv, gotRes, err = tr.Run(context.Background(), tc, "act-score-61-approve", "exec_cmd", exactArgs)
		doneCh <- err
	}()

	pending := waitForPendingApproval(t, st, task.ID, 2*time.Second)
	if pending.RiskScore != 61 || pending.ToolName != "exec_cmd" || pending.ArgsSHA256 != review.HashArgs(exactArgs) {
		t.Fatalf("unexpected pending approval: %+v", pending)
	}
	if execSpy.calls.Load() != 0 {
		t.Fatalf("tool must not execute before approval")
	}

	if _, err := approvals.Approve(context.Background(), pending.ID, "approved by user"); err != nil {
		t.Fatalf("approve failed: %v", err)
	}

	if err := <-doneCh; err != nil {
		t.Fatalf("expected approved tool to succeed, got err=%v", err)
	}
	if gotInv.Status != domain.InvocationSucceeded || gotRes.Output != "exec-ok" {
		t.Fatalf("unexpected invocation/result after approve: inv=%+v res=%+v", gotInv, gotRes)
	}
	if execSpy.calls.Load() != 1 || execSpy.lastArgs != exactArgs {
		t.Fatalf("expected exact payload executed once, calls=%d args=%q", execSpy.calls.Load(), execSpy.lastArgs)
	}
	if rev.CallCount() != 1 {
		t.Fatalf("user approval must bypass any second model review, got %d review calls", rev.CallCount())
	}

	finalApr, err := st.GetToolApproval(context.Background(), pending.ID)
	if err != nil || finalApr.Status != domain.ToolApprovalConsumed || finalApr.ConsumedAt == nil {
		t.Fatalf("expected consumed approval, got %+v err=%v", finalApr, err)
	}

	// Replay: approving or consuming the same approval a second time must fail.
	if _, err := approvals.Approve(context.Background(), pending.ID, "replay"); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("expected ErrInvalidTransition on replay approve, got %v", err)
	}
	if _, err := st.ConsumeToolApproval(context.Background(), pending.ID, task.ID, "act-score-61-approve", "exec_cmd", review.HashArgs(exactArgs), time.Now().UTC()); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("expected ErrInvalidTransition on replay consume, got %v", err)
	}
}

func TestM4Score61RejectTimeoutAndCancelNeverExecute(t *testing.T) {
	t.Run("reject", func(t *testing.T) {
		st, tr, approvals, execSpy, _, task, run := setupReviewRunnerTest(t)
		approvals.SetTimeout(5 * time.Second)
		tr.SetReviewer(&fakeReviewer{
			fn: func(_ context.Context, _ review.ReviewRequest) (review.ReviewDecision, error) {
				return review.ReviewDecision{RiskScore: 85, Reason: "High risk", Model: review.SupportedDecisionModel}, nil
			},
		})
		tc := ToolContext{SessionID: task.SessionID, TaskID: task.ID, RunID: run.ID, TaskTitle: task.Title, TaskGoal: task.Goal}

		doneCh := make(chan error, 1)
		var gotInv domain.ToolInvocation
		go func() {
			var err error
			gotInv, _, err = tr.Run(context.Background(), tc, "act-reject-1", "exec_cmd", `{"command":"sh","args":["-c","echo danger"]}`)
			doneCh <- err
		}()

		pending := waitForPendingApproval(t, st, task.ID, 2*time.Second)
		if _, err := approvals.Reject(context.Background(), pending.ID, "do not run"); err != nil {
			t.Fatalf("reject failed: %v", err)
		}
		err := <-doneCh
		if err == nil || !strings.Contains(err.Error(), "rejected") {
			t.Fatalf("expected rejection error, got %v", err)
		}
		if execSpy.calls.Load() != 0 {
			t.Fatalf("rejected tool must never execute")
		}
		if gotInv.Status != domain.InvocationFailed {
			t.Fatalf("rejected invocation must be failed, got %s", gotInv.Status)
		}
	})

	t.Run("timeout_default_deny", func(t *testing.T) {
		st, tr, approvals, execSpy, _, task, run := setupReviewRunnerTest(t)
		approvals.SetTimeout(80 * time.Millisecond)
		tr.SetReviewer(&fakeReviewer{
			fn: func(_ context.Context, _ review.ReviewRequest) (review.ReviewDecision, error) {
				return review.ReviewDecision{RiskScore: 90, Reason: "Destructive", Model: review.SupportedDecisionModel}, nil
			},
		})
		tc := ToolContext{SessionID: task.SessionID, TaskID: task.ID, RunID: run.ID, TaskTitle: task.Title, TaskGoal: task.Goal}

		inv, _, err := tr.Run(context.Background(), tc, "act-timeout-1", "exec_cmd", `{"command":"rm","args":["-rf","x"]}`)
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("expected timeout error, got %v", err)
		}
		if execSpy.calls.Load() != 0 || inv.Status != domain.InvocationFailed {
			t.Fatalf("timed-out tool must never execute (calls=%d status=%s)", execSpy.calls.Load(), inv.Status)
		}
		list, _ := st.ListToolApprovals(context.Background(), store.ToolApprovalFilter{TaskID: task.ID})
		if len(list) != 1 || list[0].Status != domain.ToolApprovalExpired {
			t.Fatalf("expected expired approval persisted, got %+v", list)
		}
		// Late approval after expiry must be rejected.
		if _, err := approvals.Approve(context.Background(), list[0].ID, "too late"); !errors.Is(err, store.ErrInvalidTransition) {
			t.Fatalf("expected ErrInvalidTransition on expired approval, got %v", err)
		}
	})

	t.Run("five_minute_clock_expiry_boundary", func(t *testing.T) {
		st, _, approvals, _, _, task, run := setupReviewRunnerTest(t)
		t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		curNow := t0
		approvals.SetClock(func() time.Time { return curNow })

		apr, err := st.CreateToolApproval(context.Background(), store.CreateToolApprovalInput{
			SessionID:    task.SessionID,
			TaskID:       task.ID,
			RunID:        run.ID,
			ActionID:     "act-5m-clock",
			ToolName:     "exec_cmd",
			ArgsSHA256:   review.HashArgs(`{"command":"ls"}`),
			ArgsSummary:  "ls",
			RiskScore:    75,
			ReviewReason: "Check 5m expiry",
			ExpiresAt:    t0.Add(review.DefaultApprovalTimeout),
			Now:          t0,
		})
		if err != nil {
			t.Fatalf("create approval: %v", err)
		}
		if !apr.ExpiresAt.Equal(t0.Add(5 * time.Minute)) {
			t.Fatalf("expected 5m expiry, got %s", apr.ExpiresAt)
		}

		// Exact equality now == expires_at must be treated as expired (default deny).
		curNow = t0.Add(5 * time.Minute)
		if _, err := approvals.Approve(context.Background(), apr.ID, "at exact 5m"); !errors.Is(err, store.ErrApprovalExpired) {
			t.Fatalf("expected ErrApprovalExpired at exact expires_at equality, got %v", err)
		}
		got, _ := st.GetToolApproval(context.Background(), apr.ID)
		if got.Status != domain.ToolApprovalExpired {
			t.Fatalf("expected status expired at exact equality, got %s", got.Status)
		}

		// Approve 1s before expiry, then attempt ConsumeToolApproval at exact expires_at equality -> must expire and fail.
		apr2, err := st.CreateToolApproval(context.Background(), store.CreateToolApprovalInput{
			SessionID:    task.SessionID,
			TaskID:       task.ID,
			RunID:        run.ID,
			ActionID:     "act-5m-consume-eq",
			ToolName:     "exec_cmd",
			ArgsSHA256:   review.HashArgs(`{"command":"ls"}`),
			ArgsSummary:  `{"command":"ls"}`,
			RiskScore:    75,
			ReviewReason: "Check consume exact 5m expiry",
			ExpiresAt:    t0.Add(review.DefaultApprovalTimeout),
			Now:          t0,
		})
		if err != nil {
			t.Fatalf("create approval 2: %v", err)
		}
		curNow = t0.Add(5*time.Minute - time.Second)
		if _, err := approvals.Approve(context.Background(), apr2.ID, "before 5m"); err != nil {
			t.Fatalf("approve before expiry failed: %v", err)
		}
		if _, err := st.ConsumeToolApproval(
			context.Background(),
			apr2.ID,
			task.ID,
			"act-5m-consume-eq",
			"exec_cmd",
			review.HashArgs(`{"command":"ls"}`),
			t0.Add(5*time.Minute),
		); !errors.Is(err, store.ErrApprovalExpired) {
			t.Fatalf("expected ConsumeToolApproval to reject exact expires_at equality with ErrApprovalExpired, got %v", err)
		}
		got2, _ := st.GetToolApproval(context.Background(), apr2.ID)
		if got2.Status != domain.ToolApprovalExpired {
			t.Fatalf("expected approval 2 expired on exact-boundary consume, got %s", got2.Status)
		}
	})

	t.Run("context_cancel", func(t *testing.T) {
		st, tr, approvals, execSpy, _, task, run := setupReviewRunnerTest(t)
		approvals.SetTimeout(5 * time.Second)
		tr.SetReviewer(&fakeReviewer{
			fn: func(_ context.Context, _ review.ReviewRequest) (review.ReviewDecision, error) {
				return review.ReviewDecision{RiskScore: 70, Reason: "Needs user confirm", Model: review.SupportedDecisionModel}, nil
			},
		})
		tc := ToolContext{SessionID: task.SessionID, TaskID: task.ID, RunID: run.ID, TaskTitle: task.Title, TaskGoal: task.Goal}

		ctx, cancel := context.WithCancel(context.Background())
		doneCh := make(chan error, 1)
		var gotInv domain.ToolInvocation
		go func() {
			var err error
			gotInv, _, err = tr.Run(ctx, tc, "act-cancel-1", "exec_cmd", `{"command":"echo","args":["hi"]}`)
			doneCh <- err
		}()

		pending := waitForPendingApproval(t, st, task.ID, 2*time.Second)
		cancel()

		err := <-doneCh
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if execSpy.calls.Load() != 0 || gotInv.Status != domain.InvocationCancelled {
			t.Fatalf("cancelled tool must never execute (calls=%d status=%s)", execSpy.calls.Load(), gotInv.Status)
		}
		after, _ := st.GetToolApproval(context.Background(), pending.ID)
		if after.Status != domain.ToolApprovalCancelled {
			t.Fatalf("expected cancelled approval, got %s", after.Status)
		}
	})
}

func TestM4OperationBindingNoMutatedArgsAndStartupReconcileCancelsStaleApprovals(t *testing.T) {
	st, _, _, _, _, task, run := setupReviewRunnerTest(t)
	ctx := context.Background()
	now := time.Now().UTC()

	origArgs := `{"command":"ls","args":["src"]}`
	mutatedArgs := `{"command":"rm","args":["-rf","src"]}`

	apr, err := st.CreateToolApproval(ctx, store.CreateToolApprovalInput{
		SessionID:    task.SessionID,
		TaskID:       task.ID,
		RunID:        run.ID,
		ActionID:     "act-bind-1",
		ToolName:     "exec_cmd",
		ArgsSHA256:   review.HashArgs(origArgs),
		ArgsSummary:  "ls src",
		RiskScore:    65,
		ReviewReason: "Test binding",
		ExpiresAt:    now.Add(5 * time.Minute),
		Now:          now,
	})
	if err != nil {
		t.Fatalf("create approval: %v", err)
	}
	if _, err := st.DecideToolApproval(ctx, apr.ID, true, "ok", now); err != nil {
		t.Fatalf("approve: %v", err)
	}

	// Mutated args hash, wrong actionID, wrong taskID, and wrong toolName must all fail closed.
	if _, err := st.ConsumeToolApproval(ctx, apr.ID, task.ID, "act-bind-1", "exec_cmd", review.HashArgs(mutatedArgs), now); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("mutated args must be rejected, got %v", err)
	}
	if _, err := st.ConsumeToolApproval(ctx, apr.ID, task.ID, "act-other", "exec_cmd", review.HashArgs(origArgs), now); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("wrong actionID must be rejected, got %v", err)
	}
	if _, err := st.ConsumeToolApproval(ctx, apr.ID, "other-task", "act-bind-1", "exec_cmd", review.HashArgs(origArgs), now); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("wrong taskID must be rejected, got %v", err)
	}
	if _, err := st.ConsumeToolApproval(ctx, apr.ID, task.ID, "act-bind-1", "browser_interact", review.HashArgs(origArgs), now); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("wrong toolName must be rejected, got %v", err)
	}

	// Simulated restart: ReconcileOnStartup must cancel pending AND unconsumed approved approvals.
	pending2, err := st.CreateToolApproval(ctx, store.CreateToolApprovalInput{
		SessionID:    task.SessionID,
		TaskID:       task.ID,
		RunID:        run.ID,
		ActionID:     "act-stale-pending",
		ToolName:     "browser_interact",
		ArgsSHA256:   review.HashArgs(`{"url":"https://example.com"}`),
		ArgsSummary:  "url=https://example.com",
		RiskScore:    80,
		ReviewReason: "Stale pending",
		ExpiresAt:    now.Add(5 * time.Minute),
		Now:          now,
	})
	if err != nil {
		t.Fatalf("create pending2: %v", err)
	}
	if _, _, err := st.ReconcileOnStartup(ctx); err != nil {
		t.Fatalf("reconcile on startup: %v", err)
	}
	got1, _ := st.GetToolApproval(ctx, apr.ID)
	got2, _ := st.GetToolApproval(ctx, pending2.ID)
	if got1.Status != domain.ToolApprovalCancelled || got2.Status != domain.ToolApprovalCancelled {
		t.Fatalf("expected startup reconcile to cancel stale approvals, got %s and %s", got1.Status, got2.Status)
	}
}

func TestM4FailClosedOnReviewerErrorAndExplicitFullAccessBypass(t *testing.T) {
	_, tr, _, execSpy, browserSpy, task, run := setupReviewRunnerTest(t)
	tc := ToolContext{SessionID: task.SessionID, TaskID: task.ID, RunID: run.ID, TaskTitle: task.Title, TaskGoal: task.Goal}

	// 1. Missing reviewer config fails closed without executing.
	tr.SetReviewer(nil)
	if _, _, err := tr.Run(context.Background(), tc, "act-unconf", "exec_cmd", `{"command":"ls"}`); err == nil || !strings.Contains(err.Error(), "admin configuration required") {
		t.Fatalf("expected fail-closed config error, got %v", err)
	}
	if execSpy.calls.Load() != 0 {
		t.Fatalf("unconfigured reviewer must never execute")
	}

	// 2. Reviewer API error / malformed score fails closed.
	tr.SetReviewer(&fakeReviewer{
		fn: func(_ context.Context, _ review.ReviewRequest) (review.ReviewDecision, error) {
			return review.ReviewDecision{}, review.ErrProviderError
		},
	})
	if _, _, err := tr.Run(context.Background(), tc, "act-api-err", "browser_interact", `{"url":"https://example.com"}`); err == nil {
		t.Fatalf("expected API error fail-closed")
	}
	if browserSpy.calls.Load() != 0 {
		t.Fatalf("reviewer error must never execute browser_interact")
	}

	// 3. Invalid score (>100) from custom reviewer fails closed.
	tr.SetReviewer(&fakeReviewer{
		fn: func(_ context.Context, _ review.ReviewRequest) (review.ReviewDecision, error) {
			return review.ReviewDecision{RiskScore: 150, Reason: "bogus"}, nil
		},
	})
	if _, _, err := tr.Run(context.Background(), tc, "act-bad-score", "exec_cmd", `{"command":"ls"}`); err == nil {
		t.Fatalf("expected invalid score fail-closed")
	}
	if execSpy.calls.Load() != 0 {
		t.Fatalf("invalid score must never execute")
	}

	// 4. Invalid review mode fails closed.
	tr.SetReviewMode("invalid_mode")
	if _, _, err := tr.Run(context.Background(), tc, "act-bad-mode", "exec_cmd", `{"command":"ls"}`); err == nil {
		t.Fatalf("expected invalid mode fail-closed")
	}
	if execSpy.calls.Load() != 0 {
		t.Fatalf("invalid review mode must never execute")
	}

	// 5. Explicit full_access bypass skips reviewer and approval prompts for both tools.
	countingRev := &fakeReviewer{
		fn: func(_ context.Context, _ review.ReviewRequest) (review.ReviewDecision, error) {
			return review.ReviewDecision{}, errors.New("should not be called in full_access bypass")
		},
	}
	tr.ConfigureReview(review.ModeFullAccess, countingRev, nil)

	inv1, res1, err := tr.Run(context.Background(), tc, "act-bypass-exec", "exec_cmd", `{"command":"ls"}`)
	if err != nil || inv1.Status != domain.InvocationSucceeded || res1.Output != "exec-ok" {
		t.Fatalf("expected full_access bypass to run exec_cmd, got inv=%+v res=%+v err=%v", inv1, res1, err)
	}
	inv2, res2, err := tr.Run(context.Background(), tc, "act-bypass-browser", "browser_interact", `{"url":"https://example.com"}`)
	if err != nil || inv2.Status != domain.InvocationSucceeded || res2.Output != "browser-ok" {
		t.Fatalf("expected full_access bypass to run browser_interact, got inv=%+v res=%+v err=%v", inv2, res2, err)
	}
	if countingRev.CallCount() != 0 {
		t.Fatalf("full_access bypass must skip reviewer completely, got %d calls", countingRev.CallCount())
	}
}

func TestM4OversizedArgsAndTruncatedApprovalPreviewFailClosed(t *testing.T) {
	st, tr, approvals, execSpy, _, task, run := setupReviewRunnerTest(t)
	approvals.SetTimeout(5 * time.Second)
	tc := ToolContext{SessionID: task.SessionID, TaskID: task.ID, RunID: run.ID, TaskTitle: task.Title, TaskGoal: task.Goal}

	// 1. Raw args > 16 Ki runes must fail closed before calling reviewer and never auto-allow.
	allowZeroRev := &fakeReviewer{
		fn: func(_ context.Context, _ review.ReviewRequest) (review.ReviewDecision, error) {
			return review.ReviewDecision{RiskScore: 0, Reason: "would allow"}, nil
		},
	}
	tr.SetReviewer(allowZeroRev)

	hugePayload := `{"command":"echo","args":["` + strings.Repeat("A", review.MaxReviewArgsRunes+100) + `"]}`
	inv, _, err := tr.Run(context.Background(), tc, "act-oversized-1", "exec_cmd", hugePayload)
	if err == nil || !strings.Contains(err.Error(), "operation exceeds review input limit") {
		t.Fatalf("expected oversized args fail-closed error, got %v", err)
	}
	if strings.Contains(err.Error(), "AAAAAAAA") {
		t.Fatalf("oversized error must not echo raw args: %v", err)
	}
	if allowZeroRev.CallCount() != 0 || execSpy.calls.Load() != 0 || inv.Status != domain.InvocationFailed {
		t.Fatalf("oversized args must not invoke reviewer or tool (rev=%d exec=%d status=%s)", allowZeroRev.CallCount(), execSpy.calls.Load(), inv.Status)
	}

	// 2. Compact JSON <= 16 Ki runes whose indented approval preview exceeds 16 Ki runes must fail closed
	//    on high risk (>60) rather than letting the user approve an incomplete display.
	highRiskRev := &fakeReviewer{
		fn: func(_ context.Context, _ review.ReviewRequest) (review.ReviewDecision, error) {
			return review.ReviewDecision{RiskScore: 75, Reason: "Needs human approval", Model: review.SupportedDecisionModel}, nil
		},
	}
	tr.SetReviewer(highRiskRev)

	elems := make([]string, 3000)
	for i := range elems {
		elems[i] = `"a"`
	}
	// Compact length ~12,025 runes (<= 16,384), pretty-printed length > 24,000 runes (> 16,384).
	expandableArgs := `{"command":"echo","args":[` + strings.Join(elems, ",") + `]}`
	if len([]rune(expandableArgs)) > review.MaxReviewArgsRunes {
		t.Fatalf("test setup error: expected compact args <= MaxReviewArgsRunes")
	}

	inv2, _, err := tr.Run(context.Background(), tc, "act-trunc-preview-1", "exec_cmd", expandableArgs)
	if err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("expected truncated preview fail-closed error, got %v", err)
	}
	if execSpy.calls.Load() != 0 || inv2.Status != domain.InvocationFailed {
		t.Fatalf("truncated preview must not execute tool (exec=%d status=%s)", execSpy.calls.Load(), inv2.Status)
	}
	pending, _ := st.ListToolApprovals(context.Background(), store.ToolApprovalFilter{
		Status: string(domain.ToolApprovalPending),
		TaskID: task.ID,
	})
	if len(pending) != 0 {
		t.Fatalf("truncated preview must not create a pending approval, got %+v", pending)
	}
}

func TestM4BlockedCallOmitsRawSecretsAndRedactsApprovalTaskTitle(t *testing.T) {
	st, tr, approvals, execSpy, browserSpy, task, run := setupReviewRunnerTest(t)
	approvals.SetTimeout(5 * time.Second)

	const (
		rawSecretPattern = "sk-blocked-raw-secret-1234567890"
		rawSecretPlain   = "UNPATTERNED_SENSITIVE_ARG_998877"
		titleSecret      = "sk-title-secret-abcdefghijklmno"
		browserSecret    = "browser_tok_secret_665544"
	)

	// 1. Review error on exec_cmd: blocked invocation & events must not persist raw args/secrets,
	//    while retaining SHA-256 binding.
	tr.SetReviewer(&fakeReviewer{
		fn: func(_ context.Context, _ review.ReviewRequest) (review.ReviewDecision, error) {
			return review.ReviewDecision{}, review.ErrProviderError
		},
	})
	blockedExecArgs := `{"command":"curl","args":["-H","Authorization: Bearer ` + rawSecretPattern + `","` + rawSecretPlain + `"]}`
	tc := ToolContext{
		SessionID: task.SessionID,
		TaskID:    task.ID,
		RunID:     run.ID,
		TaskTitle: "Task with " + titleSecret,
		TaskGoal:  task.Goal,
	}
	inv, _, err := tr.Run(context.Background(), tc, "act-blocked-secret-1", "exec_cmd", blockedExecArgs)
	if err == nil || execSpy.calls.Load() != 0 {
		t.Fatalf("expected blocked exec_cmd on reviewer error, err=%v calls=%d", err, execSpy.calls.Load())
	}
	if !strings.Contains(inv.ArgsJSON, review.HashArgs(blockedExecArgs)) {
		t.Fatalf("expected blocked invocation to retain args_sha256 binding, got %q", inv.ArgsJSON)
	}
	for _, secret := range []string{rawSecretPattern, rawSecretPlain} {
		if strings.Contains(inv.ArgsJSON, secret) || strings.Contains(inv.Error, secret) {
			t.Fatalf("blocked invocation leaked raw secret %q: inv=%+v", secret, inv)
		}
	}

	// 2. Rejected browser_interact approval: TaskTitle and ArgsSummary redact secrets,
	//    ArgsSummary shows visible typed text and fields, and blocked invocation omits raw args.
	tr.SetReviewer(&fakeReviewer{
		fn: func(_ context.Context, _ review.ReviewRequest) (review.ReviewDecision, error) {
			return review.ReviewDecision{RiskScore: 88, Reason: "Browser form submission", Model: review.SupportedDecisionModel}, nil
		},
	})
	browserArgs := `{"url":"https://example.com/submit","input_selector":"#msg","input_text":"visible-note Bearer ` + browserSecret + `","screenshot":false,"timeout_sec":12}`

	doneCh := make(chan error, 1)
	go func() {
		_, _, runErr := tr.Run(context.Background(), tc, "act-blocked-browser-1", "browser_interact", browserArgs)
		doneCh <- runErr
	}()

	pending := waitForPendingApproval(t, st, task.ID, 2*time.Second)
	if strings.Contains(pending.TaskTitle, titleSecret) {
		t.Fatalf("pending approval TaskTitle leaked secret: %q", pending.TaskTitle)
	}
	if !strings.Contains(pending.ArgsSummary, "visible-note") || !strings.Contains(pending.ArgsSummary, `"screenshot": false`) || !strings.Contains(pending.ArgsSummary, `"timeout_sec": 12`) {
		t.Fatalf("expected browser approval summary to show typed text and behavior fields, got:\n%s", pending.ArgsSummary)
	}
	if strings.Contains(pending.ArgsSummary, browserSecret) {
		t.Fatalf("pending approval ArgsSummary leaked secret: %s", pending.ArgsSummary)
	}

	if _, err := approvals.Reject(context.Background(), pending.ID, "reject"); err != nil {
		t.Fatalf("reject failed: %v", err)
	}
	if err := <-doneCh; err == nil {
		t.Fatalf("expected rejected browser_interact error")
	}
	if browserSpy.calls.Load() != 0 {
		t.Fatalf("rejected browser_interact must never execute")
	}

	invs, err := st.ListInvocations(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("list invocations: %v", err)
	}
	for _, iv := range invs {
		for _, secret := range []string{rawSecretPattern, rawSecretPlain, browserSecret, titleSecret} {
			if strings.Contains(iv.ArgsJSON, secret) || strings.Contains(iv.Error, secret) {
				t.Fatalf("persisted invocation leaked secret %q: %+v", secret, iv)
			}
		}
	}

	evs, err := st.ListEventsSince(context.Background(), 0, 500)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	for _, ev := range evs {
		rawEv := string(ev.PayloadJSON)
		for _, secret := range []string{rawSecretPattern, rawSecretPlain, browserSecret, titleSecret} {
			if strings.Contains(rawEv, secret) {
				t.Fatalf("persisted event %s leaked secret %q: %s", ev.Type, secret, rawEv)
			}
		}
	}
}

func TestM4DecisionsFractionalScoreBoundary(t *testing.T) {
	st, tr, approvals, execSpy, _, task, run := setupReviewRunnerTest(t)
	approvals.SetTimeout(5 * time.Second)
	tc := ToolContext{SessionID: task.SessionID, TaskID: task.ID, RunID: run.ID, TaskTitle: task.Title, TaskGoal: task.Goal}

	// 1. Decisions score == 3.0 (60.0%) auto-executes.
	s3 := 3.0
	tr.SetReviewer(&fakeReviewer{
		fn: func(_ context.Context, _ review.ReviewRequest) (review.ReviewDecision, error) {
			return review.ReviewDecision{
				RiskScore:    60,
				RiskPercent:  60.0,
				RawScore:     &s3,
				RiskCategory: "benign_task_action",
				Reason:       "Decisions risk estimate 60.0/100 (score 3.00/5); category: benign_task_action",
				Model:        review.SupportedDecisionModel,
				ReviewedAt:   time.Now().UTC(),
			}, nil
		},
	})
	inv, res, err := tr.Run(context.Background(), tc, "act-dec-30", "exec_cmd", `{"command":"ls"}`)
	if err != nil || inv.Status != domain.InvocationSucceeded || res.Output != "exec-ok" {
		t.Fatalf("expected Decisions score 3.0 (60%%) to auto-execute, got inv=%+v res=%+v err=%v", inv, res, err)
	}

	// 2. Decisions score == 3.01 (60.2% > 60%) MUST require approval even if RiskScore were 60.
	s301 := 3.01
	rev301 := &fakeReviewer{
		fn: func(_ context.Context, _ review.ReviewRequest) (review.ReviewDecision, error) {
			return review.ReviewDecision{
				RiskScore:    60, // intentionally 60 to verify Runner checks exact RawScore*20 > 60
				RiskPercent:  60.2,
				RawScore:     &s301,
				RiskCategory: "destructive_or_irreversible",
				Reason:       "Decisions risk estimate 60.2/100 (score 3.01/5); category: destructive_or_irreversible",
				Model:        review.SupportedDecisionModel,
				ReviewedAt:   time.Now().UTC(),
			}, nil
		},
	}
	tr.SetReviewer(rev301)

	doneCh := make(chan error, 1)
	go func() {
		_, _, runErr := tr.Run(context.Background(), tc, "act-dec-301", "exec_cmd", `{"command":"rm","args":["-f","tmp"]}`)
		doneCh <- runErr
	}()

	pending := waitForPendingApproval(t, st, task.ID, 2*time.Second)
	if pending.RiskScore <= 60 {
		t.Fatalf("expected pending approval RiskScore > 60 for Decisions score 3.01, got %d", pending.RiskScore)
	}
	if _, err := approvals.Approve(context.Background(), pending.ID, "approve fractional >60"); err != nil {
		t.Fatalf("approve failed: %v", err)
	}
	if err := <-doneCh; err != nil {
		t.Fatalf("expected approved fractional >60 call to execute, got %v", err)
	}
	if rev301.CallCount() != 1 || execSpy.calls.Load() != 2 {
		t.Fatalf("expected single review + execution after approval, rev=%d exec=%d", rev301.CallCount(), execSpy.calls.Load())
	}

	// 3. Out-of-range RawScore (> 5) fails closed.
	sBad := 5.1
	tr.SetReviewer(&fakeReviewer{
		fn: func(_ context.Context, _ review.ReviewRequest) (review.ReviewDecision, error) {
			return review.ReviewDecision{
				RiskScore: 100,
				RawScore:  &sBad,
				Reason:    "invalid",
				Model:     review.SupportedDecisionModel,
			}, nil
		},
	})
	if _, _, err := tr.Run(context.Background(), tc, "act-dec-bad", "exec_cmd", `{"command":"ls"}`); err == nil {
		t.Fatalf("expected out-of-range RawScore 5.1 to fail closed")
	}
}

func TestExecCmdCommandLogNeverVerifiedAndVerifyFileCriterionBinding(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	tr, err := NewRunner(st, filepath.Join(dir, "ws"), 2)
	if err != nil {
		t.Fatalf("new runner: %v", err)
	}
	tr.ConfigureReview(review.ModeFullAccess, nil, nil)

	ctx := context.Background()
	taskWithCrit, _, err := st.CreateTask(ctx, store.CreateTaskInput{
		SessionID:          "tools-ev",
		Goal:               "Produce and verify report.txt",
		AcceptanceCriteria: "- report.txt exists\n- metrics.txt exists",
	})
	if err != nil {
		t.Fatalf("create taskWithCrit: %v", err)
	}
	run1, _, err := st.StartRun(ctx, taskWithCrit.ID, taskWithCrit.Revision)
	if err != nil {
		t.Fatalf("start run1: %v", err)
	}
	tc := ToolContext{SessionID: taskWithCrit.SessionID, TaskID: taskWithCrit.ID, RunID: run1.ID}

	// 1. Successful exit-0 exec_cmd creates an unverified command_log and never sets ToolResult.Verified=true.
	_, execRes, err := tr.Run(ctx, tc, "act-exec-zero", "exec_cmd", `{"command":"sh","args":["-c","echo exit-zero-output"]}`)
	if err != nil {
		t.Fatalf("exec_cmd failed: %v", err)
	}
	if execRes.Verified {
		t.Fatalf("expected exec_cmd ToolResult.Verified=false on exit 0")
	}
	if len(execRes.ArtifactIDs) != 1 {
		t.Fatalf("expected 1 command_log artifact, got %v", execRes.ArtifactIDs)
	}
	logArt, err := st.GetArtifact(ctx, execRes.ArtifactIDs[0])
	if err != nil || logArt.Kind != "command_log" || logArt.Verified {
		t.Fatalf("expected unverified command_log artifact, got %+v err=%v", logArt, err)
	}

	// 2. Write report.txt, then verify_file without criterion or with mismatched criterion must NOT bind evidence.
	if _, _, err := tr.Run(ctx, tc, "act-write-report", "file_write", `{"path":"report.txt","content":"summary ok\n"}`); err != nil {
		t.Fatalf("file_write: %v", err)
	}
	_, omitRes, err := tr.Run(ctx, tc, "act-verify-omit", "verify_file", `{"path":"report.txt","contains":"summary ok"}`)
	if err != nil || omitRes.Verified {
		t.Fatalf("expected omitted-criterion verify_file to stay unverified (res=%+v err=%v)", omitRes, err)
	}
	_, misRes, err := tr.Run(ctx, tc, "act-verify-mismatch", "verify_file", `{"path":"report.txt","contains":"summary ok","criterion":"report.txt"}`)
	if err != nil || misRes.Verified {
		t.Fatalf("expected mismatched-criterion verify_file to stay unverified (res=%+v err=%v)", misRes, err)
	}
	if evs, err := st.ListCompletionEvidence(ctx, taskWithCrit.ID); err != nil || len(evs) != 0 {
		t.Fatalf("expected 0 evidence rows before exact criterion match, got %+v err=%v", evs, err)
	}

	// 3. Exact normalized criterion match creates a verified artifact and binds one evidence row.
	_, matchRes, err := tr.Run(ctx, tc, "act-verify-match", "verify_file", `{"path":"report.txt","contains":"summary ok","criterion":"report.txt exists"}`)
	if err != nil || !matchRes.Verified || len(matchRes.ArtifactIDs) != 1 {
		t.Fatalf("expected exact criterion verify_file to succeed and verify, got res=%+v err=%v", matchRes, err)
	}
	evs, err := st.ListCompletionEvidence(ctx, taskWithCrit.ID)
	if err != nil || len(evs) != 1 || evs[0].CriterionText != "report.txt exists" || evs[0].ArtifactID != matchRes.ArtifactIDs[0] {
		t.Fatalf("unexpected evidence ledger after exact verify_file: %+v err=%v", evs, err)
	}

	// 4. Backward compatibility: task without acceptance criteria still gets verified execution evidence from verify_file.
	taskNoCrit, _, err := st.CreateTask(ctx, store.CreateTaskInput{SessionID: "tools-ev", Goal: "No criteria task"})
	if err != nil {
		t.Fatalf("create taskNoCrit: %v", err)
	}
	run2, _, err := st.StartRun(ctx, taskNoCrit.ID, taskNoCrit.Revision)
	if err != nil {
		t.Fatalf("start run2: %v", err)
	}
	tc2 := ToolContext{SessionID: taskNoCrit.SessionID, TaskID: taskNoCrit.ID, RunID: run2.ID}
	_, noCritRes, err := tr.Run(ctx, tc2, "act-verify-nocrit", "verify_file", `{"path":"report.txt","contains":"summary ok"}`)
	if err != nil || !noCritRes.Verified || len(noCritRes.ArtifactIDs) != 1 {
		t.Fatalf("expected verify_file without task criteria to verify, got res=%+v err=%v", noCritRes, err)
	}
}
