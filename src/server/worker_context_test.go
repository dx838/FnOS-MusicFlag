package server

import (
	"context"
	"net"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// startBlockingSocket 启动一个接收请求但永不响应的假 worker，用于验证取消能否立即返回。
func startBlockingSocket(t *testing.T) (string, func()) {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "fake.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	var wg sync.WaitGroup
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				buf := make([]byte, 4096)
				_, _ = c.Read(buf)
				<-release
			}(conn)
		}
	}()
	var once sync.Once
	return sock, func() {
		once.Do(func() {
			close(release)
			_ = ln.Close()
			wg.Wait()
		})
	}
}

func dummyWorkerProcess(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	return cmd
}

func TestCallContextCancel(t *testing.T) {
	t.Run("read_tags 只断开连接", func(t *testing.T) {
		sock, cleanup := startBlockingSocket(t)
		defer cleanup()
		w := &Worker{SocketPath: sock, cmd: dummyWorkerProcess(t)}

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(50 * time.Millisecond)
			cancel()
		}()
		start := time.Now()
		_, err := w.CallContext(ctx, map[string]any{"cmd": "read_tags", "audio_path": "/tmp/x"})
		if err != context.Canceled {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("cancel took too long: %v", elapsed)
		}
		if w.cmd == nil {
			t.Fatal("non-classify cancel must not kill the worker")
		}
	})

	t.Run("classify 终止推理进程", func(t *testing.T) {
		sock, cleanup := startBlockingSocket(t)
		defer cleanup()
		w := &Worker{SocketPath: sock, cmd: dummyWorkerProcess(t)}

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(50 * time.Millisecond)
			cancel()
		}()
		start := time.Now()
		_, err := w.CallContext(ctx, map[string]any{"cmd": "classify", "audio_path": "/tmp/x"})
		if err != context.Canceled {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("cancel took too long: %v", elapsed)
		}
		if w.cmd != nil {
			t.Fatal("classify cancel must kill the worker process")
		}
	})
}
