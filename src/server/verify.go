package server

import "os"

// 标签校验结论常量，作为前端状态点的覆盖值。
const (
	tagVerifySynced   = "synced"   // 文件标签与数据库完全一致
	tagVerifyUnsynced = "unsynced" // 文件标签与数据库不一致（待回写）
	tagVerifyChecking = "checking" // 检测到文件变更，正在校验真实标签
)

// VerifyTagState 批量判定指定曲目的真实标签状态。
// 返回 map[fileID] 状态指针：非 nil 为覆盖状态（synced/unsynced/checking）；
// nil 表示不适用（多副本、无分类结果、文件未变更或不可读），前端应回落到
// 原有的时间戳逻辑（tagged_at vs updated_at）。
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
	if err != nil || len(files) != 1 {
		return nil // 多副本或不存在：状态点无法代表每个文件，跳过校验
	}
	if len(GenreValues(track)) == 0 {
		return nil // 无分类结果，期望值为空，不校验
	}
	info, err := os.Stat(files[0].Path)
	if err != nil {
		return nil // 文件不可读，跳过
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
	// 尚未在此 mtime 校验过：先返回 checking，后台异步读取真实标签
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
		// 读取失败不落库，保持 checking，下次轮询自动重试
		return
	}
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
