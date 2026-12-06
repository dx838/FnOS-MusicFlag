package server

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	ModelArchiveName  = "musicflag-models-v1.tar.gz"
	ModelChecksumName = ModelArchiveName + ".sha256"
	ModelPartsName    = ModelArchiveName + ".parts.sha256"
	modelStateSetting = "model_file_state"

	maxModelChecksumSize = 64 << 10
	maxModelArchiveSize  = 512 << 20
	maxModelUnpackedSize = 1 << 30
	MaxModelUploadSize   = maxModelArchiveSize + maxModelChecksumSize + (1 << 20)

	// 模型发布源：Gitee 优先，GitHub 备用；摘要与分包位于同一目录。
	modelSourceGitee  = "https://gitee.com/binai0/musicflag-models/releases/download/v1/"
	modelSourceGithub = "https://github.com/dx838/musicflag-models/releases/download/v1/"
)

// DefaultModelSources 返回内置下载源的尝试顺序。
func DefaultModelSources() []string {
	return []string{modelSourceGitee, modelSourceGithub}
}

// modelPartNamePattern 约束分包文件名，数字后缀保证合并顺序稳定。
var modelPartNamePattern = regexp.MustCompile(`^` + regexp.QuoteMeta(ModelArchiveName) + `\.part-\d{3}$`)

// modelPartRef 是摘要文件中的一个分包条目。
type modelPartRef struct {
	Name   string
	SHA256 string
}

// modelPartsManifest 是分包摘要：完整包 SHA256 与按顺序排列的分包。
type modelPartsManifest struct {
	FullSHA256 string
	Parts      []modelPartRef
}

var requiredModelFiles = []string{
	"instrument/model_int8.onnx",
	"instrument/config.json",
	"mood/mert_emotion_int8.onnx",
	"lid/model.onnx",
	"lid/labels.json",
	"svd/model.onnx",
	"svd/model.onnx.data",
	"svd/config.json",
}

var allowedModelDirs = map[string]bool{
	"instrument": true,
	"mood":       true,
	"lid":        true,
	"svd":        true,
}

// ModelFileState 是上传或下载的模型通过校验并安装后持久化的状态标志。
type ModelFileState struct {
	Ready         bool   `json:"ready"`
	Source        string `json:"source"`
	SHA256        string `json:"sha256"`
	ChecksumMtime int64  `json:"checksum_mtime"`
	InstalledAt   int64  `json:"installed_at"`
}

// ModelStatus 是设置页使用的模型状态；时间字段分别为毫秒和 Unix 秒。
type ModelStatus struct {
	Status        string `json:"status"`
	Ready         bool   `json:"ready"`
	Source        string `json:"source,omitempty"`
	SHA256        string `json:"sha256,omitempty"`
	ChecksumMtime int64  `json:"checksum_mtime,omitempty"`
	InstalledAt   int64  `json:"installed_at,omitempty"`
	Message       string `json:"message,omitempty"`
}

// ModelManager 管理数据目录中的外置模型；随包模型仅作为过渡回退。
type ModelManager struct {
	Store      *Store
	BundledDir string
	InstallDir string
	// TempDir 为上传/下载分包的临时目录（fnOS @apptemp），安装结束后清空。
	TempDir string
	// Sources 为下载源目录（以 / 结尾），按顺序尝试。
	Sources []string
}

func NewModelManager(store *Store, bundledDir, installDir, tempDir string) *ModelManager {
	return &ModelManager{Store: store, BundledDir: bundledDir, InstallDir: installDir, TempDir: tempDir}
}

// ResolveModelTempDir 返回分包临时目录：优先 fnOS 官方变量 TRIM_PKGTMP
// （安装目录的 tmp -> /vol{n}/@apptemp/{appname}），缺失时由 /vol1/@appdata/<app>
// 推导同卷 /vol1/@apptemp/<app>，形态不符回退数据目录下 tmp。
func ResolveModelTempDir(dataDir string) string {
	if dir := strings.TrimSpace(os.Getenv("TRIM_PKGTMP")); dir != "" {
		return dir
	}
	if parent := filepath.Dir(dataDir); filepath.Base(parent) == "@appdata" {
		return filepath.Join(filepath.Dir(parent), "@apptemp", filepath.Base(dataDir))
	}
	return filepath.Join(dataDir, "tmp")
}

