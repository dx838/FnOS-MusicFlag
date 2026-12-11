package server

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func fileStaleState(t *testing.T, store *Store, path string) (int, int64) {
	t.Helper()
	var streak int
	var staleAt int64
	if err := store.db.QueryRow("SELECT miss_streak, COALESCE(stale_at,0) FROM files WHERE path=?", path).
		Scan(&streak, &staleAt); err != nil {
		t.Fatal(err)
	}
	return streak, staleAt
}

func TestMarkStalePaths(t *testing.T) {
	store := openTestStore(t)
	root := t.TempDir()
	hit := filepath.Join(root, "hit.mp3")
	missing := filepath.Join(root, "missing.mp3")
	outside := filepath.Join(t.TempDir(), "outside.mp3")

	for i, p := range []string{hit, missing, outside} {
		fileID := "stale-" + string(rune('a'+i))
		if err := store.UpsertTrack(Track{FileID: fileID, AudioHash: fileID, FilePath: p, MusicType: "instrumental"}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertFile(p, fileID, "md5", 1, 1); err != nil {
			t.Fatal(err)
		}
	}
	startedAt := time.Now().Unix() + 10

	// 第一次未命中：只累加计数，不写 stale_at。
	if err := store.MarkStalePaths([]string{root}, []string{hit}, startedAt); err != nil {
		t.Fatal(err)
	}
	if streak, staleAt := fileStaleState(t, store, missing); streak != 1 || staleAt != 0 {
		t.Fatalf("first miss = (%d,%d), want (1,0)", streak, staleAt)
	}
	if streak, staleAt := fileStaleState(t, store, outside); streak != 0 || staleAt != 0 {
		t.Fatalf("outside path changed = (%d,%d), want (0,0)", streak, staleAt)
	}

	// 第二次连续未命中：写入 stale_at。
	if err := store.MarkStalePaths([]string{root}, []string{hit}, startedAt); err != nil {
		t.Fatal(err)
	}
	streak, staleAt := fileStaleState(t, store, missing)
	if streak != 2 || staleAt <= 0 {
		t.Fatalf("second miss = (%d,%d), want streak 2 and stale_at set", streak, staleAt)
	}
	rows, err := store.ListStaleFiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Path != missing || rows[0].CopyCount != 1 {
		t.Fatalf("ListStaleFiles = %+v, want one row for %s", rows, missing)
	}

	// 重新命中：计数与标记清零。
	if err := store.MarkStalePaths([]string{root}, []string{hit, missing}, startedAt); err != nil {
		t.Fatal(err)
	}
	if streak, staleAt := fileStaleState(t, store, missing); streak != 0 || staleAt != 0 {
		t.Fatalf("reappeared = (%d,%d), want (0,0)", streak, staleAt)
	}

	// 再次标记后显式保留：清掉标记。
	if err := store.MarkStalePaths([]string{root}, []string{hit}, startedAt); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkStalePaths([]string{root}, []string{hit}, startedAt); err != nil {
		t.Fatal(err)
	}
	if err := store.KeepStaleFile(missing); err != nil {
		t.Fatal(err)
	}
	if streak, staleAt := fileStaleState(t, store, missing); streak != 0 || staleAt != 0 {
		t.Fatalf("after keep = (%d,%d), want (0,0)", streak, staleAt)
	}

	// 仅移除记录：files 行与最后的曲目关联一起删掉，不触碰磁盘。
	if err := store.MarkStalePaths([]string{root}, []string{hit}, startedAt); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkStalePaths([]string{root}, []string{hit}, startedAt); err != nil {
		t.Fatal(err)
	}
	if err := store.ForgetStaleFile(missing); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetFile(missing); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("after forget GetFile err = %v, want sql.ErrNoRows", err)
	}
}

