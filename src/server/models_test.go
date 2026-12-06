package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

var testModelFiles = []string{
	"instrument/model_int8.onnx",
	"instrument/config.json",
	"mood/mert_emotion_int8.onnx",
	"lid/model.onnx",
	"lid/labels.json",
	"svd/model.onnx",
	"svd/model.onnx.data",
	"svd/config.json",
}

func newTestModelManager(t *testing.T) *ModelManager {
	t.Helper()
	root := t.TempDir()
	return NewModelManager(
		openTestStore(t),
		filepath.Join(root, "bundled"),
		filepath.Join(root, "data", "models", "v1"),
		filepath.Join(root, "apptemp", "MusicFlag"),
	)
}

func writeTestModelFiles(t *testing.T, root, content string) {
	t.Helper()
	for _, name := range testModelFiles {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func writeTestModelArchive(t *testing.T, content string, extra map[string]string, omit string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	archivePath := filepath.Join(dir, ModelArchiveName)
	file, err := os.Create(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(file)
	tw := tar.NewWriter(gz)
	for _, name := range testModelFiles {
		if name == omit {
			continue
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	for name, value := range extra {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(value))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(value)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(raw)
	checksumPath := archivePath + ".sha256"
	if err := os.WriteFile(checksumPath, []byte(fmt.Sprintf("%x  %s\n", digest, ModelArchiveName)), 0o644); err != nil {
		t.Fatal(err)
	}
	return archivePath, checksumPath
}

func TestModelStatusUsesBundledModelsDuringTransition(t *testing.T) {
	manager := newTestModelManager(t)
	writeTestModelFiles(t, manager.BundledDir, "bundled")

	status := manager.Status()
	if status.Status != "builtin" || !status.Ready || status.Source != "builtin" {
		t.Fatalf("unexpected status: %+v", status)
	}
	if got := manager.ActiveDir(); got != manager.BundledDir {
		t.Fatalf("ActiveDir = %q, want %q", got, manager.BundledDir)
	}
}

func TestModelStatusMissingWithoutBundledModels(t *testing.T) {
	manager := newTestModelManager(t)

	status := manager.Status()
	if status.Status != "missing" || status.Ready {
		t.Fatalf("unexpected status: %+v", status)
	}
	if got := manager.ActiveDir(); got != manager.InstallDir {
		t.Fatalf("ActiveDir = %q, want external install path %q", got, manager.InstallDir)
	}
}

func TestModelManagerInstallsVerifiedUpload(t *testing.T) {
	manager := newTestModelManager(t)
	archive, checksum := writeTestModelArchive(t, "v1", nil, "")

	updated, err := manager.Install(archive, checksum, 1764900000123, "upload")
	if err != nil {
		t.Fatal(err)
	}
	if !updated {
		t.Fatal("first install was reported as unchanged")
	}
	status := manager.Status()
	if status.Status != "installed" || !status.Ready || status.Source != "upload" {
		t.Fatalf("unexpected status: %+v", status)
	}
	if status.ChecksumMtime != 1764900000123 || status.InstalledAt <= 0 || len(status.SHA256) != 64 {
		t.Fatalf("model metadata was not persisted: %+v", status)
	}
	if got := manager.ActiveDir(); got != manager.InstallDir {
		t.Fatalf("ActiveDir = %q, want %q", got, manager.InstallDir)
	}
	raw, err := os.ReadFile(filepath.Join(manager.InstallDir, "instrument", "model_int8.onnx"))
	if err != nil || string(raw) != "v1" {
		t.Fatalf("installed model = %q, %v", raw, err)
	}
	if manager.Store.GetSetting(modelStateSetting, "") == "" {
		t.Fatal("model state flag was not stored in settings")
	}
}

func TestModelManagerSkipsUnchangedDigest(t *testing.T) {
	manager := newTestModelManager(t)
	archive, checksum := writeTestModelArchive(t, "v1", nil, "")
	if _, err := manager.Install(archive, checksum, 1000, "upload"); err != nil {
		t.Fatal(err)
	}
	before := manager.Status()
	marker := filepath.Join(manager.InstallDir, "preserve-on-skip")
	if err := os.WriteFile(marker, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	updated, err := manager.Install(archive, checksum, 2000, "upload")
	if err != nil {
		t.Fatal(err)
	}
	if updated {
		t.Fatal("unchanged SHA256 triggered reinstallation")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("unchanged install was replaced: %v", err)
	}
	after := manager.Status()
	if after.ChecksumMtime != 2000 || after.InstalledAt != before.InstalledAt || after.SHA256 != before.SHA256 {
		t.Fatalf("unexpected metadata after skip: before=%+v after=%+v", before, after)
	}
}

func TestModelManagerInstallsChangedDigest(t *testing.T) {
	manager := newTestModelManager(t)
	archiveV1, checksumV1 := writeTestModelArchive(t, "v1", nil, "")
	if _, err := manager.Install(archiveV1, checksumV1, 1000, "upload"); err != nil {
		t.Fatal(err)
	}
	before := manager.Status()
	archiveV2, checksumV2 := writeTestModelArchive(t, "v2", nil, "")

	updated, err := manager.Install(archiveV2, checksumV2, 2000, "upload")
	if err != nil {
		t.Fatal(err)
	}
	if !updated {
		t.Fatal("changed SHA256 was not installed")
	}
	after := manager.Status()
	if after.SHA256 == before.SHA256 || after.ChecksumMtime != 2000 {
		t.Fatalf("digest metadata was not updated: before=%+v after=%+v", before, after)
	}
	raw, err := os.ReadFile(filepath.Join(manager.InstallDir, "svd", "model.onnx"))
	if err != nil || string(raw) != "v2" {
		t.Fatalf("updated model = %q, %v", raw, err)
	}
}

func TestModelManagerRejectsChecksumMismatchWithoutReplacingInstall(t *testing.T) {
	manager := newTestModelManager(t)
	archiveV1, checksumV1 := writeTestModelArchive(t, "v1", nil, "")
	if _, err := manager.Install(archiveV1, checksumV1, 1000, "upload"); err != nil {
		t.Fatal(err)
	}
	before := manager.Status()
	archiveV2, _ := writeTestModelArchive(t, "v2", nil, "")

	updated, err := manager.Install(archiveV2, checksumV1, 2000, "upload")
	if err == nil || updated {
		t.Fatalf("checksum mismatch accepted: updated=%v err=%v", updated, err)
	}
	after := manager.Status()
	if after.SHA256 != before.SHA256 || after.ChecksumMtime != before.ChecksumMtime {
		t.Fatalf("failed upload changed state: before=%+v after=%+v", before, after)
	}
	raw, err := os.ReadFile(filepath.Join(manager.InstallDir, "lid", "model.onnx"))
	if err != nil || string(raw) != "v1" {
		t.Fatalf("failed upload replaced model: %q, %v", raw, err)
	}
}

func TestModelManagerRejectsUnsafeArchive(t *testing.T) {
	manager := newTestModelManager(t)
	archive, checksum := writeTestModelArchive(t, "v1", map[string]string{"../escape.txt": "bad"}, "")

	updated, err := manager.Install(archive, checksum, 1000, "upload")
	if err == nil || updated {
		t.Fatalf("unsafe archive accepted: updated=%v err=%v", updated, err)
	}
	if status := manager.Status(); status.Status != "missing" {
		t.Fatalf("unsafe archive changed status: %+v", status)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(manager.InstallDir), "escape.txt")); !os.IsNotExist(err) {
		t.Fatalf("archive escaped install directory: %v", err)
	}
}

func TestModelManagerRejectsIncompleteArchive(t *testing.T) {
	manager := newTestModelManager(t)
	archive, checksum := writeTestModelArchive(t, "v1", nil, "lid/model.onnx")

	updated, err := manager.Install(archive, checksum, 1000, "upload")
	if err == nil || updated {
		t.Fatalf("incomplete archive accepted: updated=%v err=%v", updated, err)
	}
	if status := manager.Status(); status.Status != "missing" {
		t.Fatalf("incomplete archive changed status: %+v", status)
	}
}

func TestModelStatusReportsIncompleteExternalModels(t *testing.T) {
	manager := newTestModelManager(t)
	archive, checksum := writeTestModelArchive(t, "v1", nil, "")
	if _, err := manager.Install(archive, checksum, 1000, "upload"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(manager.InstallDir, "svd", "model.onnx")); err != nil {
		t.Fatal(err)
	}

	status := manager.Status()
	if status.Status != "error" || status.Ready || status.Message == "" {
		t.Fatalf("unexpected incomplete model status: %+v", status)
	}
}

// splitTestArchive 把测试模型包切成多个分包，并按发布格式写出摘要文件。
func splitTestArchive(t *testing.T, archivePath string, chunkSize int) ([]string, string) {
	t.Helper()
	raw, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	var names []string
	var summary strings.Builder
	full := sha256.Sum256(raw)
	fmt.Fprintf(&summary, "%x  %s\n", full, ModelArchiveName)
	for offset, index := 0, 1; offset < len(raw); index++ {
		end := offset + chunkSize
		if end > len(raw) {
			end = len(raw)
		}
		name := fmt.Sprintf("%s.part-%03d", ModelArchiveName, index)
		if err := os.WriteFile(filepath.Join(dir, name), raw[offset:end], 0o644); err != nil {
			t.Fatal(err)
		}
		partSum := sha256.Sum256(raw[offset:end])
		fmt.Fprintf(&summary, "%x  %s\n", partSum, name)
		names = append(names, name)
		offset = end
	}
	manifest := filepath.Join(dir, ModelArchiveName+".parts.sha256")
	if err := os.WriteFile(manifest, []byte(summary.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return names, manifest
}

// buildPartsUpload 生成分包上传请求；order 为上传顺序，用于验证服务端按摘要顺序合并。
func buildPartsUpload(t *testing.T, manifest string, partNames []string) *http.Request {
	t.Helper()
	dir := filepath.Dir(manifest)
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	manifestPart, err := writer.CreateFormFile("manifest", filepath.Base(manifest))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manifestPart.Write(raw); err != nil {
		t.Fatal(err)
	}
	for _, name := range partNames {
		part, err := writer.CreateFormFile("part", name)
		if err != nil {
			t.Fatal(err)
		}
		file, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(part, file); err != nil {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.WriteField("checksum_mtime", "1764900000123"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/api/models/upload", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	return req
}

func TestModelManagerInstallsFromParts(t *testing.T) {
	manager := newTestModelManager(t)
	archive, _ := writeTestModelArchive(t, "v1", nil, "")
	names, manifest := splitTestArchive(t, archive, 64)

	updated, err := manager.InstallParts(buildPartsUpload(t, manifest, names), "upload")
	if err != nil {
		t.Fatal(err)
	}
	if !updated {
		t.Fatal("parts upload was reported as unchanged")
	}
	status := manager.Status()
	if status.Status != "installed" || status.ChecksumMtime != 1764900000123 {
		t.Fatalf("unexpected parts upload status: %+v", status)
	}
	raw, err := os.ReadFile(filepath.Join(manager.InstallDir, "mood", "mert_emotion_int8.onnx"))
	if err != nil || string(raw) != "v1" {
		t.Fatalf("installed model = %q, %v", raw, err)
	}
}

func TestModelManagerInstallsPartsUploadedOutOfOrder(t *testing.T) {
	manager := newTestModelManager(t)
	archive, _ := writeTestModelArchive(t, "v1", nil, "")
	names, manifest := splitTestArchive(t, archive, 64)
	shuffled := []string{names[2], names[0], names[len(names)-1], names[1]}
	for _, name := range names[3 : len(names)-1] {
		shuffled = append(shuffled, name)
	}

	updated, err := manager.InstallParts(buildPartsUpload(t, manifest, shuffled), "upload")
	if err != nil || !updated {
		t.Fatalf("out-of-order parts rejected: updated=%v err=%v", updated, err)
	}
	raw, err := os.ReadFile(filepath.Join(manager.InstallDir, "svd", "config.json"))
	if err != nil || string(raw) != "v1" {
		t.Fatalf("merged model = %q, %v", raw, err)
	}
}

func TestModelManagerRejectsMissingPart(t *testing.T) {
	manager := newTestModelManager(t)
	archive, _ := writeTestModelArchive(t, "v1", nil, "")
	names, manifest := splitTestArchive(t, archive, 64)

	updated, err := manager.InstallParts(buildPartsUpload(t, manifest, names[1:]), "upload")
	if err == nil || updated {
		t.Fatalf("missing part accepted: updated=%v err=%v", updated, err)
	}
	if status := manager.Status(); status.Status != "missing" {
		t.Fatalf("missing part changed status: %+v", status)
	}
}

func TestModelManagerRejectsCorruptedPart(t *testing.T) {
	manager := newTestModelManager(t)
	archive, _ := writeTestModelArchive(t, "v1", nil, "")
	names, manifest := splitTestArchive(t, archive, 64)
	target := filepath.Join(filepath.Dir(manifest), names[0])
	if err := os.WriteFile(target, []byte("corrupted"), 0o644); err != nil {
		t.Fatal(err)
	}

	updated, err := manager.InstallParts(buildPartsUpload(t, manifest, names), "upload")
	if err == nil || updated {
		t.Fatalf("corrupted part accepted: updated=%v err=%v", updated, err)
	}
}

func TestModelManagerRejectsMergedChecksumMismatch(t *testing.T) {
	manager := newTestModelManager(t)
	archive, _ := writeTestModelArchive(t, "v1", nil, "")
	names, manifest := splitTestArchive(t, archive, 64)
	raw, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitN(string(raw), "\n", 2)
	tampered := strings.Repeat("a", 64) + lines[0][64:] + "\n" + lines[1]
	if err := os.WriteFile(manifest, []byte(tampered), 0o644); err != nil {
		t.Fatal(err)
	}

	updated, err := manager.InstallParts(buildPartsUpload(t, manifest, names), "upload")
	if err == nil || updated {
		t.Fatalf("tampered full checksum accepted: updated=%v err=%v", updated, err)
	}
}

func TestModelManagerRejectsUnknownPartName(t *testing.T) {
	manager := newTestModelManager(t)
	archive, _ := writeTestModelArchive(t, "v1", nil, "")
	names, manifest := splitTestArchive(t, archive, 64)
	req := buildPartsUpload(t, manifest, names)
	// 追加一个摘要中不存在的分包文件名
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	parts, err := req.MultipartReader()
	if err != nil {
		t.Fatal(err)
	}
	for {
		part, err := parts.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		dst, err := writer.CreateFormFile(part.FormName(), part.FileName())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(dst, part); err != nil {
			t.Fatal(err)
		}
	}
	extra, err := writer.CreateFormFile("part", ModelArchiveName+".part-999")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := extra.Write([]byte("extra")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	unknown := httptest.NewRequest("POST", "/api/models/upload", &body)
	unknown.Header.Set("Content-Type", writer.FormDataContentType())

	updated, err := manager.InstallParts(unknown, "upload")
	if err == nil || updated {
		t.Fatalf("unknown part accepted: updated=%v err=%v", updated, err)
	}
}

func TestModelManagerCleansAppTempAfterInstall(t *testing.T) {
	manager := newTestModelManager(t)
	archive, _ := writeTestModelArchive(t, "v1", nil, "")
	names, manifest := splitTestArchive(t, archive, 64)

	if _, err := manager.InstallParts(buildPartsUpload(t, manifest, names), "upload"); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(manager.TempDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("apptemp 残留临时文件: %v", entries)
	}
	// 模型目录同级只保留摘要，不留上传中间目录
	siblings, err := os.ReadDir(filepath.Dir(manager.InstallDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range siblings {
		if strings.HasPrefix(entry.Name(), ".") {
			t.Fatalf("模型目录残留临时项: %s", entry.Name())
		}
	}
}

func TestModelManagerCleansAppTempAfterFailure(t *testing.T) {
	manager := newTestModelManager(t)
	archive, _ := writeTestModelArchive(t, "v1", nil, "")
	names, manifest := splitTestArchive(t, archive, 64)

	if _, err := manager.InstallParts(buildPartsUpload(t, manifest, names[1:]), "upload"); err == nil {
		t.Fatal("missing part accepted")
	}
	entries, err := os.ReadDir(manager.TempDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("apptemp 失败后残留临时文件: %v", entries)
	}
}

func TestModelManagerPersistsPartsSummary(t *testing.T) {
	manager := newTestModelManager(t)
	archive, _ := writeTestModelArchive(t, "v1", nil, "")
	names, manifest := splitTestArchive(t, archive, 64)
	if _, err := manager.InstallParts(buildPartsUpload(t, manifest, names), "upload"); err != nil {
		t.Fatal(err)
	}

	stored := filepath.Join(filepath.Dir(manager.InstallDir), ModelPartsName)
	got, err := os.ReadFile(stored)
	if err != nil {
		t.Fatalf("摘要未写入 appdata: %v", err)
	}
	want, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("appdata 摘要与上传摘要不一致:\n%s\n%s", got, want)
	}
}

func TestResolveModelTempDir(t *testing.T) {
	t.Setenv("TRIM_PKGTMP", "")
	if got := ResolveModelTempDir("/vol1/@appdata/MusicFlag"); got != "/vol1/@apptemp/MusicFlag" {
		t.Errorf("推导 apptemp = %q", got)
	}
	if got := ResolveModelTempDir("/tmp/dev/var"); got != filepath.Join("/tmp/dev/var", "tmp") {
		t.Errorf("非 appdata 布局回退 = %q", got)
	}
	t.Setenv("TRIM_PKGTMP", "/custom/apptemp")
	if got := ResolveModelTempDir("/vol1/@appdata/MusicFlag"); got != "/custom/apptemp" {
		t.Errorf("环境变量优先 = %q", got)
	}
}

// serveModelRelease 按发布目录提供分包与摘要，模拟 Release 下载。
func serveModelRelease(t *testing.T, manifest string) (*httptest.Server, *int32) {
	t.Helper()
	dir := filepath.Dir(manifest)
	var hits int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		name := filepath.Base(r.URL.Path)
		if !strings.HasPrefix(name, ModelArchiveName) {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, filepath.Join(dir, name))
	}))
	t.Cleanup(server.Close)
	return server, &hits
}

func TestModelManagerDownloadsAndInstalls(t *testing.T) {
	manager := newTestModelManager(t)
	archive, _ := writeTestModelArchive(t, "v1", nil, "")
	names, manifest := splitTestArchive(t, archive, 64)
	release, hits := serveModelRelease(t, manifest)
	manager.Sources = []string{release.URL + "/"}

	updated, err := manager.Download(context.Background(), release.Client())
	if err != nil {
		t.Fatal(err)
	}
	if !updated {
		t.Fatal("download was reported as unchanged")
	}
	status := manager.Status()
	if status.Status != "installed" || status.Source != "download" || status.ChecksumMtime <= 0 {
		t.Fatalf("unexpected download status: %+v", status)
	}
	if got := atomic.LoadInt32(hits); got != int32(len(names))+1 {
		t.Fatalf("release hits = %d, want %d", got, len(names)+1)
	}
	entries, err := os.ReadDir(manager.TempDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("apptemp 残留: %v", entries)
	}
	stored, err := os.ReadFile(filepath.Join(filepath.Dir(manager.InstallDir), ModelPartsName))
	if err != nil || string(stored) == "" {
		t.Fatalf("摘要未落盘: %v", err)
	}
}

func TestModelManagerDownloadSkipsUnchangedDigest(t *testing.T) {
	manager := newTestModelManager(t)
	archive, _ := writeTestModelArchive(t, "v1", nil, "")
	_, manifest := splitTestArchive(t, archive, 64)
	release, hits := serveModelRelease(t, manifest)
	manager.Sources = []string{release.URL + "/"}
	if _, err := manager.Download(context.Background(), release.Client()); err != nil {
		t.Fatal(err)
	}
	before := manager.Status()
	atomic.StoreInt32(hits, 0)

	updated, err := manager.Download(context.Background(), release.Client())
	if err != nil {
		t.Fatal(err)
	}
	if updated {
		t.Fatal("unchanged digest triggered reinstall")
	}
	if got := atomic.LoadInt32(hits); got != 1 {
		t.Fatalf("unchanged download fetched %d files, want summary only", got)
	}
	if after := manager.Status(); after.InstalledAt != before.InstalledAt {
		t.Fatalf("unchanged download changed install time: %+v -> %+v", before, after)
	}
}

func TestModelManagerDownloadFallsBackToNextSource(t *testing.T) {
	manager := newTestModelManager(t)
	archive, _ := writeTestModelArchive(t, "v1", nil, "")
	_, manifest := splitTestArchive(t, archive, 64)
	release, _ := serveModelRelease(t, manifest)
	broken := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(broken.Close)
	manager.Sources = []string{broken.URL + "/", release.URL + "/"}

	updated, err := manager.Download(context.Background(), release.Client())
	if err != nil || !updated {
		t.Fatalf("fallback download failed: updated=%v err=%v", updated, err)
	}
	if status := manager.Status(); status.Status != "installed" {
		t.Fatalf("unexpected status: %+v", status)
	}
}

func TestModelManagerDownloadRejectsCorruptedPart(t *testing.T) {
	manager := newTestModelManager(t)
	archive, _ := writeTestModelArchive(t, "v1", nil, "")
	names, manifest := splitTestArchive(t, archive, 64)
	dir := filepath.Dir(manifest)
	release := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := filepath.Base(r.URL.Path)
		switch name {
		case ModelPartsName:
			http.ServeFile(w, r, manifest)
		case names[0]:
			_, _ = w.Write([]byte("corrupted"))
		default:
			http.ServeFile(w, r, filepath.Join(dir, name))
		}
	}))
	t.Cleanup(release.Close)
	manager.Sources = []string{release.URL + "/"}

	updated, err := manager.Download(context.Background(), release.Client())
	if err == nil || updated {
		t.Fatalf("corrupted part accepted: updated=%v err=%v", updated, err)
	}
	if status := manager.Status(); status.Status != "missing" {
		t.Fatalf("failed download changed status: %+v", status)
	}
}
