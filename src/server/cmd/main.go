package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"fnos-music-classifier/src/server"
)

// trackPageRequest 是曲目页主列表按需分页的请求体；条件字段与结构化搜索保持一致。
type trackPageRequest struct {
	server.SearchRequest
	Offset int `json:"offset"`
	Limit  int `json:"limit"`
}

// collectPageTracks 按当前条件取出命中曲目及副本映射，并按入库时间稳定排序。
// 排序键不随扫描 / 标签回写变化，翻页期间不会出现重复行或跳行。
func collectPageTracks(store *server.Store, req server.SearchRequest) ([]server.Track, map[string][]server.FileRecord, error) {
	tracks, err := store.ListTracks()
	if err != nil {
		return nil, nil, err
	}
	files, err := store.ListFiles()
	if err != nil {
		return nil, nil, err
	}
	pathsByID := make(map[string][]string, len(tracks))
	filesByID := make(map[string][]server.FileRecord, len(tracks))
	for _, f := range files {
		pathsByID[f.FileID] = append(pathsByID[f.FileID], f.Path)
		filesByID[f.FileID] = append(filesByID[f.FileID], f)
	}
	matched := make([]server.Track, 0, len(tracks))
	for i := range tracks {
		t := &tracks[i]
		paths := pathsByID[t.FileID]
		if len(paths) == 0 {
			paths = []string{t.FilePath}
		}
		if req.Match(t, paths) {
			matched = append(matched, *t)
		}
	}
	sort.Slice(matched, func(i, j int) bool {
		if matched[i].CreatedAt != matched[j].CreatedAt {
			return matched[i].CreatedAt > matched[j].CreatedAt
		}
		return matched[i].FileID > matched[j].FileID
	})
	return matched, filesByID, nil
}

