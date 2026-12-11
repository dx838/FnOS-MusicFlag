package server

import (
	"database/sql"
	"errors"
	"math"
	"path/filepath"
	"testing"
	"time"
)

func testConfidence(value float64) *float64 {
	return &value
}

func assertFloatClose(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Errorf("%s = %v, want %v", name, got, want)
	}
}

func TestDimWeightsConfidence(t *testing.T) {
	weights := DimWeights{Type: 2, Instrument: 1, Mood: 1, Language: 1, Rhythm: 1}
	values := map[string]float64{
		"type": 0.8, "instrument": 0.6, "mood": 0.5, "rhythm": 0.5, "language": -0.3,
	}
	assertFloatClose(t, "weighted confidence", weights.Confidence(values, 0.1), 3.9/6)

	partial := map[string]float64{"type": 0.8, "language": -0.3}
	assertFloatClose(t, "partial confidence", weights.Confidence(partial, 0.1), (1.6+0.7)/3)

	if got := weights.Confidence(map[string]float64{}, 0.123); !math.IsNaN(got) && got != 0.123 {
		t.Errorf("fallback confidence = %v, want 0.123", got)
	}
}

func TestDimWeightsConfidenceFaultValues(t *testing.T) {
	weights := DimWeights{Type: 2, Instrument: 1, Mood: 1, Language: 1, Rhythm: 1}
	// 类型 1 与情绪 -1 为故障值：分子计 0，但权重仍进分母
	values := map[string]float64{
		"type": 1.0, "instrument": 0.6, "mood": -1.0, "rhythm": 0.5, "language": -0.3,
	}
	assertFloatClose(t, "fault confidence", weights.Confidence(values, 0.1), 1.8/6)

	// 语言 -1 / +1 也是故障值，不能按换算后的 0 或满分 1 参与
	assertFloatClose(t, "language -1", weights.Confidence(map[string]float64{"type": 0.8, "language": -1}, 0.1), 1.6/3)
	assertFloatClose(t, "language +1", weights.Confidence(map[string]float64{"type": 0.8, "language": 1}, 0.1), 1.6/3)

	// 值 0 同样按 0 分、权重计入
	assertFloatClose(t, "zero confidence", weights.Confidence(map[string]float64{"type": 0, "mood": 0.8}, 0.1), 0.8/3)
}

func TestLabelUnlessFault(t *testing.T) {
	confidences := map[string]float64{
		"type": 0, "instrument": 1, "mood": -1, "rhythm": 0.7, "language": -0.4,
	}
	cases := []struct{ key, label, want string }{
		{"type", "vocal", ""},
		{"instrument", "piano", ""},
		{"mood", "happy", ""},
		{"rhythm", "mid", "mid"},
		{"language", "en", "en"},
	}
	for _, c := range cases {
		if got := labelUnlessFault(c.label, confidences, c.key); got != c.want {
			t.Errorf("labelUnlessFault(%q) = %q, want %q", c.key, got, c.want)
		}
	}
}

func TestStoreRecomputeFaultConfidence(t *testing.T) {
	store := openTestStore(t)
	weights := DimWeights{Type: 2, Instrument: 1, Mood: 1, Language: 1, Rhythm: 1}
	track := Track{
		FileID: "track-fault", AudioHash: "hash-fault", FilePath: "/music/fault.flac",
		DCType: testConfidence(1), DCInstrument: testConfidence(0.6), DCMood: testConfidence(-1),
		DCRhythm: testConfidence(0.5), DCLanguage: testConfidence(-0.3),
	}
	if err := store.UpsertTrack(track); err != nil {
		t.Fatal(err)
	}
	if err := store.RecomputeConfidenceAndUncertain(weights, 0.6); err != nil {
		t.Fatal(err)
	}
	got, err := store.FindTrackByFileID(track.FileID)
	if err != nil {
		t.Fatal(err)
	}
	assertFloatClose(t, "fault confidence recomputed", got.Confidence, 1.8/6)
	if got.Uncertain != 1 {
		t.Errorf("uncertain = %d, want 1", got.Uncertain)
	}
}

