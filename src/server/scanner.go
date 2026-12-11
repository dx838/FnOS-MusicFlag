package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

var audioExts = map[string]bool{
	".flac": true, ".mp3": true, ".wav": true, ".aac": true,
	".ogg": true, ".wma": true, ".m4a": true,
}

// Scanner scans audio directories and fills task_items.
type Scanner struct {
	Store       *Store
	Worker      *Worker
	ErrorLogger *log.Logger
	MusicDirs   []string
	FFMPEG      string
	ModelsDir   string
	SyncTag     bool
	// MaxDepth 为扫描目录时从根目录往下允许进入的最大子目录层数（根目录本身
	// 不计入）；超出层数的子目录不再遍历，防止目录嵌套过深拖慢扫描。
	// 非法或越界时回退默认 6。
	MaxDepth int
	// ConfidenceThreshold 为分类置信度门槛：低于该值标记待复核且不回写；
	// 零值或越界时回退默认 0.5。
	ConfidenceThreshold float64
	// Weights 为综合置信度的各维度权重；非法或越界按默认 1 处理。
	Weights DimWeights
	// PauseRequested 非空时，在每个条目处理间隙询问是否请求手动暂停；
	// 返回 true 则任务置为 paused（pause_reason=manual）并停止。
	PauseRequested func(taskID int64) bool
	// verifyWorker 为标签校验专用的独立 worker（只读标签、不加载模型），
	// 与扫描 worker 隔离以保证校验最高优先级；为 nil 时不做校验。
	verifyWorker *Worker
	// verifyInFlight 去重正在异步校验的 file_id，避免重复读取文件标签。
	verifyInFlight sync.Map
	// verifyFailedAt 记录读标签失败后的冷却窗口（按 fileID 存 verifyCooldown），
	// 期间不再返回 checking，避免前端每秒重拉形成持续读盘；纯内存，不写盘。
	verifyFailedAt sync.Map
	// reviewInFlight 去重正在后台回写的 file_id，避免人工改判保存后重复写标签。
	reviewInFlight sync.Map
}

// SetVerifyWorker 注入标签校验专用 worker。
func (s *Scanner) SetVerifyWorker(w *Worker) {
	s.verifyWorker = w
}

// ScanOptions is the per-task scan configuration chosen on the tasks page.
type ScanOptions struct {
	Dirs     []string `json:"dirs"`
	Keywords []string `json:"keywords"`
	Mode     string   `json:"mode"` // incremental | full
	// SyncTag 为本次任务是否回写 Genre；nil 表示沿用全局设置（手动扫描）。
	SyncTag *bool `json:"sync_tag,omitempty"`
}

// ParseConfidenceThreshold 解析设置中的置信度门槛；非法或越界时回退默认 0.5。
// 节奏维度置信度上限为 0.90，历史设置超过 0.90 时按 0.90 处理，避免升级后拦截全部有声音乐。
func ParseConfidenceThreshold(raw string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || v < 0 || v > 1 {
		return 0.5
	}
	if v > 0.90 {
		return 0.90
	}
	return v
}

// confidenceThreshold 返回当前生效的置信度门槛，零值回退默认 0.5。
func (s *Scanner) confidenceThreshold() float64 {
	if s.ConfidenceThreshold <= 0 || s.ConfidenceThreshold > 1 {
		return 0.5
	}
	if s.ConfidenceThreshold > 0.90 {
		return 0.90
	}
	return s.ConfidenceThreshold
}

// DimWeights 为综合置信度的各维度权重，1 表示不偏向该维度。
type DimWeights struct {
	Type       int
	Instrument int
	Mood       int
	Language   int
	Rhythm     int
}

// ParseDimWeight 解析维度权重；非法或超出 1–9999 时回退 1。
func ParseDimWeight(raw string) int {
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v < 1 || v > 9999 {
		return 1
	}
	return v
}

// LoadDimWeights 从设置读取五个维度的权重。
func LoadDimWeights(s *Store) DimWeights {
	return DimWeights{
		Type:       ParseDimWeight(s.GetSetting("dim_weight_type", "1")),
		Instrument: ParseDimWeight(s.GetSetting("dim_weight_instrument", "1")),
		Mood:       ParseDimWeight(s.GetSetting("dim_weight_mood", "1")),
		Language:   ParseDimWeight(s.GetSetting("dim_weight_language", "1")),
		Rhythm:     ParseDimWeight(s.GetSetting("dim_weight_rhythm", "1")),
	}
}

