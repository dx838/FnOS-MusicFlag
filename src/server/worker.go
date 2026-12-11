package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Worker manages one short-lived Python process speaking one JSON object per line over a Unix socket.
type Worker struct {
	SocketPath  string
	ScriptPath  string
	PythonBin   string
	IdleTimeout time.Duration
	Stderr      io.Writer

	mu       sync.Mutex
	cmd      *exec.Cmd
	lastUsed time.Time
	// idleTimer 为空闲回收的单次定时器：Worker 拉起或每次使用后重新上膛，
	// 空闲达到 IdleTimeout 时触发一次回收（终止进程、回收僵尸、清理 socket）。
	// 无周期轮询，Worker 退出后不再有任何唤醒。
	idleTimer *time.Timer
}

// Response is the minimal protocol shared with the echo worker.
type Response struct {
	ReqID      string         `json:"req_id,omitempty"`
	OK         bool           `json:"ok"`
	Echo       map[string]any `json:"echo,omitempty"`
	Error      string         `json:"error,omitempty"`
	Pong       bool           `json:"pong,omitempty"`
	FileID     string         `json:"file_id,omitempty"`
	AudioHash  string         `json:"audio_hash,omitempty"`
	Duration   float64        `json:"duration,omitempty"`
	MusicType  string         `json:"music_type,omitempty"`
	Instrument string         `json:"instrument,omitempty"`
	Mood       string         `json:"mood,omitempty"`
	Language   string         `json:"language,omitempty"`
	Rhythm     string         `json:"rhythm,omitempty"`
	Confidence float64        `json:"confidence,omitempty"`
	Candidates map[string]any `json:"candidates,omitempty"`
	// DimensionConfidence 为各维度置信度（type/instrument/mood/language/rhythm），由 Go 层拆分落库。
	DimensionConfidence map[string]float64 `json:"dimension_confidence,omitempty"`
	OriginalGenre       []string           `json:"original_genre,omitempty"`
	ManagedGenre        []string           `json:"managed_genre,omitempty"`
	OtherGenre          []string           `json:"other_genre"`
}

func NewWorker(socketPath, scriptPath, pythonBin string, idle time.Duration) *Worker {
	if idle <= 0 {
		idle = 10 * time.Minute
	}
	return &Worker{SocketPath: socketPath, ScriptPath: scriptPath, PythonBin: pythonBin, IdleTimeout: idle}
}

func (w *Worker) Ensure() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ensureLocked()
}

func (w *Worker) Call(req map[string]any) (Response, error) {
	return w.CallContext(context.Background(), req)
}

// CallContext 与 Call 相同，但 ctx 取消时会立即放弃等待响应。
// 对只读的 classify 请求还会终止推理进程，真正中断当前曲目的计算；
// 写标签等会修改音频文件的命令只断开连接，让 Python 侧完成当前写入。
func (w *Worker) CallContext(ctx context.Context, req map[string]any) (Response, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	if err := w.ensureLocked(); err != nil {
		return Response{}, err
	}
	timeout := 15 * time.Second
	if req["cmd"] == "classify" {
		timeout = 10 * time.Minute
	}
	resp, err := w.callLockedCtx(ctx, req, timeout)
	if err == nil {
		w.lastUsed = time.Now()
		// 每次成功使用后重新上膛空闲定时器，使空闲回收从最后一次使用重新计时
		w.armIdleLocked()
	}
	return resp, err
}

