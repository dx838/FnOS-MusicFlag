package test

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"

	"fnos-music-classifier/src/server"
	_ "modernc.org/sqlite"
)

func TestStoreScanReviewRoundTrip(t *testing.T) {
	store, err := server.OpenDB(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	track := server.Track{
		FileID:     "11111111-1111-4111-8111-111111111111",
		AudioHash:  "hash-1",
		FilePath:   "/music/a.flac",
		MD5:        "md5-1",
		Duration:   123.5,
		MusicType:  "instrumental",
		Instrument: "piano",
		Mood:       "relaxed",
		Source:     "scan",
	}
	if err := store.UpsertTrack(track); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertFile(track.FilePath, track.FileID, track.MD5, 100, 1); err != nil {
		t.Fatal(err)
	}

	got, err := store.FindTrackByAudioHash("hash-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.MusicType != "instrumental" || got.Instrument != "piano" {
		t.Fatalf("unexpected track: %+v", got)
	}
	if got.Duration != 123.5 {
		t.Fatalf("duration = %v, want 123.5", got.Duration)
	}
	if got.OtherGenre != nil {
		t.Fatalf("unread other genre must remain NULL: %v", got.OtherGenre)
	}
	if err := store.SetOtherGenre(track.FileID, []string{"流行", "电影"}); err != nil {
		t.Fatal(err)
	}

	file, err := store.GetFile(track.FilePath)
	if err != nil || file.FileID != track.FileID {
		t.Fatalf("unexpected file record: %+v, %v", file, err)
	}

	labels := map[string]string{"music_type": "vocal", "language": "zh"}
	if err := store.ApplyReview(track.FileID, labels, nil); err != nil {
		t.Fatal(err)
	}
	got, err = store.FindTrackByAudioHash("hash-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.MusicType != "vocal" || got.Language != "zh" || got.ManualReview != 1 {
		t.Fatalf("review not applied: %+v", got)
	}
	if want := []string{"流行", "电影"}; !reflect.DeepEqual(got.OtherGenre, want) {
		t.Fatalf("nil review must preserve other genre: %v, want %v", got.OtherGenre, want)
	}

	if err := store.ApplyReview(track.FileID, labels, []string{"流行", "现场"}); err != nil {
		t.Fatal(err)
	}
	got, err = store.FindTrackByAudioHash("hash-1")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"流行", "现场"}; !reflect.DeepEqual(got.OtherGenre, want) {
		t.Fatalf("review other genre = %v, want %v", got.OtherGenre, want)
	}

	if err := store.ApplyReview(track.FileID, labels, []string{}); err != nil {
		t.Fatal(err)
	}
	got, err = store.FindTrackByAudioHash("hash-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.OtherGenre == nil || len(got.OtherGenre) != 0 {
		t.Fatalf("empty review must clear other genre: %#v", got.OtherGenre)
	}

	labels = map[string]string{"music_type": "instrumental", "language": "en"}
	if err := store.ApplyReview(track.FileID, labels, nil); err != nil {
		t.Fatal(err)
	}
	got, err = store.FindTrackByAudioHash("hash-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.MusicType != "instrumental" || got.Language != "" {
		t.Fatalf("instrumental review must clear language: %+v", got)
	}
}

func TestStoreCreatesLookupIndexes(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "app.db")
	store, err := server.OpenDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, name := range []string{"idx_tracks_audio_hash", "idx_tracks_md5", "idx_files_file_id"} {
		var found string
		if err := db.QueryRow("SELECT name FROM sqlite_master WHERE type='index' AND name=?", name).Scan(&found); err != nil {
			t.Fatalf("index %s: %v", name, err)
		}
	}
}

func TestStoreManagedGenreRoundTrip(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "app.db")
	legacy, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = legacy.Exec(`CREATE TABLE files (
		path TEXT PRIMARY KEY, file_id TEXT NOT NULL, file_size INTEGER,
		mtime INTEGER, md5 TEXT, seen_at INTEGER)`)
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	// OpenDB 应为已有 files 表自动补充 managed_genre。
	store, err := server.OpenDB(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	track := server.Track{FileID: "file-1", AudioHash: "hash-1", FilePath: "/music/a.flac"}
	if err := store.UpsertTrack(track); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertFile(track.FilePath, track.FileID, "md5-1", 100, 1); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetManagedGenre(track.FilePath); err != nil || len(got) != 0 {
		t.Fatalf("initial managed genre = %v, %v", got, err)
	}

	want := []string{"纯音乐", "钢琴"}
	if err := store.SetManagedGenre(track.FilePath, want); err != nil {
		t.Fatal(err)
	}
	// 常规文件缓存刷新不能清除标签归属。
	if err := store.UpsertFile(track.FilePath, track.FileID, "md5-2", 200, 2); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetManagedGenre(track.FilePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("managed genre = %v, want %v", got, want)
	}

	if err := store.SetManagedGenre(track.FilePath, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetManagedGenre(track.FilePath); err != nil || len(got) != 0 {
		t.Fatalf("cleared managed genre = %v, %v", got, err)
	}
}
