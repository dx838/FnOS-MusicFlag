package server

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseScanMaxDepth(t *testing.T) {
	cases := []struct {
		raw  string
		want int
	}{
		{"6", 6},
		{"1", 1},
		{"20", 20},
		{" 3 ", 3},
		{"0", ScanMaxDepthDefault},
		{"21", ScanMaxDepthDefault},
		{"-1", ScanMaxDepthDefault},
		{"abc", ScanMaxDepthDefault},
		{"", ScanMaxDepthDefault},
	}
	for _, c := range cases {
		if got := ParseScanMaxDepth(c.raw); got != c.want {
			t.Errorf("ParseScanMaxDepth(%q) = %d, want %d", c.raw, got, c.want)
		}
	}
}

func TestCollectFilesMaxDepth(t *testing.T) {
	root := t.TempDir()
	// 建 4 层嵌套目录 root/d1/d2/d3/d4，每层放一个同名配对音频（mp3+lrc）
	// 一次性建出最深的 root/d1/d2/d3/d4 目录树
	if err := os.MkdirAll(filepath.Join(root, "d1", "d2", "d3", "d4"), 0o755); err != nil {
		t.Fatal(err)
	}
	levels := []string{root}
	for i := 1; i <= 4; i++ {
		levels = append(levels, filepath.Join(levels[i-1], fmt.Sprintf("d%d", i)))
	}
	for i, dir := range levels {
		name := fmt.Sprintf("track%d", i)
		if err := os.WriteFile(filepath.Join(dir, name+".mp3"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".lrc"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 最多进入 2 层子目录：track0–track2 可见，第 3 层及更深被跳过
	got, err := CollectFiles([]string{root}, nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(got, "\n")
	for i := 0; i <= 2; i++ {
		if !strings.Contains(joined, fmt.Sprintf("track%d", i)) {
			t.Errorf("depth 2: track%d 应被扫描到，实际 %v", i, got)
		}
	}
	for i := 3; i <= 4; i++ {
		if strings.Contains(joined, fmt.Sprintf("track%d", i)) {
			t.Errorf("depth 2: track%d 超出层数不应被扫描到，实际 %v", i, got)
		}
	}

	// 非法层数回退默认 6：全部可见
	got, err = CollectFiles([]string{root}, nil, 99)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 {
		t.Errorf("depth 默认: 应扫到 5 个文件，实际 %v", got)
	}
}

func TestVerifyOneMissingFile(t *testing.T) {
	store := openTestStore(t)
	scanner := &Scanner{Store: store}
	root := t.TempDir()
	missing1 := filepath.Join(root, "gone1.mp3")
	missing2 := filepath.Join(root, "gone2.mp3")
	existing := filepath.Join(root, "exists.mp3")
	if err := os.WriteFile(existing, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(existing)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		paths []string
		want  string // 空表示回落旧逻辑（nil）
	}{
		{"single-missing", []string{missing1}, tagVerifyMissing},
		{"all-copies-missing", []string{missing1, missing2}, tagVerifyMissing},
		{"partial-copies-present", []string{existing, missing1}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fileID := "verify-" + c.name
			if err := store.UpsertTrack(Track{
				FileID: fileID, AudioHash: fileID, FilePath: c.paths[0], MusicType: "instrumental",
			}); err != nil {
				t.Fatal(err)
			}
			for _, p := range c.paths {
				mtime := int64(1)
				if p == existing {
					mtime = info.ModTime().Unix()
				}
				if err := store.UpsertFile(p, fileID, "", 1, mtime); err != nil {
					t.Fatal(err)
				}
			}
			got := scanner.verifyOne(fileID)
			if c.want == "" {
				if got != nil {
					t.Fatalf("fallback = %q, want nil", *got)
				}
				return
			}
			if got == nil || *got != c.want {
				t.Fatalf("state = %v, want %q", got, c.want)
			}
		})
	}
}

func TestVerifyReadFailureCooldown(t *testing.T) {
	store := openTestStore(t)
	audio := filepath.Join(t.TempDir(), "song.mp3")
	if err := os.WriteFile(audio, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(audio)
	if err != nil {
		t.Fatal(err)
	}
	curMtime := info.ModTime().Unix()
	fileID := "verify-cooldown"
	if err := store.UpsertTrack(Track{
		FileID: fileID, AudioHash: fileID, FilePath: audio, MusicType: "instrumental",
	}); err != nil {
		t.Fatal(err)
	}
	// 库内记录旧 mtime，使当前文件被判定为“已变更”，触发标签校验。
	if err := store.UpsertFile(audio, fileID, "md5", 1, curMtime-100); err != nil {
		t.Fatal(err)
	}

	// 不存在的 Python 解释器让 read_tags 立即失败；同步跑一次以建立冷却窗口。
	worker := NewWorker(filepath.Join(t.TempDir(), "no.sock"), "noop.py", "/nonexistent/python", time.Second)
	scanner := &Scanner{Store: store}
	scanner.SetVerifyWorker(worker)
	scanner.runVerify(fileID)
	// 后续只观察 verifyOne 的返回值，关闭 worker 避免异步校验干扰断言。
	scanner.SetVerifyWorker(nil)

	raw, ok := scanner.verifyFailedAt.Load(fileID)
	if !ok {
		t.Fatal("read failure did not record cooldown")
	}
	cd := raw.(verifyCooldown)
	if cd.mtime != curMtime {
		t.Fatalf("cooldown mtime = %d, want %d", cd.mtime, curMtime)
	}

	// 冷却期内回落旧逻辑，不再返回 checking（前端因此停止 1 秒重拉）。
	if got := scanner.verifyOne(fileID); got != nil {
		t.Fatalf("cooldown state = %q, want nil", *got)
	}

	// 冷却到期后允许再次校验。
	scanner.verifyFailedAt.Store(fileID, verifyCooldown{mtime: curMtime, until: time.Now().Add(-time.Second).UnixNano()})
	if got := scanner.verifyOne(fileID); got == nil || *got != tagVerifyChecking {
		t.Fatalf("expired cooldown state = %v, want checking", got)
	}

	// mtime 变化视为新状态，即使冷却未到期也立即重试。
	scanner.verifyFailedAt.Store(fileID, verifyCooldown{mtime: curMtime - 100, until: time.Now().Add(time.Hour).UnixNano()})
	if got := scanner.verifyOne(fileID); got == nil || *got != tagVerifyChecking {
		t.Fatalf("new mtime state = %v, want checking", got)
	}
}

// fakeFFmpeg 输出固定 PCM，避免测试依赖真实 ffmpeg；ComputeAudioHashFromFile
// 只读取它的 stdout，因此脚本参数位置固定为 $4（-i 后的音频路径）。
func fakeFFmpeg(t *testing.T, payload []byte) string {
	t.Helper()
	dir := t.TempDir()
	pcm := filepath.Join(dir, "pcm.bin")
	if err := os.WriteFile(pcm, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(script, []byte(fmt.Sprintf("#!/bin/sh\ncat %q\n", pcm)), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

// fakeWorker 在 Unix socket 上响应最小协议，覆盖 classify 与 write_tags。
func fakeWorker(t *testing.T) *Worker {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "worker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				line, err := bufio.NewReader(c).ReadString('\n')
				if err != nil {
					return
				}
				var req map[string]any
				if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &req); err != nil {
					return
				}
				resp := Response{OK: true}
				switch req["cmd"] {
				case "classify":
					resp.FileID, _ = req["file_id"].(string)
					resp.MusicType = "instrumental"
					resp.Instrument = "piano"
					resp.Confidence = 0.9
				case "write_tags":
					resp.ManagedGenre = []string{}
					resp.OtherGenre = []string{}
				}
				payload, _ := json.Marshal(resp)
				_, _ = c.Write(append(payload, '\n'))
			}(conn)
		}
	}()
	worker := &Worker{SocketPath: sock, cmd: exec.Command("true"), IdleTimeout: time.Hour}
	t.Cleanup(func() { _ = worker.Shutdown() })
	return worker
}

func writeTestAudio(t *testing.T, path string, data []byte) os.FileInfo {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func TestProcessItemKeepsCurrentPathWhenOldExists(t *testing.T) {
	store := openTestStore(t)
	oldRoot, newRoot := t.TempDir(), t.TempDir()
	oldPath := filepath.Join(oldRoot, "old.wav")
	newPath := filepath.Join(newRoot, "new.wav")
	writeTestAudio(t, oldPath, []byte("old"))
	writeTestAudio(t, newPath, []byte("new"))

	pcm := []byte("pcm")
	audioHash, err := ComputeAudioHash(bytes.NewReader(pcm))
	if err != nil {
		t.Fatal(err)
	}
	fileID := "path-keep"
	if err := store.UpsertTrack(Track{
		FileID: fileID, AudioHash: audioHash, FilePath: oldPath,
		FileSize: 1, Mtime: 1, MD5: "old-md5",
		MusicType: "instrumental", ManualReview: 1, ManualLabels: "manual",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertFile(oldPath, fileID, "old-md5", 1, 1); err != nil {
		t.Fatal(err)
	}

	scanner := &Scanner{
		Store: store, MusicDirs: []string{oldRoot, newRoot},
		FFMPEG: fakeFFmpeg(t, pcm), Worker: fakeWorker(t),
	}
	done, failed, err := scanner.processItem(context.Background(), TaskItem{Path: newPath, FileID: fileID}, "incremental", false)
	if err != nil || done != 1 || failed != 0 {
		t.Fatalf("processItem = (%d,%d,%v), want (1,0,nil)", done, failed, err)
	}
	got, err := store.FindTrackByFileID(fileID)
	if err != nil {
		t.Fatal(err)
	}
	if got.FilePath != oldPath {
		t.Fatalf("current path = %q, want old path %q", got.FilePath, oldPath)
	}
	if got.ManualReview != 1 || got.ManualLabels != "manual" {
		t.Fatalf("manual review lost: review=%d labels=%q", got.ManualReview, got.ManualLabels)
	}
	if rec, err := store.GetFile(newPath); err != nil || rec.FileID != fileID {
		t.Fatalf("new copy not added: rec=%+v err=%v", rec, err)
	}
}

func TestProcessItemUpdatesCurrentPathWhenOldMissing(t *testing.T) {
	store := openTestStore(t)
	oldRoot, newRoot := t.TempDir(), t.TempDir()
	oldPath := filepath.Join(oldRoot, "gone.wav")
	newPath := filepath.Join(newRoot, "new.wav")
	newData := []byte("new")
	info := writeTestAudio(t, newPath, newData)
	md5sum, err := ComputeMD5(bytes.NewReader(newData))
	if err != nil {
		t.Fatal(err)
	}
	pcm := []byte("pcm")
	audioHash, err := ComputeAudioHash(bytes.NewReader(pcm))
	if err != nil {
		t.Fatal(err)
	}
	fileID := "path-update"
	if err := store.UpsertTrack(Track{
		FileID: fileID, AudioHash: audioHash, FilePath: oldPath,
		FileSize: 1, Mtime: 1, MD5: "old-md5",
		MusicType: "instrumental", ManualReview: 1, ManualLabels: "manual",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertFile(oldPath, fileID, "old-md5", 1, 1); err != nil {
		t.Fatal(err)
	}

	scanner := &Scanner{
		Store: store, MusicDirs: []string{oldRoot, newRoot},
		FFMPEG: fakeFFmpeg(t, pcm), Worker: fakeWorker(t),
	}
	done, failed, err := scanner.processItem(context.Background(), TaskItem{Path: newPath, FileID: fileID}, "incremental", false)
	if err != nil || done != 1 || failed != 0 {
		t.Fatalf("processItem = (%d,%d,%v), want (1,0,nil)", done, failed, err)
	}
	got, err := store.FindTrackByFileID(fileID)
	if err != nil {
		t.Fatal(err)
	}
	if got.FilePath != newPath {
		t.Fatalf("current path = %q, want new path %q", got.FilePath, newPath)
	}
	if got.FileSize != info.Size() || got.Mtime != info.ModTime().Unix() || got.MD5 != md5sum {
		t.Fatalf("metadata not refreshed: size=%d mtime=%d md5=%q", got.FileSize, got.Mtime, got.MD5)
	}
	if _, err := store.GetFile(oldPath); err != nil {
		t.Fatalf("old files row should remain for stale marking: %v", err)
	}
}

func TestProcessItemCacheHitRefreshesMissingCurrentPath(t *testing.T) {
	store := openTestStore(t)
	root := t.TempDir()
	newPath := filepath.Join(root, "cached.wav")
	data := []byte("cache")
	info := writeTestAudio(t, newPath, data)
	md5sum, err := ComputeMD5(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	oldPath := filepath.Join(t.TempDir(), "gone.wav")
	fileID := "path-cache"
	if err := store.UpsertTrack(Track{
		FileID: fileID, AudioHash: "hash", FilePath: oldPath,
		FileSize: info.Size(), Mtime: info.ModTime().Unix(), MD5: md5sum,
		MusicType: "instrumental",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertFile(newPath, fileID, md5sum, info.Size(), info.ModTime().Unix()); err != nil {
		t.Fatal(err)
	}

	scanner := &Scanner{Store: store, MusicDirs: []string{root}, Worker: fakeWorker(t)}
	done, failed, err := scanner.processItem(context.Background(), TaskItem{Path: newPath}, "incremental", true)
	if err != nil || done != 1 || failed != 0 {
		t.Fatalf("processItem = (%d,%d,%v), want (1,0,nil)", done, failed, err)
	}
	got, err := store.FindTrackByFileID(fileID)
	if err != nil {
		t.Fatal(err)
	}
	if got.FilePath != newPath {
		t.Fatalf("current path = %q, want %q", got.FilePath, newPath)
	}
	if got.TaggedAt == 0 {
		t.Fatal("cache hit should still refresh pending tag writeback")
	}
}

func TestProcessItemReassignsReplacedContentToOwner(t *testing.T) {
	store := openTestStore(t)
	root := t.TempDir()
	replacedPath := filepath.Join(root, "replaced.wav")
	ownerPath := filepath.Join(root, "owner.wav")
	writeTestAudio(t, replacedPath, []byte("old"))
	writeTestAudio(t, ownerPath, []byte("new"))

	oldPCM := []byte("old-pcm")
	newPCM := []byte("new-pcm")
	oldHash, err := ComputeAudioHash(bytes.NewReader(oldPCM))
	if err != nil {
		t.Fatal(err)
	}
	newHash, err := ComputeAudioHash(bytes.NewReader(newPCM))
	if err != nil {
		t.Fatal(err)
	}
	oldID, ownerID := "owner-old", "owner-new"
	if err := store.UpsertTrack(Track{FileID: oldID, AudioHash: oldHash, FilePath: replacedPath, MusicType: "instrumental"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertFile(replacedPath, oldID, "old-md5", 1, 1); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertTrack(Track{FileID: ownerID, AudioHash: newHash, FilePath: ownerPath, MusicType: "vocal"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertFile(ownerPath, ownerID, "new-md5", 1, 1); err != nil {
		t.Fatal(err)
	}

	// replaced 路径的内容已换成 owner 曲目的音频：ffmpeg 按路径输出不同 PCM。
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "old.bin"), oldPCM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "new.bin"), newPCM, 0o644); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "ffmpeg")
	body := fmt.Sprintf("#!/bin/sh\ncase \"$4\" in\n  *replaced.wav) cat %q ;;\n  *) cat %q ;;\nesac\n",
		filepath.Join(dir, "new.bin"), filepath.Join(dir, "old.bin"))
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	scanner := &Scanner{Store: store, MusicDirs: []string{root}, FFMPEG: script, Worker: fakeWorker(t)}
	done, failed, err := scanner.processItem(context.Background(), TaskItem{Path: replacedPath, FileID: oldID}, "incremental", false)
	if err != nil || done != 1 || failed != 0 {
		t.Fatalf("processItem = (%d,%d,%v), want (1,0,nil)", done, failed, err)
	}
	if rec, err := store.GetFile(replacedPath); err != nil || rec.FileID != ownerID {
		t.Fatalf("replaced path = %+v, %v; want owner %s", rec, err, ownerID)
	}
	files, err := store.ListFilesByFileID(ownerID)
	if err != nil || len(files) != 2 {
		t.Fatalf("owner copies = %d, %v; want 2", len(files), err)
	}
	if _, err := store.FindTrackByFileID(oldID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("old track should be removed after last path reassigned: %v", err)
	}
}

func TestProcessItemNormalBranchKeepsExistingCurrentPath(t *testing.T) {
	store := openTestStore(t)
	oldRoot, newRoot := t.TempDir(), t.TempDir()
	oldPath := filepath.Join(oldRoot, "old.wav")
	newPath := filepath.Join(newRoot, "new.wav")
	writeTestAudio(t, oldPath, []byte("old"))
	writeTestAudio(t, newPath, []byte("new"))

	pcm := []byte("pcm")
	audioHash, err := ComputeAudioHash(bytes.NewReader(pcm))
	if err != nil {
		t.Fatal(err)
	}
	fileID := "path-normal-keep"
	if err := store.UpsertTrack(Track{
		FileID: fileID, AudioHash: audioHash, FilePath: oldPath,
		FileSize: 11, Mtime: 22, MD5: "old-md5",
		MusicType: "instrumental", CreatedAt: 33, TaggedAt: 44,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertFile(oldPath, fileID, "old-md5", 11, 22); err != nil {
		t.Fatal(err)
	}

	scanner := &Scanner{
		Store: store, MusicDirs: []string{oldRoot, newRoot},
		FFMPEG: fakeFFmpeg(t, pcm), Worker: fakeWorker(t),
	}
	done, failed, err := scanner.processItem(context.Background(), TaskItem{Path: newPath}, "incremental", false)
	if err != nil || done != 1 || failed != 0 {
		t.Fatalf("processItem = (%d,%d,%v), want (1,0,nil)", done, failed, err)
	}
	got, err := store.FindTrackByFileID(fileID)
	if err != nil {
		t.Fatal(err)
	}
	if got.FilePath != oldPath {
		t.Fatalf("current path = %q, want old path %q", got.FilePath, oldPath)
	}
	if got.FileSize != 11 || got.Mtime != 22 || got.MD5 != "old-md5" {
		t.Fatalf("track metadata should describe current path: size=%d mtime=%d md5=%q", got.FileSize, got.Mtime, got.MD5)
	}
	if got.CreatedAt != 33 {
		t.Fatalf("created_at = %d, want 33", got.CreatedAt)
	}
	if rec, err := store.GetFile(newPath); err != nil || rec.FileID != fileID {
		t.Fatalf("new copy not added: rec=%+v err=%v", rec, err)
	}
}