func (w *Worker) ensureLocked() error {
	if w.cmd != nil {
		// A busy single-threaded worker cannot answer ping in time; only check
		// that the socket is accepting connections instead of killing it.
		if conn, err := net.DialTimeout("unix", w.SocketPath, 300*time.Millisecond); err == nil {
			_ = conn.Close()
			return nil
		}
		w.killLocked()
	}
	if err := os.MkdirAll(filepath.Dir(w.SocketPath), 0o755); err != nil {
		return err
	}
	_ = os.Remove(w.SocketPath)
	cmd := exec.Command(w.PythonBin, w.ScriptPath, w.SocketPath, fmt.Sprintf("%d", int(w.IdleTimeout.Seconds())))
	cmd.Stderr = w.Stderr
	if cmd.Stderr == nil {
		cmd.Stderr = os.Stderr
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	w.cmd = cmd
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("unix", w.SocketPath, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			w.lastUsed = time.Now()
			// Worker 启动即上膛空闲定时器，空闲超时后由 idleCheck 回收
			w.armIdleLocked()
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	w.cmd = nil
	return fmt.Errorf("worker 未在 3s 内就绪")
}

func (w *Worker) callLocked(req map[string]any, timeout time.Duration) (Response, error) {
	return w.callLockedCtx(context.Background(), req, timeout)
}

func (w *Worker) callLockedCtx(ctx context.Context, req map[string]any, timeout time.Duration) (Response, error) {
	conn, err := net.DialTimeout("unix", w.SocketPath, 2*time.Second)
	if err != nil {
		return Response{}, err
	}
	defer conn.Close()
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return Response{}, err
	}
	data, err := json.Marshal(req)
	if err != nil {
		return Response{}, err
	}
	if _, err := conn.Write(append(data, '\n')); err != nil {
		return Response{}, err
	}
	// 取消时关闭连接让 ReadString 立即返回；classify 只解码音频、不写磁盘，
	// 可安全终止推理进程以真正中断当前曲目，避免后台继续占用 CPU。
	done := make(chan struct{})
	defer close(done)
	Go("worker-ctx-watch", func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	})
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			if req["cmd"] == "classify" {
				w.killLocked()
			}
			return Response{}, ctxErr
		}
		return Response{}, err
	}
	var resp Response
	if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &resp); err != nil {
		return Response{}, err
	}
	if !resp.OK && resp.Error != "" {
		return resp, fmt.Errorf("worker: %s", resp.Error)
	}
	return resp, nil
}

// killLocked 终止当前推理进程。调用方必须持有 w.mu。
func (w *Worker) killLocked() {
	if w.idleTimer != nil {
		w.idleTimer.Stop()
		w.idleTimer = nil
	}
	if w.cmd == nil || w.cmd.Process == nil {
		return
	}
	_ = w.cmd.Process.Kill()
	_ = w.cmd.Wait()
	w.cmd = nil
}

func (w *Worker) Shutdown() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cmd == nil {
		return nil
	}
	_, _ = w.callLocked(map[string]any{"cmd": "shutdown"}, time.Second)
	w.killLocked()
	_ = os.Remove(w.SocketPath)
	return nil
}

// armIdleLocked 重新上膛空闲回收定时器。调用方必须持有 w.mu。
// 单次定时器替代 1 秒周期 reaper：Worker 启动与每次使用后重新计时，
// 触发时回收进程并清空定时器；Worker 空闲退出后不再有任何唤醒。
func (w *Worker) armIdleLocked() {
	if w.idleTimer != nil {
		w.idleTimer.Stop()
	}
	w.idleTimer = time.AfterFunc(w.IdleTimeout, w.idleCheck)
}

// idleCheck 在空闲超时后回收 Worker：终止进程（若 Python 已自行退出则空转）、
// 回收僵尸进程并清理 socket 文件。若距最后使用尚不足 IdleTimeout
// （定时器与使用并发时），按剩余时长重新上膛。
func (w *Worker) idleCheck() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cmd == nil {
		w.killLocked()
		return
	}
	if remaining := w.IdleTimeout - time.Since(w.lastUsed); remaining > 0 {
		if w.idleTimer != nil {
			w.idleTimer.Stop()
		}
		w.idleTimer = time.AfterFunc(remaining, w.idleCheck)
		return
	}
	w.killLocked()
	_ = os.Remove(w.SocketPath)
}