func main() {
	appDest := getenv("TRIM_APPDEST", ".")
	dataDir := getenv("TRIM_PKGVAR", filepath.Join(appDest, "var"))
	if err := os.MkdirAll(filepath.Join(dataDir, "run"), 0o755); err != nil {
		log.Fatal(err)
	}

	const maxLogSize = 5 << 20
	infoLog, err := server.NewRotatingFile(filepath.Join(dataDir, "info.log"), maxLogSize)
	if err != nil {
		log.Fatal(err)
	}
	defer infoLog.Close()
	log.SetOutput(infoLog)
	errorLog, err := server.NewRotatingFile(filepath.Join(dataDir, "error.log"), maxLogSize)
	if err != nil {
		log.Fatal(err)
	}
	defer errorLog.Close()
	errorLogger := log.New(errorLog, "", log.LstdFlags)

	// 先监听、后初始化（配合 GUI规范 §5.8 首屏骨架）：manifest 为 ctl_stop=true
	// + checkport=true，关闭应用即停进程，重开时 fnOS 要等端口可达才打开窗口。
	// 若等 OpenDB、启动恢复全部完成才监听，磁盘唤醒与数据库初始化期间窗口只能
	// 白屏等待，首页骨架屏没有机会出现。进程一起步就监听：静态页面（含骨架屏）
	// 立即返回；/api 请求阻塞在就绪门上，初始化完成后统一放行，等待期正好被
	// 前端骨架屏覆盖。
	ready := make(chan struct{})
	var lateHandler atomic.Value // /api 就绪后的完整路由（dbHome.wrap(mux)）
	earlyMux := http.NewServeMux()
	earlyMux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	earlyMux.Handle("/", noStaleStatic(http.FileServer(http.Dir(getenv("MC_WWW", filepath.Join(appDest, "www"))))))
	earlyRoot := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			<-ready
			lateHandler.Load().(http.Handler).ServeHTTP(w, r)
			return
		}
		earlyMux.ServeHTTP(w, r)
	})
	earlyHandler := http.Handler(earlyRoot)
	if prefix := getenv("MC_GATEWAY_PREFIX", ""); prefix != "" {
		earlyHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// /app/MusicFlag（无尾斜杠）经 StripPrefix 会剥成空路径，被 ServeMux 301 到
			// 站点根（fnOS 桌面），且 301 会被浏览器永久缓存。这里直接返回首页，
			// 由 index.html 的 <base> 保证相对 API 路径仍落在应用前缀下。
			if r.URL.Path == prefix {
				r2 := r.Clone(r.Context())
				u := *r.URL
				u.Path = prefix + "/"
				r2.URL = &u
				r = r2
			}
			http.StripPrefix(prefix, earlyRoot).ServeHTTP(w, r)
		})
	}
	addr := getenv("MC_LISTEN", ":"+getenv("TRIM_SERVICE_PORT", "18080"))
	srv := &http.Server{Addr: addr, Handler: trimGatewayAuth(earlyHandler), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 120 * time.Second}
	// 监听失败经 serveErr 传回主 goroutine 统一处理，不在 goroutine 内 log.Fatal
	// （os.Exit 会跳过所有 defer）；长连接（SSE/静态资源）靠 IdleTimeout 回收
	serveErr := make(chan error, 1)
	server.Go("http-serve", func() {
		if path, ok := strings.CutPrefix(addr, "unix:"); ok {
			_ = os.Remove(path)
			ln, err := net.Listen("unix", path)
			if err != nil {
				serveErr <- fmt.Errorf("监听 unix socket %s 失败: %w", path, err)
				return
			}
			log.Printf("server listening on unix %s", path)
			if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
				serveErr <- fmt.Errorf("HTTP 服务异常退出: %w", err)
				return
			}
			return
		}
		log.Printf("server listening on %s", addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			serveErr <- fmt.Errorf("监听 %s 失败（端口可能被占用）: %w", addr, err)
			return
		}
	})

	store, err := server.OpenDB(filepath.Join(dataDir, "app.db"))
	if err != nil {
		log.Fatal(err)
	}
	defer store.Close()

	// 设置持久化在应用配置目录（fnOS TRIM_PKGETC，即 @appconf）下的
	// settings.json；首次启动自动从旧库 settings 表迁移并删除旧表
	// （见 settingsfile.go）
	confDir := getenv("TRIM_PKGETC", dataDir)
	if err := os.MkdirAll(confDir, 0o755); err != nil {
		log.Fatal(err)
	}
	store.SetSettingsPath(filepath.Join(confDir, "settings.json"))

	pythonBin := getenv("MC_PYTHON", getenv("TRIM_PYTHON", "python3"))
	worker := server.NewWorker(
		getenv("MC_SOCKET", filepath.Join(dataDir, "run", "musicclassify.sock")),
		getenv("MC_WORKER_SCRIPT", filepath.Join(appDest, "app", "pyworker", "worker.py")),
		pythonBin,
		10*time.Minute,
	)
	worker.Stderr = infoLog
	if v := os.Getenv("MC_IDLE_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			worker.IdleTimeout = d
		}
	}

	// 标签校验专用 worker：独立进程，只读标签不加载模型，与扫描 worker 隔离，
	// 保证曲目页按需校验最高优先级，不被扫描任务阻塞。
	verifyWorker := server.NewWorker(
		getenv("MC_VERIFY_SOCKET", filepath.Join(dataDir, "run", "tagverify.sock")),
		getenv("MC_WORKER_SCRIPT", filepath.Join(appDest, "app", "pyworker", "worker.py")),
		pythonBin,
		2*time.Minute,
	)
	verifyWorker.Stderr = infoLog

	modelManager := server.NewModelManager(
		store,
		getenv("MC_MODELS_DIR", ""),
		filepath.Join(dataDir, "models", "v1"),
		server.ResolveModelTempDir(dataDir),
	)
	modelManager.Sources = server.DefaultModelSources()
	downloadClient := &http.Client{Timeout: 30 * time.Minute}
	// 模型文件不随包发布，未安装时拒绝创建/恢复扫描任务，避免逐条失败。
	modelReady := func() error {
		if modelManager.Status().Ready {
			return nil
		}
		return errors.New("模型文件未安装或不可用，请等待自动下载完成或在设置页上传模型分包")
	}
	scanner := &server.Scanner{
		Store:               store,
		Worker:              worker,
		ErrorLogger:         errorLogger,
		MusicDirs:           musicDirs(store, appDest, dataDir),
		FFMPEG:              getenv("MC_FFMPEG", filepath.Join(appDest, "app", "bin", "ffmpeg")),
		ModelsDir:           modelManager.ActiveDir(),
		SyncTag:             store.GetSetting("sync_genre_tag", "false") == "true",
		ConfidenceThreshold: server.ParseConfidenceThreshold(store.GetSetting("confidence_threshold", "0.5")),
		Weights:             server.LoadDimWeights(store),
		MaxDepth:            server.ParseScanMaxDepth(store.GetSetting("scan_max_depth", "6")),
	}
	scanner.SetVerifyWorker(verifyWorker)

	// 用户可见路径转换（fnOS trim.file.convertPath，失败回退原路径）
	sem := server.NewSemanticPaths()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// max_task_records 限制保留的已结束任务数量，防止任务日志无限增长
	pruneTasks := func() {
		n, err := strconv.Atoi(store.GetSetting("max_task_records", "50"))
		if err != nil || n <= 0 {
			return
		}
		if err := store.PruneTasks(n); err != nil {
			log.Printf("prune tasks: %v", err)
		}
	}
	pruneTasks()
	// 上次退出（含升级重启）时正在运行的任务在 DB 中遗留为 running，且
	// 「暂停中」等内存态已丢失；统一转为 paused 保留断点，否则这些任务
	// 会以「运行中」假象展示且永远无法被「结束」。必须在后台线程启动前完成。
	if n, err := store.RecoverInterruptedTasks(); err != nil {
		log.Printf("recover interrupted tasks: %v", err)
	} else if n > 0 {
		log.Printf("已将 %d 个上次未完成的运行中任务转为暂停状态", n)
	}
	// 上次退出时后台回写 goroutine 随进程消失，人工改判已落库但标签未写入
	// 文件的曲目在此补写；失败仅记录日志，状态点与后续扫描补写继续兜底。
	if n, err := scanner.RecoverPendingReviews(); err != nil {
		log.Printf("recover pending review writebacks: %v", err)
	} else if n > 0 {
		log.Printf("启动补写 %d 首人工改判曲目的标签", n)
	}

	wasQuiet := false
	quietWarned := false
	isQuiet := func() bool {
		quiet, err := server.IsQuietAt(time.Now(), store.GetSetting("quiet_hours", "[]"))
		if err != nil {
			// isQuiet 由任务处理（每条目）与启动检查等事件调用，配置错误只警告一次避免刷屏
			if !quietWarned {
				log.Printf("quiet_hours 配置错误: %v", err)
				quietWarned = true
			}
		} else {
			quietWarned = false
		}
		if quiet && !wasQuiet && store.GetSetting("quiet_keep_worker", "false") == "false" {
			_ = worker.Shutdown()
		}
		wasQuiet = quiet
		return quiet
	}

	var taskMu sync.Mutex
	taskCtl := struct {
		running   bool
		modelBusy bool
		creating  bool // 正在锁外遍历目录创建扫描任务（防止 /api/scan 重复入队）
		id        int64
		cancel    context.CancelFunc
		paused    bool // 已请求手动暂停，RunTask 在条目间隙检查
		stopped   bool // 已请求结束，RunTask 退出后置 stopped 状态
	}{}
	// tryStartPending 在下方赋值；任务自动启动完全事件驱动（D12 空闲零磁盘）：
	// 创建任务、任务结束、模型下载/上传完成、设置保存、应用启动（含有限次
	// 启动重试）都会调用它，静默期由一次性定时器在静默结束时唤醒。无周期轮询。
	var tryStartPending func()
	var quietTimer *time.Timer
	// launchTask 启动指定任务；调用方需持有 taskMu 并确保无任务在运行
	launchTask := func(taskID int64) {
		taskCtx, cancel := context.WithCancel(ctx)
		taskCtl.running = true
		taskCtl.id = taskID
		taskCtl.cancel = cancel
		taskCtl.paused = false
		taskCtl.stopped = false
		server.Go("launchTask", func() {
			defer cancel()
			var taskErr error
			// 无论正常返回还是 panic，都在 defer 中落终态并清理 taskCtl，
			// 避免任务以「运行中」假象卡死；defer 先于 Go 的 recover 执行
			defer func() {
				if r := recover(); r != nil {
					log.Printf("[panic] task %d: %v\n%s", taskID, r, debug.Stack())
					taskErr = errors.New("任务执行异常终止")
				}
				taskMu.Lock()
				stopped := taskCtl.stopped
				if stopped {
					if err := store.SetTaskStatus(taskID, "stopped", ""); err != nil {
						log.Printf("task %d: 置 stopped 失败: %v", taskID, err)
					}
				} else if taskErr != nil {
					log.Printf("task %d ended: %v", taskID, taskErr)
					if err := store.SetTaskStatus(taskID, "failed", ""); err != nil {
						log.Printf("task %d: 置 failed 失败: %v", taskID, err)
					}
				}
				taskCtl.running = false
				taskCtl.id = 0
				taskCtl.cancel = nil
				taskCtl.paused = false
				taskCtl.stopped = false
				taskMu.Unlock()
				pruneTasks()
				// 任务结束事件：队列中若有待跑任务（queued / 静默暂停）则顺势启动
				tryStartPending()
			}()
			taskErr = scanner.RunTask(taskCtx, taskID, isQuiet)
		})
	}
	scanner.PauseRequested = func(taskID int64) bool {
		taskMu.Lock()
		defer taskMu.Unlock()
		return taskCtl.running && taskCtl.id == taskID && taskCtl.paused
	}

	// scheduleQuietResume 把「静默结束时刻」变成一次性定时器（D12 空闲零磁盘）：
	// 静默规则已缓存在内存，结束时刻可精确推算；每次触发都重新推算（设置保存
	// 等事件也会重算），推算失败（如全天静默规则）按 10 分钟兜底重查。
	scheduleQuietResume := func() {
		taskMu.Lock()
		defer taskMu.Unlock()
		if quietTimer != nil {
			quietTimer.Stop()
			quietTimer = nil
		}
		end, ok, err := server.NextQuietEnd(time.Now(), store.GetSetting("quiet_hours", "[]"))
		if err != nil {
			log.Printf("推算静默结束时刻失败: %v", err)
		}
		delay := 10 * time.Minute
		if ok {
			delay = time.Until(end)
			if delay < time.Second {
				delay = time.Second
			}
		}
		quietTimer = time.AfterFunc(delay, tryStartPending)
	}
	tryStartPending = func() {
		if ctx.Err() != nil {
			return
		}
		taskMu.Lock()
		if taskCtl.running || taskCtl.modelBusy || taskCtl.creating {
			taskMu.Unlock()
			return
		}
		if isQuiet() {
			taskMu.Unlock()
			scheduleQuietResume()
			return
		}
		if modelReady() != nil {
			taskMu.Unlock()
			return
		}
		ids, err := store.ListAutoStartableTasks()
		if err != nil {
			taskMu.Unlock()
			log.Printf("list auto startable tasks: %v", err)
			return
		}
		for _, id := range ids {
			// 复核状态：任务可能在读取列表后被用户结束或删除；
			// 与 stop 第二分支（同样持锁检查并落终态）互斥。
			if st, err := store.TaskStatus(id); err != nil || (st != "queued" && st != "paused") {
				continue
			}
			launchTask(id)
			break
		}
		taskMu.Unlock()
	}
	// 启动即触发一次启动检查（覆盖升级重启遗留的 interrupted 任务）；模型未
	// 就绪时由下载完成/上传事件或有限次启动重试兜底，此后无任何周期检查。
	tryStartPending()
	for _, d := range []time.Duration{30 * time.Second, 3 * time.Minute} {
		time.AfterFunc(d, tryStartPending)
	}

	// 首次安装或模型缺失时自动从内置下载源获取；已安装则只核对摘要，不重复下载。
	server.Go("model-download", func() {
		if modelManager.Status().Ready {
			return
		}
		taskMu.Lock()
		if taskCtl.modelBusy {
			taskMu.Unlock()
			return
		}
		taskCtl.modelBusy = true
		taskMu.Unlock()
		defer func() {
			taskMu.Lock()
			taskCtl.modelBusy = false
			taskMu.Unlock()
		}()
		downloadCtx, downloadCancel := context.WithTimeout(ctx, 30*time.Minute)
		defer downloadCancel()
		updated, err := modelManager.Download(downloadCtx, downloadClient)
		if err != nil {
			log.Printf("模型自动下载失败: %v", err)
			return
		}
		if updated {
			scanner.ModelsDir = modelManager.ActiveDir()
			log.Printf("模型自动下载并安装完成")
			// 模型就绪事件：等待中的 queued / interrupted 任务可以启动了
			tryStartPending()
		}
	})

	// 定时扫描：按设置页保存的 scheduled_scan 自动创建扫描任务（事件驱动，D12）。
	// 下次触发时刻由 NextRun 精确推算后设一次性定时器；设置保存时通过
	// scanCfgDirty 唤醒重新推算（不补跑历史时刻）。到点若已有任务运行，每 30 秒
	// 重试直至空闲——该窗口内本就有任务在跑，不引入待机磁盘动作。
	// 同一天命中多条规则（如每月 0 与 1、每周 1 与 -6）也只创建一个任务：
	// NextRun 每次只返回一个触发时间，创建后再计算下一次。
	scanCfgDirty := make(chan struct{}, 1)
	notifyScanConfig := func() {
		select {
		case scanCfgDirty <- struct{}{}:
		default:
		}
	}
	server.Go("scheduled-scan", func() {
		for {
			// 1) 计算下次触发时刻；未启用/配置非法时等待配置事件
			spec, err := server.ParseScheduledScan(store.GetSetting("scheduled_scan", ""))
			if err != nil {
				log.Printf("scheduled scan: %v", err)
			}
			var nextRun time.Time
			if err == nil && spec.Enabled {
				if next, ok := spec.NextRun(time.Now()); ok {
					nextRun = next
				}
			}
			if nextRun.IsZero() {
				select {
				case <-ctx.Done():
					return
				case <-scanCfgDirty:
				}
				continue
			}
			// 2) 等到触发时刻或配置变化
			select {
			case <-ctx.Done():
				return
			case <-scanCfgDirty:
				continue
			case <-time.After(time.Until(nextRun)):
			}
			// 3) 到点：创建任务；任务运行中则每 30 秒重试，配置变更则放弃本次
		createLoop:
			for {
				if err := modelReady(); err != nil {
					log.Printf("scheduled scan: %v", err)
					break
				}
				taskMu.Lock()
				if taskCtl.running || taskCtl.modelBusy || taskCtl.creating {
					taskMu.Unlock()
					log.Printf("scheduled scan: 任务运行中，顺延 %s", nextRun.Format("01-02 15:04"))
					select {
					case <-ctx.Done():
						return
					case <-scanCfgDirty:
						break createLoop
					case <-time.After(30 * time.Second):
						continue
					}
				}
				// 目录遍历可能耗时较长（大曲库），放到锁外执行，避免阻塞
				// 需要 taskMu 的暂停 / 结束等接口；创建期间用 creating 标记防重入。
				taskCtl.creating = true
				taskMu.Unlock()
				syncTag := spec.SyncTag
				taskID, err := scanner.EnqueueScan(server.ScanOptions{
					Dirs: spec.Dirs, Keywords: spec.Keywords, Mode: spec.Mode, SyncTag: &syncTag,
				})
				taskMu.Lock()
				taskCtl.creating = false
				// 遍历期间可能有任务借隙启动：新任务保持 queued，
				// 由任务结束等事件触发自动启动。
				if err == nil && !taskCtl.running && !taskCtl.modelBusy {
					launchTask(taskID)
				}
				taskMu.Unlock()
				if err != nil {
					log.Printf("scheduled scan: %v", err)
				} else {
					log.Printf("scheduled scan: 已创建任务 %d", taskID)
				}
				break
			}
		}
	})

	// apiLimiter 为写操作端点提供轻量服务端频控（令牌桶）：每动作每秒补充 1 个
	// 令牌、突发容量 3，超限返回 429。单用户 NAS 应用按动作全局限流即可，
	// 作为前端按钮锁与确认弹窗之外误操作的最后防线。
	apiLimiter := newRateLimiter()
	// dbHome 为数据库休眠判定与首页快照缓存（GUI规范 §6.2 v1.99、项目计划 D12）
	dbHome := newDBHomeCache()

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	// /api/echo：worker 调试通道。默认关闭（MC_ENABLE_ECHO=1 才开放），且仅允许
	// 只读命令（ping / read_tags），read_tags 的 audio_path 必须在音乐目录白名单内；
	// write/clear/restore 等写命令只能经 /api/review 内部路径触达，防止调试通道
	// 被用来对任意路径写标签。
	mux.HandleFunc("/api/echo", func(w http.ResponseWriter, r *http.Request) {
		if getenv("MC_ENABLE_ECHO", "") != "1" {
			failJSON(w, http.StatusNotFound, "echo disabled")
			return
		}
		if !apiLimiter.allow("echo") {
			failJSON(w, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
			return
		}
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			failJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		switch cmd, _ := req["cmd"].(string); cmd {
		case "ping", "read_tags":
			if cmd == "read_tags" {
				if p, _ := req["audio_path"].(string); !audioPathAllowed(filepath.Clean(p), scanner.MusicDirs) {
					failJSON(w, http.StatusForbidden, "audio_path not allowed")
					return
				}
			}
		default:
			failJSON(w, http.StatusForbidden, "cmd not allowed")
			return
		}
		if req["req_id"] == nil {
			req["req_id"] = time.Now().Format("20060102150405.000000000")
		}
		resp, err := worker.Call(req)
		writeJSON(w, resp, err)
	})
	mux.HandleFunc("/api/tracks", func(w http.ResponseWriter, r *http.Request) {
		tracks, err := store.ListTracks()
		if err == nil {
			paths := make([]string, 0, len(tracks))
			for _, t := range tracks {
				paths = append(paths, t.FilePath)
			}
			display := sem.Display(paths)
			for i := range tracks {
				tracks[i].DisplayFilePath = display[tracks[i].FilePath]
			}
		}
		dbHome.writeCached(w, "/api/tracks", tracks, err)
	})
	// 曲目页主列表按需分页（GUI规范.md §6.3 v1.82）：只返回条件匹配后的当前页
	// 记录及对应副本，条件口径与 /api/tracks/search 一致；总数由独立接口统计。
	mux.HandleFunc("/api/tracks/page", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			failJSON(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req trackPageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			failJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		if msg := req.Valid(); msg != "" {
			failJSON(w, http.StatusBadRequest, msg)
			return
		}
		offset, limit := req.Offset, req.Limit
		if offset < 0 {
			offset = 0
		}
		if limit < 1 {
			limit = 50
		}
		if limit > 200 {
			limit = 200
		}
		matched, filesByID, err := collectPageTracks(store, req.SearchRequest)
		if err != nil {
			writeJSON(w, nil, err)
			return
		}
		if offset > len(matched) {
			offset = len(matched)
		}
		end := offset + limit
		if end > len(matched) {
			end = len(matched)
		}
		rows := matched[offset:end]
		pageFiles := make([]server.FileRecord, 0, len(rows))
		for _, t := range rows {
			pageFiles = append(pageFiles, filesByID[t.FileID]...)
		}
		if len(rows) > 0 {
			paths := make([]string, 0, len(rows))
			for i := range rows {
				paths = append(paths, rows[i].FilePath)
			}
			display := sem.Display(paths)
			for i := range rows {
				rows[i].DisplayFilePath = display[rows[i].FilePath]
			}
		}
		if len(pageFiles) > 0 {
			paths := make([]string, 0, len(pageFiles))
			for i := range pageFiles {
				paths = append(paths, pageFiles[i].Path)
			}
			display := sem.Display(paths)
			for i := range pageFiles {
				pageFiles[i].DisplayPath = display[pageFiles[i].Path]
			}
		}
		writeJSON(w, map[string]any{"tracks": rows, "files": pageFiles, "has_more": end < len(matched)}, nil)
	})
	mux.HandleFunc("/api/tracks/count", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			failJSON(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req server.SearchRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			failJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		if msg := req.Valid(); msg != "" {
			failJSON(w, http.StatusBadRequest, msg)
			return
		}
		matched, _, err := collectPageTracks(store, req)
		if err != nil {
			writeJSON(w, nil, err)
			return
		}
		writeJSON(w, map[string]any{"total": len(matched)}, nil)
	})
	// 按需校验当前页曲目的真实标签状态：仅对文件 mtime 与记录不一致的曲目读取
	// 文件标签并与数据库比对，结果落库缓存；多副本、无分类、文件未变的返回 null。
	mux.HandleFunc("/api/tracks/verify", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			failJSON(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			IDs []string `json:"ids"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			failJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		results := scanner.VerifyTagState(req.IDs)
		writeJSON(w, map[string]any{"results": results}, nil)
	})
	// 曲目结构化搜索（GUI规范.md §6.3 v1.61）：三框条件序列化为结构化 JSON，
	// 在库内最新数据上求值，返回与 /api/tracks、/api/files 同形状的匹配子集。
	// 只读接口，不参与写操作频控。
	mux.HandleFunc("/api/tracks/search", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			failJSON(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req server.SearchRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			failJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		if msg := req.Valid(); msg != "" {
			failJSON(w, http.StatusBadRequest, msg)
			return
		}
		tracks, err := store.ListTracks()
		if err != nil {
			writeJSON(w, nil, err)
			return
		}
		files, err := store.ListFiles()
		if err != nil {
			writeJSON(w, nil, err)
			return
		}
		pathsByID := make(map[string][]string, len(tracks))
		for _, f := range files {
			pathsByID[f.FileID] = append(pathsByID[f.FileID], f.Path)
		}
		matched := make([]server.Track, 0, len(tracks))
		keep := make(map[string]bool, len(tracks))
		for i := range tracks {
			t := &tracks[i]
			paths := pathsByID[t.FileID]
			if len(paths) == 0 {
				paths = []string{t.FilePath}
			}
			if req.Match(t, paths) {
				matched = append(matched, *t)
				keep[t.FileID] = true
			}
		}
		matchedFiles := make([]server.FileRecord, 0, len(files))
		for _, f := range files {
			if keep[f.FileID] {
				matchedFiles = append(matchedFiles, f)
			}
		}
		if len(matched) > 0 {
			paths := make([]string, 0, len(matched))
			for i := range matched {
				paths = append(paths, matched[i].FilePath)
			}
			display := sem.Display(paths)
			for i := range matched {
				matched[i].DisplayFilePath = display[matched[i].FilePath]
			}
		}
		if len(matchedFiles) > 0 {
			paths := make([]string, 0, len(matchedFiles))
			for _, f := range matchedFiles {
				paths = append(paths, f.Path)
			}
			display := sem.Display(paths)
			for i := range matchedFiles {
				matchedFiles[i].DisplayPath = display[matchedFiles[i].Path]
			}
		}
		writeJSON(w, map[string]any{"tracks": matched, "files": matchedFiles}, nil)
	})
	mux.HandleFunc("/api/files", func(w http.ResponseWriter, r *http.Request) {
		files, err := store.ListFiles()
		if err == nil {
			paths := make([]string, 0, len(files))
			for _, f := range files {
				paths = append(paths, f.Path)
			}
			display := sem.Display(paths)
			for i := range files {
				files[i].DisplayPath = display[files[i].Path]
			}
		}
		writeJSON(w, files, err)
	})
	// 数据治理（D14）：只列已标记的疑似失效记录，不参与分档轮询。
	mux.HandleFunc("/api/stale/files", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			failJSON(w, http.StatusMethodNotAllowed, "仅支持 GET 请求")
			return
		}
		files, err := store.ListStaleFiles()
		if err == nil {
			// 仅在列表请求时按音乐目录白名单探测残留，不做后台轮询。
			server.FillStaleResidual(files, scanner.MusicDirs)
			paths := make([]string, 0, len(files))
			for _, f := range files {
				paths = append(paths, f.Path)
			}
			display := sem.Display(paths)
			for i := range files {
				files[i].DisplayPath = display[files[i].Path]
			}
		}
		writeJSON(w, files, err)
	})
	// 保留疑似失效记录：只清标记，不触碰磁盘。
	mux.HandleFunc("/api/stale/keep", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			failJSON(w, http.StatusMethodNotAllowed, "仅支持 POST 请求")
			return
		}
		if !apiLimiter.allow("stale-keep") {
			failJSON(w, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
			return
		}
		var req struct {
			Path string `json:"path"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			failJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		path := filepath.Clean(strings.TrimSpace(req.Path))
		if !audioPathAllowed(path, scanner.MusicDirs) {
			writeJSON(w, nil, server.ErrUser(http.StatusForbidden, "路径不在音乐目录内，拒绝保留: %s", path))
			return
		}
		if err := store.KeepStaleFile(path); err != nil {
			writeJSON(w, nil, err)
			return
		}
		writeJSON(w, map[string]any{"ok": true}, nil)
	})
	// 仅移除数据库记录：不删除磁盘文件；与运行中任务互斥。
	mux.HandleFunc("/api/stale/forget", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			failJSON(w, http.StatusMethodNotAllowed, "仅支持 POST 请求")
			return
		}
		if !apiLimiter.allow("stale-forget") {
			failJSON(w, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
			return
		}
		var req struct {
			Path string `json:"path"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			failJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		path := filepath.Clean(strings.TrimSpace(req.Path))
		if !audioPathAllowed(path, scanner.MusicDirs) {
			writeJSON(w, nil, server.ErrUser(http.StatusForbidden, "路径不在音乐目录内，拒绝移除记录: %s", path))
			return
		}
		rec, err := store.GetFile(path)
		if errors.Is(err, sql.ErrNoRows) {
			failJSON(w, http.StatusNotFound, "file record not found")
			return
		}
		if err != nil {
			writeJSON(w, nil, err)
			return
		}
		taskMu.Lock()
		runningID := taskCtl.id
		running := taskCtl.running
		taskMu.Unlock()
		if running {
			pending, err := store.TaskItemPending(runningID, rec.FileID)
			if err != nil {
				writeJSON(w, nil, err)
				return
			}
			if pending {
				failJSON(w, http.StatusConflict, "该曲目正在被扫描任务处理，请等待任务完成或结束后再移除记录")
				return
			}
		}
		if err := store.ForgetStaleFile(path); err != nil {
			writeJSON(w, nil, err)
			return
		}
		writeJSON(w, map[string]any{"ok": true}, nil)
	})
	// 批量移除数据库记录：只做安全动作，不删除磁盘文件；与运行中任务互斥。
	mux.HandleFunc("/api/stale/forget-batch", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			failJSON(w, http.StatusMethodNotAllowed, "仅支持 POST 请求")
			return
		}
		if !apiLimiter.allow("stale-forget") {
			failJSON(w, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
			return
		}
		var req struct {
			Paths []string `json:"paths"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			failJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		if len(req.Paths) == 0 {
			failJSON(w, http.StatusBadRequest, "请选择要移除的记录")
			return
		}
		if len(req.Paths) > 200 {
			failJSON(w, http.StatusBadRequest, "一次最多移除 200 条记录")
			return
		}
		seen := make(map[string]bool, len(req.Paths))
		recs := make([]server.FileRecord, 0, len(req.Paths))
		for _, raw := range req.Paths {
			path := filepath.Clean(strings.TrimSpace(raw))
			if seen[path] {
				continue
			}
			seen[path] = true
			if !audioPathAllowed(path, scanner.MusicDirs) {
				writeJSON(w, nil, server.ErrUser(http.StatusForbidden, "路径不在音乐目录内，拒绝移除记录: %s", path))
				return
			}
			rec, err := store.GetFile(path)
			if errors.Is(err, sql.ErrNoRows) {
				failJSON(w, http.StatusNotFound, "记录不存在，请刷新列表后重试: "+path)
				return
			}
			if err != nil {
				writeJSON(w, nil, err)
				return
			}
			recs = append(recs, rec)
		}
		taskMu.Lock()
		runningID := taskCtl.id
		running := taskCtl.running
		taskMu.Unlock()
		if running {
			for _, rec := range recs {
				pending, err := store.TaskItemPending(runningID, rec.FileID)
				if err != nil {
					writeJSON(w, nil, err)
					return
				}
				if pending {
					failJSON(w, http.StatusConflict, "曲目正在被扫描任务处理，请等待任务完成后重试: "+rec.Path)
					return
				}
			}
		}
		for _, rec := range recs {
			if err := store.ForgetStaleFile(rec.Path); err != nil {
				writeJSON(w, nil, err)
				return
			}
		}
		writeJSON(w, map[string]any{"ok": true, "removed": len(recs)}, nil)
	})
	// 按位置清理：只清当前副本的同名歌词 / 封面、空目录与数据库记录，
	// 其它副本与曲目保留；音频重新出现时拒绝，避免误删。
	mux.HandleFunc("/api/stale/clean", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			failJSON(w, http.StatusMethodNotAllowed, "仅支持 POST 请求")
			return
		}
		if !apiLimiter.allow("stale-clean") {
			failJSON(w, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
			return
		}
		var req struct {
			Path string `json:"path"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			failJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		path := filepath.Clean(strings.TrimSpace(req.Path))
		if !audioPathAllowed(path, scanner.MusicDirs) {
			writeJSON(w, nil, server.ErrUser(http.StatusForbidden, "路径不在音乐目录内，拒绝清理: %s", path))
			return
		}
		rec, err := store.GetFile(path)
		if errors.Is(err, sql.ErrNoRows) {
			failJSON(w, http.StatusNotFound, "file record not found")
			return
		}
		if err != nil {
			writeJSON(w, nil, err)
			return
		}
		taskMu.Lock()
		runningID := taskCtl.id
		running := taskCtl.running
		taskMu.Unlock()
		if running {
			pending, err := store.TaskItemPending(runningID, rec.FileID)
			if err != nil {
				writeJSON(w, nil, err)
				return
			}
			if pending {
				failJSON(w, http.StatusConflict, "该曲目正在被扫描任务处理，请等待任务完成或结束后再清理")
				return
			}
		}
		removed, err := store.CleanStaleLocation(path, scanner.MusicDirs)
		if err != nil {
			writeJSON(w, nil, err)
			return
		}
		writeJSON(w, map[string]any{"ok": true, "removed": removed}, nil)
	})
	mux.HandleFunc("/api/tasks", func(w http.ResponseWriter, r *http.Request) {
		tasks, err := store.ListTasks()
		dbHome.writeCached(w, "/api/tasks", tasks, err)
	})
	// 按任务读取 error.log（含轮转历史）中的失败明细，供任务页点击失败数查看
	mux.HandleFunc("/api/logs", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.URL.Query().Get("task_id"), 10, 64)
		if err != nil || id <= 0 {
			failJSON(w, http.StatusBadRequest, "task_id 参数无效")
			return
		}
		task, err := store.GetTask(id)
		if err != nil {
			writeJSON(w, nil, err)
			return
		}
		limit := 500
		if v := r.URL.Query().Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				limit = n
			}
		}
		if limit > 1000 {
			limit = 1000
		}
		offset := 0
		if v := r.URL.Query().Get("offset"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				offset = n
			}
		}
		writeJSON(w, server.QueryTaskLog(errorLog.Path(), task.ID, task.StartedAt, task.FinishedAt, limit, offset), nil)
	})
	mux.HandleFunc("/api/tasks/delete", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			failJSON(w, http.StatusMethodNotAllowed, "仅支持 POST 请求")
			return
		}
		if !apiLimiter.allow("tasks-delete") {
			failJSON(w, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
			return
		}
		var req struct {
			ID int64 `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			failJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := store.DeleteTask(req.ID); err != nil {
			writeJSON(w, nil, err)
			return
		}
		writeJSON(w, map[string]any{"ok": true}, nil)
	})
	// 任务人工控制：暂停 / 启动 / 结束
	mux.HandleFunc("/api/tasks/pause", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			failJSON(w, http.StatusMethodNotAllowed, "仅支持 POST 请求")
			return
		}
		if !apiLimiter.allow("tasks-pause") {
			failJSON(w, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
			return
		}
		var req struct {
			ID int64 `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			failJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		taskMu.Lock()
		match := taskCtl.running && taskCtl.id == req.ID
		if match {
			taskCtl.paused = true
		}
		taskMu.Unlock()
		if !match {
			failJSON(w, http.StatusConflict, "任务未在运行中")
			return
		}
		writeJSON(w, map[string]any{"ok": true}, nil)
	})
	mux.HandleFunc("/api/tasks/resume", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			failJSON(w, http.StatusMethodNotAllowed, "仅支持 POST 请求")
			return
		}
		if !apiLimiter.allow("tasks-resume") {
			failJSON(w, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
			return
		}
		var req struct {
			ID int64 `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			failJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		taskMu.Lock()
		defer taskMu.Unlock()
		if taskCtl.running || taskCtl.modelBusy {
			failJSON(w, http.StatusConflict, "已有任务运行或模型处理中，请等待完成")
			return
		}
		status, err := store.TaskStatus(req.ID)
		if err != nil {
			writeJSON(w, nil, err)
			return
		}
		if status != "paused" {
			failJSON(w, http.StatusConflict, "任务未处于暂停状态")
			return
		}
		if err := modelReady(); err != nil {
			failJSON(w, http.StatusConflict, err.Error())
			return
		}
		launchTask(req.ID)
		writeJSON(w, map[string]any{"ok": true}, nil)
	})
	mux.HandleFunc("/api/tasks/stop", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			failJSON(w, http.StatusMethodNotAllowed, "仅支持 POST 请求")
			return
		}
		if !apiLimiter.allow("tasks-stop") {
			failJSON(w, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
			return
		}
		var req struct {
			ID int64 `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			failJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		taskMu.Lock()
		if taskCtl.running && taskCtl.id == req.ID {
			taskCtl.stopped = true
			taskCtl.paused = false
			cancel := taskCtl.cancel
			taskMu.Unlock()
			if cancel != nil {
				cancel()
			}
			// 立即落终态：取消后 RunTask 会放弃当前条目并退出，这里同步删除
			// task_items，前端下一次刷新即可看到 stopped，无需等待当前曲目。
			if err := store.SetTaskStatus(req.ID, "stopped", ""); err != nil {
				writeJSON(w, nil, err)
				return
			}
			writeJSON(w, map[string]any{"ok": true}, nil)
			return
		}
		taskMu.Unlock()
		// 未在运行的任务：暂停（含静默暂停 / 启动恢复的 interrupted）与排队中
		// 都可直接置为已结束。整个检查与落终态在 taskMu 内完成，与空闲恢复
		// 线程（同样持锁复核状态后再启动）互斥，避免刚结束的任务被复活。
		taskMu.Lock()
		status, err := store.TaskStatus(req.ID)
		if err != nil {
			taskMu.Unlock()
			writeJSON(w, nil, err)
			return
		}
		if status != "paused" && status != "queued" {
			taskMu.Unlock()
			failJSON(w, http.StatusConflict, "任务未在运行中或已暂停")
			return
		}
		if err := store.SetTaskStatus(req.ID, "stopped", ""); err != nil {
			taskMu.Unlock()
			writeJSON(w, nil, err)
			return
		}
		taskMu.Unlock()
		writeJSON(w, map[string]any{"ok": true}, nil)
	})
	mux.HandleFunc("/api/tasks/current", func(w http.ResponseWriter, r *http.Request) {
		task, err := store.CurrentTask()
		if errors.Is(err, sql.ErrNoRows) {
			writeJSON(w, map[string]any{}, nil)
			return
		}
		if err != nil {
			writeJSON(w, nil, err)
			return
		}
		taskMu.Lock()
		pauseRequested := taskCtl.running && taskCtl.id == task.ID && taskCtl.paused
		taskMu.Unlock()
		out := map[string]any{"task": task, "pause_requested": pauseRequested}
		// progress_cursor 指向最近完成项；处理中的曲目即下一个 pending 项
		if item, err := store.NextTaskItem(task.ID); err == nil {
			shown := sem.Display([]string{item.Path})[item.Path]
			out["current"] = map[string]any{
				"task_id": item.TaskID, "seq": item.Seq, "file_id": item.FileID,
				"path": item.Path, "status": item.Status,
				"display_path": shown,
			}
		}
		writeJSON(w, out, nil)
	})
	// resolveTrackID 支持以 md5（内容主键，前端不展示）或 file_id 定位曲目
	resolveTrackID := func(fileID, md5 string) (string, error) {
		if fileID != "" {
			return fileID, nil
		}
		if md5 != "" {
			return store.FileIDByMD5(md5)
		}
		return "", sql.ErrNoRows
	}
	mux.HandleFunc("/api/delete", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			failJSON(w, http.StatusMethodNotAllowed, "仅支持 POST 请求")
			return
		}
		if !apiLimiter.allow("delete") {
			failJSON(w, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
			return
		}
		var req struct {
			FileID string `json:"file_id"`
			MD5    string `json:"md5"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			failJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		fileID, err := resolveTrackID(req.FileID, req.MD5)
		if errors.Is(err, sql.ErrNoRows) {
			failJSON(w, http.StatusNotFound, "track not found")
			return
		}
		if err != nil {
			writeJSON(w, nil, err)
			return
		}
		// 与运行中任务互斥：该曲目仍在当前任务待处理清单中时拒绝删除，
		// 避免任务写标签与删除文件并发产生写/删竞态。
		taskMu.Lock()
		runningID := taskCtl.id
		running := taskCtl.running
		taskMu.Unlock()
		if running {
			pending, err := store.TaskItemPending(runningID, fileID)
			if err != nil {
				writeJSON(w, nil, err)
				return
			}
			if pending {
				failJSON(w, http.StatusConflict, "该曲目正在被扫描任务处理，请等待任务完成或结束后再删除")
				return
			}
		}
		paths, err := store.DeleteTrack(fileID)
		if errors.Is(err, sql.ErrNoRows) {
			failJSON(w, http.StatusNotFound, "track not found")
			return
		}
		if err != nil {
			writeJSON(w, nil, err)
			return
		}
		var removed []string
		for _, path := range paths {
			// 路径白名单复检：只允许删除音乐目录内的文件，
			// 防止数据库路径被污染后删到任意路径。
			if !audioPathAllowed(filepath.Clean(path), scanner.MusicDirs) {
				writeJSON(w, nil, server.ErrUser(http.StatusForbidden, "路径不在音乐目录内，拒绝删除: %s", path))
				return
			}
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				writeJSON(w, nil, err)
				return
			}
			removed = append(removed, path)
			// 删除同目录下同名歌词与封面图（仅限音乐目录内、精确同名普通文件）
			sidecars, err := server.DeleteSidecars(path, scanner.MusicDirs)
			if err != nil {
				writeJSON(w, nil, err)
				return
			}
			removed = append(removed, sidecars...)
			// 目录删空时一并删除（os.Remove 保证非空目录不会被删）
			if dirRemoved, err := server.RemoveDirIfEmpty(filepath.Dir(path), scanner.MusicDirs); err != nil {
				writeJSON(w, nil, err)
				return
			} else if dirRemoved {
				removed = append(removed, filepath.Dir(path))
			}
		}
		writeJSON(w, map[string]any{"ok": true, "removed": removed}, nil)
	})
	// 只读音频流（试听）：按 file_id / md5 定位曲目，返回音乐目录白名单内
	// 第一个存在的副本。http.ServeContent 支持 Range，浏览器可拖动进度条。
	// 不接受 path 参数、不暴露原始路径，防止被用作任意文件读取。
	mux.HandleFunc("/api/track/audio", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			failJSON(w, http.StatusMethodNotAllowed, "仅支持 GET 请求")
			return
		}
		fileID, err := resolveTrackID(r.URL.Query().Get("file_id"), r.URL.Query().Get("md5"))
		if errors.Is(err, sql.ErrNoRows) {
			failJSON(w, http.StatusNotFound, "track not found")
			return
		}
		if err != nil {
			writeJSON(w, nil, err)
			return
		}
		records, err := store.ListFilesByFileID(fileID)
		if err != nil {
			writeJSON(w, nil, err)
			return
		}
		roots := musicDirs(store, appDest)
		for _, rec := range records {
			path := filepath.Clean(rec.Path)
			if !audioPathAllowed(path, roots) {
				continue
			}
			fh, err := os.Open(path)
			if err != nil {
				continue
			}
			st, err := fh.Stat()
			if err != nil || st.IsDir() {
				fh.Close()
				continue
			}
			if ct := audioContentType(path); ct != "" {
				w.Header().Set("Content-Type", ct)
			}
			http.ServeContent(w, r, filepath.Base(path), st.ModTime(), fh)
			fh.Close()
			return
		}
		failJSON(w, http.StatusNotFound, "audio file not available")
	})
	// 双击曲名跳转（GUI规范 §6.3 v1.114）：按需挑出第一个真实存在的副本路径。
	// 仅接受 file_id / md5，路径来自数据库记录，不接受客户端传入 path。
	mux.HandleFunc("/api/track/jump-path", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			failJSON(w, http.StatusMethodNotAllowed, "仅支持 GET 请求")
			return
		}
		fileID, err := resolveTrackID(r.URL.Query().Get("file_id"), r.URL.Query().Get("md5"))
		if errors.Is(err, sql.ErrNoRows) {
			failJSON(w, http.StatusNotFound, "track not found")
			return
		}
		if err != nil {
			writeJSON(w, nil, err)
			return
		}
		writeJSON(w, map[string]any{"path": store.ExistingAudioPath(fileID)}, nil)
	})
	mux.HandleFunc("/api/models/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			failJSON(w, http.StatusMethodNotAllowed, "仅支持 GET 请求")
			return
		}
		writeJSON(w, modelManager.Status(), nil)
	})
	mux.HandleFunc("/api/models/upload", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			failJSON(w, http.StatusMethodNotAllowed, "仅支持 POST 请求")
			return
		}
		taskMu.Lock()
		if taskCtl.running || taskCtl.modelBusy {
			taskMu.Unlock()
			failJSON(w, http.StatusConflict, "已有任务运行或模型处理中，请等待完成")
			return
		}
		taskCtl.modelBusy = true
		taskMu.Unlock()
		defer func() {
			taskMu.Lock()
			taskCtl.modelBusy = false
			taskMu.Unlock()
		}()

		r.Body = http.MaxBytesReader(w, r.Body, server.MaxModelUploadSize)
		updated, err := modelManager.InstallParts(r, "upload")
		if err != nil {
			// 安装失败原因（分包缺失/摘要不符等）对操作者有明确意义，按用户可见错误返回
			writeJSON(w, nil, server.ErrUser(http.StatusBadRequest, "模型安装失败：%v", err))
			return
		}
		if updated {
			scanner.ModelsDir = modelManager.ActiveDir()
			// Python 会缓存已加载模型，关闭旧进程后下次识别才使用新文件。
			_ = worker.Shutdown()
			// 模型就绪事件：等待中的 queued / interrupted 任务可以启动了
			tryStartPending()
		}
		writeJSON(w, map[string]any{"updated": updated, "status": modelManager.Status()}, nil)
	})
	mux.HandleFunc("/api/models/download", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			failJSON(w, http.StatusMethodNotAllowed, "仅支持 POST 请求")
			return
		}
		taskMu.Lock()
		if taskCtl.running || taskCtl.modelBusy {
			taskMu.Unlock()
			failJSON(w, http.StatusConflict, "已有任务运行或模型处理中，请等待完成")
			return
		}
		taskCtl.modelBusy = true
		taskMu.Unlock()
		defer func() {
			taskMu.Lock()
			taskCtl.modelBusy = false
			taskMu.Unlock()
		}()

		downloadCtx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
		defer cancel()
		updated, err := modelManager.Download(downloadCtx, downloadClient)
		if err != nil {
			writeJSON(w, nil, server.ErrUser(http.StatusBadGateway, "模型下载失败：%v", err))
			return
		}
		if updated {
			scanner.ModelsDir = modelManager.ActiveDir()
			_ = worker.Shutdown()
			// 模型就绪事件：等待中的 queued / interrupted 任务可以启动了
			tryStartPending()
		}
		writeJSON(w, map[string]any{"updated": updated, "status": modelManager.Status()}, nil)
	})
	// settingKeys 允许经 /api/settings 写入的键白名单，
	// 防止任意键写入污染设置表。
	settingKeys := map[string]bool{
		"wizard_music_dir": true, "quiet_hours": true, "quiet_keep_worker": true,
		"sync_genre_tag": true, "confidence_threshold": true,
		"dim_weight_type": true, "dim_weight_instrument": true, "dim_weight_mood": true,
		"dim_weight_language": true, "dim_weight_rhythm": true,
		"worker_idle_timeout": true, "max_task_records": true, "tracks_page_size": true,
		"track_lock_timeout": true, "track_lock_scope": true, "scheduled_scan": true,
		"scan_max_depth": true,
	}
	// 重算单飞：置信度全库重算耗时较长，重复/并发提交时直接拒绝，避免重复重算。
	var recomputeBusy atomic.Bool
	mux.HandleFunc("/api/settings", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if !apiLimiter.allow("settings") {
				failJSON(w, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
				return
			}
			var values map[string]string
			if err := json.NewDecoder(r.Body).Decode(&values); err != nil {
				failJSON(w, http.StatusBadRequest, err.Error())
				return
			}
			for k := range values {
				if !settingKeys[k] {
					failJSON(w, http.StatusBadRequest, "未知的设置项: "+k)
					return
				}
			}
			for k, v := range values {
				if err := store.SetSetting(k, v); err != nil {
					writeJSON(w, nil, err)
					return
				}
			}
			thresholdChanged := false
			if raw, ok := values["confidence_threshold"]; ok {
				threshold := server.ParseConfidenceThreshold(raw)
				thresholdChanged = threshold != scanner.ConfidenceThreshold
				scanner.ConfidenceThreshold = threshold
			}
			weightsChanged := false
			for _, key := range []string{"dim_weight_type", "dim_weight_instrument", "dim_weight_mood", "dim_weight_language", "dim_weight_rhythm"} {
				if _, ok := values[key]; ok {
					weightsChanged = true
					break
				}
			}
			weights := server.LoadDimWeights(store)
			scanner.Weights = weights
			if weightsChanged || thresholdChanged {
				if !recomputeBusy.CompareAndSwap(false, true) {
					failJSON(w, http.StatusConflict, "置信度重算进行中，请稍后再试")
					return
				}
				err := store.RecomputeConfidenceAndUncertain(weights, scanner.ConfidenceThreshold)
				recomputeBusy.Store(false)
				if err != nil {
					writeJSON(w, nil, err)
					return
				}
			}
			scanner.MusicDirs = musicDirs(store, appDest, dataDir)
			scanner.SyncTag = store.GetSetting("sync_genre_tag", "false") == "true"
			scanner.MaxDepth = server.ParseScanMaxDepth(store.GetSetting("scan_max_depth", "6"))
			// 设置保存事件：静默规则可能变化，重算静默结束定时器并尝试启动待跑任务
			if _, ok := values["scheduled_scan"]; ok {
				// 定时扫描配置变更：唤醒定时线程重新推算触发时刻
				notifyScanConfig()
			}
			tryStartPending()
		}
		settings, err := store.ListSettings()
		if err == nil {
			if settings == nil {
				settings = map[string]string{}
			}
			// 附带 fnOS 注入的授权目录，供设置页直接并入音乐目录
			settings["authorized_music_dirs"] = strings.Join(authorizedDirs(appDest, dataDir), ":")
			// 音乐目录的显示路径映射（原路径→语义化路径，JSON 对象）
			dirs := strings.Split(settings["wizard_music_dir"]+":"+settings["authorized_music_dirs"], ":")
			shown := sem.Display(dirs)
			if displayJSON, jerr := json.Marshal(shown); jerr == nil {
				settings["music_dirs_display"] = string(displayJSON)
			}
		}
		writeJSON(w, settings, err)
	})
	// 设置页解锁时前端请求一次备份：md5 与最近有效备份一致则跳过，
	// 只保留两个有效备份供手动回退（见 settingsfile.go）
	mux.HandleFunc("/api/settings/backup", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			failJSON(w, http.StatusMethodNotAllowed, "仅支持 POST 请求")
			return
		}
		if !apiLimiter.allow("settings") {
			failJSON(w, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
			return
		}
		backed, err := store.BackupSettingsFile()
		writeJSON(w, map[string]any{"backed_up": backed}, err)
	})
	mux.HandleFunc("/api/scan", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			failJSON(w, http.StatusMethodNotAllowed, "仅支持 POST 请求")
			return
		}
		if !apiLimiter.allow("scan") {
			failJSON(w, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
			return
		}
		var opts server.ScanOptions
		if err := json.NewDecoder(r.Body).Decode(&opts); err != nil && err != io.EOF {
			failJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := modelReady(); err != nil {
			failJSON(w, http.StatusConflict, err.Error())
			return
		}
		// 目录遍历（EnqueueScan 内 CollectFiles）可能耗时较长，放到锁外执行，
		// 避免大曲库时阻塞需要 taskMu 的暂停 / 结束等接口；
		// 创建期间用 creating 标记防止并发 /api/scan 重复入队。
		taskMu.Lock()
		if taskCtl.running || taskCtl.modelBusy || taskCtl.creating {
			taskMu.Unlock()
			failJSON(w, http.StatusConflict, "已有任务运行、模型处理中或正在创建扫描任务，请等待完成")
			return
		}
		taskCtl.creating = true
		taskMu.Unlock()
		taskID, err := scanner.EnqueueScan(opts)
		taskMu.Lock()
		taskCtl.creating = false
		// 遍历期间可能有任务借隙启动（如定时任务）：新任务保持 queued，
		// 由任务结束等事件触发自动启动。
		if err == nil && !taskCtl.running && !taskCtl.modelBusy {
			launchTask(taskID)
		}
		taskMu.Unlock()
		if err != nil {
			writeJSON(w, nil, err)
			return
		}
		writeJSON(w, map[string]any{"task_id": taskID}, nil)
	})
	mux.HandleFunc("/api/track/genre", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			failJSON(w, http.StatusMethodNotAllowed, "仅支持 POST 请求")
			return
		}
		var req struct {
			FileID string `json:"file_id"`
			MD5    string `json:"md5"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			failJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		fileID, err := resolveTrackID(req.FileID, req.MD5)
		if errors.Is(err, sql.ErrNoRows) {
			failJSON(w, http.StatusNotFound, "track not found")
			return
		}
		if err != nil {
			writeJSON(w, nil, err)
			return
		}
		values, err := scanner.ReadOtherGenre(fileID)
		writeJSON(w, map[string]any{"other_genre": values}, err)
	})
	mux.HandleFunc("/api/review", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			failJSON(w, http.StatusMethodNotAllowed, "仅支持 POST 请求")
			return
		}
		if !apiLimiter.allow("review") {
			failJSON(w, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
			return
		}
		var req struct {
			FileID     string            `json:"file_id"`
			MD5        string            `json:"md5"`
			Labels     map[string]string `json:"labels"`
			OtherGenre []string          `json:"other_genre"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			failJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		fileID, err := resolveTrackID(req.FileID, req.MD5)
		if errors.Is(err, sql.ErrNoRows) {
			failJSON(w, http.StatusNotFound, "track not found")
			return
		}
		if err != nil {
			writeJSON(w, nil, err)
			return
		}
		if err := store.ApplyReview(fileID, req.Labels, req.OtherGenre); err != nil {
			writeJSON(w, nil, err)
			return
		}
		// 改判已落库即返回；标签回写转后台执行，避免与运行中的推理任务
		// 争抢 worker 导致保存请求长时间阻塞。回写失败仅记录日志，由
		// tagged_at / tag_verify 状态点与后续扫描补写兜底。
		scanner.WriteBackReviewedAsync(fileID, req.OtherGenre)
		writeJSON(w, map[string]any{"ok": true, "tag_pending": true}, nil)
	})
	// 初始化完成：全部 /api 路由已注册，放行就绪门（见 main 顶部「先监听、
	// 后初始化」）。Store 先于 close 执行，gated handler 收到 close 即可见。
	// 静态资源由早期 mux（earlyMux）全程服务，不再在此注册「/」。
	lateHandler.Store(dbHome.wrap(mux))
	close(ready)

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	exitCode := 0
	select {
	case <-stop:
	case err := <-serveErr:
		log.Printf("%v", err)
		exitCode = 1
	}
	cancel()
	_ = worker.Shutdown()
	_ = srv.Close()
	if exitCode != 0 {
		// os.Exit 不执行 defer，手工补齐关键清理
		_ = store.Close()
		_ = infoLog.Close()
		_ = errorLog.Close()
		os.Exit(1)
	}
}

