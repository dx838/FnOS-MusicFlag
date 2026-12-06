package server

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testLogLine(ts time.Time, task, seq int, path, msg string) string {
	return fmt.Sprintf("%s scan task %d item %d failed: path=%q error=%s\n",
		ts.Format(logTimeLayout), task, seq, path, msg)
}

func TestQueryTaskLogFiltersByTaskAndTime(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "error.log")
	base := time.Date(2026, 12, 5, 9, 0, 0, 0, time.Local)
	content := testLogLine(base, 1, 0, "/a.flac", "err-a") +
		testLogLine(base.Add(5*time.Second), 2, 0, "/b.flac", "err-b") +
		testLogLine(base.Add(10*time.Second), 1, 1, "/c.flac", "err-c") +
		testLogLine(base.Add(3600*time.Second), 1, 2, "/d.flac", "err-d")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	start := base.Add(-time.Second).Unix()
	end := base.Add(20 * time.Second).Unix()
	res := QueryTaskLog(path, 1, start, end, 0, 0)

	if res.Count != 2 || len(res.Lines) != 2 {
		t.Fatalf("count = %d, want 2 (lines=%+v)", res.Count, res.Lines)
	}
	if res.Lines[0].Path != "/a.flac" || res.Lines[1].Path != "/c.flac" {
		t.Fatalf("paths = %q,%q, want /a.flac,/c.flac", res.Lines[0].Path, res.Lines[1].Path)
	}
	if res.Lines[1].Seq != 1 || res.Lines[1].Error != "err-c" {
		t.Fatalf("unexpected line: %+v", res.Lines[1])
	}
}

func TestQueryTaskLogIncludesRotatedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "error.log")
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.Local)
	// 任务跨轮转：前半在 .1（更旧），后半在当前文件
	backup := testLogLine(base, 7, 0, "/old-1.flac", "err-1") +
		testLogLine(base.Add(time.Second), 7, 1, "/old-2.flac", "err-2")
	current := testLogLine(base.Add(2*time.Second), 7, 2, "/new-1.flac", "err-3")
	if err := os.WriteFile(path+".1", []byte(backup), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(current), 0o644); err != nil {
		t.Fatal(err)
	}

	res := QueryTaskLog(path, 7, base.Add(-time.Second).Unix(), base.Add(5*time.Second).Unix(), 0, 0)

	if res.Count != 3 {
		t.Fatalf("count = %d, want 3 (lines=%+v)", res.Count, res.Lines)
	}
	wantFiles := []string{"error.log.1", "error.log"}
	if strings.Join(res.Files, ",") != strings.Join(wantFiles, ",") {
		t.Fatalf("files = %v, want %v", res.Files, wantFiles)
	}
	for i, want := range []string{"/old-1.flac", "/old-2.flac", "/new-1.flac"} {
		if res.Lines[i].Path != want {
			t.Fatalf("line %d path = %q, want %q", i, res.Lines[i].Path, want)
		}
	}
}

func TestQueryTaskLogSkipsFileOutsideRange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "error.log")
	old := time.Date(2026, 12, 1, 8, 0, 0, 0, time.Local)
	if err := os.WriteFile(path, []byte(testLogLine(old, 3, 0, "/x.flac", "boom")), 0o644); err != nil {
		t.Fatal(err)
	}

	res := QueryTaskLog(path, 3, old.Add(24*time.Hour).Unix(), old.Add(25*time.Hour).Unix(), 0, 0)

	if res.Count != 0 || len(res.Lines) != 0 {
		t.Fatalf("count = %d, want 0", res.Count)
	}
}

