-- 应用启动时由 Store.Migrate 执行；所有 CREATE 均带 IF NOT EXISTS，可重复执行。
-- 设计约束见 docs/项目计划.md §4：tracks.file_path 只存当前位置，副本路径在 files 表；
-- md5 仅用于变更预检，稳定身份是 file_id，内容相同由 audio_hash 判定。

-- tracks：每首曲目一条，分类结果、人工复核与标签回写状态都落在这里。
-- audio_hash 相同的重复文件只入一条，多个路径记入 files 表。
CREATE TABLE IF NOT EXISTS tracks (
    file_id              TEXT PRIMARY KEY, -- 稳定主键（UUID），写入 MC_FILE_ID 标签；路径变化不影响
    audio_hash           TEXT NOT NULL,    -- 解码音频帧摘要，判定内容相同；标签字节变化不影响
    file_path            TEXT NOT NULL,    -- 当前位置；多副本 / 移动历史见 files 表
    file_size            INTEGER,          -- 当前副本字节数，配合 mtime / md5 做变更预检
    mtime                INTEGER,          -- 当前副本修改时间（Unix 秒）
    md5                  TEXT,             -- 文件字节 MD5，仅作变更预检，不作身份
    duration             REAL,             -- 音频时长（秒）
    music_type           TEXT,             -- 一级分类 code：instrumental / vocal
    instrument           TEXT,             -- 乐器 code
    mood                 TEXT,             -- 情绪 code
    language             TEXT,             -- 语言 code
    rhythm               TEXT,             -- 节奏 code
    confidence           INTEGER,          -- 综合置信度，按 1e6 缩放存储；读取时还原为浮点
    dc_type              INTEGER,          -- 各维度置信度（同样按 1e6 缩放）；NULL 表示该维度推理失败
    dc_instrument        INTEGER,
    dc_mood              INTEGER,
    dc_rhythm            INTEGER,
    dc_language          INTEGER,
    candidates           TEXT,             -- Top3 候选标签 JSON 对象字符串
    uncertain            INTEGER DEFAULT 0,-- 1 表示低置信度，默认不自动回写标签
    manual_review        INTEGER DEFAULT 0,-- 1 表示人工改判过，后续扫描保留人工标记
    manual_labels        TEXT,             -- 人工改判标签 JSON 字符串
    other_genre          TEXT,             -- 管理范围外的 Genre 原值 JSON 数组字符串
    tagged_at            INTEGER,          -- 最近一次成功回写标签的时间（Unix 秒）
    source               TEXT,             -- 来源：scan / manual 等
    created_at           INTEGER,          -- 首次入库时间（Unix 秒）
    updated_at           INTEGER,          -- 最近更新时间（Unix 秒）；大于 tagged_at 表示有新结果待回写
    tag_verify_mtime     INTEGER,          -- 最近一次标签校验时文件的 mtime，避免重复校验同一状态
    tag_verify_state     TEXT              -- 标签校验结论：synced / unsynced / checking / missing
);

-- files：同一曲目可对应多个路径（多副本 / 移动历史），path 是唯一键。
-- 扫描命中按 path 插入或更新，旧 path 不会自动删除；失效判定见 stale.go 的 MarkStalePaths。
CREATE TABLE IF NOT EXISTS files (
    path      TEXT PRIMARY KEY, -- 实际文件路径，扫描时的唯一键
    file_id   TEXT NOT NULL REFERENCES tracks(file_id), -- 所属曲目，指向 tracks.file_id
    file_size INTEGER, -- 最近一次扫描 / 回写时的字节数
    mtime     INTEGER, -- 最近一次扫描 / 回写时的修改时间（Unix 秒）
    md5       TEXT,    -- 最近一次扫描 / 回写时的文件字节 MD5，仅作变更预检
    seen_at      INTEGER, -- 最近一次出现在扫描命中集中的时间（Unix 秒）
    managed_genre TEXT NOT NULL DEFAULT '[]', -- 本应用上次写入该路径的 Genre 管理值 JSON
    miss_streak  INTEGER NOT NULL DEFAULT 0, -- 连续未命中次数；达 2 次才写 stale_at
    stale_at     INTEGER -- 疑似失效时间（Unix 秒），NULL 表示未失效
);

-- tasks：一次扫描任务一条；task_items 是启动时冻结的文件快照，游标只指向 task_items.seq。
-- status 取值：queued / running / paused / done / failed / stopped；
-- pause_reason 取值：manual / quiet / interrupted（仅 status=paused 时有意义）。
CREATE TABLE IF NOT EXISTS tasks (
    id              INTEGER PRIMARY KEY AUTOINCREMENT, -- 任务 ID
    task_type       TEXT, -- 任务类型，目前为 scan
    status          TEXT, -- 任务状态，见上方取值说明
    pause_reason    TEXT, -- 暂停原因，见上方取值说明
    progress_cursor INTEGER, -- 最近完成的 task_items.seq，断点续跑依据
    total_count     INTEGER, -- 快照条目总数
    finished_count  INTEGER, -- 处理成功的条目数
    failed_count    INTEGER, -- 处理失败的条目数
    error_msg       TEXT, -- 任务级错误说明
    started_at      INTEGER, -- 开始时间（Unix 秒）
    finished_at     INTEGER, -- 结束时间（Unix 秒）
    updated_at      INTEGER, -- 状态最近更新时间（Unix 秒）
    log             TEXT, -- 任务日志文本
    params          TEXT -- 任务参数 JSON（目录、关键字、模式、是否回写等）
);

-- task_items：任务入队时一次性写入的音频路径快照；终态任务会清理明细，只保留汇总。
CREATE TABLE IF NOT EXISTS task_items (
    task_id INTEGER NOT NULL REFERENCES tasks(id), -- 所属任务
    seq     INTEGER NOT NULL, -- 任务内序号，progress_cursor 指向它
    file_id TEXT NOT NULL, -- 入队时已匹配的 file_id；新路径为空串，处理时再解析
    path    TEXT NOT NULL, -- 冻结的音频路径
    status  TEXT NOT NULL DEFAULT 'pending', -- pending / done / failed
    PRIMARY KEY (task_id, seq)
);

-- tag_backup：回写 Genre 前按格式备份原值，供清除管理标签或还原使用。
CREATE TABLE IF NOT EXISTS tag_backup (
    file_id        TEXT NOT NULL REFERENCES tracks(file_id), -- 所属曲目
    format         TEXT NOT NULL, -- 音频格式（如 flac / mp3 / m4a）
    original_genre TEXT NOT NULL, -- 回写前原 Genre 的 JSON 数组字符串
    created_at     INTEGER, -- 备份时间（Unix 秒）
    PRIMARY KEY (file_id, format)
);

-- 索引：audio_hash 必须唯一（由启动迁移先归并历史重复再创建，见 Store.ensureAudioHashUnique），
-- 保证一个内容摘要只对应一条曲目；md5 与 files.file_id 为普通非唯一索引，
-- 分别用于变更预检和按 file_id 汇总副本路径（见 docs/项目计划.md §4.7）。
CREATE INDEX IF NOT EXISTS idx_tracks_md5 ON tracks(md5);
CREATE INDEX IF NOT EXISTS idx_files_file_id ON files(file_id);
