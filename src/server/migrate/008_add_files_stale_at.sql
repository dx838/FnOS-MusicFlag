-- 旧库补列：数据治理，连续两次未命中写入的疑似失效时间
ALTER TABLE files ADD COLUMN stale_at INTEGER;
