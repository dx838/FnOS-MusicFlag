-- 旧库补列：本应用写入的 Genre 管理值
ALTER TABLE files ADD COLUMN managed_genre TEXT NOT NULL DEFAULT '[]';