func TestQueryTaskLogPaginatesFromNewest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "error.log")
	base := time.Date(2026, 12, 5, 11, 0, 0, 0, time.Local)
	var b strings.Builder
	for i := 0; i < 10; i++ {
		b.WriteString(testLogLine(base.Add(time.Duration(i)*time.Second), 4, i, fmt.Sprintf("/t%d.flac", i), "e"))
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name      string
		offset    int
		wantPaths []string
		wantMore  bool
	}{
		{name: "latest", offset: 0, wantPaths: []string{"/t7.flac", "/t8.flac", "/t9.flac"}, wantMore: true},
		{name: "middle", offset: 3, wantPaths: []string{"/t4.flac", "/t5.flac", "/t6.flac"}, wantMore: true},
		{name: "oldest partial", offset: 9, wantPaths: []string{"/t0.flac"}, wantMore: false},
		{name: "beyond total", offset: 10, wantPaths: nil, wantMore: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := QueryTaskLog(path, 4, base.Add(-time.Second).Unix(), base.Add(time.Minute).Unix(), 3, tt.offset)
			if res.Count != 10 || res.HasMore != tt.wantMore {
				t.Fatalf("count = %d, hasMore = %v, want 10/%v", res.Count, res.HasMore, tt.wantMore)
			}
			if len(res.Lines) != len(tt.wantPaths) {
				t.Fatalf("lines = %d, want %d", len(res.Lines), len(tt.wantPaths))
			}
			for i, want := range tt.wantPaths {
				if res.Lines[i].Path != want {
					t.Fatalf("line %d path = %q, want %q", i, res.Lines[i].Path, want)
				}
			}
		})
	}
}

func TestQueryTaskLogTruncatesToLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "error.log")
	base := time.Date(2026, 12, 5, 11, 0, 0, 0, time.Local)
	var b strings.Builder
	for i := 0; i < 10; i++ {
		b.WriteString(testLogLine(base.Add(time.Duration(i)*time.Second), 4, i, fmt.Sprintf("/t%d.flac", i), "e"))
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	res := QueryTaskLog(path, 4, base.Add(-time.Second).Unix(), base.Add(time.Minute).Unix(), 3, 0)

	if !res.Truncated || res.Count != 10 || len(res.Lines) != 3 {
		t.Fatalf("truncated=%v count=%d lines=%d, want true/10/3", res.Truncated, res.Count, len(res.Lines))
	}
	// 保留最新 3 条
	if res.Lines[2].Path != "/t9.flac" {
		t.Fatalf("last path = %q, want /t9.flac", res.Lines[2].Path)
	}
}

// 大文件才会走到二分定位；验证二分后仍能取到时间窗内的全部行。
func TestQueryTaskLogBinarySearchLargeFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "error.log")
	base := time.Date(2026, 12, 5, 12, 0, 0, 0, time.Local)
	const total = 20000
	var b strings.Builder
	for i := 0; i < total; i++ {
		b.WriteString(testLogLine(base.Add(time.Duration(i)*time.Second), 9, i, fmt.Sprintf("/music/track-%05d.flac", i), "decode error"))
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() <= logBackoff {
		t.Fatalf("file size %d too small to exercise binary search", info.Size())
	}

	// 取中间一段，确保需要二分跳转
	start := base.Add(10000 * time.Second).Unix()
	end := base.Add(10005 * time.Second).Unix()
	res := QueryTaskLog(path, 9, start, end, 0, 0)

	if res.Count != 6 {
		t.Fatalf("count = %d, want 6", res.Count)
	}
	if res.Lines[0].Path != "/music/track-10000.flac" || res.Lines[5].Path != "/music/track-10005.flac" {
		t.Fatalf("range = %q..%q, want track-10000..track-10005", res.Lines[0].Path, res.Lines[5].Path)
	}
}

func TestParseTaskLogLineHandlesEscapedPath(t *testing.T) {
	line := `2026/12/05 09:20:53 scan task 5 item 12 failed: path="/vol1/a\"b.flac" error=exit status 234`
	rec, ok := parseTaskLogLine(line, 5)
	if !ok {
		t.Fatalf("failed to parse %q", line)
	}
	if rec.Path != `/vol1/a"b.flac` || rec.Seq != 12 || rec.Error != "exit status 234" {
		t.Fatalf("unexpected record: %+v", rec)
	}
	if _, ok := parseTaskLogLine(line, 6); ok {
		t.Fatal("task id mismatch should not match")
	}
}
