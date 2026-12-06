package test

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"fnos-music-classifier/src/server"
)

func newTestWorker(t *testing.T) (*server.Worker, string) {
	t.Helper()
	pythonBin := "../tools/python312/bin/python3"
	if _, err := os.Stat(pythonBin); err != nil {
		t.Skip("本地验证 Python 尚未安装")
	}
	if err := exec.Command(pythonBin, "-c", "import sys; sys.path.insert(0,'../app/pyworker/vendor'); import numpy, onnxruntime, mutagen").Run(); err != nil {
		t.Skip("Python 依赖尚未安装")
	}

	sock := filepath.Join(t.TempDir(), "musicclassify.sock")
	worker := server.NewWorker(sock, "../app/pyworker/worker.py", pythonBin, 30*time.Second)
	if err := worker.Ensure(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = worker.Shutdown() })
	return worker, pythonBin
}

func TestWorkerPing(t *testing.T) {
	worker, _ := newTestWorker(t)
	resp, err := worker.Call(map[string]any{"ping": true})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Pong {
		t.Fatalf("unexpected pong response: %+v", resp)
	}
}

func TestWorkerClassifyDuration(t *testing.T) {
	worker, pythonBin := newTestWorker(t)
	audio := filepath.Join(t.TempDir(), "duration.wav")
	cmd := exec.Command(pythonBin, "-c", `import sys, wave
with wave.open(sys.argv[1], "wb") as w:
    w.setnchannels(1)
    w.setsampwidth(2)
    w.setframerate(8000)
    w.writeframes(b"\0\0" * 20000)
`, audio)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create WAV: %v: %s", err, output)
	}

	resp, err := worker.Call(map[string]any{
		"cmd": "classify", "audio_path": audio,
		"ffmpeg": "../app/bin/ffmpeg", "models_dir": "../../models",
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Duration < 2.49 || resp.Duration > 2.51 {
		t.Fatalf("duration = %v, want 2.5 seconds", resp.Duration)
	}
}

func TestWorkerGenreOwnership(t *testing.T) {
	worker, pythonBin := newTestWorker(t)
	audio := filepath.Join(t.TempDir(), "sample.wav")
	cmd := exec.Command(pythonBin, "-c", `import sys, wave
with wave.open(sys.argv[1], "wb") as w:
    w.setnchannels(1)
    w.setsampwidth(2)
    w.setframerate(8000)
    w.writeframes(b"\0\0" * 800)
`, audio)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create WAV: %v: %s", err, output)
	}

	call := func(req map[string]any) server.Response {
		resp, err := worker.Call(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	readGenre := func() []string {
		return call(map[string]any{"cmd": "read_tags", "audio_path": audio}).OriginalGenre
	}
	assertGenre := func(name string, got, want []string) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s = %v, want %v", name, got, want)
		}
	}
	scope := server.ManagedGenreValues()
	call(map[string]any{
		"cmd": "restore_tags", "audio_path": audio,
		"values": []string{"流行", "中文", "MC-旧标签"},
	})

	// 自动回写未传 other_genre：封闭字典标签全部归程序管理，其它标签原样保留。
	first := call(map[string]any{
		"cmd": "write_tags", "audio_path": audio, "file_id": "file-1",
		"values": []string{"纯音乐", "中文", "钢琴"}, "managed_scope": scope,
	})
	assertGenre("first managed genre", first.ManagedGenre, []string{"纯音乐", "中文", "钢琴"})
	assertGenre("first other genre", first.OtherGenre, []string{"流行"})
	assertGenre("genre after first write", readGenre(), []string{"流行; 纯音乐; 中文; 钢琴"})

	second := call(map[string]any{
		"cmd": "write_tags", "audio_path": audio, "file_id": "file-1",
		"values": []string{"有声音乐", "英语"}, "managed_genre": first.ManagedGenre,
		"managed_scope": scope,
	})
	assertGenre("genre before second write", second.OriginalGenre, []string{"流行; 纯音乐; 中文; 钢琴"})
	assertGenre("second managed genre", second.ManagedGenre, []string{"有声音乐", "英语"})
	assertGenre("second other genre", second.OtherGenre, []string{"流行"})

	// 模拟外部程序新增“电影”，下一次自动回写仍需以文件当前内容为准。
	call(map[string]any{
		"cmd": "restore_tags", "audio_path": audio,
		"values": []string{"流行", "电影", "有声音乐", "英语"},
	})
	automatic := call(map[string]any{
		"cmd": "write_tags", "audio_path": audio, "file_id": "file-1",
		"values": []string{"纯音乐", "钢琴"}, "managed_genre": second.ManagedGenre,
		"managed_scope": scope,
	})
	assertGenre("automatic other genre", automatic.OtherGenre, []string{"流行", "电影"})
	assertGenre("genre after automatic write", readGenre(), []string{"流行; 电影; 纯音乐; 钢琴"})

	// 人工编辑可添加、替换其它标签；管理范围内的输入会被拒绝，重复项会去重。
	manual := call(map[string]any{
		"cmd": "write_tags", "audio_path": audio, "file_id": "file-1",
		"values": []string{"有声音乐", "英语"}, "managed_genre": automatic.ManagedGenre,
		"managed_scope": scope, "other_genre": []string{"电影", "现场", "中文", "MC-伪造", "电影"},
	})
	assertGenre("manual other genre", manual.OtherGenre, []string{"电影", "现场"})
	assertGenre("genre after manual edit", readGenre(), []string{"电影; 现场; 有声音乐; 英语"})

	replaced := call(map[string]any{
		"cmd": "write_tags", "audio_path": audio, "file_id": "file-1",
		"values": []string{"有声音乐", "英语"}, "managed_genre": manual.ManagedGenre,
		"managed_scope": scope, "other_genre": []string{"流行"},
	})
	assertGenre("replaced other genre", replaced.OtherGenre, []string{"流行"})
	assertGenre("genre after replacement", readGenre(), []string{"流行; 有声音乐; 英语"})

	clearedOther := call(map[string]any{
		"cmd": "write_tags", "audio_path": audio, "file_id": "file-1",
		"values": []string{"有声音乐", "英语"}, "managed_genre": replaced.ManagedGenre,
		"managed_scope": scope, "other_genre": []string{},
	})
	if clearedOther.OtherGenre == nil || len(clearedOther.OtherGenre) != 0 {
		t.Fatalf("cleared other genre = %#v, want non-nil empty slice", clearedOther.OtherGenre)
	}
	assertGenre("genre after clearing other", readGenre(), []string{"有声音乐; 英语"})

	// 清除程序标签时同样只处理管理范围，保留当前其它标签。
	withOther := call(map[string]any{
		"cmd": "write_tags", "audio_path": audio, "file_id": "file-1",
		"values": []string{"有声音乐", "英语"}, "managed_genre": clearedOther.ManagedGenre,
		"managed_scope": scope, "other_genre": []string{"流行"},
	})
	cleared := call(map[string]any{
		"cmd": "clear_tags", "audio_path": audio, "managed_genre": withOther.ManagedGenre,
		"managed_scope": scope,
	})
	assertGenre("genre before clear", cleared.OriginalGenre, []string{"流行; 有声音乐; 英语"})
	assertGenre("genre after clear", readGenre(), []string{"流行"})
}
