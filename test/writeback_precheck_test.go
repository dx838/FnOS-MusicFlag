package test

import (
	"errors"
	"net/http"
	"path/filepath"
	"testing"

	"fnos-music-classifier/src/server"
)

// 回写预检：文件不存在/被移动时，改判回写必须返回用户可见错误（409 + 中文提示），
// 而不是把 worker 的英文原始异常透给前端。
func TestWriteBackReviewedMissingFile(t *testing.T) {
	store, err := server.OpenDB(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	track := server.Track{
		FileID:    "11111111-1111-4111-8111-111111111111",
		AudioHash: "hash-precheck",
		FilePath:  filepath.Join(t.TempDir(), "missing.flac"),
		MD5:       "md5-precheck",
		MusicType: "instrumental",
		Source:    "scan",
	}
	if err := store.UpsertTrack(track); err != nil {
		t.Fatal(err)
	}
	s := &server.Scanner{Store: store, MusicDirs: []string{"/"}}
	err = s.WriteBackReviewed(track.FileID, nil)
	var ae *server.APIError
	if !errors.As(err, &ae) {
		t.Fatalf("WriteBackReviewed error = %v, want *server.APIError", err)
	}
	if ae.Status != http.StatusConflict {
		t.Fatalf("status = %d, want %d", ae.Status, http.StatusConflict)
	}
}