func (m *ModelManager) loadState() (ModelFileState, error) {
	var state ModelFileState
	raw := m.Store.GetSetting(modelStateSetting, "")
	if raw == "" {
		return state, nil
	}
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return ModelFileState{}, fmt.Errorf("模型状态记录无效: %w", err)
	}
	return state, nil
}

func (m *ModelManager) saveState(state ModelFileState) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return m.Store.SetSetting(modelStateSetting, string(raw))
}

func modelsComplete(dir string) bool {
	if dir == "" {
		return false
	}
	for _, name := range requiredModelFiles {
		info, err := os.Stat(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	return true
}

func (m *ModelManager) Status() ModelStatus {
	state, err := m.loadState()
	if err == nil && state.Ready {
		status := ModelStatus{
			Status: "installed", Ready: true, Source: state.Source,
			SHA256: state.SHA256, ChecksumMtime: state.ChecksumMtime, InstalledAt: state.InstalledAt,
		}
		if modelsComplete(m.InstallDir) {
			return status
		}
		status.Status = "error"
		status.Ready = false
		status.Message = "外置模型文件不完整"
		if modelsComplete(m.BundledDir) {
			status.Ready = true
			status.Message += "，当前回退内置模型"
		}
		return status
	}

	if modelsComplete(m.BundledDir) {
		return ModelStatus{Status: "builtin", Ready: true, Source: "builtin"}
	}
	if err != nil {
		return ModelStatus{Status: "error", Ready: false, Message: err.Error()}
	}
	return ModelStatus{Status: "missing", Ready: false}
}

func (m *ModelManager) ActiveDir() string {
	state, err := m.loadState()
	if err == nil && state.Ready && modelsComplete(m.InstallDir) {
		return m.InstallDir
	}
	if modelsComplete(m.BundledDir) {
		return m.BundledDir
	}
	return m.InstallDir
}

// InstallParts 接收分包与分包摘要，校验各分包后按摘要顺序合并，再核对完整包 SHA256 安装。
func (m *ModelManager) InstallParts(r *http.Request, source string) (bool, error) {
	reader, err := r.MultipartReader()
	if err != nil {
		return false, fmt.Errorf("上传请求格式无效: %w", err)
	}
	parent := filepath.Dir(m.InstallDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return false, err
	}
	if err := os.MkdirAll(m.TempDir, 0o755); err != nil {
		return false, err
	}
	uploadDir, err := os.MkdirTemp(m.TempDir, ".upload-*")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(uploadDir)

	manifestPath := filepath.Join(uploadDir, ModelPartsName)
	partPaths := map[string]string{}
	var checksumMtime int64
	hasManifest := false
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return false, err
		}
		switch part.FormName() {
		case "part":
			name := filepath.Base(part.FileName())
			if !modelPartNamePattern.MatchString(name) {
				return false, fmt.Errorf("分包文件名无效: %s", part.FileName())
			}
			if _, ok := partPaths[name]; ok {
				return false, fmt.Errorf("分包 %s 重复上传", name)
			}
			destination := filepath.Join(uploadDir, name)
			if err := copyModelUploadPart(part, destination, maxModelArchiveSize); err != nil {
				return false, err
			}
			partPaths[name] = destination
		case "manifest":
			if hasManifest {
				return false, fmt.Errorf("分包摘要文件重复上传")
			}
			hasManifest = true
			if err := copyModelUploadPart(part, manifestPath, maxModelChecksumSize); err != nil {
				return false, err
			}
		case "checksum_mtime":
			raw, err := io.ReadAll(io.LimitReader(part, 32))
			if err != nil {
				return false, err
			}
			checksumMtime, err = strconv.ParseInt(string(raw), 10, 64)
			if err != nil || checksumMtime <= 0 {
				return false, fmt.Errorf("摘要文件时间无效")
			}
		default:
			return false, fmt.Errorf("未知上传字段 %q", part.FormName())
		}
	}
	if !hasManifest || len(partPaths) == 0 || checksumMtime <= 0 {
		return false, fmt.Errorf("请上传全部分包文件、分包摘要和摘要文件时间")
	}

	manifest, err := parsePartsManifest(manifestPath)
	if err != nil {
		return false, err
	}
	if len(partPaths) != len(manifest.Parts) {
		return false, fmt.Errorf("分包数量不符：摘要记录 %d 个，实际上传 %d 个", len(manifest.Parts), len(partPaths))
	}
	archivePath := filepath.Join(uploadDir, ModelArchiveName)
	merged, err := mergeModelParts(manifest.Parts, partPaths, archivePath)
	if err != nil {
		return false, err
	}
	if !strings.EqualFold(merged, manifest.FullSHA256) {
		return false, fmt.Errorf("分包合并后的 SHA256 与摘要不符：期望 %s，实际 %s", manifest.FullSHA256, merged)
	}
	// 合并结果按完整包处理，复用单包校验与安装流程。
	summaryRaw, err := os.ReadFile(manifestPath)
	if err != nil {
		return false, err
	}
	return m.finishInstall(archivePath, merged, summaryRaw, checksumMtime, source)
}

