package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/local/new-agent/internal/domain"
)

func TestResumeTreeKeepsDependenciesAndFencesAmbiguousChild(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "agent.db"), filepath.Join(dir, "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	create := func(parent, goal string) domain.Task {
		t.Helper()
		task, _, err := st.CreateTask(ctx, CreateTaskInput{SessionID: "lifecycle", ParentTaskID: parent, Goal: goal})
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	start := func(task domain.Task) (domain.Run, domain.Task) {
		t.Helper()
		run, task, err := st.StartRun(ctx, task.ID, task.Revision)
		if err != nil {
			t.Fatal(err)
		}
		return run, task
	}

	rootRun, root := start(create("", "parent"))
	childRun, child := start(create(root.ID, "child"))
	leafRun, leaf := start(create(child.ID, "leaf"))
	child, parked, _, err := st.ParkTaskForSubtasks(ctx, child.ID, childRun.ID, child.Revision, child.Usage, []string{leaf.ID})
	if err != nil || !parked {
		t.Fatalf("park child=%v err=%v", parked, err)
	}
	root, err = st.UpdateTaskFromRun(ctx, root.ID, rootRun.ID, root.Revision, domain.TaskCompleted, "", "", root.Usage, nil)
	if err != nil || root.Status != domain.TaskWaiting || root.Wakeup == nil || root.Wakeup.RefID != child.ID {
		t.Fatalf("root applied premature completion: %+v err=%v", root, err)
	}
	if _, _, err := st.RecordInvocationIntent(ctx, domain.ToolInvocation{
		ActionID: "possibly-written", TaskID: leaf.ID, RunID: leafRun.ID, ToolName: "file_write",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyUserControl(ctx, root.ID, "pause", ""); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{root.ID, child.ID, leaf.ID} {
		task, err := st.GetTask(ctx, id)
		if err != nil || task.Status != domain.TaskPaused {
			t.Fatalf("cascade pause: %+v err=%v", task, err)
		}
	}
	res, err := st.ApplyUserControlDetailed(ctx, root.ID, "resume", "")
	if err != nil || res.Task.Status != domain.TaskWaiting || res.Task.Wakeup.RefID != child.ID || len(res.ResumedChildIDs) != 0 {
		t.Fatalf("resumed root: %+v err=%v", res, err)
	}
	resumedChild, err := st.GetTask(ctx, child.ID)
	if err != nil || resumedChild.Status != domain.TaskWaiting || resumedChild.Wakeup.RefID != leaf.ID {
		t.Fatalf("resumed child: %+v err=%v", resumedChild, err)
	}
	resumedLeaf, err := st.GetTask(ctx, leaf.ID)
	if err != nil || resumedLeaf.Status != domain.TaskReconcilePending {
		t.Fatalf("resumed leaf: %+v err=%v", resumedLeaf, err)
	}
}
