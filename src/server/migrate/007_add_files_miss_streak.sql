-- 旧库补列：数据治理，连续未命中次数，命中即清零
ALTER TABLE files ADD COLUMN miss_streak INTEGER NOT NULL DEFAULT 0;