// isFaultConfidence 判断维度置信度是否为故障端点值：0、100% 或 -100%。
// 模型正常输出不会恰好落在这些端点，出现即视为识别故障。
func isFaultConfidence(value float64) bool {
	const eps = 1e-9
	return math.Abs(value) < eps || math.Abs(value-1) < eps || math.Abs(value+1) < eps
}

// labelUnlessFault 在维度置信度为故障值时返回空标签，避免把不可信结果写入分类标签。
func labelUnlessFault(label string, confidences map[string]float64, key string) string {
	if value, ok := confidences[key]; ok && isFaultConfidence(value) {
		return ""
	}
	return label
}

// ScanMaxDepthDefault 为扫描最大层数的默认值。
const ScanMaxDepthDefault = 6

// ParseScanMaxDepth 解析扫描最大层数设置；非法或超出 1–20 时回退默认 6。
func ParseScanMaxDepth(raw string) int {
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v < 1 || v > 20 {
		return ScanMaxDepthDefault
	}
	return v
}

// Confidence 按有效维度计算加权平均综合置信度。
// 纯音乐语言保存为负数，计算时先换算为 1 + value；缺失维度与其权重都不参与。
// 故障值（0 / 100% / -100%）按 0 分计入，权重仍保留在分母中。
func (w DimWeights) Confidence(values map[string]float64, fallback float64) float64 {
	items := []struct {
		key    string
		weight int
	}{
		{"type", w.Type},
		{"instrument", w.Instrument},
		{"mood", w.Mood},
		{"language", w.Language},
		{"rhythm", w.Rhythm},
	}
	totalWeight := 0
	total := 0.0
	for _, item := range items {
		value, ok := values[item.key]
		if !ok || item.weight <= 0 {
			continue
		}
		totalWeight += item.weight
		if isFaultConfidence(value) {
			continue
		}
		if item.key == "language" && value < 0 {
			value = 1 + value
		}
		total += value * float64(item.weight)
	}
	if totalWeight == 0 {
		return fallback
	}
	return total / float64(totalWeight)
}

func normalizeKeywords(raw []string) []string {
	var keys []string
	seen := map[string]bool{}
	for _, item := range raw {
		for _, k := range strings.FieldsFunc(item, func(r rune) bool {
			return r == ',' || r == '，' || r == ' ' || r == '\t'
		}) {
			k = strings.ToLower(strings.TrimSpace(k))
			if k != "" && !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
	}
	return keys
}

func pathWithin(child, parent string) bool {
	if child == parent {
		return true
	}
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// resolveScanDirs keeps requested targets within the configured music dirs.
func resolveScanDirs(requested, configured []string) ([]string, error) {
	if len(configured) == 0 {
		return nil, ErrUser(http.StatusBadRequest, "尚未设置音乐目录，请先在「设置」页添加目录并保存")
	}
	if len(requested) == 0 {
		return configured, nil
	}
	var out []string
	for _, r := range requested {
		r = filepath.Clean(strings.TrimSpace(r))
		ok := false
		for _, c := range configured {
			if pathWithin(r, filepath.Clean(c)) {
				ok = true
				break
			}
		}
		if !ok {
			return nil, ErrUser(http.StatusBadRequest, "无法扫描 %s：该目录未获得访问授权或未保存为音乐目录，请在「设置」页通过「选择目录」添加并保存，必要时重启应用使授权生效", r)
		}
		out = append(out, r)
	}
	return out, nil
}

// imageExts 判定「歌曲图」：与音频同名的图片文件。
var imageExts = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".webp": true,
}

// sidecarStems 返回目录内拥有同名 lrc 或图片文件的音频文件名（不含扩展名）。
// 目录读取失败时返回错误，由调用方终止收集，避免静默绕过配对规则。
func sidecarStems(dir string) (map[string]bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	stems := make(map[string]bool)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(e.Name()))
		if ext != ".lrc" && !imageExts[ext] {
			continue
		}
		stems[strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))] = true
	}
	return stems, nil
}

// insideMusicRoots 判断目录是否严格位于某个音乐根目录之内（音乐根目录本身不算）。
func insideMusicRoots(dir string, musicRoots []string) bool {
	if dir == "." || dir == string(filepath.Separator) || len(musicRoots) == 0 {
		return false
	}
	for _, root := range musicRoots {
		if dir == filepath.Clean(root) {
			return false
		}
	}
	for _, root := range musicRoots {
		if pathWithin(dir, filepath.Clean(root)) {
			return true
		}
	}
	return false
}