func musicDirs(store *server.Store, appRoots ...string) []string {
	raw := os.Getenv("MC_MUSIC_DIRS")
	if raw == "" {
		raw = store.GetSetting("wizard_music_dir", "")
	}
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ":")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" && !isAppOwnPath(p, appRoots) {
			out = append(out, p)
		}
	}
	return out
}

// audioPathAllowed 报告 path 是否严格位于某个音乐根目录之内（根目录本身不算），
// 与 scanner 的扫描口径一致，防止试听接口读取音乐目录之外的文件。
func audioPathAllowed(path string, roots []string) bool {
	if !filepath.IsAbs(path) || len(roots) == 0 {
		return false
	}
	dir := filepath.Dir(path)
	for _, root := range roots {
		r := filepath.Clean(root)
		if r == dir || strings.HasPrefix(dir, r+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// audioContentType 为常见音频格式给出显式 Content-Type，避免依赖 mime 表推断；
// 返回空串时交给 http.ServeContent 自行嗅探。
func audioContentType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".flac":
		return "audio/flac"
	case ".mp3":
		return "audio/mpeg"
	case ".wav":
		return "audio/wav"
	case ".aac":
		return "audio/aac"
	case ".ogg":
		return "audio/ogg"
	case ".m4a":
		return "audio/mp4"
	case ".wma":
		return "audio/x-ms-wma"
	}
	return ""
}

// authorizedDirs 返回 fnOS 注入的应用授权目录（TRIM_DATA_ACCESSIBLE_PATHS），
// 过滤应用自身路径后随 /api/settings 下发，供设置页并入音乐目录。
func authorizedDirs(appRoots ...string) []string {
	out := []string{}
	for _, p := range strings.Split(os.Getenv("MC_MUSIC_DIRS"), ":") {
		if p = strings.TrimSpace(p); p != "" && !isAppOwnPath(p, appRoots) {
			out = append(out, p)
		}
	}
	return out
}

// isAppOwnPath 报告 p 是否为应用自身的安装/数据区域
// （appRoots 的自身、下级或上级目录，对应 config/resource 声明的应用共享目录）。
func isAppOwnPath(p string, appRoots []string) bool {
	for _, root := range appRoots {
		if root == "." || !filepath.IsAbs(root) || !filepath.IsAbs(p) {
			continue
		}
		if isWithin(p, root) || isWithin(root, p) {
			return true
		}
	}
	return false
}

func isWithin(child, parent string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// rateLimiter 按动作键维护令牌桶，实现写操作端点的服务端频控。
type rateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*rateBucket
}

type rateBucket struct {
	tokens float64
	last   time.Time
}

// allow 报告 key 本次请求是否放行：每秒补充 1 个令牌，桶容量（突发）为 3。
func (l *rateLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	b, ok := l.buckets[key]
	if !ok {
		b = &rateBucket{tokens: 3, last: now}
		l.buckets[key] = b
	}
	b.tokens = math.Min(3, b.tokens+now.Sub(b.last).Seconds())
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func newRateLimiter() *rateLimiter {
	return &rateLimiter{buckets: map[string]*rateBucket{}}
}

// writeJSON 统一 JSON 响应：成功回 value；失败时用户可见错误（server.APIError）
// 按其状态码原样返回 {"error": msg}，其余一律视为内部错误——只记日志，前端
// 收到通用提示，避免把 SQL、绝对路径等内部信息透出。
func writeJSON(w http.ResponseWriter, value any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		var ae *server.APIError
		if errors.As(err, &ae) {
			w.WriteHeader(ae.Status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": ae.Message})
			return
		}
		log.Printf("api 500: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "内部错误，请稍后重试或查看服务日志"})
		return
	}
	_ = json.NewEncoder(w).Encode(value)
}

// failJSON 输出用户可见的错误 JSON，替代 http.Error 的纯文本错误体，
// 保持全部接口错误响应格式统一。
func failJSON(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// dbHomeCache 管理数据库空闲休眠判定与首页只读数据快照。
// 连接句柄的空闲断开由连接池完成（db.go SetConnMaxIdleTime，10 分钟对齐
// Worker 空闲超时）；这里补充上层行为：距上次数据库访问超过 dbIdleAfter
// 判定为休眠，此时首页轮询的只读接口直接回内存快照，不触碰数据库、不唤醒
// 磁盘；其余 /api 请求视为用户动作，刷新计时（访问数据库即恢复连接）。
const dbIdleAfter = 10 * time.Minute

// maxSnapshotBytes 为首页快照上限：超限不缓存，休眠期首页显示 '-'，
// 避免大曲库下无上限的内存缓存。
const maxSnapshotBytes = 8 << 20

type dbHomeCache struct {
	mu        sync.Mutex
	snap      map[string][]byte // 首页只读接口 -> 最近一次成功响应的 JSON
	lastTouch atomic.Int64      // 最近一次数据库访问时间（unixNano）
}

func newDBHomeCache() *dbHomeCache {
	d := &dbHomeCache{snap: map[string][]byte{}}
	d.lastTouch.Store(time.Now().UnixNano()) // 启动即视为在线，首个请求走实时数据
	return d
}

func (d *dbHomeCache) touch() { d.lastTouch.Store(time.Now().UnixNano()) }

func (d *dbHomeCache) closed() bool {
	return time.Since(time.Unix(0, d.lastTouch.Load())) > dbIdleAfter
}

// remember 缓存首页只读接口的成功响应；超出上限不缓存，休眠期回空数据。
func (d *dbHomeCache) remember(path string, body []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(body) > maxSnapshotBytes {
		delete(d.snap, path)
		return
	}
	d.snap[path] = body
}

// writeCached 成功时把响应体快照进缓存再输出（单次 marshal）；失败路径与 writeJSON 一致。
func (d *dbHomeCache) writeCached(w http.ResponseWriter, path string, value any, err error) {
	if err == nil {
		if body, mErr := json.Marshal(value); mErr == nil {
			d.remember(path, body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
			return
		}
	}
	writeJSON(w, value, err)
}

// wrap 包装全部路由：仅 /api 参与休眠判定。休眠期间首页轮询的只读 GET 直接
// 回快照（无快照回空数据）并带 X-DB-State: closed 响应头，前端据此切换休眠
// 态；带 force=1 或其它接口照常触达数据库并刷新计时。GET /api/settings 与
// /api/models/status 只读内存 / 文件系统，不刷新计时，避免页面开着就阻止
// 数据库空闲断开。
func (d *dbHomeCache) wrap(next http.Handler) http.Handler {
	empty := map[string]string{
		"/api/tracks": "[]", "/api/files": "[]", "/api/tasks": "[]", "/api/tasks/current": "{}",
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if !strings.HasPrefix(path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}
		force := r.URL.Query().Get("force") == "1"
		if _, home := empty[path]; home && !force && d.closed() {
			d.mu.Lock()
			body, has := d.snap[path]
			d.mu.Unlock()
			if !has {
				body = []byte(empty[path])
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-DB-State", "closed")
			_, _ = w.Write(body)
			return
		}
		touch := !(r.Method == http.MethodGet && (path == "/api/settings" || path == "/api/models/status"))
		if touch {
			d.touch()
		}
		// 免计时接口不触碰数据库，如实回报当前休眠状态：页面启动先拉设置，
		// 若回 open 会覆盖休眠标记，导致首页首拉绕过快照直接唤醒数据库。
		state := "open"
		if !touch && d.closed() {
			state = "closed"
		}
		w.Header().Set("X-DB-State", state)
		next.ServeHTTP(w, r)
	})
}

// noStaleStatic 给 www 静态文件统一加 Cache-Control: no-cache（GUI规范 v1.81）：
// 可缓存但每次使用前必须向服务端重新验证，http.FileServer 自带 Last-Modified
// 条件请求，未变更返回 304、变更立即取新，避免升级后 index.html 与 css/js
// 缓存版本错位导致的样式错乱；不引入构建链、不采用手工维护的 ?v= 版本参数。
func noStaleStatic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		next.ServeHTTP(w, r)
	})
}

// trimGatewayAuth 显式拒绝未经 fnOS 统一网关的访问：网关校验 NAS 登录会话后
// 才把请求转发到 app.sock，并注入可信身份头 X-Trim-Userid / X-Trim-Username，
// 缺少这两者即视为绕过网关的裸 socket 访问，返回 403。/healthz 是进程存活
// 探针，不涉及用户数据，放行。本地调试（不走网关直连服务）设
// MC_GATEWAY_AUTH=off 关闭校验；缺省开启。
func trimGatewayAuth(next http.Handler) http.Handler {
	switch strings.ToLower(getenv("MC_GATEWAY_AUTH", "on")) {
	case "off", "0", "false", "no":
		return next
	}
	rejected := new(atomic.Bool)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" ||
			strings.TrimSpace(r.Header.Get("X-Trim-Userid")) != "" ||
			strings.TrimSpace(r.Header.Get("X-Trim-Username")) != "" {
			next.ServeHTTP(w, r)
			return
		}
		if rejected.CompareAndSwap(false, true) {
			log.Printf("拒绝未经 fnOS 网关的访问（缺少 X-Trim-* 身份头）: %s %s", r.Method, r.URL.Path)
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":"forbidden: 本应用仅允许经 fnOS 桌面网关访问"}`)
			return
		}
		http.Error(w, "403 Forbidden：本应用仅允许经 fnOS 桌面网关访问", http.StatusForbidden)
	})
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
