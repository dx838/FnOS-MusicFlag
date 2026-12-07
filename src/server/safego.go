package server

import (
	"log"
	"runtime/debug"
)

// Go 在新 goroutine 中运行 fn，panic 时记录堆栈而不是让整个进程崩溃。
// 后台任务 goroutine 一旦 panic 会终止整个服务，且正在运行的任务不落终态。
// 需要保证状态一致时（如 launchTask 落终态、清理 taskCtl），应在 fn 内部
// 用 defer 完成收尾：fn 的 defer 在 panic 传播时先于本层 recover 执行。
func Go(name string, fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[panic] %s: %v\n%s", name, r, debug.Stack())
			}
		}()
		fn()
	}()
}
