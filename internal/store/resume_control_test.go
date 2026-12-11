package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/local/new-agent/internal/domain"
)

func TestResumeControlsAreIdempotentAcrossWaitingAndRunnableStates(t *testing.T) {
	for _, status := range []domain.TaskStatus{domain.TaskQueued, domain.TaskRunning, domain.TaskPaused, domain.TaskFailed, domain.TaskWaiting} {
		kinds := []string{""}
		if status == domain.TaskWaiting {
			kinds = []string{"subtask", budgetWakeupKind}
		}
		for _, kind := range kinds {
			t.Run(string(status)+"/"+kind, func(t *testing.T) {
				ctx := context.Background()
				dir := t.TempDir()
				st, err := Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close()
				task, _, err := st.CreateTask(ctx, CreateTaskInput{Goal: "control fixture"})
				if err != nil {
					t.Fatal(err)
				}
				if status != domain.TaskQueued {
					run, started, err := st.StartRun(ctx, task.ID, task.Revision)
					if err != nil {
						t.Fatal(err)
					}
					task = started
					if status != domain.TaskRunning {
						var wakeup *domain.WakeupCondition
						if kind != "" {
							wakeup = &domain.WakeupCondition{Kind: kind, RefID: "dependency"}
						}
						task, err = st.UpdateTaskFromRun(ctx, task.ID, run.ID, task.Revision, status, "", "", task.Usage, wakeup)
						if err != nil {
							t.Fatal(err)
						}
					}
				}
				var wait sync.WaitGroup
				results := make(chan ControlResult, 20)
				for range 20 {
					wait.Go(func() {
						res, err := st.ApplyUserControlDetailed(ctx, task.ID, "resume", "")
						if err != nil {
							t.Error(err)
							return
						}
						results <- res
					})
				}
				wait.Wait()
				close(results)
				wantRevision, changes, wantStatus := task.Revision, 0, status
				if status == domain.TaskPaused || status == domain.TaskFailed {
					wantRevision++
					wantStatus = domain.TaskQueued
					changes = 1
				}
				var actualChanges int
				for res := range results {
					if !res.Unchanged {
						actualChanges++
					}
					if res.Task.Status != wantStatus || res.Task.Revision != wantRevision || res.Task.ActiveRunID != task.ActiveRunID ||
						(kind != "" && (res.Task.Wakeup == nil || *res.Task.Wakeup != *task.Wakeup)) {
						t.Errorf("duplicate resume changed active state: %+v", res.Task)
					}
				}
				if actualChanges != changes {
					t.Fatalf("control changes=%d want=%d", actualChanges, changes)
				}
			})
		}
	}
}