// DeleteSidecars 删除音频文件同目录下与它同名的歌词和封面图，返回实际删除的路径。
// 与扫描配对规则一致：文件名主干与音频文件精确同名（区分大小写），扩展名不区分大小写。
// 只删除普通文件/符号链接；同名的目录及其它任何文件一律不动，不存在则静默跳过。
// 音频所在目录必须位于配置的音乐目录之内，否则不做任何删除。
func DeleteSidecars(audioPath string, musicRoots []string) ([]string, error) {
	dir := filepath.Clean(filepath.Dir(audioPath))
	if !insideMusicRoots(dir, musicRoots) {
		return nil, nil
	}
	stem := strings.TrimSuffix(filepath.Base(audioPath), filepath.Ext(audioPath))
	if stem == "" || stem == "." || stem == string(filepath.Separator) {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var removed []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(e.Name()))
		if ext != ".lrc" && !imageExts[ext] {
			continue
		}
		if strings.TrimSuffix(e.Name(), filepath.Ext(e.Name())) != stem {
			continue
		}
		p := filepath.Join(dir, e.Name())
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return removed, err
		}
		removed = append(removed, p)
	}
	return removed, nil
}

// RemoveDirIfEmpty 仅当目录已完全为空时删除它，返回是否删除。
// 「判定为空→删除」由 os.Remove 的文件系统语义兜底：非空目录删除必然失败，
// 即使检查与删除之间有新文件写入，也只会得到失败而不会误删。
// 目录必须严格位于某个音乐根目录之内（音乐根目录本身及外部目录一律不删）。
func RemoveDirIfEmpty(dir string, musicRoots []string) (bool, error) {
	dir = filepath.Clean(dir)
	if !insideMusicRoots(dir, musicRoots) {
		return false, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if len(entries) > 0 {
		return false, nil
	}
	if err := os.Remove(dir); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// scanWalkErr 把遍历目录时的常见文件系统错误转成用户可读提示，
// 避免 "open /vol1/xxx: permission denied" 这类英文原文直接出现在任务页。
func scanWalkErr(path string, err error) error {
	switch {
	case errors.Is(err, fs.ErrPermission):
		return ErrUser(http.StatusForbidden, "没有权限访问 %s：请检查 fnOS 是否已授权本应用访问该目录，可在「设置」页通过「选择目录」重新添加并保存，必要时重启应用使授权生效", path)
	case errors.Is(err, fs.ErrNotExist):
		return ErrUser(http.StatusBadRequest, "目录不存在或已被移除：%s，请检查「设置」页的音乐目录配置", path)
	}
	return ErrUser(http.StatusBadRequest, "无法访问 %s：%v", path, err)
}

// CollectFiles walks configured directories and returns supported audio paths.
// Only audio files paired with a same-named .lrc file or image file are collected.
// Keywords match any part of the path relative to its scanned root, so they can
// target a directory name as well as a file name (case-insensitive).
// maxDepth 限定从根目录往下允许进入的最大子目录层数（根目录不计入）；
// 超出层数的子目录整棵跳过，非法值按默认 6 处理。
func CollectFiles(dirs, keywords []string, maxDepth int) ([]string, error) {
	if maxDepth < 1 || maxDepth > 20 {
		maxDepth = ScanMaxDepthDefault
	}
	keys := normalizeKeywords(keywords)
	var out []string
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		root := filepath.Clean(dir)
		stems := map[string]bool{}
		// stemsDir 记录 stems 当前对应的目录：WalkDir 深度优先遍历会在处理
		// 本目录文件之前先下钻子目录，不能只靠访问目录时刷新配对信息，
		// 否则音频会拿错别目录的配对结果而漏扫。
		stemsDir := ""
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return scanWalkErr(path, err)
			}
			// dirDepth：目录相对根目录的层数，根目录为 0
			rel, err := filepath.Rel(root, path)
			if err != nil {
				rel = path
			}
			dirDepth := 0
			if rel != "." {
				dirDepth = strings.Count(rel, string(filepath.Separator)) + 1
			}
			if d.IsDir() {
				if dirDepth > maxDepth {
					// 子目录已超出允许层数，整棵跳过
					return fs.SkipDir
				}
				var sErr error
				stems, sErr = sidecarStems(path)
				if sErr != nil {
					return scanWalkErr(path, sErr)
				}
				stemsDir = path
				return nil
			}
			if !audioExts[strings.ToLower(filepath.Ext(path))] {
				return nil
			}
			if fileDir := filepath.Dir(path); fileDir != stemsDir {
				var sErr error
				stems, sErr = sidecarStems(fileDir)
				if sErr != nil {
					return scanWalkErr(path, sErr)
				}
				stemsDir = fileDir
			}
			if !stems[strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))] {
				return nil
			}
			if len(keys) > 0 {
				rel, err := filepath.Rel(root, path)
				if err != nil {
					rel = path
				}
				lower := strings.ToLower(rel)
				matched := false
				for _, k := range keys {
					if strings.Contains(lower, k) {
						matched = true
						break
					}
				}
				if !matched {
					return nil
				}
			}
			out = append(out, path)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// EnqueueScan creates a scan task with a frozen file snapshot and its options.
