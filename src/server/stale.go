package server

import (
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// 残留分类：none 只需清理数据库；sidecars / dir 还需清理文件。
const (
	staleResidualNone     = "none"
	staleResidualSidecars = "sidecars"
	staleResidualDir      = "dir"
)

// StaleFile 是数据治理页的一条疑似失效记录。
type StaleFile struct {
	Path         string `json:"path"`
	FileID       string `json:"file_id"`
	DisplayPath  string `json:"display_path,omitempty"`
	SeenAt       int64  `json:"seen_at"`
	StaleAt      int64  `json:"stale_at"`
	MissStreak   int    `json:"miss_streak"`
	CopyCount    int    `json:"copy_count"`
	MusicType    string `json:"music_type"`
	ManualReview int    `json:"manual_review"`
	// Residual 与 ResidualPaths 由列表请求时的显式探测填充，不落库。
	Residual      string   `json:"residual"`
	ResidualPaths []string `json:"residual_paths,omitempty"`
}

// ListTaskItemPaths 返回任务冻结快照中的全部命中路径，用于扫描完成后的差集判定。
func (s *Store) ListTaskItemPaths(taskID int64) ([]string, error) {
	rows, err := s.db.Query("SELECT path FROM task_items WHERE task_id=?", taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		out = append(out, path)
	}
	return out, rows.Err()
}

// MarkStalePaths 在显式扫描正常完成时更新疑似失效标记：
// 命中路径刷新 seen_at 并清零计数；扫描范围内未命中且 seen_at 早于本次
// 扫描开始时间的路径累加未命中次数，连续两次未命中才写 stale_at。
// 只读写数据库，不做文件 Stat，也不启动任何后台轮询。
func (s *Store) MarkStalePaths(dirs, hitPaths []string, startedAt int64) error {
	hit := make(map[string]bool, len(hitPaths))
	for _, p := range hitPaths {
		hit[filepath.Clean(p)] = true
	}
	rows, err := s.db.Query("SELECT path, COALESCE(seen_at,0), COALESCE(miss_streak,0) FROM files")
	if err != nil {
		return err
	}
	type miss struct {
		path   string
		streak int
	}
	var hits []string
	var misses []miss
	for rows.Next() {
		var path string
		var seenAt int64
		var streak int
		if err := rows.Scan(&path, &seenAt, &streak); err != nil {
			rows.Close()
			return err
		}
		inScope := false
		for _, d := range dirs {
			if pathWithin(path, filepath.Clean(d)) {
				inScope = true
				break
			}
		}
		if !inScope {
			continue
		}
		if hit[filepath.Clean(path)] {
			hits = append(hits, path)
			continue
		}
		if seenAt < startedAt {
			misses = append(misses, miss{path: path, streak: streak})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	for _, p := range hits {
		if _, err := tx.Exec("UPDATE files SET seen_at=?, miss_streak=0, stale_at=NULL WHERE path=?", now, p); err != nil {
			return err
		}
	}
	for _, m := range misses {
		streak := m.streak + 1
		if streak >= 2 {
			if _, err := tx.Exec("UPDATE files SET miss_streak=?, stale_at=? WHERE path=?", streak, now, m.path); err != nil {
				return err
			}
		} else if _, err := tx.Exec("UPDATE files SET miss_streak=? WHERE path=?", streak, m.path); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListStaleFiles 返回已标记的疑似失效记录及副本数、人工复核信息。
func (s *Store) ListStaleFiles() ([]StaleFile, error) {
	rows, err := s.db.Query(`SELECT f.path, f.file_id, COALESCE(f.seen_at,0), COALESCE(f.stale_at,0),
		COALESCE(f.miss_streak,0),
		(SELECT COUNT(*) FROM files f2 WHERE f2.file_id=f.file_id),
		COALESCE(t.music_type,''), COALESCE(t.manual_review,0)
		FROM files f LEFT JOIN tracks t ON t.file_id=f.file_id
		WHERE f.stale_at IS NOT NULL ORDER BY f.stale_at DESC, f.path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StaleFile
	for rows.Next() {
		var f StaleFile
		if err := rows.Scan(&f.Path, &f.FileID, &f.SeenAt, &f.StaleAt, &f.MissStreak, &f.CopyCount, &f.MusicType, &f.ManualReview); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// FillStaleResidual 仅在数据治理列表请求时调用，按扫描配对规则探测每条记录
// 是否仍有同名歌词 / 封面或可由本应用删除的空目录。禁止后台轮询与定时器。
func FillStaleResidual(files []StaleFile, roots []string) {
	for i := range files {
		f := &files[i]
		f.Residual = staleResidualNone
		f.ResidualPaths = nil
		path := filepath.Clean(f.Path)
		allowed := false
		for _, root := range roots {
			if pathWithin(path, filepath.Clean(root)) {
				allowed = true
				break
			}
		}
		if !allowed {
			continue
		}
		if st, err := os.Stat(path); err == nil && !st.IsDir() {
			continue // 音频实际存在，不需要清理残留
		}
		dir := filepath.Dir(path)
		stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
		entries, readErr := os.ReadDir(dir)
		var sidecars []string
		if readErr == nil {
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
				sidecars = append(sidecars, filepath.Join(dir, e.Name()))
			}
		}
		f.ResidualPaths = sidecars
		if len(sidecars) > 0 {
			f.Residual = staleResidualSidecars
			continue
		}
		if readErr == nil && len(entries) == 0 && insideMusicRoots(dir, roots) {
			f.Residual = staleResidualDir
		}
	}
}

// KeepStaleFile 清除一条疑似失效标记，计入的未命中次数一并归零。
func (s *Store) KeepStaleFile(path string) error {
	_, err := s.db.Exec("UPDATE files SET miss_streak=0, stale_at=NULL WHERE path=?", path)
	return err
}

// ForgetStaleFile 仅移除指定副本的数据库记录，不触碰磁盘文件。
// 该副本是曲目最后一个路径时，同时清理曲目、备份和任务快照关联。
func (s *Store) ForgetStaleFile(path string) error {
	var fileID string
	if err := s.db.QueryRow("SELECT file_id FROM files WHERE path=?", path).Scan(&fileID); err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM files WHERE path=?", path); err != nil {
		return err
	}
	var remaining int
	if err := tx.QueryRow("SELECT COUNT(*) FROM files WHERE file_id=?", fileID).Scan(&remaining); err != nil {
		return err
	}
	if remaining == 0 {
		for _, q := range []string{
			"DELETE FROM tracks WHERE file_id=?",
			"DELETE FROM tag_backup WHERE file_id=?",
			"DELETE FROM task_items WHERE file_id=?",
		} {
			if _, err := tx.Exec(q, fileID); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// CleanStaleLocation 只清理指定副本位置：删除同名歌词 / 封面与已清空的目录，
// 再删除该副本的 files 行；其它副本与曲目记录保持不变（最后一个副本时按
// ForgetStaleFile 口径清曲目关联）。音频若已重新出现则拒绝清理，避免误删。
func (s *Store) CleanStaleLocation(path string, roots []string) ([]string, error) {
	path = filepath.Clean(path)
	var staleAt sql.NullInt64
	if err := s.db.QueryRow("SELECT stale_at FROM files WHERE path=?", path).Scan(&staleAt); err != nil {
		return nil, err
	}
	if !staleAt.Valid {
		return nil, ErrUser(http.StatusConflict, "该路径未被标记为疑似失效，请刷新列表后重试")
	}
	if st, err := os.Stat(path); err == nil && !st.IsDir() {
		return nil, ErrUser(http.StatusConflict, "音频文件仍存在，已取消清理，请刷新列表后重试")
	}
	removed, err := DeleteSidecars(path, roots)
	if err != nil {
		return removed, err
	}
	dir := filepath.Dir(path)
	dirRemoved, err := RemoveDirIfEmpty(dir, roots)
	if err != nil {
		return removed, err
	}
	if dirRemoved {
		removed = append(removed, dir)
	}
	if err := s.ForgetStaleFile(path); err != nil {
		return removed, err
	}
	return removed, nil
}