func TestStoreRecomputeWeightedConfidenceAndUncertain(t *testing.T) {
	store := openTestStore(t)
	weights := DimWeights{Type: 2, Instrument: 1, Mood: 1, Language: 1, Rhythm: 1}
	language := -0.3
	tracks := []Track{
		{
			FileID: "track-weighted", AudioHash: "hash-weighted", FilePath: "/music/a.flac",
			MusicType: "vocal", Instrument: "piano", Mood: "calm", Rhythm: "slow", Language: "zh",
			DCType: testConfidence(0.8), DCInstrument: testConfidence(0.6), DCMood: testConfidence(0.5),
			DCRhythm: testConfidence(0.5), DCLanguage: &language, Uncertain: 0,
		},
		{
			FileID: "track-low", AudioHash: "hash-low", FilePath: "/music/b.flac",
			DCType: testConfidence(0.4), Uncertain: 0,
		},
		{
			FileID: "track-manual", AudioHash: "hash-manual", FilePath: "/music/c.flac",
			Confidence: 0.9, ManualReview: 1, Uncertain: 0,
		},
	}
	for _, track := range tracks {
		if err := store.UpsertTrack(track); err != nil {
			t.Fatal(err)
		}
	}

	if err := store.RecomputeConfidenceAndUncertain(weights, 0.6); err != nil {
		t.Fatal(err)
	}

	got, err := store.FindTrackByFileID("track-weighted")
	if err != nil {
		t.Fatal(err)
	}
	assertFloatClose(t, "weighted confidence", got.Confidence, 3.9/6)
	if got.Uncertain != 0 {
		t.Errorf("uncertain = %d, want 0", got.Uncertain)
	}

	low, err := store.FindTrackByFileID("track-low")
	if err != nil {
		t.Fatal(err)
	}
	assertFloatClose(t, "low confidence", low.Confidence, 0.4)
	if low.Uncertain != 1 {
		t.Errorf("low uncertain = %d, want 1", low.Uncertain)
	}

	manual, err := store.FindTrackByFileID("track-manual")
	if err != nil {
		t.Fatal(err)
	}
	assertFloatClose(t, "manual confidence", manual.Confidence, 0.9)
	if manual.Uncertain != 0 {
		t.Errorf("manual uncertain = %d, want 0", manual.Uncertain)
	}
}

func openTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := OpenDB(filepath.Join(t.TempDir(), "musicflag.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestGetSettingCache(t *testing.T) {
	store := openTestStore(t)

	if got := store.GetSetting("nonexistent_key", "fallback"); got != "fallback" {
		t.Fatalf("missing key = %q, want fallback", got)
	}
	if err := store.SetSetting("nonexistent_key", "v1"); err != nil {
		t.Fatal(err)
	}
	if got := store.GetSetting("nonexistent_key", "fallback"); got != "v1" {
		t.Fatalf("after set = %q, want v1", got)
	}
	if err := store.SetSetting("nonexistent_key", "v2"); err != nil {
		t.Fatal(err)
	}
	if got := store.GetSetting("nonexistent_key", "fallback"); got != "v2" {
		t.Fatalf("after update = %q, want v2", got)
	}
}

func TestListAutoStartableTasksInterrupted(t *testing.T) {
	store := openTestStore(t)

	// 升级重启前正在运行的任务：恢复后应可自动续跑
	running, err := store.CreateTaskWithParams("scan", "{}")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetTaskStatus(running, "running", ""); err != nil {
		t.Fatal(err)
	}
	n, err := store.RecoverInterruptedTasks()
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("RecoverInterruptedTasks affected %d tasks, want 1", n)
	}

	// 手动暂停的任务不允许自动恢复
	manual, err := store.CreateTaskWithParams("scan", "{}")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetTaskStatus(manual, "paused", "manual"); err != nil {
		t.Fatal(err)
	}

	ids, err := store.ListAutoStartableTasks()
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != running {
		t.Fatalf("ListAutoStartableTasks = %v, want [%d]", ids, running)
	}
}