// finishInstall 写入完整包校验并安装，成功后把分包摘要落到 appdata。
func (m *ModelManager) finishInstall(archivePath, merged string, summaryRaw []byte, checksumMtime int64, source string) (bool, error) {
	checksumPath := filepath.Join(filepath.Dir(archivePath), ModelChecksumName)
	if err := os.WriteFile(checksumPath, []byte(fmt.Sprintf("%s  %s\n", merged, ModelArchiveName)), 0o600); err != nil {
		return false, err
	}
	updated, err := m.Install(archivePath, checksumPath, checksumMtime, source)
	if err != nil {
		return false, err
	}
	// 摘要文件与模型一起存入 appdata，重装模型时不会被目录替换一并删除。
	if err := os.WriteFile(filepath.Join(filepath.Dir(m.InstallDir), ModelPartsName), summaryRaw, 0o644); err != nil {
		return false, err
	}
	return updated, nil
}

// Download 依次尝试各下载源，按远端摘要获取并校验分包后安装。
// 远端摘要与已安装模型一致时只更新摘要时间，不重复下载分包。
func (m *ModelManager) Download(ctx context.Context, client *http.Client) (bool, error) {
	if client == nil {
		client = http.DefaultClient
	}
	var lastErr error
	for _, source := range m.Sources {
		updated, err := m.downloadFrom(ctx, client, source)
		if err == nil {
			return updated, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("未配置模型下载源")
	}
	return false, lastErr
}

func (m *ModelManager) downloadFrom(ctx context.Context, client *http.Client, source string) (bool, error) {
	base := strings.TrimSuffix(source, "/") + "/"
	resp, err := httpGet(ctx, client, base+ModelPartsName)
	if err != nil {
		return false, err
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxModelChecksumSize+1))
	resp.Body.Close()
	if err != nil {
		return false, err
	}
	if len(raw) > maxModelChecksumSize {
		return false, fmt.Errorf("分包摘要文件过大")
	}
	manifest, err := parsePartsManifestData(raw)
	if err != nil {
		return false, err
	}
	checksumMtime := summaryMtime(resp)

	previous, stateErr := m.loadState()
	if stateErr == nil && previous.Ready && strings.EqualFold(previous.SHA256, manifest.FullSHA256) && modelsComplete(m.InstallDir) {
		previous.ChecksumMtime = checksumMtime
		if err := m.saveState(previous); err != nil {
			return false, err
		}
		return false, nil
	}

	if err := os.MkdirAll(m.TempDir, 0o755); err != nil {
		return false, err
	}
	downloadDir, err := os.MkdirTemp(m.TempDir, ".download-*")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(downloadDir)

	partPaths := make(map[string]string, len(manifest.Parts))
	for _, ref := range manifest.Parts {
		destination := filepath.Join(downloadDir, ref.Name)
		if err := downloadModelFile(ctx, client, base+ref.Name, destination); err != nil {
			return false, fmt.Errorf("下载分包 %s: %w", ref.Name, err)
		}
		actual, err := fileSHA256(destination)
		if err != nil {
			return false, err
		}
		if !strings.EqualFold(actual, ref.SHA256) {
			return false, fmt.Errorf("分包 SHA256 校验失败: %s", ref.Name)
		}
		partPaths[ref.Name] = destination
	}
	archivePath := filepath.Join(downloadDir, ModelArchiveName)
	merged, err := mergeModelParts(manifest.Parts, partPaths, archivePath)
	if err != nil {
		return false, err
	}
	if !strings.EqualFold(merged, manifest.FullSHA256) {
		return false, fmt.Errorf("分包合并后的 SHA256 与摘要不符：期望 %s，实际 %s", manifest.FullSHA256, merged)
	}
	return m.finishInstall(archivePath, merged, raw, checksumMtime, "download")
}

