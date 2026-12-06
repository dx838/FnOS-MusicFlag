package test

import (
	"os"
	"path/filepath"
	"testing"

	"fnos-music-classifier/src/server"
)

// exists 判断路径是否仍存在。
func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err == nil {
		return true
	}
	if os.IsNotExist(err) {
		return false
	}
	t.Fatalf("lstat %s: %v", path, err)
	return false
}

func TestDeleteSidecarsRemovesLyricsAndCover(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "album")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.flac")
	write("a.lrc")   // 同名歌词 → 删
	write("a.JPG")   // 同名封面（扩展名不区分大小写，与扫描配对一致）→ 删
	write("a.jpeg")  // 同名封面 → 删
	write("a.txt")   // 非歌词/封面扩展名 → 保留
	write("b.lrc")   // 其它歌曲的歌词 → 保留
	write("a2.lrc")  // 主干不同名 → 保留
	write("a.lrc2")  // 扩展名不匹配 → 保留

	removed, err := server.DeleteSidecars(filepath.Join(dir, "a.flac"), []string{root})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, p := range removed {
		got[filepath.Base(p)] = true
	}
	for _, want := range []string{"a.lrc", "a.JPG", "a.jpeg"} {
		if !got[want] {
			t.Fatalf("未删除 %s：removed=%v", want, removed)
		}
	}
	if len(removed) != 3 {
		t.Fatalf("删除数量不符，removed=%v", removed)
	}
	for _, keep := range []string{"a.flac", "a.txt", "b.lrc", "a2.lrc", "a.lrc2"} {
		if !exists(t, filepath.Join(dir, keep)) {
			t.Fatalf("不应删除 %s", keep)
		}
	}
}

func TestDeleteSidecarsSkipsDirAndOutsideMusicRoots(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "in")
	outside := filepath.Join(root, "out")
	for _, d := range []string{inside, outside} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// 同名条目是目录 → 不删
	if err := os.Mkdir(filepath.Join(inside, "c.lrc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inside, "c.flac"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	removed, err := server.DeleteSidecars(filepath.Join(inside, "c.flac"), []string{inside})
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 0 {
		t.Fatalf("同名目录不应被删除，removed=%v", removed)
	}
	if !exists(t, filepath.Join(inside, "c.lrc")) {
		t.Fatal("同名目录不应被删除")
	}
	// 目录不在音乐根之内 → 不做任何动作
	if err := os.WriteFile(filepath.Join(outside, "d.lrc"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "d.flac"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if removed, err := server.DeleteSidecars(filepath.Join(outside, "d.flac"), []string{inside}); err != nil || len(removed) != 0 {
		t.Fatalf("音乐目录之外不应删除任何文件：removed=%v err=%v", removed, err)
	}
	if !exists(t, filepath.Join(outside, "d.lrc")) {
		t.Fatal("音乐目录之外的文件不应被删除")
	}
}

func TestRemoveDirIfEmpty(t *testing.T) {
	root := t.TempDir()
	empty := filepath.Join(root, "empty")
	full := filepath.Join(root, "full")
	for _, d := range []string{empty, full} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(full, "cover.jpg"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 空目录 → 删除
	removed, err := server.RemoveDirIfEmpty(empty, []string{root})
	if err != nil || !removed {
		t.Fatalf("空目录应被删除：removed=%v err=%v", removed, err)
	}
	if exists(t, empty) {
		t.Fatal("空目录应已删除")
	}
	// 非空目录 → 不删
	removed, err = server.RemoveDirIfEmpty(full, []string{root})
	if err != nil || removed {
		t.Fatalf("非空目录不应删除：removed=%v err=%v", removed, err)
	}
	if !exists(t, full) {
		t.Fatal("非空目录不应被删除")
	}
	// 音乐根目录本身 → 保护，即使为空也不删
	rootInner := filepath.Join(root, "musicroot")
	if err := os.Mkdir(rootInner, 0o755); err != nil {
		t.Fatal(err)
	}
	removed, err = server.RemoveDirIfEmpty(rootInner, []string{rootInner})
	if err != nil || removed {
		t.Fatalf("音乐根目录不应删除：removed=%v err=%v", removed, err)
	}
	if !exists(t, rootInner) {
		t.Fatal("音乐根目录不应被删除")
	}
	// 不在任何音乐根之内 → 不删
	stray := filepath.Join(root, "stray")
	if err := os.Mkdir(stray, 0o755); err != nil {
		t.Fatal(err)
	}
	removed, err = server.RemoveDirIfEmpty(stray, []string{rootInner})
	if err != nil || removed {
		t.Fatalf("音乐根之外目录不应删除：removed=%v err=%v", removed, err)
	}
	if !exists(t, stray) {
		t.Fatal("音乐根之外的目录不应被删除")
	}
}
