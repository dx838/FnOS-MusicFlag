CREATE TABLE IF NOT EXISTS tracks (
    file_id              TEXT PRIMARY KEY,
    audio_hash           TEXT NOT NULL,
    file_path            TEXT NOT NULL,
    file_size            INTEGER,
    mtime                INTEGER,
    md5                  TEXT,
    duration             REAL,
    music_type           TEXT,
    instrument           TEXT,
    mood                 TEXT,
    language             TEXT,
    rhythm               TEXT,
    confidence           INTEGER,
    dc_type              INTEGER,
    dc_instrument        INTEGER,
    dc_mood              INTEGER,
    dc_rhythm            INTEGER,
    dc_language          INTEGER,
    candidates           TEXT,
    uncertain            INTEGER DEFAULT 0,
    manual_review        INTEGER DEFAULT 0,
    manual_labels        TEXT,
    other_genre          TEXT,
    tagged_at            INTEGER,
    source               TEXT,
    created_at           INTEGER,
    updated_at           INTEGER,
    tag_verify_mtime     INTEGER,
    tag_verify_state     TEXT
);

CREATE TABLE IF NOT EXISTS files (
    path      TEXT PRIMARY KEY,
    file_id   TEXT NOT NULL REFERENCES tracks(file_id),
    file_size INTEGER,
    mtime     INTEGER,
    md5       TEXT,
    seen_at   INTEGER,
    managed_genre TEXT NOT NULL DEFAULT '[]'
);

CREATE TABLE IF NOT EXISTS tasks (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    task_type       TEXT,
    status          TEXT,
    pause_reason    TEXT,
    progress_cursor INTEGER,
    total_count     INTEGER,
    finished_count  INTEGER,
    failed_count    INTEGER,
    error_msg       TEXT,
    started_at      INTEGER,
    finished_at     INTEGER,
    updated_at      INTEGER,
    log             TEXT,
    params          TEXT
);

CREATE TABLE IF NOT EXISTS task_items (
    task_id INTEGER NOT NULL REFERENCES tasks(id),
    seq     INTEGER NOT NULL,
    file_id TEXT NOT NULL,
    path    TEXT NOT NULL,
    status  TEXT NOT NULL DEFAULT 'pending',
    PRIMARY KEY (task_id, seq)
);

CREATE TABLE IF NOT EXISTS tag_backup (
    file_id        TEXT NOT NULL REFERENCES tracks(file_id),
    format         TEXT NOT NULL,
    original_genre TEXT NOT NULL,
    created_at     INTEGER,
    PRIMARY KEY (file_id, format)
);

CREATE INDEX IF NOT EXISTS idx_tracks_audio_hash ON tracks(audio_hash);
CREATE INDEX IF NOT EXISTS idx_tracks_md5 ON tracks(md5);
CREATE INDEX IF NOT EXISTS idx_files_file_id ON files(file_id);

CREATE TABLE IF NOT EXISTS settings (
    key   TEXT PRIMARY KEY,
    value TEXT
);

INSERT OR IGNORE INTO settings(key, value) VALUES
    ('worker_idle_timeout', '600'),
    ('quiet_keep_worker', 'false'),
    ('quiet_hours', '[]'),
    ('sync_genre_tag', 'false'),
    ('quiet_allow_manual', 'false'),
    ('svd_vocal_ratio', '0.15'),
    ('confidence_threshold', '0.5'),
    ('dim_weight_type', '1'),
    ('dim_weight_instrument', '1'),
    ('dim_weight_mood', '1'),
    ('dim_weight_language', '1'),
    ('dim_weight_rhythm', '1'),
    ('max_task_records', '50'),
    ('scan_max_depth', '6');
