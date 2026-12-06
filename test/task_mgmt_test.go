package test

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fnos-music-classifier/src/server"
)

func TestDeleteTaskGuardAndPrune(t *testing.T) {
	store, err := server.OpenDB(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// 造 4 个任务：1 running + 3 done，各带 1 条 item
	runningID, err := store.CreateTask("scan")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetTaskStatus(runningID, "running", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.AddTaskItem(runningID, 0, "f1", "/music/a.flac"); err != nil {
		t.Fatal(err)
	}
	doneIDs := make([]int64, 3)
	for i := range doneIDs {
		id, err := store.CreateTask("scan")
		if err != nil {
			t.Fatal(err)
		}
		doneIDs[i] = id
		if err := store.AddTaskItem(id, 0, "f1", "/music/a.flac"); err != nil {
			t.Fatal(err)
		}
		if err := store.SetTaskStatus(id, "done", ""); err != nil {
			t.Fatal(err)
		}
	}

	// running/queued/paused 任务不允许删除
	if err := store.DeleteTask(runningID); err == nil {
		t.Fatal("expected error deleting running task")
	}

	// 正常删除 done 任务，items 一并删除
	if err := store.DeleteTask(doneIDs[0]); err != nil {
		t.Fatal(err)
	}
	tasks, err := store.ListTasks()
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 3 {
		t.Fatalf("expected 3 tasks after delete, got %d", len(tasks))
	}

	// PruneTasks(2)：保留最近 2 条 done，running 不受影响
	if err := store.PruneTasks(2); err != nil {
		t.Fatal(err)
	}
	tasks, err = store.ListTasks()
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 3 {
		t.Fatalf("expected running + 2 done tasks, got %d", len(tasks))
	}
	ids := map[int64]bool{}
	for _, t := range tasks {
		ids[t.ID] = true
	}
	if ids[doneIDs[0]] {
		t.Fatal("deleted task should stay deleted")
	}
	if !ids[doneIDs[1]] || !ids[doneIDs[2]] {
		t.Fatal("newest 2 done tasks should be kept")
	}
	if !ids[runningID] {
		t.Fatal("running task should be kept")
	}

	// PruneTasks(0) / 负数：不清理
	if err := store.PruneTasks(0); err != nil {
		t.Fatal(err)
	}
	tasks, _ = store.ListTasks()
	if len(tasks) != 3 {
		t.Fatalf("prune with max<=0 should keep tasks, got %d", len(tasks))
	}
}

func TestCompleteTaskItemAdvancesCursor(t *testing.T) {
	store, err := server.OpenDB(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	id, err := store.CreateTask("scan")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AddTaskItems(id, []server.TaskItem{
		{Seq: 0, Path: "/music/a.flac"},
		{Seq: 1, Path: "/music/b.flac"},
	}); err != nil {
		t.Fatal(err)
	}
	item, err := store.NextTaskItem(id)
	if err != nil || item.Seq != 0 {
		t.Fatalf("first item = %+v, %v", item, err)
	}
	if err := store.CompleteTaskItem(id, item.Seq, "done", 1, 0); err != nil {
		t.Fatal(err)
	}
	item, err = store.NextTaskItem(id)
	if err != nil || item.Seq != 1 {
		t.Fatalf("next item = %+v, %v", item, err)
	}
	tasks, err := store.ListTasks()
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0].ProgressCursor != 0 || tasks[0].FinishedCount != 1 {
		t.Fatalf("unexpected task progress: %+v", tasks)
	}
}

func TestTaskItemsRetainedOnlyForUnfinishedTasks(t *testing.T) {
	store, err := server.OpenDB(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	pausedID, err := store.CreateTask("scan")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AddTaskItem(pausedID, 0, "", "/music/paused.flac"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetTaskStatus(pausedID, "paused", "manual"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.NextTaskItem(pausedID); err != nil {
		t.Fatalf("paused task must retain its snapshot: %v", err)
	}

	for _, status := range []string{"done", "failed", "stopped", "canceled"} {
		id, err := store.CreateTask("scan")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.AddTaskItem(id, 0, "", "/music/"+status+".flac"); err != nil {
			t.Fatal(err)
		}
		if err := store.SetTaskStatus(id, status, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := store.NextTaskItem(id); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("%s task retained pending items: %v", status, err)
		}
	}

	legacyID, err := store.CreateTask("scan")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetTaskStatus(legacyID, "done", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.AddTaskItem(legacyID, 0, "", "/music/legacy.flac"); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.NextTaskItem(legacyID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("legacy finished task retained pending items: %v", err)
	}
}

func TestEnqueueScanOptions(t *testing.T) {
	store, err := server.OpenDB(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	root := t.TempDir()
	for _, p := range []string{"周杰伦/夜曲.flac", "周杰伦/夜曲.lrc", "周杰伦/晴天.wav", "纯音乐/钢琴曲.mp3"} {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	scanner := &server.Scanner{Store: store, MusicDirs: []string{root}}

	if _, err := scanner.EnqueueScan(server.ScanOptions{Dirs: []string{t.TempDir()}}); err == nil {
		t.Fatal("expected rejection of a dir outside configured music dirs")
	}

	id, err := scanner.EnqueueScan(server.ScanOptions{
		Dirs:     []string{filepath.Join(root, "周杰伦")},
		Keywords: []string{"夜曲"},
		Mode:     "full",
	})
	if err != nil {
		t.Fatal(err)
	}
	item, err := store.NextTaskItem(id)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(item.Path) != "夜曲.flac" {
		t.Fatalf("unexpected first item: %s", item.Path)
	}
	if err := store.CompleteTaskItem(id, item.Seq, "done", 1, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := store.NextTaskItem(id); err == nil {
		t.Fatal("keyword filter should leave only one item")
	}
	tasks, err := store.ListTasks()
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || !strings.Contains(tasks[0].Params, `"mode":"full"`) || !strings.Contains(tasks[0].Params, "夜曲") {
		t.Fatalf("scan options not persisted: %+v", tasks)
	}
}

func TestEnqueueScanPrecheck(t *testing.T) {
	store, err := server.OpenDB(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	scanner := &server.Scanner{Store: store}
	_, err = scanner.EnqueueScan(server.ScanOptions{})
	if err == nil || !strings.Contains(err.Error(), "音乐目录") {
		t.Fatalf("expected music-dir error, got %v", err)
	}

	emptyDir := filepath.Join(t.TempDir(), "empty-dir")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	scanner.MusicDirs = []string{emptyDir}
	_, err = scanner.EnqueueScan(server.ScanOptions{})
	if err == nil || !strings.Contains(err.Error(), "音频文件") {
		t.Fatalf("expected no-audio error, got %v", err)
	}
}