func httpGet(ctx context.Context, client *http.Client, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 %s 失败: %w", url, err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("请求 %s 失败: HTTP %d", url, resp.StatusCode)
	}
	return resp, nil
}

func downloadModelFile(ctx context.Context, client *http.Client, url, destination string) error {
	resp, err := httpGet(ctx, client, url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	file, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	written, copyErr := io.Copy(file, io.LimitReader(resp.Body, maxModelArchiveSize+1))
	closeErr := file.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if written > maxModelArchiveSize {
		return fmt.Errorf("文件超过大小限制")
	}
	return nil
}

// summaryMtime 取摘要响应的最后修改时间，缺失时用当前时间。
func summaryMtime(resp *http.Response) int64 {
	if modified := resp.Header.Get("Last-Modified"); modified != "" {
		if ts, err := http.ParseTime(modified); err == nil {
			return ts.UnixMilli()
		}
	}
	return time.Now().UnixMilli()
}

// parsePartsManifest 解析发布脚本生成的文本摘要；完整包一行，分包按合并顺序排列。
func parsePartsManifest(filePath string) (modelPartsManifest, error) {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return modelPartsManifest{}, err
	}
	return parsePartsManifestData(raw)
}

func parsePartsManifestData(raw []byte) (modelPartsManifest, error) {
	if len(raw) == 0 || len(raw) > maxModelChecksumSize {
		return modelPartsManifest{}, fmt.Errorf("分包摘要文件为空或过大")
	}
	var manifest modelPartsManifest
	seen := map[string]bool{}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 {
			return modelPartsManifest{}, fmt.Errorf("分包摘要格式无效: %q", line)
		}
		digest := strings.ToLower(fields[0])
		decoded, err := hex.DecodeString(digest)
		if err != nil || len(decoded) != sha256.Size {
			return modelPartsManifest{}, fmt.Errorf("分包摘要包含无效 SHA256: %q", line)
		}
		name := filepath.Base(strings.TrimPrefix(fields[1], "*"))
		if seen[name] {
			return modelPartsManifest{}, fmt.Errorf("分包摘要包含重复文件 %s", name)
		}
		seen[name] = true
		switch {
		case name == ModelArchiveName:
			if manifest.FullSHA256 != "" {
				return modelPartsManifest{}, fmt.Errorf("分包摘要重复记录完整包")
			}
			manifest.FullSHA256 = digest
		case modelPartNamePattern.MatchString(name):
			manifest.Parts = append(manifest.Parts, modelPartRef{Name: name, SHA256: digest})
		default:
			return modelPartsManifest{}, fmt.Errorf("分包摘要包含未知文件 %s", name)
		}
	}
	if manifest.FullSHA256 == "" {
		return modelPartsManifest{}, fmt.Errorf("分包摘要缺少完整包 SHA256")
	}
	if len(manifest.Parts) == 0 {
		return modelPartsManifest{}, fmt.Errorf("分包摘要缺少分包记录")
	}
	return manifest, nil
}