func (s *Scanner) EnqueueScan(opts ScanOptions) (int64, error) {
	dirs, err := resolveScanDirs(opts.Dirs, s.MusicDirs)
	if err != nil {
		return 0, err
	}
	keys := normalizeKeywords(opts.Keywords)
	if opts.Mode != "full" {
		opts.Mode = "incremental"
	}
	params, err := json.Marshal(ScanOptions{Dirs: dirs, Keywords: keys, Mode: opts.Mode, SyncTag: opts.SyncTag})
	if err != nil {
		return 0, err
	}
	paths, err := CollectFiles(dirs, keys, s.MaxDepth)
	if err != nil {
		return 0, err
	}
	if len(paths) == 0 {
		if len(keys) > 0 {
			return 0, ErrUser(http.StatusBadRequest, "关键字未匹配到可识别的音频文件，请调整关键字或目录")
		}
		return 0, ErrUser(http.StatusBadRequest, "目标文件夹中未找到可识别的音频文件，请检查目录配置")
	}
	taskID, err := s.Store.CreateTaskWithParams("scan", string(params))
	if err != nil {
		return 0, err
	}
	items := make([]TaskItem, 0, len(paths))
	for i, path := range paths {
		fileID := ""
		if rec, err := s.Store.GetFile(path); err == nil {
			fileID = rec.FileID
		}
		items = append(items, TaskItem{Seq: i, FileID: fileID, Path: path})
	}
	if err := s.Store.AddTaskItems(taskID, items); err != nil {
		return taskID, err
	}
	_, err = s.Store.db.Exec("UPDATE tasks SET total_count=?, started_at=? WHERE id=?", len(paths), time.Now().Unix(), taskID)
	return taskID, err
}

// RunTask processes pending items one by one. isQuiet pauses the task when true.
func (s *Scanner) RunTask(ctx context.Context, taskID int64, isQuiet func() bool) error {
	_ = s.Store.SetTaskStatus(taskID, "running", "")
	var paramsRaw string
	_ = s.Store.db.QueryRow("SELECT COALESCE(params,'') FROM tasks WHERE id=?", taskID).Scan(&paramsRaw)
	var opts ScanOptions
	_ = json.Unmarshal([]byte(paramsRaw), &opts)
	taskFailed := 0
	// 定时任务在任务参数中显式指定是否回写；手动扫描沿用全局设置
	syncTag := s.SyncTag
	if opts.SyncTag != nil {
		syncTag = *opts.SyncTag
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if s.PauseRequested != nil && s.PauseRequested(taskID) {
			return s.Store.SetTaskStatus(taskID, "paused", "manual")
		}
		if isQuiet != nil && isQuiet() {
			return s.Store.SetTaskStatus(taskID, "paused", "quiet")
		}
		item, err := s.Store.NextTaskItem(taskID)
		if errors.Is(err, sql.ErrNoRows) {
			// 数据治理：仅无关键字、无失败项且正常完成的扫描做差集标记（D14）。
			if taskFailed == 0 && len(opts.Keywords) == 0 {
				var startedAt int64
				_ = s.Store.db.QueryRow("SELECT COALESCE(started_at,0) FROM tasks WHERE id=?", taskID).Scan(&startedAt)
				if startedAt > 0 {
					paths, qErr := s.Store.ListTaskItemPaths(taskID)
					if qErr != nil {
						return qErr
					}
					if mErr := s.Store.MarkStalePaths(opts.Dirs, paths, startedAt); mErr != nil {
						return mErr
					}
				}
			}
			return s.Store.SetTaskStatus(taskID, "done", "")
		}
		if err != nil {
			return err
		}
		done, failed, err := s.processItem(ctx, item, opts.Mode, syncTag)
		// 结束时当前曲目被中断：不记账、不推进游标，也不再处理后续曲目。
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			errorLogger := s.ErrorLogger
			if errorLogger == nil {
				errorLogger = log.Default()
			}
			errorLogger.Printf("scan task %d item %d failed: path=%q error=%v", taskID, item.Seq, item.Path, err)
			failed = 1
		}
		status := map[bool]string{true: "failed", false: "done"}[failed > 0]
		if err := s.Store.CompleteTaskItem(taskID, item.Seq, status, done, failed); err != nil {
			return err
		}
		taskFailed += failed
	}
}