func TestTrackConfidenceStoredAsMillionScaledIntegers(t *testing.T) {
	store := openTestStore(t)
	language := -0.3
	track := Track{
		FileID:     "track-scale",
		AudioHash:  "hash-scale",
		FilePath:   "/music/instrumental.flac",
		Confidence: 0.75,
		DCType:     testConfidence(0.75),
		DCLanguage: &language,
	}
	if err := store.UpsertTrack(track); err != nil {
		t.Fatal(err)
	}

	got, err := store.FindTrackByFileID(track.FileID)
	if err != nil {
		t.Fatal(err)
	}
	assertFloatClose(t, "got.confidence", got.Confidence, 0.75)
	if got.DCType == nil {
		t.Fatal("dc_type = nil, want 0.75")
	}
	assertFloatClose(t, "got.dc_type", *got.DCType, 0.75)
	if got.DCLanguage == nil {
		t.Fatal("dc_language = nil, want -0.3")
	}
	assertFloatClose(t, "got.dc_language", *got.DCLanguage, -0.3)

	var confidence int64
	var dcType, dcLanguage sql.NullInt64
	if err := store.db.QueryRow(`SELECT confidence, dc_type, dc_language FROM tracks WHERE file_id = ?`, track.FileID).
		Scan(&confidence, &dcType, &dcLanguage); err != nil {
		t.Fatal(err)
	}
	if confidence != 750000 {
		t.Errorf("stored confidence = %d, want 750000", confidence)
	}
	if !dcType.Valid || dcType.Int64 != 750000 {
		t.Errorf("stored dc_type = %v, want 750000", dcType)
	}
	if !dcLanguage.Valid || dcLanguage.Int64 != -300000 {
		t.Errorf("stored dc_language = %v, want -300000", dcLanguage)
	}
}

func TestTrackDimensionConfidenceColumns(t *testing.T) {
	store := openTestStore(t)
	track := Track{
		FileID:       "track-1",
		AudioHash:    "hash-1",
		FilePath:     "/music/a.flac",
		DCType:       testConfidence(0.75),
		DCInstrument: testConfidence(0.62),
		DCMood:       testConfidence(0.81),
		DCRhythm:     testConfidence(0.73),
	}
	if err := store.UpsertTrack(track); err != nil {
		t.Fatal(err)
	}

	got, err := store.FindTrackByFileID(track.FileID)
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]*float64{
		"type": got.DCType, "instrument": got.DCInstrument,
		"mood": got.DCMood, "rhythm": got.DCRhythm,
	}
	want := map[string]float64{"type": 0.75, "instrument": 0.62, "mood": 0.81, "rhythm": 0.73}
	for name, value := range values {
		if value == nil || *value != want[name] {
			t.Errorf("dc_%s = %v, want %v", name, value, want[name])
		}
	}
	if got.DCLanguage != nil {
		t.Fatalf("dc_language = %v, want NULL", *got.DCLanguage)
	}

	var fileID string
	if err := store.db.QueryRow(`SELECT file_id FROM tracks
		WHERE dc_instrument = 620000 AND dc_language IS NULL`).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	if fileID != track.FileID {
		t.Fatalf("file_id = %q, want %q", fileID, track.FileID)
	}
}

func TestApplyReviewClearsDimensionConfidence(t *testing.T) {
	store := openTestStore(t)
	track := Track{
		FileID:       "track-1",
		AudioHash:    "hash-1",
		FilePath:     "/music/a.flac",
		DCType:       testConfidence(0.75),
		DCInstrument: testConfidence(0.62),
		DCMood:       testConfidence(0.81),
		DCRhythm:     testConfidence(0.73),
		DCLanguage:   testConfidence(0.95),
	}
	if err := store.UpsertTrack(track); err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyReview(track.FileID, map[string]string{"mood": "happy"}, nil); err != nil {
		t.Fatal(err)
	}

	got, err := store.FindTrackByFileID(track.FileID)
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]*float64{
		"type": got.DCType, "instrument": got.DCInstrument, "mood": got.DCMood,
		"rhythm": got.DCRhythm, "language": got.DCLanguage,
	}
	for name, value := range values {
		if value != nil {
			t.Errorf("dc_%s = %v, want NULL", name, *value)
		}
	}
}

