package server

import (
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql pragma.sql migrate/*.sql
var sqlScripts embed.FS

// Track is one row of tracks. Label fields store codes, not Genre display values.
type Track struct {
	FileID       string   `json:"file_id"`
	AudioHash    string   `json:"audio_hash"`
	FilePath     string   `json:"file_path"`
	FileSize     int64    `json:"file_size"`
	Mtime        int64    `json:"mtime"`
	MD5          string   `json:"md5"`
	Duration     float64  `json:"duration"`
	MusicType    string   `json:"music_type"`
	Instrument   string   `json:"instrument"`
	Mood         string   `json:"mood"`
	Language     string   `json:"language"`
	Rhythm       string   `json:"rhythm"`
	Confidence   float64  `json:"confidence"`
	DCType       *float64 `json:"dc_type,omitempty"`
	DCInstrument *float64 `json:"dc_instrument,omitempty"`
	DCMood       *float64 `json:"dc_mood,omitempty"`
	DCRhythm     *float64 `json:"dc_rhythm,omitempty"`
	DCLanguage   *float64 `json:"dc_language,omitempty"`
	Candidates   string   `json:"candidates"`
	Uncertain    int      `json:"uncertain"`
	ManualReview int      `json:"manual_review"`
	ManualLabels string   `json:"manual_labels"`
	OtherGenre   []string `json:"other_genre"`
	TaggedAt     int64    `json:"tagged_at"`
	Source       string   `json:"source"`
	CreatedAt    int64    `json:"created_at"`
	UpdatedAt    int64    `json:"updated_at"`
	// TagVerifyMtime 为最近一次校验真实标签时文件的 mtime；TagVerifyState 为
	// 该校验结论（synced / unsynced）。由校验流程维护，不参与 UpsertTrack，
	// 避免扫描/回写时被覆盖清零。
	TagVerifyMtime int64  `json:"tag_verify_mtime"`
	TagVerifyState string `json:"tag_verify_state"`
	// DisplayFilePath 为 file_path 的用户可见显示路径（fnOS 语义化路径，
	// 由 API 层填充；转换失败时与 file_path 相同），不落库。
	DisplayFilePath string `json:"display_file_path,omitempty"`
}

const confidenceScale = 1_000_000

func scaleConfidence(value float64) int64 {
	return int64(math.Round(value * confidenceScale))
}

func scaleConfidencePtr(value *float64) *int64 {
	if value == nil {
		return nil
	}
	scaled := scaleConfidence(*value)
	return &scaled
}

func unscaleConfidence(value int64) float64 {
	return float64(value) / confidenceScale
}

func confidenceFromNull(value sql.NullInt64) *float64 {
	if !value.Valid {
		return nil
	}
	unscaled := unscaleConfidence(value.Int64)
	return &unscaled
}

// FileRecord is one scanned path in the files table.
type FileRecord struct {
	Path     string `json:"path"`
	FileID   string `json:"file_id"`
	FileSize int64  `json:"file_size"`
	Mtime    int64  `json:"mtime"`
	MD5      string `json:"md5"`
	SeenAt   int64  `json:"seen_at"`
	// DisplayPath 为 Path 的用户可见显示路径（fnOS 语义化路径，由 API 层
	// 填充；转换失败时与 Path 相同），不落库。
	DisplayPath string `json:"display_path,omitempty"`
}

// TaskRecord is one queued scan/reclassify/rewrite job.
type TaskRecord struct {
	ID             int64  `json:"id"`
	TaskType       string `json:"task_type"`
	Status         string `json:"status"`
	PauseReason    string `json:"pause_reason"`
	ProgressCursor int    `json:"progress_cursor"`
	TotalCount     int    `json:"total_count"`
	FinishedCount  int    `json:"finished_count"`
	FailedCount    int    `json:"failed_count"`
	ErrorMsg       string `json:"error_msg"`
	StartedAt      int64  `json:"started_at"`
	FinishedAt     int64  `json:"finished_at"`
	UpdatedAt      int64  `json:"updated_at"`
	Params         string `json:"params"`
}

// TaskItem is a frozen item of a task.
type TaskItem struct {
	TaskID int64
	Seq    int
	FileID string
	Path   string
	Status string
}

// Store wraps the SQLite database.
type Store struct {
	db *sql.DB

	// settingsMu 保护设置文件状态：设置持久化在设置 JSON 文件（见
	// settingsfile.go），首次访问整表载入内存，之后读写不再触碰磁盘。
	settingsMu     sync.Mutex
	settingsPath   string
	settingsData   map[string]string
	settingsLoaded bool
}

func OpenDB(path string) (*Store, error) {
	// busy_timeout 经 DSN 下发给每个连接：连接池中的连接是各自独立的，
	// PRAGMA 只在执行它的连接上生效，DSN 参数才能覆盖全部连接
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	// 空闲连接自动断开（磁盘休眠优化）：与 Worker 空闲超时对齐，无任何访问
	// 10 分钟后连接池释放 SQLite 文件句柄，下次访问自动重开连接。WAL 是库
	// 文件级持久属性、busy_timeout 走 DSN，新连接自动生效，无需重放 PRAGMA。
	// 连接池只关闭空闲连接、从不关闭使用中的连接，断开瞬间有请求也安全。
	db.SetConnMaxIdleTime(10 * time.Minute)
	// SQLite 单写者模型，单连接串行化读写，避免多连接下的锁竞争。
	db.SetMaxOpenConns(1)
	pragma, err := sqlScripts.ReadFile("pragma.sql")
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.Exec(string(pragma)); err != nil {
		_ = db.Close()
		return nil, err
	}
	s := &Store{
		db:           db,
		settingsPath: filepath.Join(filepath.Dir(path), settingsFileName),
	}
	if err := s.Migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Migrate() error {
	schema, err := sqlScripts.ReadFile("schema.sql")
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(string(schema)); err != nil {
		return err
	}
	// 迁移脚本按文件名顺序逐个执行：旧库补列；新库已由 schema.sql 创建。
	// 补列脚本先查列是否已存在，存在则跳过，避免依赖驱动错误文案判断
	entries, err := sqlScripts.ReadDir("migrate")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		stmt, err := sqlScripts.ReadFile("migrate/" + entry.Name())
		if err != nil {
			return err
		}
		if table, column, ok := alterAddColumn(string(stmt)); ok {
			exists, err := s.columnExists(table, column)
			if err != nil {
				return err
			}
			if exists {
				continue
			}
		}
		if _, err := s.db.Exec(string(stmt)); err != nil {
			return err
		}
	}
	return s.ensureAudioHashUnique()
}

// ensureAudioHashUnique 保证 tracks.audio_hash 全局唯一：历史库或外部导入可能留下
// 多个 file_id 共用同一内容摘要，先按 audio_hash 归并曲目，再建立唯一索引。
// 已是唯一索引时只读一次 sqlite_master，不做表扫描（空闲零磁盘开销）。
func (s *Store) ensureAudioHashUnique() error {
	unique, exists, err := s.audioHashIndexState()
	if err != nil {
		return err
	}
	if exists && unique {
		return nil
	}
	hashes, err := s.duplicateAudioHashes()
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, hash := range hashes {
		if err := mergeAudioHashGroup(tx, hash); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DROP INDEX IF EXISTS idx_tracks_audio_hash`); err != nil {
		return err
	}
	if _, err := tx.Exec(`CREATE UNIQUE INDEX idx_tracks_audio_hash ON tracks(audio_hash)`); err != nil {
		return err
	}
	return tx.Commit()
}

// audioHashIndexState 报告 idx_tracks_audio_hash 是否存在、是否为唯一索引。
func (s *Store) audioHashIndexState() (unique, exists bool, err error) {
	var ddl string
	err = s.db.QueryRow(`SELECT COALESCE(sql,'') FROM sqlite_master
		WHERE type='index' AND name='idx_tracks_audio_hash'`).Scan(&ddl)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return strings.Contains(strings.ToUpper(ddl), "UNIQUE"), true, nil
}

// duplicateAudioHashes 返回存在多条曲目的 audio_hash（正常情况下应为空）。
func (s *Store) duplicateAudioHashes() ([]string, error) {
	rows, err := s.db.Query(`SELECT audio_hash FROM tracks GROUP BY audio_hash HAVING COUNT(*) > 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			return nil, err
		}
		out = append(out, hash)
	}
	return out, rows.Err()
}

// mergeAudioHashGroup 把同一 audio_hash 的多条曲目归并到一条保留项：
// 人工改判优先，其次最早创建（file_id 字典序兜底，保证每次结果一致）。
// files / task_items / tag_backup 的关联改指向保留项后删除其余 tracks 行。
func mergeAudioHashGroup(tx *sql.Tx, hash string) error {
	rows, err := tx.Query(`SELECT file_id FROM tracks WHERE audio_hash=?
		ORDER BY COALESCE(manual_review,0) DESC, COALESCE(created_at,0) ASC, file_id ASC`, hash)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(ids) < 2 {
		return nil
	}
	keep := ids[0]
	for _, drop := range ids[1:] {
		if _, err := tx.Exec(`UPDATE files SET file_id=? WHERE file_id=?`, keep, drop); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE task_items SET file_id=? WHERE file_id=?`, keep, drop); err != nil {
			return err
		}
		// 同一格式的备份保留保留项自己的原值，其余格式转移到保留项。
		if _, err := tx.Exec(`INSERT OR IGNORE INTO tag_backup(file_id,format,original_genre,created_at)
			SELECT ?,format,original_genre,created_at FROM tag_backup WHERE file_id=?`, keep, drop); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM tag_backup WHERE file_id=?`, drop); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM tracks WHERE file_id=?`, drop); err != nil {
			return err
		}
	}
	return nil
}

// alterAddColumn 从迁移语句中提取 ALTER TABLE <table> ADD COLUMN <column> 的表与列名。
// 表名来自 embed 的迁移脚本而非用户输入，PRAGMA 拼接是安全的。
func alterAddColumn(stmt string) (table, column string, ok bool) {
	fields := strings.Fields(strings.ToLower(stmt))
	for i, f := range fields {
		if f == "add" && i+2 < len(fields) && fields[i+1] == "column" {
			return fields[i-1], strings.TrimSuffix(fields[i+2], ","), true
		}
	}
	return "", "", false
}

// columnExists 查询 SQLite 表中是否存在指定列。
func (s *Store) columnExists(table, column string) (bool, error) {
	rows, err := s.db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return false, err
		}
		if strings.EqualFold(name, column) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// GetSetting 读取设置。设置持久化在设置 JSON 文件中（见 settingsfile.go），
// 首次访问整表载入内存，之后读取均在内存进行，空闲期不产生磁盘 IO。
func (s *Store) GetSetting(key, fallback string) string {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	s.ensureSettingsLoaded()
	if value, ok := s.settingsData[key]; ok {
		return value
	}
	return fallback
}

func (s *Store) SetSetting(key, value string) error {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	s.ensureSettingsLoaded()
	if old, ok := s.settingsData[key]; ok && old == value {
		return nil // 值未变化不写盘
	}
	s.settingsData[key] = value
	return s.writeSettingsFile()
}

func (s *Store) ListSettings() (map[string]string, error) {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	s.ensureSettingsLoaded()
	out := make(map[string]string, len(s.settingsData))
	for k, v := range s.settingsData {
		out[k] = v
	}
	return out, nil
}

// ApplyReview stores manual corrections and updates the visible label columns.
// otherGenre 为 nil 时保持不变；非 nil 空数组表示清空全部其它标签。
func (s *Store) ApplyReview(fileID string, labels map[string]string, otherGenre []string) error {
	if labels["music_type"] == "instrumental" {
		delete(labels, "language")
	}
	raw, err := json.Marshal(labels)
	if err != nil {
		return err
	}
	otherRaw, err := json.Marshal(otherGenre)
	if err != nil {
		return err
	}
	value := func(key string) string { return labels[key] }
	_, err = s.db.Exec(`UPDATE tracks SET
		music_type = CASE WHEN ?='' THEN music_type ELSE ? END,
		instrument = CASE WHEN ?='' THEN instrument ELSE ? END,
		mood = CASE WHEN ?='' THEN mood ELSE ? END,
		language = CASE WHEN ?='instrumental' THEN '' WHEN ?='' THEN language ELSE ? END,
		rhythm = CASE WHEN ?='' THEN rhythm ELSE ? END,
		other_genre = CASE WHEN ? THEN ? ELSE other_genre END,
		dc_type=NULL,dc_instrument=NULL,dc_mood=NULL,dc_rhythm=NULL,dc_language=NULL,
		manual_review=1, manual_labels=?, updated_at=? WHERE file_id=?`,
		value("music_type"), value("music_type"),
		value("instrument"), value("instrument"),
		value("mood"), value("mood"),
		value("music_type"), value("language"), value("language"),
		value("rhythm"), value("rhythm"),
		otherGenre != nil, string(otherRaw), string(raw), time.Now().Unix(), fileID)
	return err
}

// SetOtherGenre 同步扫描或悬停读取到的其它标签，不改变曲目的分类更新时间。
func (s *Store) SetOtherGenre(fileID string, values []string) error {
	if values == nil {
		values = []string{}
	}
	raw, err := json.Marshal(values)
	if err != nil {
		return err
	}
	_, err = s.db.Exec("UPDATE tracks SET other_genre=? WHERE file_id=?", string(raw), fileID)
	return err
}

// SetTagVerify 记录某曲目在指定文件 mtime 下的真实标签校验结论（synced / unsynced）。
func (s *Store) SetTagVerify(fileID string, mtime int64, state string) error {
	_, err := s.db.Exec("UPDATE tracks SET tag_verify_mtime=?, tag_verify_state=? WHERE file_id=?",
		mtime, state, fileID)
	return err
}

func (s *Store) GetFile(path string) (FileRecord, error) {
	var f FileRecord
	err := s.db.QueryRow(`SELECT path,file_id,COALESCE(file_size,0),COALESCE(mtime,0),COALESCE(md5,''),COALESCE(seen_at,0)
		FROM files WHERE path=?`, path).
		Scan(&f.Path, &f.FileID, &f.FileSize, &f.Mtime, &f.MD5, &f.SeenAt)
	return f, err
}

func (s *Store) UpsertFile(path, fileID, md5 string, size, mtime int64) error {
	_, err := s.db.Exec(`INSERT INTO files(path,file_id,file_size,mtime,md5,seen_at) VALUES(?,?,?,?,?,?)
		ON CONFLICT(path) DO UPDATE SET file_id=excluded.file_id,file_size=excluded.file_size,
		mtime=excluded.mtime,md5=excluded.md5,seen_at=excluded.seen_at`,
		path, fileID, size, mtime, md5, time.Now().Unix())
	return err
}

// GetManagedGenre 返回指定文件上次由本应用写入的 Genre 管理值。
func (s *Store) GetManagedGenre(path string) ([]string, error) {
	var raw string
	if err := s.db.QueryRow("SELECT managed_genre FROM files WHERE path=?", path).Scan(&raw); err != nil {
		return nil, err
	}
	values := []string{}
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil, err
	}
	return values, nil
}

// SetManagedGenre 记录本次实际添加的 Genre，供下次更新或清除时精确移除。
func (s *Store) SetManagedGenre(path string, values []string) error {
	if values == nil {
		values = []string{}
	}
	raw, err := json.Marshal(values)
	if err != nil {
		return err
	}
	result, err := s.db.Exec("UPDATE files SET managed_genre=? WHERE path=?", string(raw), path)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *Store) FindTrackByAudioHash(hash string) (Track, error) {
	// 唯一索引下最多一行；ORDER BY 只作为旧库尚未完成迁移时的确定性兜底。
	return s.scanTrack(s.db.QueryRow(trackSelect+
		" WHERE audio_hash=? ORDER BY COALESCE(created_at,0) ASC, file_id ASC LIMIT 1", hash))
}

func (s *Store) FindTrackByFileID(fileID string) (Track, error) {
	return s.scanTrack(s.db.QueryRow(trackSelect+" WHERE file_id=?", fileID))
}

// SetTaggedAt 记录最近一次回写时间；调用方需保证它不早于 updated_at，
// 否则曲目列表会把刚回写的曲目误判为「有新数据未写入」。
func (s *Store) SetTaggedAt(fileID string, at int64) error {
	_, err := s.db.Exec(`UPDATE tracks SET tagged_at=? WHERE file_id=?`, at, fileID)
	return err
}

// ListPendingReviewWritebacks 返回人工改判已落库但标签尚未写入音频文件的曲目
// id（updated_at > tagged_at 或从未回写）。供启动时补写上次中断遗留的回写；
// 只取 manual_review=1，自动识别结果仍受回写开关与置信度门槛控制，不在此列。
func (s *Store) ListPendingReviewWritebacks() ([]string, error) {
	rows, err := s.db.Query(`SELECT file_id FROM tracks
		WHERE manual_review=1 AND COALESCE(tagged_at,0) < updated_at
		ORDER BY updated_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

const trackSelect = `SELECT file_id,audio_hash,file_path,COALESCE(file_size,0),COALESCE(mtime,0),COALESCE(md5,''),
	COALESCE(duration,0),COALESCE(music_type,''),COALESCE(instrument,''),COALESCE(mood,''),
	COALESCE(language,''),COALESCE(rhythm,''),COALESCE(confidence,0),
	dc_type,dc_instrument,dc_mood,dc_rhythm,dc_language,
	COALESCE(candidates,''),COALESCE(uncertain,0),COALESCE(manual_review,0),COALESCE(manual_labels,''),
	COALESCE(tagged_at,0),COALESCE(source,''),COALESCE(created_at,0),COALESCE(updated_at,0),
	other_genre,COALESCE(tag_verify_mtime,0),COALESCE(tag_verify_state,'') FROM tracks`

type rowScanner interface {
	Scan(dest ...any) error
}

func (s *Store) scanTrack(row rowScanner) (Track, error) {
	var t Track
	var confidence int64
	var dcType, dcInstrument, dcMood, dcRhythm, dcLanguage sql.NullInt64
	var other sql.NullString
	var verifyState string
	err := row.Scan(&t.FileID, &t.AudioHash, &t.FilePath, &t.FileSize, &t.Mtime, &t.MD5,
		&t.Duration, &t.MusicType, &t.Instrument, &t.Mood, &t.Language, &t.Rhythm,
		&confidence, &dcType, &dcInstrument, &dcMood, &dcRhythm, &dcLanguage,
		&t.Candidates, &t.Uncertain, &t.ManualReview, &t.ManualLabels,
		&t.TaggedAt, &t.Source, &t.CreatedAt, &t.UpdatedAt, &other,
		&t.TagVerifyMtime, &verifyState)
	if err != nil {
		return t, err
	}
	t.Confidence = unscaleConfidence(confidence)
	t.DCType = confidenceFromNull(dcType)
	t.DCInstrument = confidenceFromNull(dcInstrument)
	t.DCMood = confidenceFromNull(dcMood)
	t.DCRhythm = confidenceFromNull(dcRhythm)
	t.DCLanguage = confidenceFromNull(dcLanguage)
	t.TagVerifyState = verifyState
	if !other.Valid {
		return t, nil
	}
	t.OtherGenre = []string{}
	if err := json.Unmarshal([]byte(other.String), &t.OtherGenre); err != nil {
		return t, err
	}
	return t, nil
}

func (s *Store) UpsertTrack(t Track) error {
	if t.CreatedAt == 0 {
		t.CreatedAt = time.Now().Unix()
	}
	t.UpdatedAt = time.Now().Unix()
	var otherGenre any
	if t.OtherGenre != nil {
		raw, err := json.Marshal(t.OtherGenre)
		if err != nil {
			return err
		}
		otherGenre = string(raw)
	}
	_, err := s.db.Exec(`INSERT INTO tracks(file_id,audio_hash,file_path,file_size,mtime,md5,duration,
		music_type,instrument,mood,language,rhythm,confidence,
		dc_type,dc_instrument,dc_mood,dc_rhythm,dc_language,candidates,
		uncertain,manual_review,manual_labels,tagged_at,source,created_at,updated_at,other_genre)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(file_id) DO UPDATE SET audio_hash=excluded.audio_hash,file_path=excluded.file_path,
		file_size=excluded.file_size,mtime=excluded.mtime,md5=excluded.md5,duration=excluded.duration,
		music_type=excluded.music_type,instrument=excluded.instrument,mood=excluded.mood,
		language=excluded.language,rhythm=excluded.rhythm,confidence=excluded.confidence,
		dc_type=excluded.dc_type,dc_instrument=excluded.dc_instrument,dc_mood=excluded.dc_mood,
		dc_rhythm=excluded.dc_rhythm,dc_language=excluded.dc_language,candidates=excluded.candidates,
		uncertain=excluded.uncertain,manual_review=excluded.manual_review,
		manual_labels=excluded.manual_labels,tagged_at=excluded.tagged_at,source=excluded.source,
		updated_at=excluded.updated_at,other_genre=excluded.other_genre`,
		t.FileID, t.AudioHash, t.FilePath, t.FileSize, t.Mtime, t.MD5, t.Duration,
		t.MusicType, t.Instrument, t.Mood, t.Language, t.Rhythm, scaleConfidence(t.Confidence),
		scaleConfidencePtr(t.DCType), scaleConfidencePtr(t.DCInstrument), scaleConfidencePtr(t.DCMood),
		scaleConfidencePtr(t.DCRhythm), scaleConfidencePtr(t.DCLanguage), t.Candidates,
		t.Uncertain, t.ManualReview, t.ManualLabels,
		t.TaggedAt, t.Source, t.CreatedAt, t.UpdatedAt, otherGenre)
	return err
}

func (s *Store) ListTracks() ([]Track, error) {
	rows, err := s.db.Query(trackSelect + " ORDER BY updated_at DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Track
	for rows.Next() {
		t, err := s.scanTrack(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// SetReview stores human-corrected codes and keeps the automatic values untouched.
func (s *Store) SetReview(fileID string, labels map[string]string) error {
	raw, err := json.Marshal(labels)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE tracks SET manual_review=1, manual_labels=?, updated_at=? WHERE file_id=?`,
		string(raw), time.Now().Unix(), fileID)
	return err
}

func (s *Store) CreateTask(taskType string) (int64, error) {
	return s.CreateTaskWithParams(taskType, "")
}

func (s *Store) CreateTaskWithParams(taskType, params string) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO tasks(task_type,status,params,updated_at) VALUES(?, 'queued', ?, ?)`,
		taskType, params, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) AddTaskItem(taskID int64, seq int, fileID, path string) error {
	return s.AddTaskItems(taskID, []TaskItem{{Seq: seq, FileID: fileID, Path: path}})
}

// AddTaskItems 在单个事务中保存任务冻结快照。
func (s *Store) AddTaskItems(taskID int64, items []TaskItem) error {
	if len(items) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO task_items(task_id,seq,file_id,path,status) VALUES(?,?,?,?,'pending')`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, item := range items {
		if _, err := stmt.Exec(taskID, item.Seq, item.FileID, item.Path); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) NextTaskItem(taskID int64) (TaskItem, error) {
	var item TaskItem
	err := s.db.QueryRow(`SELECT task_id,seq,file_id,path,status FROM task_items
		WHERE task_id=? AND status='pending'
		AND seq>COALESCE((SELECT progress_cursor FROM tasks WHERE id=?),-1)
		ORDER BY seq LIMIT 1`, taskID, taskID).
		Scan(&item.TaskID, &item.Seq, &item.FileID, &item.Path, &item.Status)
	return item, err
}

// CompleteTaskItem 原子更新条目状态与任务进度。
func (s *Store) CompleteTaskItem(taskID int64, seq int, status string, addDone, addFailed int) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE task_items SET status=? WHERE task_id=? AND seq=?`, status, taskID, seq); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE tasks SET progress_cursor=?,
		finished_count=COALESCE(finished_count,0)+?, failed_count=COALESCE(failed_count,0)+?, updated_at=? WHERE id=?`,
		seq, addDone, addFailed, time.Now().Unix(), taskID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) SetTaskStatus(taskID int64, status, reason string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE tasks SET status=?, pause_reason=?, updated_at=? WHERE id=?`,
		status, reason, time.Now().Unix(), taskID); err != nil {
		return err
	}
	// 历史任务只保留汇总；未完成任务仍保留完整快照用于断点恢复。
	switch status {
	case "done", "failed", "stopped", "canceled":
		if _, err := tx.Exec(`DELETE FROM task_items WHERE task_id=?`, taskID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

const taskColumns = `id,task_type,status,COALESCE(pause_reason,''),COALESCE(progress_cursor,0),
	COALESCE(total_count,0),COALESCE(finished_count,0),COALESCE(failed_count,0),
	COALESCE(error_msg,''),COALESCE(started_at,0),COALESCE(finished_at,0),COALESCE(updated_at,0),
	COALESCE(params,'')`

func scanTask(row *sql.Row) (TaskRecord, error) {
	var t TaskRecord
	err := row.Scan(&t.ID, &t.TaskType, &t.Status, &t.PauseReason, &t.ProgressCursor,
		&t.TotalCount, &t.FinishedCount, &t.FailedCount, &t.ErrorMsg,
		&t.StartedAt, &t.FinishedAt, &t.UpdatedAt, &t.Params)
	return t, err
}

func (s *Store) ListTasks() ([]TaskRecord, error) {
	rows, err := s.db.Query("SELECT " + taskColumns + " FROM tasks ORDER BY id DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TaskRecord
	for rows.Next() {
		var t TaskRecord
		if err := rows.Scan(&t.ID, &t.TaskType, &t.Status, &t.PauseReason, &t.ProgressCursor,
			&t.TotalCount, &t.FinishedCount, &t.FailedCount, &t.ErrorMsg,
			&t.StartedAt, &t.FinishedAt, &t.UpdatedAt, &t.Params); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// CurrentTask returns the newest running or paused task, if any.
func (s *Store) CurrentTask() (TaskRecord, error) {
	return scanTask(s.db.QueryRow("SELECT " + taskColumns +
		" FROM tasks WHERE status IN ('running','paused') ORDER BY id DESC LIMIT 1"))
}

// GetTask returns a task by id.
func (s *Store) GetTask(id int64) (TaskRecord, error) {
	return scanTask(s.db.QueryRow("SELECT "+taskColumns+" FROM tasks WHERE id=?", id))
}

// DeleteTrack removes a track with all related records and returns all audio
// file paths registered for it (the same song may exist in several directories).
func (s *Store) DeleteTrack(fileID string) ([]string, error) {
	var trackPath string
	if err := s.db.QueryRow("SELECT file_path FROM tracks WHERE file_id=?", fileID).Scan(&trackPath); err != nil {
		return nil, err
	}
	paths := []string{trackPath}
	rows, err := s.db.Query("SELECT path FROM files WHERE file_id=?", fileID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return nil, err
		}
		if p != trackPath {
			paths = append(paths, p)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	for _, q := range []string{
		"DELETE FROM tracks WHERE file_id=?",
		"DELETE FROM files WHERE file_id=?",
		"DELETE FROM task_items WHERE file_id=?",
		"DELETE FROM tag_backup WHERE file_id=?",
	} {
		if _, err := tx.Exec(q, fileID); err != nil {
			_ = tx.Rollback()
			return nil, err
		}
	}
	return paths, tx.Commit()
}

// ReleaseTrackPath 在 fileID 的某个副本改归属到其它曲目后收尾：已无副本时删除
// tracks 行及标签备份；仍有副本且 tracks.file_path 正指向被移走的路径时，改指向
// 剩余副本中最近见过的一条，避免曲目当前位置落在别的内容上。
func (s *Store) ReleaseTrackPath(fileID, removedPath string) error {
	if fileID == "" {
		return nil
	}
	var current string
	err := s.db.QueryRow("SELECT file_path FROM tracks WHERE file_id=?", fileID).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // file_id 已无曲目，无需收尾
	}
	if err != nil {
		return err
	}
	var next, nextMD5 string
	var nextSize, nextMtime int64
	err = s.db.QueryRow(`SELECT path,COALESCE(file_size,0),COALESCE(mtime,0),COALESCE(md5,'')
		FROM files WHERE file_id=? ORDER BY COALESCE(seen_at,0) DESC, path ASC LIMIT 1`,
		fileID).Scan(&next, &nextSize, &nextMtime, &nextMD5)
	if errors.Is(err, sql.ErrNoRows) {
		// 最后一个副本已改归属：曲目失去全部路径，连同标签备份一起删除。
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		for _, q := range []string{
			"DELETE FROM tracks WHERE file_id=?",
			"DELETE FROM tag_backup WHERE file_id=?",
		} {
			if _, err := tx.Exec(q, fileID); err != nil {
				_ = tx.Rollback()
				return err
			}
		}
		return tx.Commit()
	}
	if err != nil {
		return err
	}
	if current != removedPath || current == next {
		return nil // 当前路径未被本次移走，或无需变更，避免无意义的写盘
	}
	_, err = s.db.Exec(`UPDATE tracks SET file_path=?,file_size=?,mtime=?,md5=? WHERE file_id=?`,
		next, nextSize, nextMtime, nextMD5, fileID)
	return err
}

// FileIDByMD5 resolves a track by its file MD5.
func (s *Store) FileIDByMD5(md5 string) (string, error) {
	var id string
	err := s.db.QueryRow("SELECT file_id FROM tracks WHERE md5=? LIMIT 1", md5).Scan(&id)
	return id, err
}

// ListFiles returns all scanned file paths with their track mapping.
func (s *Store) ListFiles() ([]FileRecord, error) {
	rows, err := s.db.Query("SELECT path,file_id,COALESCE(file_size,0),COALESCE(mtime,0),COALESCE(md5,''),COALESCE(seen_at,0) FROM files")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FileRecord
	for rows.Next() {
		var f FileRecord
		if err := rows.Scan(&f.Path, &f.FileID, &f.FileSize, &f.Mtime, &f.MD5, &f.SeenAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ListFilesByFileID 返回某曲目对应的全部文件记录（用于判断是否多副本）。
func (s *Store) ListFilesByFileID(fileID string) ([]FileRecord, error) {
	rows, err := s.db.Query("SELECT path,file_id,COALESCE(file_size,0),COALESCE(mtime,0),COALESCE(md5,''),COALESCE(seen_at,0) FROM files WHERE file_id=?", fileID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FileRecord
	for rows.Next() {
		var f FileRecord
		if err := rows.Scan(&f.Path, &f.FileID, &f.FileSize, &f.Mtime, &f.MD5, &f.SeenAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ListAutoStartableTasks 返回空闲时可自动启动的任务 id：
// 静默期自动暂停的任务、已创建但尚未启动（queued）的任务，以及应用重启
// （含升级）时被标记为 interrupted 的任务——升级前正在运行的任务在重启后
// 应从断点自动续跑。
// 手动暂停的任务不在此列，必须由用户显式恢复。
// 由事件驱动的启动检查（tryStartPending）在触发时查询，无周期轮询。
func (s *Store) ListAutoStartableTasks() ([]int64, error) {
	rows, err := s.db.Query(`SELECT id FROM tasks
		WHERE status='queued'
		   OR (status='paused' AND pause_reason='quiet')
		   OR (status='paused' AND pause_reason='interrupted')
		ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// TaskItemPending 报告指定任务是否仍有该曲目的待处理条目。
// 用于删除曲目与运行中任务的互斥：任务正在排队处理该文件时拒绝删除。
func (s *Store) TaskItemPending(taskID int64, fileID string) (bool, error) {
	var one int
	err := s.db.QueryRow(`SELECT 1 FROM task_items
		WHERE task_id=? AND file_id=? AND status='pending' LIMIT 1`,
		taskID, fileID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// RecoverInterruptedTasks 把应用退出时遗留的 running 任务转为 paused
// （pause_reason='interrupted'，保留 task_items 断点可续跑）。应用被停止 /
// 升级重启时正在运行的任务无人落终态，DB 会停留为 running；不恢复的话这些
// 任务会以「运行中」假象展示在当前任务面板，且结束接口对其返回 409 永远
// 无法结束。转为 interrupted 后由启动检查与静默结束定时器等事件触发续跑。
// 返回受影响的任务数。
func (s *Store) RecoverInterruptedTasks() (int64, error) {
	res, err := s.db.Exec(`UPDATE tasks SET status='paused', pause_reason='interrupted', updated_at=?
		WHERE status='running'`, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// TaskStatus returns the status of one task.
func (s *Store) TaskStatus(id int64) (string, error) {
	var status string
	err := s.db.QueryRow("SELECT status FROM tasks WHERE id=?", id).Scan(&status)
	return status, err
}

// DeleteTask removes one task record and its frozen items. Running or paused
// tasks must not be deleted.
func (s *Store) DeleteTask(id int64) error {
	var status string
	if err := s.db.QueryRow("SELECT status FROM tasks WHERE id=?", id).Scan(&status); err != nil {
		return err
	}
	if status == "running" || status == "paused" || status == "queued" {
		return ErrUser(http.StatusConflict, "任务正在进行中或排队中，不能删除")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	for _, q := range []string{
		"DELETE FROM tasks WHERE id=?",
		"DELETE FROM task_items WHERE task_id=?",
	} {
		if _, err := tx.Exec(q, id); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// PruneTasks keeps at most max finished (done/failed/stopped) tasks, deleting the
// oldest ones together with orphaned task_items.
func (s *Store) PruneTasks(max int) error {
	if max <= 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM tasks WHERE status IN ('done','failed','stopped') AND id NOT IN
		(SELECT id FROM tasks WHERE status IN ('done','failed','stopped') ORDER BY id DESC LIMIT ?)`, max); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.Exec("DELETE FROM task_items WHERE task_id NOT IN (SELECT id FROM tasks)"); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *Store) BackupGenre(fileID, format, originalGenre string) error {
	_, err := s.db.Exec(`INSERT INTO tag_backup(file_id,format,original_genre,created_at) VALUES(?,?,?,?)
		ON CONFLICT(file_id,format) DO UPDATE SET original_genre=excluded.original_genre,created_at=excluded.created_at`,
		fileID, format, originalGenre, time.Now().Unix())
	return err
}

func (s *Store) GetGenreBackup(fileID, format string) (string, error) {
	var raw string
	err := s.db.QueryRow(`SELECT original_genre FROM tag_backup WHERE file_id=? AND format=?`, fileID, format).Scan(&raw)
	return raw, err
}

func (s *Store) CountTracks() (int, error) {
	var n int
	err := s.db.QueryRow("SELECT COUNT(*) FROM tracks").Scan(&n)
	return n, err
}

func (s *Store) CountUncertain() (int, error) {
	var n int
	err := s.db.QueryRow("SELECT COUNT(*) FROM tracks WHERE uncertain=1 AND manual_review=0").Scan(&n)
	return n, err
}

// RecomputeUncertain 按新的置信度门槛重算未人工复核曲目的待复核状态。
// 人工改判曲目视为已确认，保持原状态不变。
func (s *Store) RecomputeUncertain(threshold float64) error {
	_, err := s.db.Exec(`UPDATE tracks
		SET uncertain=CASE WHEN COALESCE(confidence,0) < CAST(ROUND(?*?, 0) AS INTEGER) THEN 1 ELSE 0 END
		WHERE manual_review=0`, threshold, confidenceScale)
	return err
}

// RecomputeConfidenceAndUncertain 按维度权重重算未人工复核曲目的综合置信度，
// 再按门槛刷新待复核状态。没有任何有效维度置信度的曲目保留原综合置信度。
func (s *Store) RecomputeConfidenceAndUncertain(weights DimWeights, threshold float64) error {
	faultValues := fmt.Sprintf("(%d, %d, -%d)", 0, confidenceScale, confidenceScale)
	languageEffective := fmt.Sprintf(`CASE WHEN dc_language IS NULL THEN NULL
		WHEN dc_language IN %s THEN 0
		WHEN dc_language < 0 THEN %d + dc_language ELSE dc_language END`, faultValues, confidenceScale)
	_, err := s.db.Exec(`UPDATE tracks
		SET confidence=COALESCE(CAST(ROUND((
			COALESCE((CASE WHEN dc_type IN `+faultValues+` THEN 0 ELSE dc_type END)*?, 0) +
			COALESCE((CASE WHEN dc_instrument IN `+faultValues+` THEN 0 ELSE dc_instrument END)*?, 0) +
			COALESCE((CASE WHEN dc_mood IN `+faultValues+` THEN 0 ELSE dc_mood END)*?, 0) +
			COALESCE((CASE WHEN dc_rhythm IN `+faultValues+` THEN 0 ELSE dc_rhythm END)*?, 0) +
			COALESCE((`+languageEffective+`)*?, 0)
		) * 1.0 / NULLIF(
			(CASE WHEN dc_type IS NOT NULL THEN ? ELSE 0 END) +
			(CASE WHEN dc_instrument IS NOT NULL THEN ? ELSE 0 END) +
			(CASE WHEN dc_mood IS NOT NULL THEN ? ELSE 0 END) +
			(CASE WHEN dc_rhythm IS NOT NULL THEN ? ELSE 0 END) +
			(CASE WHEN dc_language IS NOT NULL THEN ? ELSE 0 END), 0), 0) AS INTEGER), confidence)
		WHERE manual_review=0`,
		weights.Type, weights.Instrument, weights.Mood, weights.Rhythm, weights.Language,
		weights.Type, weights.Instrument, weights.Mood, weights.Rhythm, weights.Language)
	if err != nil {
		return err
	}
	return s.RecomputeUncertain(threshold)
}

func (s *Store) String() string { return fmt.Sprintf("Store{%p}", s.db) }
