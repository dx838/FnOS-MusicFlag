package server

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