func TestCleanStaleLocation(t *testing.T) {
	store := openTestStore(t)
	root := t.TempDir()
	dirA := filepath.Join(root, "a")
	dirB := filepath.Join(root, "b")
	for _, d := range []string{dirA, dirB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	audioA := filepath.Join(dirA, "song.mp3")
	audioB := filepath.Join(dirB, "song.mp3")
	lrcA := filepath.Join(dirA, "song.lrc")
	if err := os.WriteFile(lrcA, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(audioB, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertTrack(Track{FileID: "clean-1", AudioHash: "clean-1", FilePath: audioB, MusicType: "instrumental"}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{audioA, audioB} {
		if err := store.UpsertFile(p, "clean-1", "md5", 1, 1); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.db.Exec("UPDATE files SET stale_at=? WHERE path=?", time.Now().Unix(), audioA); err != nil {
		t.Fatal(err)
	}

	// 只清当前位置：同名歌词与删空的目录一起删掉，其它副本与曲目保留。
	removed, err := store.CleanStaleLocation(audioA, []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 2 {
		t.Fatalf("removed = %v, want lrc and dir", removed)
	}
	if _, err := os.Stat(lrcA); !os.IsNotExist(err) {
		t.Fatalf("lrc still exists, err = %v", err)
	}
	if _, err := os.Stat(dirA); !os.IsNotExist(err) {
		t.Fatalf("dir still exists, err = %v", err)
	}
	if _, err := store.GetFile(audioA); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("cleaned path GetFile err = %v, want sql.ErrNoRows", err)
	}
	if _, err := store.GetFile(audioB); err != nil {
		t.Fatalf("other copy err = %v, want kept", err)
	}
	var tracks int
	if err := store.db.QueryRow("SELECT COUNT(*) FROM tracks WHERE file_id=?", "clean-1").Scan(&tracks); err != nil {
		t.Fatal(err)
	}
	if tracks != 1 {
		t.Fatalf("track count = %d, want 1", tracks)
	}

	// 音频重新出现时拒绝清理，记录与文件都不动。
	audioC := filepath.Join(root, "c", "back.mp3")
	if err := os.MkdirAll(filepath.Dir(audioC), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(audioC, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertFile(audioC, "clean-2", "md5", 1, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec("UPDATE files SET stale_at=? WHERE path=?", time.Now().Unix(), audioC); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CleanStaleLocation(audioC, []string{root}); err == nil {
		t.Fatal("CleanStaleLocation with existing audio = nil error, want conflict")
	}
	if _, err := store.GetFile(audioC); err != nil {
		t.Fatalf("existing audio record removed: %v", err)
	}
}

func TestFillStaleResidual(t *testing.T) {
	root := t.TempDir()
	// none：目录本身不存在
	none := filepath.Join(root, "gone", "song.mp3")

	// sidecars：音频缺失但同名歌词 / 封面仍在
	sidecarDir := filepath.Join(root, "sidecars")
	if err := os.MkdirAll(sidecarDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sidecarAudio := filepath.Join(sidecarDir, "song.mp3")
	for _, name := range []string{"song.lrc", "song.jpg"} {
		if err := os.WriteFile(filepath.Join(sidecarDir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// dir：目录还在但为空
	emptyDir := filepath.Join(root, "empty")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dirAudio := filepath.Join(emptyDir, "song.mp3")

	// alive：音频实际存在，不应算残留
	aliveDir := filepath.Join(root, "alive")
	if err := os.MkdirAll(aliveDir, 0o755); err != nil {
		t.Fatal(err)
	}
	aliveAudio := filepath.Join(aliveDir, "song.mp3")
	if err := os.WriteFile(aliveAudio, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	files := []StaleFile{{Path: none}, {Path: sidecarAudio}, {Path: dirAudio}, {Path: aliveAudio}}
	FillStaleResidual(files, []string{root})
	want := []struct {
		residual string
		count    int
	}{
		{staleResidualNone, 0},
		{staleResidualSidecars, 2},
		{staleResidualDir, 0},
		{staleResidualNone, 0},
	}
	for i, w := range want {
		if files[i].Residual != w.residual || len(files[i].ResidualPaths) != w.count {
			t.Errorf("case %d residual = %s/%d, want %s/%d", i, files[i].Residual, len(files[i].ResidualPaths), w.residual, w.count)
		}
	}
}