func (s *Scanner) processItem(ctx context.Context, item TaskItem, mode string, syncTag bool) (int, int, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	path := item.Path
	f, err := os.Open(path)
	if err != nil {
		return 0, 1, err
	}
	stat, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return 0, 1, err
	}
	md5, err := ComputeMD5(f)
	_ = f.Close()
	if err != nil {
		return 0, 1, err
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}

	// 全量重新识别忽略 MD5 缓存；人工已复核曲目仍跳过，保留人工标记
	if mode != "full" {
		if rec, err := s.Store.GetFile(path); err == nil &&
			rec.MD5 == md5 && rec.FileSize == stat.Size() && rec.Mtime == stat.ModTime().Unix() && rec.FileID != "" {
			// 文件未变不会重新识别，但仍需修正当前路径，并为「已识别、尚未回写」的曲目补写标签；
			// 人工改判过的曲目视为已确认，不再受置信度限制。
			if track, err := s.Store.FindTrackByFileID(rec.FileID); err == nil {
				if current := s.currentTrackPath(track.FileID, path); current != track.FilePath {
					track.FilePath = current
					if current == path {
						track.FileSize = stat.Size()
						track.Mtime = stat.ModTime().Unix()
						track.MD5 = md5
					}
					if err := s.Store.UpsertTrack(track); err != nil {
						log.Printf("task %d#%d refresh track path: %v", item.TaskID, item.Seq, err)
					}
				}
				if syncTag &&
					(track.TaggedAt == 0 || track.UpdatedAt > track.TaggedAt) &&
					(track.Uncertain == 0 || track.ManualReview == 1) {
					if err := s.writeBackTags(path, track, nil); err != nil {
						return 0, 1, err
					}
				}
			}
			return 1, 0, nil
		}
	}

	audioHash, err := ComputeAudioHashFromFile(s.FFMPEG, path)
	if err != nil {
		return 0, 1, err
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}

	fileID := item.FileID
	var existing Track
	hasExisting := false
	if fileID != "" {
		if track, err := s.Store.FindTrackByFileID(fileID); err == nil {
			existing = track
			hasExisting = true
		}
	}
	// 内容以 audio_hash 为准：路径内容被替换后，旧曲目的摘要与本次不一致，
	// 改按内容查归属，避免把新内容写回旧曲目而与已有曲目撞 audio_hash 唯一索引。
	if !hasExisting || existing.AudioHash != audioHash {
		track, err := s.Store.FindTrackByAudioHash(audioHash)
		switch {
		case err == nil:
			existing = track
			hasExisting = true
			fileID = track.FileID
		case !errors.Is(err, sql.ErrNoRows):
			return 0, 1, fmt.Errorf("查询 audio_hash 对应曲目失败: %w", err)
		}
	}
	if fileID == "" {
		fileID, err = NewFileID()
		if err != nil {
			return 0, 1, err
		}
	}

	// 人工改判且音频内容未变时不重新推理，保留人工标签；仅刷新元数据、路径和必要的回写。
	if hasExisting && existing.ManualReview == 1 && existing.AudioHash == audioHash {
		track := existing
		track.FilePath = s.currentTrackPath(fileID, path)
		if track.FilePath == path {
			track.FileSize = stat.Size()
			track.Mtime = stat.ModTime().Unix()
			track.MD5 = md5
		}
		if err := s.Store.UpsertTrack(track); err != nil {
			return 0, 1, err
		}
		if err := s.Store.UpsertFile(path, fileID, md5, stat.Size(), stat.ModTime().Unix()); err != nil {
			return 0, 1, err
		}
		s.releasePreviousOwner(item.FileID, fileID, path)
		if syncTag && (track.TaggedAt == 0 || track.UpdatedAt > track.TaggedAt) {
			if err := s.writeBackTags(path, track, nil); err != nil {
				return 0, 1, err
			}
		}
		return 1, 0, nil
	}

	resp, err := s.Worker.CallContext(ctx, map[string]any{
		"cmd":        "classify",
		"req_id":     fmt.Sprintf("scan-%d-%d", item.TaskID, item.Seq),
		"audio_path": path,
		"file_id":    fileID,
		"ffmpeg":     s.FFMPEG,
		"models_dir": s.ModelsDir,
	})
	if err != nil {
		return 0, 1, err
	}
	if !resp.OK {
		return 0, 1, fmt.Errorf("worker classify failed: %s", resp.Error)
	}
	if resp.FileID != "" {
		fileID = resp.FileID
	}
	if resp.AudioHash != "" {
		audioHash = resp.AudioHash
	}

	dimensionConfidence := func(key string) *float64 {
		value, ok := resp.DimensionConfidence[key]
		if !ok {
			return nil
		}
		return &value
	}
	currentPath := path
	if hasExisting && existing.AudioHash == audioHash {
		currentPath = s.currentTrackPath(fileID, path)
	}
	track := Track{
		FileID:       fileID,
		AudioHash:    audioHash,
		FilePath:     currentPath,
		FileSize:     stat.Size(),
		Mtime:        stat.ModTime().Unix(),
		MD5:          md5,
		Duration:     resp.Duration,
		MusicType:    labelUnlessFault(resp.MusicType, resp.DimensionConfidence, "type"),
		Instrument:   labelUnlessFault(resp.Instrument, resp.DimensionConfidence, "instrument"),
		Mood:         labelUnlessFault(resp.Mood, resp.DimensionConfidence, "mood"),
		Language:     labelUnlessFault(resp.Language, resp.DimensionConfidence, "language"),
		Rhythm:       labelUnlessFault(resp.Rhythm, resp.DimensionConfidence, "rhythm"),
		Confidence:   s.Weights.Confidence(resp.DimensionConfidence, resp.Confidence),
		DCType:       dimensionConfidence("type"),
		DCInstrument: dimensionConfidence("instrument"),
		DCMood:       dimensionConfidence("mood"),
		DCRhythm:     dimensionConfidence("rhythm"),
		DCLanguage:   dimensionConfidence("language"),
		Candidates:   "{}",
		Uncertain:    0,
		OtherGenre:   OtherGenreValues(resp.OriginalGenre),
		Source:       "scan",
		CreatedAt:    time.Now().Unix(),
		UpdatedAt:    time.Now().Unix(),
	}
	if hasExisting && existing.FileID == fileID {
		if currentPath != path {
			track.FileSize = existing.FileSize
			track.Mtime = existing.Mtime
			track.MD5 = existing.MD5
		}
		track.CreatedAt = existing.CreatedAt
		track.TaggedAt = existing.TaggedAt
	}
	if resp.Candidates != nil {
		if raw, err := jsonMarshal(resp.Candidates); err == nil {
			track.Candidates = raw
		}
	}
	if track.Confidence < s.confidenceThreshold() {
		track.Uncertain = 1
	}
	if err := s.Store.UpsertTrack(track); err != nil {
		return 0, 1, err
	}
	if err := s.Store.UpsertFile(path, fileID, md5, stat.Size(), stat.ModTime().Unix()); err != nil {
		return 0, 1, err
	}
	s.releasePreviousOwner(item.FileID, fileID, path)

	if syncTag && track.Uncertain == 0 {
		if err := s.writeBackTags(path, track, nil); err != nil {
			return 1, 0, err
		}
	}
	return 1, 0, nil
}

