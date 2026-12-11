package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSettingsFilePersistence(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenDB(filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// 全新库不再有 settings 表与预置默认值：缺失键返回调用方 fallback
	if got := store.GetSetting("confidence_threshold", "0.5"); got != "0.5" {
		t.Fatalf("missing key = %q, want fallback 0.5", got)
	}
	// 设置文件在首次写设置前不生成
	if _, err := os.Stat(filepath.Join(dir, settingsFileName)); !os.IsNotExist(err) {
		t.Fatalf("settings file should not exist before first write, err = %v", err)
	}

	if err := store.SetSetting("test_key", "v1"); err != nil {
		t.Fatal(err)
	}
	if got := store.GetSetting("test_key", "fallback"); got != "v1" {
		t.Fatalf("after set = %q, want v1", got)
	}
	data, err := os.ReadFile(filepath.Join(dir, settingsFileName))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"test_key": "v1"`) {
		t.Fatalf("settings file missing test_key: %s", data)
	}

	// 重新打开：设置从文件恢复，不依赖数据库
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store2, err := OpenDB(filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store2.Close()
	if got := store2.GetSetting("test_key", "fallback"); got != "v1" {
		t.Fatalf("after reopen = %q, want v1", got)
	}
	settings, err := store2.ListSettings()
	if err != nil {
		t.Fatal(err)
	}
	if settings["test_key"] != "v1" {
		t.Fatalf("ListSettings[test_key] = %q, want v1", settings["test_key"])
	}
}

func TestSettingsMigrateFromLegacyTable(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenDB(filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	// 模拟旧版数据库：settings 表存在且有数据，设置文件尚未生成
	if _, err := store.db.Exec("CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec("INSERT INTO settings(key,value) VALUES('legacy_key','legacy_value')"); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, settingsFileName)); !os.IsNotExist(err) {
		t.Fatalf("settings file should not exist before first access, err = %v", err)
	}

	store2, err := OpenDB(filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store2.Close()
	if got := store2.GetSetting("legacy_key", ""); got != "legacy_value" {
		t.Fatalf("migrated setting = %q, want legacy_value", got)
	}
	// 迁移结果落盘
	if _, err := os.Stat(filepath.Join(dir, settingsFileName)); err != nil {
		t.Fatalf("settings file not created after migration: %v", err)
	}
	// 迁移成功后旧 settings 表应被删除
	var tables int
	if err := store2.db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='settings'").Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if tables != 0 {
		t.Fatal("legacy settings table still exists after migration")
	}
}

func TestBackupSettingsRotation(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenDB(filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// 先写入一次设置，确保设置文件已生成落盘
	if err := store.SetSetting("backup_seed", "1"); err != nil {
		t.Fatal(err)
	}

	backups := func() []string {
		matches, err := filepath.Glob(filepath.Join(dir, settingsFileName+".bak.*"))
		if err != nil {
			t.Fatal(err)
		}
		return matches
	}

	// 首次备份：生成备份
	if backed, err := store.BackupSettingsFile(); err != nil || !backed {
		t.Fatalf("first backup = %v, %v; want backed", backed, err)
	}
	// 内容无变化：md5 一致跳过
	if backed, err := store.BackupSettingsFile(); err != nil || backed {
		t.Fatalf("unchanged backup = %v, %v; want skipped", backed, err)
	}
	if n := len(backups()); n != 1 {
		t.Fatalf("backup count = %d, want 1", n)
	}

	// 变更后备份，超过两份时只保留最新两个有效备份
	time.Sleep(1100 * time.Millisecond) // 备份名含秒级时间戳，间隔 1 秒确保不重名
	if err := store.SetSetting("rot_key", "v1"); err != nil {
		t.Fatal(err)
	}
	if backed, err := store.BackupSettingsFile(); err != nil || !backed {
		t.Fatalf("second backup = %v, %v; want backed", backed, err)
	}
	time.Sleep(1100 * time.Millisecond)
	if err := store.SetSetting("rot_key", "v2"); err != nil {
		t.Fatal(err)
	}
	if backed, err := store.BackupSettingsFile(); err != nil || !backed {
		t.Fatalf("third backup = %v, %v; want backed", backed, err)
	}
	remaining := backups()
	if n := len(remaining); n != settingsBackupKeep {
		t.Fatalf("backup count = %d, want %d", n, settingsBackupKeep)
	}
	// 最新备份是 v2 之前的状态（v1），次新是首次备份
	newest, err := os.ReadFile(remaining[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(newest), `"rot_key": "v1"`) {
		t.Fatalf("newest backup missing rot_key=v1: %s", newest)
	}
}
