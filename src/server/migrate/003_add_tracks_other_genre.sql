-- 旧库补列：范围外的其它 Genre 标签
ALTER TABLE tracks ADD COLUMN other_genre TEXT;