// currentTrackPath 决定命中曲目本次应使用的 tracks.file_path。
// 旧当前路径仍存在、不是目录且位于音乐目录内时视为多副本，保留旧路径；
// 否则把当前位置更新为本次扫描到的路径。仅在显式扫描的处理阶段调用。
func (s *Scanner) currentTrackPath(fileID, path string) string {
	if fileID == "" {
		return path
	}
	track, err := s.Store.FindTrackByFileID(fileID)
	if err != nil || track.FilePath == "" || track.FilePath == path {
		return path
	}
	st, err := os.Stat(track.FilePath)
	if err != nil || st.IsDir() || !s.pathAllowed(track.FilePath) {
		return path
	}
	return track.FilePath
}

// releasePreviousOwner 在本次路径改归属到另一曲目后，收尾旧曲目：无副本则删除，
// 当前位置仍指向被移走路径时改指向剩余副本（内容被替换成另一首已存在的音频时出现）。
func (s *Scanner) releasePreviousOwner(previous, current, path string) {
	if previous == "" || previous == current {
		return
	}
	if err := s.Store.ReleaseTrackPath(previous, path); err != nil {
		log.Printf("cleanup track %s after path reassigned: %v", previous, err)
	}
}

// writeBackTags 把分类结果写入音频 Genre 标签，并刷新文件缓存元数据。
// otherGenre 为 nil 时保留文件当前的其它标签；人工改判传入完整数组以执行增删。
// 写标签会改变文件字节与 mtime，若不刷新 files/tracks 缓存，下一次增量扫描
// 会误判文件已变更而反复重新识别。
func (s *Scanner) writeBackTags(path string, track Track, otherGenre []string) error {
	managedGenre, err := s.Store.GetManagedGenre(path)
	if err != nil {
		return err
	}
	resp, err := s.Worker.Call(map[string]any{
		"cmd":           "write_tags",
		"req_id":        fmt.Sprintf("tag-%s-%d", track.FileID, time.Now().UnixNano()),
		"audio_path":    path,
		"file_id":       track.FileID,
		"values":        GenreValues(track),
		"managed_genre": managedGenre,
		"managed_scope": ManagedGenreValues(),
		"other_genre":   otherGenre,
	})
	if err != nil {
		return err
	}
	if len(resp.OriginalGenre) > 0 {
		raw, _ := json.Marshal(resp.OriginalGenre)
		if err := s.Store.BackupGenre(track.FileID, fileFormat(path), string(raw)); err != nil {
			log.Printf("backup genre %s: %v", track.FileID, err)
		}
	}
	track.TaggedAt = time.Now().Unix()
	track.OtherGenre = resp.OtherGenre
	if st, err := os.Stat(path); err == nil {
		size, mtime := st.Size(), st.ModTime().Unix()
		sum := track.MD5
		if f, err := os.Open(path); err == nil {
			if md5sum, err := ComputeMD5(f); err == nil {
				sum = md5sum
			}
			_ = f.Close()
		}
		if err := s.Store.UpsertFile(path, track.FileID, sum, size, mtime); err != nil {
			log.Printf("refresh cache %s: %v", track.FileID, err)
		}
		// tracks 的预检字段始终描述 tracks.file_path；写的是另一副本时只刷新 files 行。
		if path == track.FilePath {
			track.FileSize = size
			track.Mtime = mtime
			track.MD5 = sum
		}
	}
	if err := s.Store.SetManagedGenre(path, resp.ManagedGenre); err != nil {
		return err
	}
	if err := s.Store.UpsertTrack(track); err != nil {
		return err
	}
	// UpsertTrack 会刷新 updated_at，这里以稍后的时间落 tagged_at，
	// 保证「已回写」判定（updated_at <= tagged_at）稳定成立。
	return s.Store.SetTaggedAt(track.FileID, time.Now().Unix())
}