func TestListPendingReviewWritebacks(t *testing.T) {
	store := openTestStore(t)
	pending := Track{FileID: "track-pending", AudioHash: "hash-1", FilePath: "/music/a.flac"}
	reviewed := Track{FileID: "track-reviewed", AudioHash: "hash-2", FilePath: "/music/b.flac"}
	auto := Track{FileID: "track-auto", AudioHash: "hash-3", FilePath: "/music/c.flac"}
	for _, tr := range []Track{pending, reviewed, auto} {
		if err := store.UpsertTrack(tr); err != nil {
			t.Fatal(err)
		}
	}
	// 改判未回写：tagged_at 仍为 0
	if err := store.ApplyReview(pending.FileID, map[string]string{"mood": "happy"}, nil); err != nil {
		t.Fatal(err)
	}
	// 改判且已回写：tagged_at 晚于 updated_at
	if err := store.ApplyReview(reviewed.FileID, map[string]string{"mood": "sad"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.SetTaggedAt(reviewed.FileID, time.Now().Unix()+1); err != nil {
		t.Fatal(err)
	}

	ids, err := store.ListPendingReviewWritebacks()
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != pending.FileID {
		t.Fatalf("pending ids = %v, want [%s]", ids, pending.FileID)
	}
}

func TestEnsureAudioHashUniqueMergesLegacyDuplicates(t *testing.T) {
	store := openTestStore(t)
	// 模拟历史库：先去掉唯一索引，再写入多个共用 audio_hash 的曲目。
	if _, err := store.db.Exec(`DROP INDEX idx_tracks_audio_hash`); err != nil {
		t.Fatal(err)
	}
	tracks := []Track{
		{FileID: "a-old", AudioHash: "hash-a", FilePath: "/music/a-old.flac", CreatedAt: 100},
		{FileID: "a-new", AudioHash: "hash-a", FilePath: "/music/a-new.flac", CreatedAt: 200},
		{FileID: "b-old", AudioHash: "hash-b", FilePath: "/music/b-old.flac", CreatedAt: 100},
		// 人工改判优先于创建时间
		{FileID: "b-manual", AudioHash: "hash-b", FilePath: "/music/b-manual.flac", CreatedAt: 200, ManualReview: 1},
	}
	for _, tr := range tracks {
		if err := store.UpsertTrack(tr); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertFile(tr.FilePath, tr.FileID, "md5-"+tr.FileID, 1, 1); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.db.Exec(`INSERT INTO tag_backup(file_id,format,original_genre,created_at) VALUES
		('b-manual','mp3','["mp3"]',1),('b-old','flac','["flac"]',1)`); err != nil {
		t.Fatal(err)
	}

	if err := store.ensureAudioHashUnique(); err != nil {
		t.Fatal(err)
	}
	// 幂等：唯一索引已存在时再次调用不改动数据。
	if err := store.ensureAudioHashUnique(); err != nil {
		t.Fatal(err)
	}

	gotA, err := store.FindTrackByAudioHash("hash-a")
	if err != nil || gotA.FileID != "a-old" {
		t.Fatalf("hash-a keep = %q, %v; want a-old", gotA.FileID, err)
	}
	gotB, err := store.FindTrackByAudioHash("hash-b")
	if err != nil || gotB.FileID != "b-manual" {
		t.Fatalf("hash-b keep = %q, %v; want b-manual", gotB.FileID, err)
	}
	if _, err := store.FindTrackByFileID("a-new"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("dropped track a-new still present: %v", err)
	}
	files, err := store.ListFilesByFileID("a-old")
	if err != nil || len(files) != 2 {
		t.Fatalf("a-old copies = %d, %v; want 2", len(files), err)
	}
	var backups int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM tag_backup WHERE file_id='b-manual'`).Scan(&backups); err != nil {
		t.Fatal(err)
	}
	if backups != 2 {
		t.Fatalf("b-manual backups = %d, want 2", backups)
	}
	// 唯一索引生效：再为同一内容插入新 file_id 必须失败。
	if err := store.UpsertTrack(Track{FileID: "a-dup", AudioHash: "hash-a", FilePath: "/music/dup.flac"}); err == nil {
		t.Fatal("duplicate audio_hash insert succeeded, want unique constraint error")
	}
}

func TestReleaseTrackPathRepointsSurvivingTrack(t *testing.T) {
	store := openTestStore(t)
	if err := store.UpsertTrack(Track{FileID: "keep", AudioHash: "hash-keep", FilePath: "/music/a.flac",
		FileSize: 1, Mtime: 1, MD5: "md5-a"}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertFile("/music/b.flac", "keep", "md5-b", 2, 2); err != nil {
		t.Fatal(err)
	}
	// /music/a.flac 内容被替换并改归属到其它曲目后，keep 应改指向剩余副本 b。
	if err := store.ReleaseTrackPath("keep", "/music/a.flac"); err != nil {
		t.Fatal(err)
	}
	got, err := store.FindTrackByFileID("keep")
	if err != nil {
		t.Fatal(err)
	}
	if got.FilePath != "/music/b.flac" || got.FileSize != 2 || got.Mtime != 2 || got.MD5 != "md5-b" {
		t.Fatalf("surviving track = %+v, want repointed to b", got)
	}
}
