package server

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// settingsFileName 是设置 JSON 文件名；备份文件为同目录下
// settings.json.bak.<unix 秒>，仅保留最新两个有效备份。
const settingsFileName = "settings.json"

const settingsBackupKeep = 2

// SetSettingsPath 指定设置 JSON 文件路径（fnOS 下为 TRIM_PKGETC/settings.json）。
// 必须在首次读写设置前调用；未调用时默认落在数据库文件同目录。
func (s *Store) SetSettingsPath(path string) {
	s.settingsMu.Lock()
	s.settingsPath = path
	s.settingsMu.Unlock()
}

// ensureSettingsLoaded 在持有 settingsMu 时调用：首次访问把设置文件整表载入
// 内存。文件缺失时从旧版 SQLite settings 表一次性迁移；解析失败留痕并按空表
// 处理（可从同目录 settings.json.bak.* 手动回退）。
func (s *Store) ensureSettingsLoaded() {
	if s.settingsLoaded {
		return
	}
	s.settingsLoaded = true
	s.settingsData = map[string]string{}
	data, err := os.ReadFile(s.settingsPath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Printf("read settings file %s: %v", s.settingsPath, err)
		}
		s.importLegacySettings()
		return
	}
	if err := json.Unmarshal(data, &s.settingsData); err != nil {
		log.Printf("parse settings file %s: %v（可从同目录 settings.json.bak.* 手动回退）", s.settingsPath, err)
	}
}

// importLegacySettings 把旧版 SQLite settings 表内容导入设置文件。写入成功后
// 自动删除旧表（新库已不再建该表，schema.sql 不含 settings）；写入失败则保留
// 旧表，下次启动重试，保证迁移完成前配置不丢。
func (s *Store) importLegacySettings() {
	rows, err := s.db.Query("SELECT key, value FROM settings")
	if err != nil {
		return // 表不存在（全新库）等情形，忽略
	}
	defer rows.Close()
	legacy := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return
		}
		legacy[k] = v
	}
	if err := rows.Err(); err != nil || len(legacy) == 0 {
		return
	}
	s.settingsData = legacy
	if err := s.writeSettingsFile(); err != nil {
		log.Printf("migrate settings to %s: %v", s.settingsPath, err)
		return
	}
	if _, err := s.db.Exec("DROP TABLE IF EXISTS settings"); err != nil {
		log.Printf("drop legacy settings table: %v", err)
	}
	log.Printf("settings migrated to %s (%d items)", s.settingsPath, len(legacy))
}

// writeSettingsFile 在持有 settingsMu 时调用：整表原子写盘（临时文件 + rename）。
func (s *Store) writeSettingsFile() error {
	data, err := json.MarshalIndent(s.settingsData, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.settingsPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, settingsFileName+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	// CreateTemp 是 0600，rename 前放开为普通配置文件权限
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, s.settingsPath)
}

// BackupSettingsFile 尝试备份一次设置文件：与最近一个有效备份内容（md5）
// 一致则跳过；否则复制当前文件为新备份并轮换，只保留最新两个有效备份
// （更旧的及无法解析的备份文件删除）。返回是否实际生成了备份。
func (s *Store) BackupSettingsFile() (bool, error) {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	dir := filepath.Dir(s.settingsPath)
	current, err := os.ReadFile(s.settingsPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil // 尚无设置文件，无可备份
		}
		return false, err
	}
	backups, err := listSettingBackups(dir)
	if err != nil {
		return false, err
	}
	if len(backups) > 0 {
		prev, err := os.ReadFile(filepath.Join(dir, backups[0]))
		if err == nil && md5Hex(prev) == md5Hex(current) {
			return false, nil // 与最近备份一致，无需重复备份
		}
	}
	backupPath := filepath.Join(dir, fmt.Sprintf("%s.bak.%d", settingsFileName, time.Now().Unix()))
	if err := os.WriteFile(backupPath, current, 0o644); err != nil {
		return false, err
	}
	if err := pruneSettingBackups(dir); err != nil {
		return true, err
	}
	return true, nil
}

// listSettingBackups 返回设置备份文件名，按时间戳从新到旧排序。
func listSettingBackups(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	prefix := settingsFileName + ".bak."
	var names []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, prefix) || e.IsDir() {
			continue
		}
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		ti, _ := strconv.ParseInt(strings.TrimPrefix(names[i], prefix), 10, 64)
		tj, _ := strconv.ParseInt(strings.TrimPrefix(names[j], prefix), 10, 64)
		return ti > tj
	})
	return names, nil
}

// pruneSettingBackups 只保留最新两个可解析为 JSON 对象的有效备份。
func pruneSettingBackups(dir string) error {
	backups, err := listSettingBackups(dir)
	if err != nil {
		return err
	}
	kept := 0
	for _, name := range backups {
		if kept < settingsBackupKeep && isValidSettingsBackup(filepath.Join(dir, name)) {
			kept++
			continue
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func isValidSettingsBackup(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return json.Unmarshal(data, &map[string]string{}) == nil
}

func md5Hex(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}