// ReadOtherGenre 按需读取旧曲目的文件标签，避免把尚未读取的 NULL 当作空数组。
// pathAllowed 报告 path 是否位于配置的音乐目录内（与扫描口径一致）。
// 读标签 / 写标签前复检，防止数据库路径被污染后触达任意文件。
func (s *Scanner) pathAllowed(path string) bool {
	if len(s.MusicDirs) == 0 {
		return false
	}
	p := filepath.Clean(path)
	for _, root := range s.MusicDirs {
		if pathWithin(p, filepath.Clean(root)) {
			return true
		}
	}
	return false
}

func (s *Scanner) ReadOtherGenre(fileID string) ([]string, error) {
	track, err := s.Store.FindTrackByFileID(fileID)
	if err != nil {
		return nil, err
	}
	if track.FilePath == "" {
		return nil, ErrUser(http.StatusBadRequest, "曲目缺少文件路径，无法读取标签")
	}
	if !s.pathAllowed(track.FilePath) {
		return nil, ErrUser(http.StatusForbidden, "文件不在音乐目录内，拒绝读取标签: %s", track.FilePath)
	}
	resp, err := s.Worker.Call(map[string]any{
		"cmd":        "read_tags",
		"req_id":     fmt.Sprintf("read-%s-%d", fileID, time.Now().UnixNano()),
		"audio_path": track.FilePath,
	})
	if err != nil {
		return nil, err
	}
	if !resp.OK {
		return nil, fmt.Errorf("worker read_tags failed: %s", resp.Error)
	}
	values := OtherGenreValues(resp.OriginalGenre)
	if err := s.Store.SetOtherGenre(fileID, values); err != nil {
		return nil, err
	}
	return values, nil
}

