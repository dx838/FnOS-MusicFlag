-- 旧库补列：真实标签校验结论（synced / unsynced）
ALTER TABLE tracks ADD COLUMN tag_verify_state TEXT;
