package test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"fnos-music-classifier/src/server"
)

func TestManualPause(t *testing.T) {
	store, err := server.OpenDB(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	id, err := store.CreateTask("scan")
	if err != nil {
		t.Fatal(err)
	}
	for seq, p := range []string{"/nonexistent/a.flac", "/nonexistent/b.flac"} {
		if err := store.AddTaskItem(id, seq, "", p); err != nil {
			t.Fatal(err)
		}
	}

	// PauseRequested 命中时任务在条目间隙置为 paused（reason=manual）并返回
	scanner := &server.Scanner{Store: store, PauseRequested: func(int64) bool { return true }}
	if err := scanner.RunTask(context.Background(), id, nil); err != nil {
		t.Fatalf("RunTask should stop cleanly on manual pause: %v", err)
	}
	tasks, err := store.ListTasks()
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0].Status != "paused" || tasks[0].PauseReason != "manual" {
		t.Fatalf("expected paused/manual task, got %+v", tasks)
	}

	// 暂停任务可直接结束：status → stopped
	if err := store.SetTaskStatus(id, "stopped", ""); err != nil {
		t.Fatal(err)
	}

	// stopped 视为已结束任务，参与 PruneTasks 清理
	doneID, err := store.CreateTask("scan")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetTaskStatus(doneID, "done", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.PruneTasks(1); err != nil {
		t.Fatal(err)
	}
	tasks, err = store.ListTasks()
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0].ID != doneID {
		t.Fatalf("prune should keep only newest finished task, got %+v", tasks)
	}
}

func TestStopCancelsCurrentItem(t *testing.T) {
	store, err := server.OpenDB(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	id, err := store.CreateTask("scan")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AddTaskItem(id, 0, "", "/nonexistent/a.flac"); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	scanner := &server.Scanner{Store: store}
	if err := scanner.RunTask(ctx, id, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("RunTask err = %v, want context.Canceled", err)
	}

	tasks, err := store.ListTasks()
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0].FailedCount != 0 || tasks[0].ProgressCursor != 0 {
		t.Fatalf("canceled item must not be counted as failed, got %+v", tasks)
	}
	if _, err := store.NextTaskItem(id); err != nil {
		t.Fatalf("canceled item should stay pending for stop cleanup: %v", err)
	}
}