// WriteBackReviewed 在人工改判保存后始终回写 Genre，不受全局开关控制。
// 人工改判是显式操作，视为已确认，忽略 uncertain 置信度限制。
func (s *Scanner) WriteBackReviewed(fileID string, otherGenre []string) error {
	track, err := s.Store.FindTrackByFileID(fileID)
	if err != nil {
		return err
	}
	if track.FilePath == "" {
		return ErrUser(http.StatusBadRequest, "曲目缺少文件路径，无法回写标签")
	}
	if !s.pathAllowed(track.FilePath) {
		return ErrUser(http.StatusForbidden, "文件不在音乐目录内，拒绝回写标签: %s", track.FilePath)
	}
	// 回写前以可写方式预检文件：提前识别文件不存在/被移动、无写权限或被占用
	// 等异常，给出明确中文提示，不必等 worker 报英文原始异常
	f, err := os.OpenFile(track.FilePath, os.O_RDWR, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ErrUser(http.StatusConflict, "文件不存在或已被移动，无法回写标签: %s", track.FilePath)
		}
		if errors.Is(err, fs.ErrPermission) {
			return ErrUser(http.StatusForbidden, "没有文件写权限，无法回写标签: %s", track.FilePath)
		}
		return ErrUser(http.StatusConflict, "文件当前不可写（可能被占用），无法回写标签: %s", track.FilePath)
	}
	_ = f.Close()
	return s.writeBackTags(track.FilePath, track, otherGenre)
}

// RecoverPendingReviews 在启动时补写上次中断遗留的人工改判回写：查询已落库
// 但尚未写入文件的改判曲目，在单个后台 goroutine 中逐条回写，避免并发争抢
// worker。与运行中扫描任务的补写共用同一 writeBackTags 通道。返回补写曲目数。
func (s *Scanner) RecoverPendingReviews() (int, error) {
	fileIDs, err := s.Store.ListPendingReviewWritebacks()
	if err != nil || len(fileIDs) == 0 {
		return 0, err
	}
	go func() {
		for _, fileID := range fileIDs {
			track, err := s.Store.FindTrackByFileID(fileID)
			if err != nil {
				continue
			}
			if _, loaded := s.reviewInFlight.LoadOrStore(fileID, struct{}{}); loaded {
				continue
			}
			if err := s.WriteBackReviewed(fileID, track.OtherGenre); err != nil {
				errorLogger := s.ErrorLogger
				if errorLogger == nil {
					errorLogger = log.Default()
				}
				errorLogger.Printf("review writeback recovery %s: %v", fileID, err)
			}
			s.reviewInFlight.Delete(fileID)
		}
	}()
	return len(fileIDs), nil
}

// WriteBackReviewedAsync 在后台执行人工改判的标签回写：接口先落库立即返回，
// 回写放入后台 goroutine，避免与运行中的推理任务争抢 worker 使保存请求长时间
// 阻塞。同一曲目在途回写自动去重；失败仅记录日志，结果由 tagged_at /
// tag_verify 状态点与后续扫描补写兜底。
func (s *Scanner) WriteBackReviewedAsync(fileID string, otherGenre []string) {
	if _, loaded := s.reviewInFlight.LoadOrStore(fileID, struct{}{}); loaded {
		return
	}
	Go("review-writeback:"+fileID, func() {
		defer s.reviewInFlight.Delete(fileID)
		if err := s.WriteBackReviewed(fileID, otherGenre); err != nil {
			errorLogger := s.ErrorLogger
			if errorLogger == nil {
				errorLogger = log.Default()
			}
			errorLogger.Printf("review tag writeback %s: %v", fileID, err)
		}
	})
}

func jsonMarshal(v any) (string, error) {
	raw, err := json.Marshal(v)
	return string(raw), err
}

func fileFormat(path string) string {
	return strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
}
