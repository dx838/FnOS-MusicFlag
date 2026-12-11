package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWorkerIdleCheckKillsIdleWorker(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "idle.sock")
	if err := os.WriteFile(sock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	w := &Worker{
		SocketPath:  sock,
		IdleTimeout: time.Second,
		cmd:         dummyWorkerProcess(t),
		lastUsed:    time.Now().Add(-time.Minute),
	}
	w.idleCheck()
	if w.cmd != nil {
		t.Fatal("idle worker should be killed")
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Fatal("stale socket file should be removed after idle kill")
	}
}

func TestWorkerIdleCheckRecentUseRearms(t *testing.T) {
	w := &Worker{
		SocketPath:  filepath.Join(t.TempDir(), "recent.sock"),
		IdleTimeout: time.Hour,
		cmd:         dummyWorkerProcess(t),
		lastUsed:    time.Now(),
	}
	w.idleCheck()
	if w.cmd == nil {
		t.Fatal("recently used worker must not be killed")
	}
	if w.idleTimer == nil {
		t.Fatal("idle timer should be re-armed for the remaining duration")
	}
	w.mu.Lock()
	w.idleTimer.Stop()
	w.mu.Unlock()
}

func TestWorkerShutdownStopsIdleTimer(t *testing.T) {
	// 用 sleep 假进程模拟 Worker；shutdown 命令超时后仍需终止进程并停表
	w := &Worker{
		SocketPath:  filepath.Join(t.TempDir(), "shutdown.sock"),
		IdleTimeout: time.Hour,
		cmd:         dummyWorkerProcess(t),
	}
	w.mu.Lock()
	w.armIdleLocked()
	w.mu.Unlock()
	if err := w.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if w.cmd != nil {
		t.Fatal("shutdown should clear worker process")
	}
	w.mu.Lock()
	armed := w.idleTimer != nil
	w.mu.Unlock()
	if armed {
		t.Fatal("shutdown should stop the idle timer")
	}
}
