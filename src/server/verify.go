package server

import (
	"errors"
	"io/fs"
	"os"
	"time"
)

// 标签校验结论常量，作为前端状态点的覆盖值。
const (
	tagVerifySynced   = "synced"   // 文件标签与数据库完全一致
	tagVerifyUnsynced = "unsynced" // 文件标签与数据库不一致（待回写）
	tagVerifyChecking = "checking" // 检测到文件变更，正在校验真实标签
	tagVerifyMissing  = "missing"  // 音频文件不存在或已被移动
)

// verifyRetryCooldown 为读标签失败后允许再次尝试的最短间隔。
const verifyRetryCooldown = 30 * time.Second

// verifyCooldown 按 mtime 记录失败退避窗口；mtime 变化视为新文件状态，立即重试。
type verifyCooldown struct {
	mtime int64
	until int64
}

// VerifyTagState 批量判定指定曲目的真实标签状态。
// 返回 map[fileID] 状态指针：非 nil 为覆盖状态（synced/unsynced/checking/missing）；
// nil 表示不适用（多副本部分存在、无分类结果、文件未变更或非不存在的不可读），
// 前端应回落到原有的时间戳逻辑（tagged_at vs updated_at）。
func (s *Scanner) VerifyTagState(fileIDs []string) map[string]*string {
	out := make(map[string]*string, len(fileIDs))
	for _, id := range fileIDs {
		out[id] = s.verifyOne(id)
	}
	return out
}

func (s *Scanner) verifyOne(fileID string) *string {
	track, err := s.Store.FindTrackByFileID(fileID)
	if err != nil {
		return nil
	}
	files, err := s.Store.ListFilesByFileID(fileID)
	if err != nil || len(files) == 0 {
		return nil // 无文件记录：状态点无从判定，跳过校验
	}
	if len(GenreValues(track)) == 0 {
		return nil // 无分类结果，期望值为空，不校验
	}
	if len(files) > 1 {
		// 多副本只有一个状态点：仅全部副本都不存在时判为缺失；
		// 部分副本存在无法表达，回落旧逻辑，由试听接口选第一个可读副本。
		allMissing := true
		for _, f := range files {
			if _, err := os.Stat(f.Path); !errors.Is(err, fs.ErrNotExist) {
				allMissing = false
				break
			}
		}
		if allMissing {
			st := tagVerifyMissing
			return &st
		}
		return nil
	}
	info, err := os.Stat(files[0].Path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			st := tagVerifyMissing
			return &st
		}
		return nil // 其它不可读错误不冒充文件缺失，回落旧逻辑
	}
	curMtime := info.ModTime().Unix()
	if curMtime == files[0].Mtime {
		return nil // 文件自上次扫描/回写后未变更，沿用旧逻辑
	}
	// 文件已变更：命中已落库的校验结论则直接复用，无需再读文件
	if track.TagVerifyMtime == curMtime && track.TagVerifyState != "" {
		st := track.TagVerifyState
		return &st
	}
	// 尚未在此 mtime 校验过：读取失败后按内存冷却退避，避免前端每秒重拉形成持续读盘。
	if c, ok := s.verifyFailedAt.Load(fileID); ok {
		v := c.(verifyCooldown)
		if v.mtime == curMtime && time.Now().UnixNano() < v.until {
			return nil // 冷却期内回落旧逻辑，不再读文件
		}
	}
	// 先返回 checking，后台异步读取真实标签
	s.queueVerify(fileID)
	checking := tagVerifyChecking
	return &checking
}

// queueVerify 触发一次后台异步校验；已在途的 file_id 不会重复入队。
func (s *Scanner) queueVerify(fileID string) {
	if s.verifyWorker == nil {
		return
	}
	if _, loaded := s.verifyInFlight.LoadOrStore(fileID, struct{}{}); loaded {
		return
	}
	Go("verify-tag:"+fileID, func() { s.runVerify(fileID) })
}

func (s *Scanner) runVerify(fileID string) {
	defer s.verifyInFlight.Delete(fileID)

	track, err := s.Store.FindTrackByFileID(fileID)
	if err != nil {
		return
	}
	files, err := s.Store.ListFilesByFileID(fileID)
	if err != nil || len(files) != 1 {
		return
	}
	if len(GenreValues(track)) == 0 {
		return
	}
	info, err := os.Stat(files[0].Path)
	if err != nil {
		return
	}
	curMtime := info.ModTime().Unix()
	if curMtime == files[0].Mtime {
		return // 期间已被扫描/回写刷新，无需校验
	}

	resp, err := s.verifyWorker.Call(map[string]any{
		"cmd":        "read_tags",
		"audio_path": files[0].Path,
	})
	if err != nil || !resp.OK {
		// 读取失败不落库，但记录内存冷却窗口：期间不再入队读文件，
		// 避免前端见 checking 每秒重拉、后端反复读盘。mtime 变化或冷却到期后自动重试。
		s.verifyFailedAt.Store(fileID, verifyCooldown{
			mtime: curMtime,
			until: time.Now().Add(verifyRetryCooldown).UnixNano(),
		})
		return
	}
	s.verifyFailedAt.Delete(fileID)
	fileGenres := resp.OriginalGenre

	// 数据库未存用户标签时，从文件补读落库，使“数据库存储该文件全部标签”成立；
	// 之后再做完全相等比较。管理标签的缺失仍会被正确判为不一致。
	if track.OtherGenre == nil {
		other := OtherGenreValues(fileGenres)
		if err := s.Store.SetOtherGenre(fileID, other); err == nil {
			track.OtherGenre = other
		}
	}

	expected := append(GenreValues(track), track.OtherGenre...)
	state := tagVerifyUnsynced
	if EqualGenreSet(expected, fileGenres) {
		state = tagVerifySynced
	}
	_ = s.Store.SetTagVerify(fileID, curMtime, state)
}

// ExistingAudioPath 返回某曲目副本中第一个真实存在的音频文件路径，跳过不存在的路径与目录。
// 仅由用户双击曲名跳转时按需调用，不参与空闲轮询，避免唤醒 NAS 磁盘。
func (s *Store) ExistingAudioPath(fileID string) string {
	files, err := s.ListFilesByFileID(fileID)
	if err != nil {
		return ""
	}
	for _, f := range files {
		st, err := os.Stat(f.Path)
		if err != nil || st.IsDir() {
			continue
		}
		return f.Path
	}
	return ""
}
