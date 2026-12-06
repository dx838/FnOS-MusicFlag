-- 旧库补列：最近一次真实标签校验的文件 mtime
ALTER TABLE tracks ADD COLUMN tag_verify_mtime INTEGER;