// mergeModelParts 按摘要顺序校验并合并分包，返回合并结果的 SHA256。
func mergeModelParts(parts []modelPartRef, paths map[string]string, destination string) (string, error) {
	out, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	for _, ref := range parts {
		source, ok := paths[ref.Name]
		if !ok {
			out.Close()
			return "", fmt.Errorf("缺少分包 %s", ref.Name)
		}
		actual, err := fileSHA256(source)
		if err != nil {
			out.Close()
			return "", err
		}
		if !strings.EqualFold(actual, ref.SHA256) {
			out.Close()
			return "", fmt.Errorf("分包 SHA256 校验失败: %s", ref.Name)
		}
		file, err := os.Open(source)
		if err != nil {
			out.Close()
			return "", err
		}
		_, copyErr := io.Copy(io.MultiWriter(out, hash), file)
		closeErr := file.Close()
		if copyErr == nil {
			copyErr = closeErr
		}
		if copyErr != nil {
			out.Close()
			return "", copyErr
		}
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func copyModelUploadPart(reader io.Reader, destination string, limit int64) error {
	file, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	written, copyErr := io.Copy(file, io.LimitReader(reader, limit+1))
	closeErr := file.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if written > limit {
		return fmt.Errorf("上传文件 %s 超过大小限制", filepath.Base(destination))
	}
	return nil
}

// Install 校验并安装模型包。SHA256 未变化时只更新校验文件时间，不替换文件。
func (m *ModelManager) Install(archivePath, checksumPath string, checksumMtime int64, source string) (bool, error) {
	expected, err := expectedModelSHA256(checksumPath)
	if err != nil {
		return false, err
	}
	actual, err := fileSHA256(archivePath)
	if err != nil {
		return false, err
	}
	if !strings.EqualFold(expected, actual) {
		return false, fmt.Errorf("模型包 SHA256 校验失败：期望 %s，实际 %s", expected, actual)
	}

	previous, err := m.loadState()
	if err != nil {
		return false, err
	}
	if previous.Ready && strings.EqualFold(previous.SHA256, actual) {
		previous.ChecksumMtime = checksumMtime
		if err := m.saveState(previous); err != nil {
			return false, err
		}
		return false, nil
	}

	parent := filepath.Dir(m.InstallDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return false, err
	}
	staging, err := os.MkdirTemp(parent, ".v1-*")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(staging)
	if err := extractModelArchive(archivePath, staging); err != nil {
		return false, err
	}
	if !modelsComplete(staging) {
		return false, fmt.Errorf("模型包缺少必需文件")
	}

	backup := m.InstallDir + ".previous"
	if err := os.RemoveAll(backup); err != nil {
		return false, err
	}
	hadPrevious := false
	if _, err := os.Stat(m.InstallDir); err == nil {
		hadPrevious = true
		if err := os.Rename(m.InstallDir, backup); err != nil {
			return false, err
		}
	} else if !os.IsNotExist(err) {
		return false, err
	}
	if err := os.Rename(staging, m.InstallDir); err != nil {
		if hadPrevious {
			_ = os.Rename(backup, m.InstallDir)
		}
		return false, err
	}

	state := ModelFileState{
		Ready: true, Source: source, SHA256: actual,
		ChecksumMtime: checksumMtime, InstalledAt: time.Now().Unix(),
	}
	if err := m.saveState(state); err != nil {
		_ = os.RemoveAll(m.InstallDir)
		if hadPrevious {
			_ = os.Rename(backup, m.InstallDir)
		}
		return false, err
	}
	_ = os.RemoveAll(backup)
	return true, nil
}

func expectedModelSHA256(checksumPath string) (string, error) {
	raw, err := os.ReadFile(checksumPath)
	if err != nil {
		return "", err
	}
	if len(raw) == 0 || len(raw) > maxModelChecksumSize {
		return "", fmt.Errorf("SHA256 校验文件为空或过大")
	}
	fields := strings.Fields(string(raw))
	if len(fields) != 2 {
		return "", fmt.Errorf("SHA256 校验文件格式无效")
	}
	digest := strings.ToLower(fields[0])
	decoded, err := hex.DecodeString(digest)
	if err != nil || len(decoded) != sha256.Size {
		return "", fmt.Errorf("SHA256 校验值无效")
	}
	name := strings.TrimPrefix(fields[1], "*")
	if filepath.Base(name) != ModelArchiveName {
		return "", fmt.Errorf("SHA256 校验文件未指向 %s", ModelArchiveName)
	}
	return digest, nil
}

func fileSHA256(filePath string) (string, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func extractModelArchive(archivePath, destination string) error {
	file, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		return fmt.Errorf("模型包不是有效的 gzip 文件: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	var total int64
	for {
		header, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("读取模型包失败: %w", err)
		}
		isDir := header.Typeflag == tar.TypeDir
		name := header.Name
		if isDir {
			name = strings.TrimSuffix(name, "/")
		}
		clean := path.Clean(name)
		if name == "" || clean != name || path.IsAbs(name) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
			return fmt.Errorf("模型包包含不安全路径 %q", header.Name)
		}
		parts := strings.Split(clean, "/")
		if !allowedModelDirs[parts[0]] {
			return fmt.Errorf("模型包包含未知目录 %q", parts[0])
		}
		target := filepath.Join(destination, filepath.FromSlash(clean))
		if isDir {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeRegA {
			return fmt.Errorf("模型包仅允许普通文件和目录: %q", header.Name)
		}
		if header.Size < 0 || header.Size > maxModelUnpackedSize-total {
			return fmt.Errorf("模型包解压后超过大小限制")
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return err
		}
		written, copyErr := io.Copy(out, tr)
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		if written != header.Size {
			return fmt.Errorf("模型文件不完整: %q", header.Name)
		}
		total += written
	}
}
