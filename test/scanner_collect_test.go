package test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fnos-music-classifier/src/server"
)

func TestCollectFilesRequiresSidecar(t *testing.T) {
	dir := t.TempDir()
	writeFile := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// 命中：同名 lrc / 图片各扩展名
	writeFile("a.flac")
	writeFile("a.lrc")
	writeFile("b.mp3")
	writeFile("b.jpg")
	writeFile("c.wav")
	writeFile("c.png")
	writeFile("d.m4a")
	writeFile("d.webp")
	writeFile("e.ogg")
	writeFile("e.JPEG")
	// 不命中：无任何同名附件；f.lrc 只配对 f.flac，不配对 g.flac
	writeFile("h.mp3")
	writeFile("f.lrc")
	writeFile("g.flac")
	// 子目录单独判定
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "x.flac"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "x.lrc"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	files, err := server.CollectFiles([]string{dir}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, f := range files {
		got[filepath.Base(f)] = true
	}
	for _, name := range []string{"a.flac", "b.mp3", "c.wav", "d.m4a", "e.ogg", "x.flac"} {
		if !got[name] {
			t.Errorf("expected %s collected, got %v", name, files)
		}
	}
	for _, name := range []string{"h.mp3", "g.flac"} {
		if got[name] {
			t.Errorf("unexpected %s collected, got %v", name, files)
		}
	}
}

func TestCollectFilesSidecarAndKeywords(t *testing.T) {
	dir := t.TempDir()
	write := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("love.flac")
	write("love.lrc")
	write("war.flac")
	write("war.png")

	files, err := server.CollectFiles([]string{dir}, []string{"love"})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || filepath.Base(files[0]) != "love.flac" {
		t.Errorf("expected only love.flac, got %v", files)
	}
}

// 目录不可读 / 不存在时，CollectFiles 返回用户可读的中文提示而非英文 PathError 原文
func TestCollectFilesFriendlyErrors(t *testing.T) {
	// 权限拒绝
	dir := t.TempDir()
	denied := filepath.Join(dir, "locked")
	if err := os.Mkdir(denied, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(denied, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(denied, 0o755) }) // 保证 TempDir 清理可删除
	_, err := server.CollectFiles([]string{dir}, nil)
	if err == nil {
		t.Fatal("expected error for unreadable dir")
	}
	if !strings.Contains(err.Error(), "没有权限访问") || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("expected friendly permission error, got %v", err)
	}
	// 目录不存在
	missing := filepath.Join(t.TempDir(), "not-exist")
	_, err = server.CollectFiles([]string{missing}, nil)
	if err == nil {
		t.Fatal("expected error for missing dir")
	}
	if !strings.Contains(err.Error(), "目录不存在") || !strings.Contains(err.Error(), "not-exist") {
		t.Fatalf("expected friendly not-exist error, got %v", err)
	}
}