func TestSteerClosesActiveRunAndPreservesWaitingDependency(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	task, _, err := st.CreateTask(ctx, CreateTaskInput{Goal: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	run, task, err := st.StartRun(ctx, task.ID, task.Revision)
	if err != nil {
		t.Fatal(err)
	}
	res, err := st.ApplyUserControlDetailed(ctx, task.ID, "resume", "Use a short summary")
	if err != nil || res.Task.Status != domain.TaskQueued || len(res.InvalidatedRuns) != 1 || res.InvalidatedRuns[0].ID != run.ID {
		t.Fatalf("resume with instruction: %+v err=%v", res, err)
	}
	runs, err := st.ListRuns(ctx, task.ID)
	if err != nil || len(runs) != 1 || runs[0].Status != domain.RunCancelled || runs[0].FinishedAt.IsZero() {
		t.Fatalf("superseded runs: %+v err=%v", runs, err)
	}
	if err := st.AppendRunMessage(ctx, task.ID, run.ID, task.Revision, "assistant", "old", "", "", ""); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("superseded run appended a message: %v", err)
	}
	messages, err := st.ListMessagesByTask(ctx, task.ID, 5)
	if err != nil || len(messages) != 1 || messages[0].Content != "[User control: resume] Use a short summary" {
		t.Fatalf("control message missing: %+v err=%v", messages, err)
	}
	run, task, err = st.StartRun(ctx, task.ID, res.Task.Revision)
	if err != nil {
		t.Fatal(err)
	}
	child, _, err := st.CreateTask(ctx, CreateTaskInput{ParentTaskID: task.ID, Goal: "dependent task"})
	if err != nil {
		t.Fatal(err)
	}
	waiting, parked, _, err := st.ParkTaskForSubtasks(ctx, task.ID, run.ID, task.Revision, task.Usage, []string{child.ID})
	if err != nil || !parked {
		t.Fatalf("park=%v err=%v", parked, err)
	}
	steered, err := st.ApplyUserControl(ctx, task.ID, "steer", "Use a table")
	if err != nil || steered.Status != domain.TaskWaiting || steered.Wakeup == nil || *steered.Wakeup != *waiting.Wakeup {
		t.Fatalf("steer lost dependencies: %+v err=%v", steered, err)
	}
}

func TestReopenedNestedDependenciesSurviveControlsAndRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path, artifacts := filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts")
	st, err := Open(path, artifacts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { st.Close() }()
	start := func(task domain.Task) (domain.Run, domain.Task) {
		t.Helper()
		r, task, err := st.StartRun(ctx, task.ID, task.Revision)
		if err != nil {
			t.Fatal(err)
		}
		return r, task
	}
	park := func(run domain.Run, task domain.Task, ids ...string) domain.Task {
		t.Helper()
		task, parked, _, err := st.ParkTaskForSubtasks(ctx, task.ID, run.ID, task.Revision, task.Usage, ids)
		if err != nil || !parked {
			t.Fatalf("park %s: %v %v", task.ID, parked, err)
		}
		return task
	}
	create := func(parent, goal string, steps int, cost float64) domain.Task {
		t.Helper()
		child, _, err := st.CreateSubtaskAtomic(ctx, CreateSubtaskAtomicInput{
			ParentTaskID: parent, Goal: goal, RequestedBudget: domain.TaskBudget{MaxSteps: steps, MaxToolCalls: steps * 2, MaxTokens: int64(steps) * 500, MaxCostUSD: cost},
		})
		if err != nil {
			t.Fatal(err)
		}
		return child
	}
	root, _, err := st.CreateTask(ctx, CreateTaskInput{Goal: "root"})
	if err != nil {
		t.Fatal(err)
	}
	rootRun, root := start(root)
	midRun, mid := start(create(root.ID, "intermediate", 8, 0.5))
	firstRun, first := start(create(mid.ID, "first", 2, 0.1))
	secondRun, second := start(create(mid.ID, "second", 2, 0.1))
	root = park(rootRun, root, mid.ID)
	park(midRun, mid, first.ID, second.ID)
	for _, item := range []struct {
		task domain.Task
		run  domain.Run
	}{{first, firstRun}, {second, secondRun}} {
		if _, err := st.UpdateTaskFromRun(ctx, item.task.ID, item.run.ID, item.task.Revision, domain.TaskFailed, "", "fixture", item.task.Usage, nil); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for _, id := range []string{first.ID, second.ID} {
		wg.Go(func() {
			if res, err := st.ApplyUserControl(ctx, id, "resume", ""); err != nil || res.Status != domain.TaskQueued {
				t.Errorf("resume %s: %+v err=%v", id, res, err)
			}
		})
	}
	wg.Wait()
	middle, err := st.GetTask(ctx, mid.ID)
	if err != nil || middle.Status != domain.TaskWaiting || middle.Wakeup == nil ||
		!strings.Contains(middle.Wakeup.RefID, first.ID) || !strings.Contains(middle.Wakeup.RefID, second.ID) {
		t.Fatalf("middle dependencies=%+v err=%v", middle, err)
	}
	if got, err := st.GetTask(ctx, root.ID); err != nil || got.Revision != root.Revision || got.Wakeup == nil || *got.Wakeup != *root.Wakeup {
		t.Fatalf("root dependency changed: %+v err=%v", got, err)
	}
	if _, err := st.ApplyUserControl(ctx, mid.ID, "steer", "Use current results"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyUserControl(ctx, root.ID, "pause", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyUserControl(ctx, root.ID, "resume", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = Open(path, artifacts)
	if err != nil {
		t.Fatal(err)
	}
	resumed, _, err := st.ReconcileOnStartup(ctx)
	if err != nil || len(resumed) != 2 {
		t.Fatalf("restart dispatch=%v err=%v", resumed, err)
	}
	if _, err := st.ApplyUserControl(ctx, root.ID, "cancel", ""); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{root.ID, mid.ID, first.ID, second.ID} {
		task, err := st.GetTask(ctx, id)
		if err != nil || task.Status != domain.TaskCancelled || task.ActiveRunID != "" {
			t.Errorf("cancelled subtree: %+v err=%v", task, err)
		}
	}
}
