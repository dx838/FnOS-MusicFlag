package test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"fnos-music-classifier/src/server"
)

// TestVerifyTagStateEndToEnd 用真实 worker 验证标签校验状态机：
// 文件未变更 → nil（回落旧逻辑）；文件 mtime 与记录不一致 → checking → 异步读取后落库为 synced/unsynced。
func TestVerifyTagStateEndToEnd(t *testing.T) {
	worker, pythonBin := newTestWorker(t)

	audio := filepath.Join(t.TempDir(), "song.wav")
	cmd := exec.Command(pythonBin, "-c", `import sys, wave
with wave.open(sys.argv[1], "wb") as w:
    w.setnchannels(1); w.setsampwidth(2); w.setframerate(8000)
    w.writeframes(b"\0\0" * 800)
`, audio)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create WAV: %v: %s", err, out)
	}

	store, err := server.OpenDB(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	fileID := "22222222-2222-4222-8222-222222222222"
	track := server.Track{
		FileID:    fileID,
		AudioHash: "hash-v",
		FilePath:  audio,
		MD5:       "md5-v",
		MusicType: "vocal", Language: "zh", Rhythm: "mid",
		Source: "scan",
	}
	if err := store.UpsertTrack(track); err != nil {
		t.Fatal(err)
	}
	// 数据库存储该文件的全部标签：管理标签 + 用户其它标签
	if err := store.SetOtherGenre(fileID, []string{"流行"}); err != nil {
		t.Fatal(err)
	}

	scanner := &server.Scanner{Store: store}
	scanner.SetVerifyWorker(worker)

	// 写入与数据库期望完全一致的标签：流行; 有声音乐; 中文; 平稳中速
	call := func(req map[string]any) server.Response {
		resp, err := worker.Call(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	call(map[string]any{
		"cmd": "write_tags", "audio_path": audio, "file_id": fileID,
		"values":        []string{"有声音乐", "中文", "平稳中速"},
		"managed_scope": server.ManagedGenreValues(), "other_genre": []string{"流行"},
	})
	// 控制文件 mtime，避免秒级碰撞导致状态机无法区分
	setMtime := func(sec int64) {
		ts := time.Unix(sec, 0)
		if err := os.Chtimes(audio, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	setMtime(1000)

	// 记录的 mtime 与当前一致 → 未变更，回落旧逻辑（nil 覆盖）
	if err := store.UpsertFile(audio, fileID, "md5-v", 100, 1000); err != nil {
		t.Fatal(err)
	}
	res := scanner.VerifyTagState([]string{fileID})
	if res[fileID] != nil {
		t.Fatalf("unchanged file: got override %v, want nil", *res[fileID])
	}

	// 把记录 mtime 改成旧值，模拟“文件自上次记录后被外部改动”
	if err := store.UpsertFile(audio, fileID, "md5-v", 100, 900); err != nil {
		t.Fatal(err)
	}
	waitState := func(want string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			r := scanner.VerifyTagState([]string{fileID})
			if r[fileID] != nil && *r[fileID] == want {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("timeout waiting for state %q; last=%v", want, scanner.VerifyTagState([]string{fileID})[fileID])
	}
	// 首次检测到变更：立即返回 checking，后台异步读取真实标签
	first := scanner.VerifyTagState([]string{fileID})
	if first[fileID] == nil || *first[fileID] != "checking" {
		t.Fatalf("changed file first call: got %v, want checking", first[fileID])
	}
	// 文件内容与数据库一致 → synced
	waitState("synced")
	// 已落库缓存，再次调用不再重复读，直接返回 synced
	cached := scanner.VerifyTagState([]string{fileID})
	if cached[fileID] == nil || *cached[fileID] != "synced" {
		t.Fatalf("cached synced: got %v, want synced", cached[fileID])
	}

	// 外部程序删除了一个管理标签（“平稳中速”）→ 不一致
	call(map[string]any{
		"cmd": "restore_tags", "audio_path": audio,
		"values": []string{"流行", "有声音乐", "中文"},
	})
	setMtime(2000) // 新的 mtime，使缓存失效并触发重新校验
	waitState("unsynced")

	// 多副本曲目应跳过校验（返回 nil），不触发 worker 读取
	if err := store.UpsertFile(audio+"2", fileID, "md5-v2", 100, 900); err != nil {
		t.Fatal(err)
	}
	multi := scanner.VerifyTagState([]string{fileID})
	if multi[fileID] != nil {
		t.Fatalf("multi-file track: got override %v, want nil", *multi[fileID])
	}
}
